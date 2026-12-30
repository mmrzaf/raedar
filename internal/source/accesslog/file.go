package accesslog

import (
	"bufio"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// errNoLine reports that the file has no complete line available.
var errNoLine = errors.New("no complete line")

// errLineTooLong reports that a complete line was longer than the buffer and
// was skipped; the position returned with it is after the line.
var errLineTooLong = errors.New("line too long")

// headSize is how many bytes from the start of a file a position checks
// besides the inode. A deleted file's inode can go at once to the file that
// replaces it, as when logrotate compresses the rotated file; the first line,
// which carries its time, tells the two apart.
const headSize = 256

// filePosition is the reader position in file mode.
type filePosition struct {
	Inode  uint64 `json:"inode"`
	Offset int64  `json:"offset"`
	// Head is the CRC-32 of the file's first HeadLength bytes: headSize, or
	// Offset when that is smaller. Positions saved by 1.0 have none and are
	// matched by inode alone.
	Head       uint32 `json:"head,omitempty"`
	HeadLength int64  `json:"head_length,omitempty"`
	// Time is the time of the last line read, zero when unknown.
	Time time.Time `json:"time,omitzero"`
}

// names reports whether file is the file the position was saved in, by the
// checksum of its first bytes; the caller has compared the inode.
func (p *filePosition) names(file *os.File) (bool, error) {
	if p.HeadLength <= 0 {
		return true, nil
	}
	head := make([]byte, p.HeadLength)
	if _, err := file.ReadAt(head, 0); err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, fmt.Errorf("read access log: %w", err)
	}
	return crc32.ChecksumIEEE(head) == p.Head, nil
}

// follower reads one access log file, following it like tail -F. It detects
// rotation by inode change and truncation by a size smaller than the current
// offset. After a rotation the file that was rotated away is read to its end
// before the follower moves on to the file that replaced it.
type follower struct {
	path       string
	file       *os.File
	reader     *bufio.Reader
	pending    []byte
	discarding bool
	inode      uint64
	offset     int64
	// head holds the first bytes of the file, min(offset, headSize) of them.
	head []byte

	// queue holds the files to read after the current one, oldest first;
	// the last is the newest file seen at path.
	queue []*os.File
}

// resume describes where a follower started reading.
type resume struct {
	// Lost reports that lines written after the saved position could not be
	// found: the file was rotated away and is gone, or it was truncated.
	Lost bool
}

// openFollower opens the access log file. Without a saved position it starts
// at the end of the file. With one, it continues exactly after the last line
// read: in the file itself, or, when the file was rotated while Raedar was
// stopped, in the rotated file found by its inode next to it, followed by any
// later rotated files and then the current file from its start. When the
// rotated file is gone or the file was truncated, reading starts at the
// beginning of the current file and the result reports lost lines.
func openFollower(path string, position *filePosition) (*follower, resume, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, resume{}, fmt.Errorf("open access log: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, resume{}, fmt.Errorf("stat access log: %w", err)
	}
	current := inodeOf(info)
	if position == nil || position.Inode == 0 {
		return startFollower(path, file, current, info.Size(), nil, resume{})
	}
	same := position.Inode == current
	if same {
		if same, err = position.names(file); err != nil {
			file.Close()
			return nil, resume{}, err
		}
	}
	switch {
	case same && position.Offset >= 0 && position.Offset <= info.Size():
		return startFollower(path, file, current, position.Offset, nil, resume{})
	case same:
		return startFollower(path, file, current, 0, nil, resume{Lost: true})
	}
	rotated, err := rotatedFiles(path, position, current)
	if err != nil {
		file.Close()
		return nil, resume{}, err
	}
	if len(rotated) == 0 {
		return startFollower(path, file, current, 0, nil, resume{Lost: true})
	}
	first := rotated[0]
	firstInfo, err := first.Stat()
	if err != nil {
		closeAll(append(rotated, file))
		return nil, resume{}, fmt.Errorf("stat rotated access log: %w", err)
	}
	offset, lost := position.Offset, false
	if offset < 0 || offset > firstInfo.Size() {
		offset, lost = 0, true
	}
	queue := append(rotated[1:], file)
	return startFollower(path, first, position.Inode, offset, queue, resume{Lost: lost})
}

// startFollower returns a follower reading file from offset.
func startFollower(path string, file *os.File, inode uint64, offset int64, queue []*os.File, started resume) (*follower, resume, error) {
	head := make([]byte, min(offset, headSize))
	if _, err := file.ReadAt(head, 0); err != nil {
		closeAll(append(queue, file))
		return nil, resume{}, fmt.Errorf("read access log: %w", err)
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		closeAll(append(queue, file))
		return nil, resume{}, fmt.Errorf("seek access log: %w", err)
	}
	return &follower{
		path:   path,
		file:   file,
		reader: bufio.NewReader(file),
		inode:  inode,
		offset: offset,
		head:   head,
		queue:  queue,
	}, started, nil
}

// rotatedFiles opens the file the position was saved in, found next to path,
// and the files rotated after it, oldest first. Rotated files share the access
// log's name as a prefix (access.log.1, access.log-20261217); compressed ones
// cannot be read and are skipped. It returns nothing when the saved file is
// gone.
func rotatedFiles(path string, position *filePosition, current uint64) ([]*os.File, error) {
	dir, base := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list access log directory: %w", err)
	}
	type candidate struct {
		path     string
		modified time.Time
		inode    uint64
	}
	var candidates []candidate
	var savedAt time.Time
	found := false
	for _, entry := range entries {
		name := entry.Name()
		if name == base || !strings.HasPrefix(name, base) || compressed(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		inode := inodeOf(info)
		if inode == current {
			continue
		}
		candidates = append(candidates, candidate{path: filepath.Join(dir, name), modified: info.ModTime(), inode: inode})
		if inode == position.Inode {
			named, err := namedBy(position, filepath.Join(dir, name))
			if err != nil {
				return nil, err
			}
			if named {
				savedAt, found = info.ModTime(), true
			}
		}
	}
	if !found {
		return nil, nil
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].modified.Before(candidates[j].modified) })
	var files []*os.File
	for _, c := range candidates {
		if c.inode != position.Inode && !c.modified.After(savedAt) {
			continue
		}
		file, err := os.Open(c.path)
		if err != nil {
			closeAll(files)
			return nil, fmt.Errorf("open rotated access log: %w", err)
		}
		files = append(files, file)
	}
	return files, nil
}

// namedBy reports whether the file at path is the one position was saved in.
func namedBy(position *filePosition, path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open rotated access log: %w", err)
	}
	defer file.Close()
	return position.names(file)
}

// compressed reports whether a rotated file name has a compression suffix.
func compressed(name string) bool {
	for _, suffix := range []string{".gz", ".bz2", ".xz", ".zst", ".lz4", ".zip"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// next returns the next complete line and the position after it, or errNoLine
// when no complete line is available yet.
func (f *follower) next() (string, filePosition, error) {
	if err := f.checkRotation(); err != nil {
		return "", filePosition{}, err
	}
	for {
		text, position, err := f.readLine()
		if err == nil {
			return text, position, nil
		}
		if errors.Is(err, errLineTooLong) {
			return "", position, err
		}
		if !errors.Is(err, errNoLine) {
			return "", filePosition{}, err
		}
		if f.grew() {
			continue // more bytes arrived in the file being read
		}
		// A rotated file waiting in the queue is complete; the newest file
		// is switched to only once it has content, so the file being read
		// can still receive the writes Traefik makes before it reopens.
		if len(f.queue) > 1 || (len(f.queue) == 1 && hasData(f.queue[0])) {
			if err := f.advance(); err != nil {
				return "", filePosition{}, err
			}
			continue
		}
		return "", filePosition{}, errNoLine
	}
}

// position returns where the follower is in the file it reads.
func (f *follower) position() filePosition {
	return filePosition{
		Inode: f.inode, Offset: f.offset,
		Head: crc32.ChecksumIEEE(f.head), HeadLength: int64(len(f.head)),
	}
}

// readLine reads one complete line from the file being followed. A line
// longer than maxLineBytes is discarded up to its newline and reported with
// errLineTooLong instead of growing pending without bound.
func (f *follower) readLine() (string, filePosition, error) {
	for {
		chunk, err := f.reader.ReadSlice('\n')
		if missing := headSize - len(f.head); missing > 0 {
			f.head = append(f.head, chunk[:min(missing, len(chunk))]...)
		}
		f.offset += int64(len(chunk))
		if !f.discarding && len(f.pending)+len(chunk) > maxLineBytes {
			f.discarding = true
			f.pending = f.pending[:0]
		}
		if !f.discarding {
			f.pending = append(f.pending, chunk...)
		}
		switch {
		case err == nil:
			if f.discarding {
				f.discarding = false
				return "", f.position(), errLineTooLong
			}
			text := string(f.pending)
			f.pending = f.pending[:0]
			return strings.TrimRight(text, "\r\n"), f.position(), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return "", filePosition{}, errNoLine
		default:
			return "", filePosition{}, fmt.Errorf("read access log: %w", err)
		}
	}
}

// checkRotation detects a truncated file and queues the file that replaced a
// rotated one.
func (f *follower) checkRotation() error {
	info, err := os.Stat(f.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // the file comes back after a rotation
		}
		return fmt.Errorf("stat access log: %w", err)
	}
	inode := inodeOf(info)
	newest := f.inode
	if len(f.queue) > 0 {
		last, err := f.queue[len(f.queue)-1].Stat()
		if err != nil {
			return fmt.Errorf("stat access log: %w", err)
		}
		newest = inodeOf(last)
	}
	switch {
	case inode == f.inode && len(f.queue) == 0:
		if info.Size() < f.offset {
			// The file was truncated in place.
			if _, err := f.file.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("seek access log: %w", err)
			}
			f.reader.Reset(f.file)
			f.pending = f.pending[:0]
			f.discarding = false
			f.head = f.head[:0]
			f.offset = 0
		}
	case inode != newest:
		replacement, err := os.Open(f.path)
		if err != nil {
			return fmt.Errorf("open access log: %w", err)
		}
		f.queue = append(f.queue, replacement)
	}
	return nil
}

// advance moves on to the next queued file.
func (f *follower) advance() error {
	next := f.queue[0]
	info, err := next.Stat()
	if err != nil {
		return fmt.Errorf("stat access log: %w", err)
	}
	old := f.file
	f.file = next
	f.queue = f.queue[1:]
	f.reader.Reset(f.file)
	f.pending = f.pending[:0]
	f.discarding = false
	f.inode = inodeOf(info)
	f.offset = 0
	f.head = nil
	if err := old.Close(); err != nil {
		return fmt.Errorf("close access log: %w", err)
	}
	return nil
}

// grew reports whether the file being read has bytes beyond the current
// offset.
func (f *follower) grew() bool {
	info, err := f.file.Stat()
	return err == nil && info.Size() > f.offset
}

// close closes the open files.
func (f *follower) close() error {
	closeAll(f.queue)
	return f.file.Close()
}

// closeAll closes files whose close errors cannot change the outcome.
func closeAll(files []*os.File) {
	for _, file := range files {
		file.Close()
	}
}

// hasData reports whether a file has content.
func hasData(file *os.File) bool {
	info, err := file.Stat()
	return err == nil && info.Size() > 0
}

// inodeOf returns the inode of a file.
func inodeOf(info fs.FileInfo) uint64 {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return stat.Ino
	}
	return 0
}

package accesslog

import (
	"bufio"
	"errors"
	"fmt"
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

// filePosition is the reader position in file mode.
type filePosition struct {
	Inode  uint64 `json:"inode"`
	Offset int64  `json:"offset"`
	// Time is the time of the last line read, zero when unknown.
	Time time.Time `json:"time,omitzero"`
}

// follower reads one access log file, following it like tail -F. It detects
// rotation by inode change and truncation by a size smaller than the current
// offset. After a rotation the file that was rotated away is read to its end
// before the follower moves on to the file that replaced it.
type follower struct {
	path    string
	file    *os.File
	reader  *bufio.Reader
	pending []byte
	inode   uint64
	offset  int64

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
	switch {
	case position == nil || position.Inode == 0:
		return startFollower(path, file, current, info.Size(), nil, resume{})
	case position.Inode == current && position.Offset >= 0 && position.Offset <= info.Size():
		return startFollower(path, file, current, position.Offset, nil, resume{})
	case position.Inode == current:
		return startFollower(path, file, current, 0, nil, resume{Lost: true})
	}
	rotated, err := rotatedFiles(path, position.Inode, current)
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
		queue:  queue,
	}, started, nil
}

// rotatedFiles opens the file with inode saved next to path, and the files
// rotated after it, oldest first. Rotated files share the access log's name as
// a prefix (access.log.1, access.log-20261217); compressed ones cannot be
// read and are skipped. It returns nothing when the saved file is gone.
func rotatedFiles(path string, saved, current uint64) ([]*os.File, error) {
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
		if inode == saved {
			savedAt, found = info.ModTime(), true
		}
	}
	if !found {
		return nil, nil
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].modified.Before(candidates[j].modified) })
	var files []*os.File
	for _, c := range candidates {
		if c.inode != saved && !c.modified.After(savedAt) {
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

// readLine reads one complete line from the file being followed.
func (f *follower) readLine() (string, filePosition, error) {
	for {
		chunk, err := f.reader.ReadSlice('\n')
		f.pending = append(f.pending, chunk...)
		f.offset += int64(len(chunk))
		switch {
		case err == nil:
			text := string(f.pending)
			f.pending = f.pending[:0]
			return strings.TrimRight(text, "\r\n"), filePosition{Inode: f.inode, Offset: f.offset}, nil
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
	f.inode = inodeOf(info)
	f.offset = 0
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

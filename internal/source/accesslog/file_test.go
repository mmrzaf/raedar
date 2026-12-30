package accesslog

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// followerLines reads the lines a follower can produce right now.
func followerLines(t *testing.T, reader *follower) []string {
	t.Helper()
	var lines []string
	for {
		text, _, err := reader.next()
		if errors.Is(err, errNoLine) {
			return lines
		}
		if err != nil {
			t.Fatalf("next() error = %v", err)
		}
		lines = append(lines, text)
	}
}

func TestFollowerTreatsAnUnknownInodeAsNoPosition(t *testing.T) {
	path := writeFile(t, "a", "b", "c")
	reader, _, err := openFollower(path, &filePosition{Inode: 0, Offset: 0})
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	// A position of inode zero names no file, so reading starts at the end.
	if got := followerLines(t, reader); len(got) != 0 {
		t.Fatalf("lines = %v, want none when starting at the end", got)
	}
	appendFile(t, path, "d")
	if got := followerLines(t, reader); len(got) != 1 || got[0] != "d" {
		t.Errorf("lines = %v, want the appended line", got)
	}
}

func TestFollowerReadsFromASavedPosition(t *testing.T) {
	path := writeFile(t, "a", "b", "c")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	reader, _, err := openFollower(path, &filePosition{Inode: inodeOf(info), Offset: 0})
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	lines := followerLines(t, reader)
	if len(lines) != 3 || lines[0] != "a" || lines[2] != "c" {
		t.Fatalf("lines = %v, want a, b and c", lines)
	}
}

func TestFollowerKeepsAPartialLine(t *testing.T) {
	path := writeFile(t, "complete")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := file.WriteString("partial"); err != nil {
		t.Fatalf("write: %v", err)
	}
	file.Close()
	reader, _, err := openFollower(path, &filePosition{Inode: inodeOf(info), Offset: 0})
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	appendFile(t, path, " rest")
	lines := followerLines(t, reader)
	if len(lines) != 2 || lines[0] != "complete" || lines[1] != "partial rest" {
		t.Errorf("lines = %v, want the completed line", lines)
	}
}

func TestFollowerFinishesTheRotatedFile(t *testing.T) {
	path := writeFile(t, "old-1", "old-2", "old-3")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	rotated := path + ".1"
	reader, _, err := openFollower(path, &filePosition{Inode: inodeOf(info), Offset: 0})
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	// Read one line, then rotate the file the way logrotate does.
	text, _, err := reader.next()
	if err != nil || text != "old-1" {
		t.Fatalf("next() = %q, %v, want old-1", text, err)
	}
	if err := os.Rename(path, rotated); err != nil {
		t.Fatalf("rename: %v", err)
	}
	appendFile(t, path, "new-1", "new-2")
	lines := followerLines(t, reader)
	want := []string{"old-2", "old-3", "new-1", "new-2"}
	if len(lines) != len(want) {
		t.Fatalf("lines = %v, want %v", lines, want)
	}
	for i, line := range want {
		if lines[i] != line {
			t.Errorf("line %d = %q, want %q", i, lines[i], line)
		}
	}
}

func TestFollowerDetectsTruncation(t *testing.T) {
	path := writeFile(t, "old-1", "old-2")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	reader, _, err := openFollower(path, &filePosition{Inode: inodeOf(info), Offset: 0})
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	if lines := followerLines(t, reader); len(lines) != 2 {
		t.Fatalf("lines = %v, want 2", lines)
	}
	// Copy-truncate: the file shrinks while keeping its inode.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	appendFile(t, path, "new-1")
	lines := followerLines(t, reader)
	if len(lines) != 1 || lines[0] != "new-1" {
		t.Errorf("lines = %v, want the line written after the truncation", lines)
	}
}

// inode returns the inode of the file at path.
func inode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	return inodeOf(info)
}

// savedAfter returns the position the follower saves after the first n lines
// of the file.
func savedAfter(t *testing.T, path string, n int) *filePosition {
	t.Helper()
	reader, _, err := openFollower(path, &filePosition{Inode: inode(t, path)})
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	var position filePosition
	for i := 0; i < n; i++ {
		if _, position, err = reader.next(); err != nil {
			t.Fatalf("next() error = %v", err)
		}
	}
	if position.Offset != lineEnd(t, path, n) || position.HeadLength != position.Offset {
		t.Fatalf("saved position = %+v, want the end of line %d with its head", position, n)
	}
	return &position
}

// lineEnd returns the offset just after the first n lines of the file.
func lineEnd(t *testing.T, path string, n int) int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	offset := 0
	for i := 0; i < n; i++ {
		offset += strings.IndexByte(string(data[offset:]), '\n') + 1
	}
	return int64(offset)
}

// assertLines fails unless lines equals want.
func assertLines(t *testing.T, lines, want []string) {
	t.Helper()
	if strings.Join(lines, ",") != strings.Join(want, ",") {
		t.Errorf("lines = %v, want %v", lines, want)
	}
}

func TestFollowerStartsAtTheEndWithoutAPosition(t *testing.T) {
	path := writeFile(t, "a", "b")
	reader, started, err := openFollower(path, nil)
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	if started.Lost {
		t.Error("Lost = true on a first start")
	}
	assertLines(t, followerLines(t, reader), nil)
}

func TestFollowerResumesInTheFileRotatedWhileStopped(t *testing.T) {
	path := writeFile(t, "old-1", "old-2", "old-3")
	saved := savedAfter(t, path, 1)
	// While Raedar is stopped the log is rotated twice.
	if err := os.Rename(path, path+".2"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	appendFile(t, path, "mid-1")
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	appendFile(t, path, "new-1", "new-2")
	// A compressed rotation and an unrelated file are ignored.
	if err := os.WriteFile(path+".3.gz", []byte("binary"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "other.log"), []byte("other\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	reader, started, err := openFollower(path, saved)
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	if started.Lost {
		t.Error("Lost = true, want the rotated files found")
	}
	assertLines(t, followerLines(t, reader), []string{"old-2", "old-3", "mid-1", "new-1", "new-2"})
	appendFile(t, path, "new-3")
	assertLines(t, followerLines(t, reader), []string{"new-3"})
}

func TestFollowerReadsTheNewFileWhenTheRotatedOneIsGone(t *testing.T) {
	path := writeFile(t, "old-1", "old-2")
	saved := savedAfter(t, path, 1)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	appendFile(t, path, "new-1", "new-2")
	reader, started, err := openFollower(path, saved)
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	if !started.Lost {
		t.Error("Lost = false, want the missing lines reported")
	}
	assertLines(t, followerLines(t, reader), []string{"new-1", "new-2"})
}

// TestFollowerTellsAReusedInodeByItsFirstLine covers a log deleted while
// Raedar was stopped whose inode went to the new file, as some filesystems do
// at once. Rewriting the file in place keeps the inode on every filesystem.
func TestFollowerTellsAReusedInodeByItsFirstLine(t *testing.T) {
	path := writeFile(t, "old-1", "old-2")
	saved := savedAfter(t, path, 1)
	if err := os.WriteFile(path, []byte("new-1\nnew-2\n"), 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if inode(t, path) != saved.Inode {
		t.Fatal("the rewrite changed the inode")
	}
	reader, started, err := openFollower(path, saved)
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	if !started.Lost {
		t.Error("Lost = false, want the lines of the replaced file reported")
	}
	assertLines(t, followerLines(t, reader), []string{"new-1", "new-2"})
}

// TestFollowerResumesAPositionWithoutHead covers a position saved by 1.0,
// which names its file by inode alone.
func TestFollowerResumesAPositionWithoutHead(t *testing.T) {
	path := writeFile(t, "old-1", "old-2")
	reader, started, err := openFollower(path, &filePosition{Inode: inode(t, path), Offset: lineEnd(t, path, 1)})
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	if started.Lost {
		t.Error("Lost = true, want the 1.0 position resumed")
	}
	assertLines(t, followerLines(t, reader), []string{"old-2"})
}

func TestFollowerReadsFromTheStartAfterATruncationWhileStopped(t *testing.T) {
	path := writeFile(t, "old-1", "old-2", "old-3")
	saved := savedAfter(t, path, 3)
	if err := os.Truncate(path, 0); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	appendFile(t, path, "new-1")
	reader, started, err := openFollower(path, saved)
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	if !started.Lost {
		t.Error("Lost = false, want the truncation reported")
	}
	assertLines(t, followerLines(t, reader), []string{"new-1"})
}

func TestFollowerSkipsAnOversizedLine(t *testing.T) {
	huge := strings.Repeat("x", maxLineBytes+64)
	path := writeFile(t, "first", huge, "after")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	reader, _, err := openFollower(path, &filePosition{Inode: inodeOf(info), Offset: 0})
	if err != nil {
		t.Fatalf("openFollower() error = %v", err)
	}
	defer reader.close()
	text, _, err := reader.next()
	if err != nil || text != "first" {
		t.Fatalf("next() = %q, %v; want first", text, err)
	}
	text, position, err := reader.next()
	if !errors.Is(err, errLineTooLong) || text != "" {
		t.Fatalf("next() over the long line = %q, %v; want errLineTooLong", text, err)
	}
	if position.Offset != lineEnd(t, path, 2) {
		t.Errorf("position offset = %d, want %d after the skipped line", position.Offset, lineEnd(t, path, 2))
	}
	text, _, err = reader.next()
	if err != nil || text != "after" {
		t.Fatalf("next() after the long line = %q, %v; want after", text, err)
	}
	if len(reader.pending) != 0 {
		t.Errorf("pending = %d bytes after the oversized line, want empty", len(reader.pending))
	}
}

func TestFollowerReportsAMissingFile(t *testing.T) {
	_, _, err := openFollower(filepath.Join(t.TempDir(), "missing.log"), nil)
	if err == nil {
		t.Fatal("openFollower() error = nil, want an error")
	}
}

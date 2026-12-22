// Package runlog reads an agent run's log (agent.log) for the owner's browser: a bounded piece by
// offset, turned into short readable lines with secrets redacted (T-84).
//
// Read runs where the file can be read: in Baton (local and satellite roles) or in the runner, which
// owns the server role's log directory. It takes a run id, never a path, and follows no link.
package runlog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"syscall"
)

// FileName is the log's name in a run's log directory.
const FileName = "agent.log"

// MaxRaw bounds what one Read returns. A log line longer than this is skipped.
const MaxRaw = 256 << 10

// Tail as the offset asks for the end of the log.
const Tail int64 = -1

// ErrBadRequest is a run id or an offset that is not one.
var ErrBadRequest = errors.New("bad run id or offset")

// ErrNotRegular is a log (or its directory) that is a link or another special file.
var ErrNotRegular = errors.New("the run's log is not a regular file")

var idPattern = regexp.MustCompile(`^r-[0-9]+-[0-9a-f]+$`)

// ValidID reports whether id has the form of a dispatched run's id.
func ValidID(id string) bool { return len(id) <= 64 && idPattern.MatchString(id) }

// Chunk is a piece of a log: whole lines only.
type Chunk struct {
	Data []byte `json:"data,omitempty"`
	// Start is the offset of Data, Next where the next Read goes on, Size the log's size now.
	Start int64 `json:"start"`
	Next  int64 `json:"next"`
	Size  int64 `json:"size"`
	// Long: a line over MaxRaw was skipped before Next.
	Long bool `json:"long,omitempty"`
	// Full: the read stopped at MaxRaw, not at the log's end.
	Full bool `json:"full,omitempty"`
	// Mid: Data goes on with a streamed message whose start is before it (Format).
	Mid bool `json:"mid,omitempty"`
	// Missing: there is no log (not written yet, or removed by the retention).
	Missing bool `json:"missing,omitempty"`
}

// Read returns the lines of <base>/<id>/agent.log from offset (Tail: the last MaxRaw bytes). While
// the run is running, a last line without its newline is left for the next Read.
func Read(base, id string, offset int64, running bool) (Chunk, error) {
	if !ValidID(id) || offset < Tail {
		return Chunk{}, ErrBadRequest
	}
	f, err := open(base, id)
	if errors.Is(err, fs.ErrNotExist) {
		return Chunk{Missing: true}, nil
	}
	if err != nil {
		return Chunk{}, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return Chunk{}, fmt.Errorf("run log: %w", err)
	}
	size := fi.Size()
	if offset == Tail {
		offset = max(0, size-MaxRaw)
	}
	if offset >= size {
		return Chunk{Start: size, Next: size, Size: size}, nil
	}
	// One byte back tells whether offset is the start of a line.
	from := max(0, offset-1)
	buf := make([]byte, min(size, offset+MaxRaw)-from)
	n, err := f.ReadAt(buf, from)
	if err != nil && !errors.Is(err, io.EOF) {
		return Chunk{}, fmt.Errorf("run log: %w", err)
	}
	buf = buf[:n]
	if int64(len(buf)) <= offset-from {
		return Chunk{Start: offset, Next: offset, Size: size}, nil // the log shrank meanwhile
	}
	c := cut(buf, from, offset, size, running)
	c.Full = offset+MaxRaw < size
	if c.Start > 0 && len(c.Data) > 0 {
		back := max(0, c.Start-MaxRaw)
		before := make([]byte, c.Start-back)
		if _, err := f.ReadAt(before, back); err != nil {
			return Chunk{}, fmt.Errorf("run log: %w", err)
		}
		c.Mid = midMessage(before, c.Data, back == 0)
	}
	return c, nil
}

// cut reduces what was read (buf, from offset from) to the whole lines from offset on.
func cut(buf []byte, from, offset, size int64, running bool) Chunk {
	data, start := buf[offset-from:], offset
	end := offset + int64(len(data))
	if offset > from && buf[0] != '\n' {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return Chunk{Start: end, Next: end, Size: size} // still inside a line whose start was skipped
		}
		data, start = data[i+1:], start+int64(i)+1
	}
	if end >= size && !running {
		return Chunk{Data: data, Start: start, Next: end, Size: size}
	}
	i := bytes.LastIndexByte(data, '\n')
	if i < 0 && start == offset && len(data) >= MaxRaw {
		return Chunk{Start: end, Next: end, Size: size, Long: true}
	}
	data = data[:i+1]
	return Chunk{Data: data, Start: start, Next: start + int64(len(data)), Size: size}
}

// open opens the log without following a link: the agent's side may own what is there, so each step
// is checked to be the directory or regular file that Lstat saw, below base only.
func open(base, id string) (*os.File, error) {
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	want, err := root.Lstat(id)
	if err != nil {
		return nil, err
	}
	if !want.IsDir() {
		return nil, ErrNotRegular
	}
	dir, err := root.OpenRoot(id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	if got, err := dir.Stat("."); err != nil || !os.SameFile(got, want) {
		return nil, ErrNotRegular
	}
	if want, err = dir.Lstat(FileName); err != nil {
		return nil, err
	}
	if !want.Mode().IsRegular() {
		return nil, ErrNotRegular
	}
	// O_NONBLOCK: a pipe swapped in after the Lstat must not hang the open.
	f, err := dir.OpenFile(FileName, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if got, err := f.Stat(); err != nil || !got.Mode().IsRegular() || !os.SameFile(got, want) {
		_ = f.Close()
		return nil, ErrNotRegular
	}
	return f, nil
}

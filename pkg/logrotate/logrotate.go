// Package logrotate provides size-capped rotation for service logs: a
// rotating io.Writer for files this process owns, and a copytruncate rotation
// for files another process holds open in append mode, like ajent child logs.
package logrotate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"time"
)

// ErrClosed reports a Write attempt after Close.
var ErrClosed = errors.New("log writer is closed")

// Writer is an append-mode io.Writer that rotates its file once a write would
// push it past max bytes, keeping at most backups numbered archives beside it
// (path.1 newest .. path.N oldest). max of 0 disables rotation. A failed
// rotation never wedges the writer: logging continues against the live file,
// or recovers on a later Write after the live file could not be reopened.
type Writer struct {
	mu      sync.Mutex
	path    string
	max     int64 // rotate when a write would push size past this, 0 disables
	backups int   // archives kept besides the live file
	file    *os.File
	size    int64 // current live file size, tracked to avoid a stat per write

	closed      bool      // set by Close; distinct from a rotation failure leaving no file
	lastFailure string    // last reported error text, so one persistent condition reports once
	errOut      io.Writer // report sink while no file is open, os.Stderr when nil
}

// NewWriter opens path for appending, creating it when missing.
func NewWriter(path string, maxBytes int64, backups int) (*Writer, error) {
	f, size, err := openLive(path)
	if err != nil {
		return nil, err
	}
	return &Writer{
		path:    path,
		max:     maxBytes,
		backups: backups,
		file:    f,
		size:    size,
	}, nil
}

// Write appends p, rotating first when the cap would be crossed. A failed
// rotation step is reported into the stream and the write still lands on the
// live file; a writer left without any file retries the reopen each call.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, ErrClosed
	}
	if w.file == nil { // an earlier rotation could not reopen: recover now
		f, size, err := openLive(w.path)
		if err != nil {
			w.reportLocked(err)
			return 0, err
		}
		w.file, w.size = f, size
		w.lastFailure = ""
	}
	if w.max > 0 && w.size+int64(len(p)) > w.max {
		if err := w.rotateLocked(); err != nil {
			w.reportLocked(err)
			if w.file == nil {
				return 0, err // nothing writable yet: retry on a later call
			}
			// degraded: the live file survived, keep logging unrotated
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

// Close releases the file. Writes afterward return ErrClosed.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// rotateLocked shifts the archives, renames the live file to path.1 and opens
// a fresh one. On failure the writer keeps its last usable handle; only a
// failed reopen clears w.file so Write can recover on a later call.
func (w *Writer) rotateLocked() error {
	if err := shiftArchives(w.path, w.backups); err != nil {
		return err // the live file and its handle are untouched
	}
	if err := os.Rename(w.path, archivePath(w.path, 1)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("rotate log %s: %w", w.path, err)
	}
	f, size, err := openLive(w.path)
	if err != nil {
		// the handle now points into path.1; drop it so writes never land there
		_ = w.file.Close()
		w.file = nil
		return err
	}
	_ = w.file.Close() // logging moves to the fresh handle either way
	w.file, w.size = f, size
	w.lastFailure = ""
	return nil
}

// reportLocked writes one line per distinct error to the live stream, falling
// back to stderr while no file is open. Writing directly avoids re-entering
// Write through the serving slog handler.
func (w *Writer) reportLocked(err error) {
	msg := err.Error()
	if msg == w.lastFailure {
		return
	}
	w.lastFailure = msg
	line := time.Now().Format(time.RFC3339) + " logrotate: " + msg + "\n"
	if f := w.file; f != nil {
		if n, werr := f.WriteString(line); werr == nil {
			w.size += int64(n)
			return
		}
	}
	out := w.errOut
	if out == nil {
		out = os.Stderr
	}
	_, _ = out.Write([]byte(line))
}

// openLive opens path for appending and reports its current size.
func openLive(path string) (*os.File, int64, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, 0, fmt.Errorf("open log %s: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("stat log %s: %w", path, err)
	}
	return f, info.Size(), nil
}

// TruncateRotate copytruncates path once it exceeds maxBytes: content moves to
// path.1, older archives shift, at most backups are kept, then the live file
// is truncated to zero. Truncation stays safe for writers holding the file
// open in append mode, which is how child logs are inherited, writes landing
// in the copy-to-truncate window are lost, which is acceptable for captured
// process output. A missing or under-cap file is not an error.
func TruncateRotate(path string, maxBytes int64, backups int) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat log %s: %w", path, err)
	}
	if maxBytes <= 0 || info.Size() <= maxBytes {
		return nil
	}
	// no archive slots: just truncate, losing the over-cap content
	if backups > 0 {
		if err = shiftArchives(path, backups); err != nil {
			return err
		}
		if err = copyFile(path, archivePath(path, 1)); err != nil {
			return err
		}
	}
	if err = os.Truncate(path, 0); err != nil {
		return fmt.Errorf("truncate log %s: %w", path, err)
	}
	return nil
}

// archivePath names the nth archive of path.
func archivePath(path string, n int) string {
	return path + "." + strconv.Itoa(n)
}

// shiftArchives drops the oldest archive and moves each remaining one up a
// slot, leaving archive slot 1 free for the current file. Missing archives are
// skipped.
func shiftArchives(path string, backups int) error {
	if backups <= 0 {
		return nil
	}
	for i := backups - 1; i >= 1; i-- {
		from, to := archivePath(path, i), archivePath(path, i+1)
		if err := os.Rename(from, to); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("shift log archives %s: %w", path, err)
		}
	}
	return nil
}

// copyFile copies src to a fresh dst, refusing to clobber an existing one.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("copy log %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("copy log %s: %w", dst, err)
	}
	if _, err = io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("copy log %s: %w", src, err)
	}
	if err = out.Close(); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("close copy %s: %w", dst, err)
	}
	return nil
}

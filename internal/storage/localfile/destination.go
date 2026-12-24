// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package localfile

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

type WriteMode uint8

const (
	Append WriteMode = iota + 1
	Replace
	Atomic
	// AppendLines preserves the record boundary when appending newline-terminated writes.
	AppendLines
)

type Rotation struct {
	SizeMiB  int
	MaxFiles int
}

// FileCheck validates an opened file before its first mutation.
type FileCheck func(path string, info os.FileInfo) error

// CheckOpened uses the descriptor identity even if its path has since changed.
func (check FileCheck) CheckOpened(file *os.File) error {
	if check == nil {
		return nil
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	return check(file.Name(), info)
}

func openRegular(path string, mode WriteMode, check FileCheck) (io.WriteCloser, error) {
	flags := os.O_WRONLY | os.O_CREATE | syscall.O_NONBLOCK
	switch mode {
	case Append:
		flags |= os.O_APPEND
	case AppendLines:
		flags = os.O_RDWR | os.O_CREATE | os.O_APPEND | syscall.O_NONBLOCK
	}
	f, err := os.OpenFile(path, flags, 0o640)
	// An empty write-only file needs no tail inspection.
	readErr := err
	if mode == AppendLines && errors.Is(err, os.ErrPermission) {
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND|syscall.O_NONBLOCK, 0)
	}
	if err != nil {
		return nil, err
	}
	// Check the opened descriptor before truncating or writing to a changed path.
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("output %q is not a regular file", path)
	}
	if err == nil && check != nil {
		err = check(path, info)
	}
	if err == nil && mode == Replace {
		err = f.Truncate(0)
	}
	if err == nil && mode == AppendLines && info.Size() > 0 {
		if readErr != nil {
			err = fmt.Errorf("read the last byte before appending records to %q: %w", path, readErr)
		} else {
			var last [1]byte
			if _, err = f.ReadAt(last[:], info.Size()-1); err == nil && last[0] != '\n' {
				return &lineAppendFile{WriteCloser: f, prepare: sync.OnceValue(func() error { return completeLastLine(f) })}, nil
			}
		}
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

type lineAppendFile struct {
	io.WriteCloser
	prepare func() error
}

func (f *lineAppendFile) Write(p []byte) (int, error) {
	if len(p) > 0 {
		if err := f.prepare(); err != nil {
			return 0, err
		}
	}
	return f.WriteCloser.Write(p)
}

func completeLastLine(f *os.File) (returnErr error) {
	// Only the first record needs coordination with other processes resuming this file.
	fd := int(f.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("output %q is locked; retry after the lock is released: %w", f.Name(), err)
		}
		return fmt.Errorf("lock %q to check its last record: %w", f.Name(), err)
	}
	defer func() { returnErr = errors.Join(returnErr, syscall.Flock(fd, syscall.LOCK_UN)) }()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return err
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
		return fmt.Errorf("read last byte of %q: %w", f.Name(), err)
	}
	if last[0] != '\n' {
		_, err = f.Write([]byte{'\n'})
	}
	return err
}

// Destination opens lazily so aborted or empty collections leave no result.
type Destination struct {
	CheckFile         FileCheck
	path              string
	prefix, extension string
	mode              WriteMode
	stdout            io.Writer
	isDirectory       bool
	isStdout          bool
	file              io.WriteCloser
	openedPath        string
}

// NewDestination resolves the target without opening or truncating a result.
func NewDestination(path, prefix, extension string, mode WriteMode, stdout io.Writer) (*Destination, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("--output-path must not be empty")
	}
	if output.IsStderr(path) {
		return nil, fmt.Errorf("--output-path %q is reserved for diagnostics", path)
	}
	if mode != Append && mode != AppendLines && mode != Replace && mode != Atomic {
		return nil, fmt.Errorf("invalid file write mode %d", mode)
	}
	d := &Destination{path: path, prefix: prefix, extension: extension, mode: mode, stdout: stdout, isStdout: output.IsStdout(path)}
	if d.isStdout {
		if stdout == nil {
			return nil, errors.New("stdout writer is nil")
		}
		return d, nil
	}
	// A missing prefix before ".." can initially hide an existing final file or link.
	parent, _ := splitOutputPath(strings.TrimRight(path, string(os.PathSeparator)))
	if parent != "" {
		if err := makeOutputDirectory(parent); err != nil {
			return nil, fmt.Errorf("create output directory %q: %w", parent, err)
		}
	}
	stat := os.Stat
	lookupPath := d.path
	if d.mode == Atomic {
		stat = os.Lstat
		if trimmed := strings.TrimRight(lookupPath, string(os.PathSeparator)); trimmed != "" {
			lookupPath = trimmed
		}
	}
	info, err := stat(lookupPath)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		resolvedPath, err := filepath.EvalSymlinks(lookupPath)
		if err != nil {
			return nil, fmt.Errorf("resolve output link %q: %w", d.path, err)
		}
		info, err = os.Lstat(resolvedPath)
		if err != nil {
			return nil, fmt.Errorf("inspect output link target %q: %w", resolvedPath, err)
		}
		if !info.Mode().IsRegular() || lookupPath != d.path {
			return nil, fmt.Errorf("output link %q must point to a regular file", d.path)
		}
		// Publish beside the resolved target so rename preserves the link.
		d.path = resolvedPath
	}
	switch {
	case err == nil:
		if !info.IsDir() && (!info.Mode().IsRegular() || strings.HasSuffix(d.path, string(os.PathSeparator))) {
			return nil, fmt.Errorf("output %q must be a file or directory", d.path)
		}
		d.isDirectory = info.IsDir()
	case errors.Is(err, os.ErrNotExist):
		d.isDirectory = strings.HasSuffix(d.path, string(os.PathSeparator))
	default:
		return nil, fmt.Errorf("inspect output %q: %w", d.path, err)
	}
	dir, name := splitOutputPath(d.path)
	if d.isDirectory {
		dir, name = d.path, ""
	}
	if dir != "" {
		if d.isDirectory && errors.Is(err, os.ErrNotExist) {
			if err := makeOutputDirectory(dir); err != nil {
				return nil, fmt.Errorf("create output directory %q: %w", dir, err)
			}
		}
		// Resolve symlinks before later joins can collapse a parent reference.
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, fmt.Errorf("resolve output directory %q: %w", dir, err)
		}
		d.path = filepath.Join(resolved, name)
	}
	return d, nil
}

// makeOutputDirectory preserves symlink/.. traversal. Creating a missing ancestor
// can expose an existing symlink at a later component, which MkdirAll rejects.
func makeOutputDirectory(dir string) error {
	info, err := os.Stat(dir)
	switch {
	case err == nil:
		if info.IsDir() {
			return nil
		}
		return &os.PathError{Op: "mkdir", Path: dir, Err: syscall.ENOTDIR}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	parent, _ := splitOutputPath(strings.TrimRight(dir, string(os.PathSeparator)))
	if parent != "" {
		if err := makeOutputDirectory(parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o750); err != nil {
		if errors.Is(err, os.ErrExist) {
			if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
				return nil
			}
		}
		return err
	}
	return nil
}

// Keep symlink/.. components intact until the filesystem resolves them.
func splitOutputPath(path string) (string, string) {
	dir, name := filepath.Split(path)
	if trimmed := strings.TrimRight(dir, string(os.PathSeparator)); trimmed != "" {
		dir = trimmed
	}
	return dir, name
}

// Open opens the result lazily. The destination retains ownership of the file.
func (d *Destination) Open() (io.Writer, error) {
	if d.isStdout {
		if file, ok := d.stdout.(*os.File); ok && d.CheckFile != nil {
			if err := d.CheckFile.CheckOpened(file); err != nil {
				return nil, err
			}
			d.CheckFile = nil
		}
		return d.stdout, nil
	}
	if d.mode == Atomic {
		return nil, errors.New("atomic output requires SaveAtomically")
	}
	if d.file != nil {
		return d.file, nil
	}
	var err error
	if d.isDirectory {
		var file *os.File
		file, err = createOutputFile(d.path, d.prefix, d.extension)
		if err == nil {
			if err := d.CheckFile.CheckOpened(file); err != nil {
				return nil, errors.Join(err, file.Close(), os.Remove(file.Name()))
			}
			d.file, d.openedPath = file, file.Name()
		}
	} else {
		var file io.WriteCloser
		file, err = openRegular(d.path, d.mode, d.CheckFile)
		if err == nil {
			d.file, d.openedPath = file, d.path
		}
	}
	if err != nil {
		return nil, fmt.Errorf("open output %q: %w", d.path, err)
	}
	return d.file, nil
}

// WriteAndClose preserves write and close failures without closing stdout.
func (d *Destination) WriteAndClose(write func(io.Writer) error) error {
	writer, err := d.Open()
	if err != nil {
		return err
	}
	if d.isStdout {
		return write(writer)
	}
	file := d.file
	d.file = nil
	if err := writeAndClose(file, write); err != nil {
		return err
	}
	log.WithField("path", d.openedPath).Info("observation data written")
	return nil
}

// Close releases an open file without creating output or closing stdout.
func (d *Destination) Close() error {
	if d.file == nil {
		return nil
	}
	file := d.file
	d.file = nil
	if err := file.Close(); err != nil {
		return fmt.Errorf("close output %q: %w", d.openedPath, err)
	}
	log.WithField("path", d.openedPath).Info("output closed")
	return nil
}

func createOutputFile(dir, prefix, ext string) (*os.File, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, fmt.Errorf("generate output filename: %w", err)
	}
	name := fmt.Sprintf("%s_%d_%x%s", prefix, time.Now().Unix(), suffix, ext)
	return os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
}

// writeAndClose preserves delayed filesystem failures as well as write errors.
func writeAndClose(file io.WriteCloser, write func(io.Writer) error) error {
	writeErr := write(file)
	closeErr := file.Close()
	if closeErr == nil {
		// Preserve the exact cancellation sentinel when cleanup succeeds.
		return writeErr
	}

	return errors.Join(writeErr, fmt.Errorf("close output: %w", closeErr))
}

// IsDirectory reports whether separate writes create distinct files.
func (d *Destination) IsDirectory() bool { return d.isDirectory }

// IsStdout reports whether empty output may be written without creating a file.
func (d *Destination) IsStdout() bool { return d.isStdout }

// SaveAtomically publishes a completed file and returns its path. Cancellation
// stops waiting for the writer before publication. A pending writer owns its
// input until it finishes. Temporary file creation, removal and publication
// use synchronous filesystem calls.
func (d *Destination) SaveAtomically(ctx context.Context, write func(io.Writer) error) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if d.mode != Atomic || d.isStdout || d.file != nil {
		return "", fmt.Errorf("atomic output requires an unopened file destination")
	}

	path := d.path
	dir := filepath.Dir(path)
	if d.isDirectory {
		dir = path
	}
	file, err := os.CreateTemp(dir, "."+d.prefix+"_*"+d.extension)
	if err != nil {
		return "", fmt.Errorf("create temporary output in %q: %w", dir, err)
	}
	tempPath := file.Name()
	// On Linux unlink can remove the name while a canceled write still owns
	// the file descriptor. Only the caller can publish the temporary file.
	defer os.Remove(tempPath)

	isDirectory := d.isDirectory
	if isDirectory {
		path = filepath.Join(dir, strings.TrimPrefix(filepath.Base(tempPath), "."))
	}
	prepared := make(chan error, 1)
	go func() {
		prepared <- prepareAtomicFile(ctx, file, path, isDirectory, write)
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case err := <-prepared:
		if err != nil {
			return "", err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Once publication begins, wait for the filesystem's result so the caller
	// knows whether the report was committed.
	if isDirectory {
		err = os.Link(tempPath, path)
	} else {
		if d.CheckFile != nil {
			info, statErr := os.Stat(path)
			switch {
			case statErr == nil:
				if err := d.CheckFile(path, info); err != nil {
					return "", err
				}
			case !errors.Is(statErr, os.ErrNotExist):
				return "", statErr
			}
		}
		err = os.Rename(tempPath, path)
	}
	if err != nil {
		return "", fmt.Errorf("publish output %q: %w", path, err)
	}
	return path, nil
}

func prepareAtomicFile(ctx context.Context, file *os.File, path string, isDirectory bool, write func(io.Writer) error) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := writeAndClose(file, write); err != nil {
		return fmt.Errorf("write output %q: %w", path, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if isDirectory {
		return nil
	}

	info, err := os.Lstat(path)
	switch {
	case err == nil && !info.Mode().IsRegular():
		return fmt.Errorf("output %q must be a regular file", path)
	case err == nil:
		if err := os.Chmod(file.Name(), info.Mode().Perm()); err != nil {
			return fmt.Errorf("preserve output permissions for %q: %w", path, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("inspect output %q: %w", path, err)
	}
	return nil
}

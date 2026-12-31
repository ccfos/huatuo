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

package filerotate

import (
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

	"golang.org/x/sys/unix"
)

const archiveTimeLayout = "2006-01-02T15-04-05.000"

// checkedLog retains the descriptor whose identity is registered with the result writer.
// Rotation retains one timestamped backup.
type checkedLog struct {
	mu                  sync.Mutex
	path                string
	file                *os.File
	info                os.FileInfo
	size, limit         int64
	check, checkArchive func(string, os.FileInfo) error
}

// OpenLog validates the handle used for every write, including after rotation.
// A size of zero disables rotation. The archive check protects other outputs during retention.
func OpenLog(path string, sizeMiB int, check, checkArchive func(string, os.FileInfo) error) (io.WriteCloser, error) {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NONBLOCK, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open log file %q: %w", path, err)
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("log path %q is not a regular file", path)
	}
	if err == nil && check != nil {
		err = check(path, info)
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	if sizeMiB == 0 {
		return file, nil
	}
	return &checkedLog{
		path: path, file: file, info: info, size: info.Size(), limit: int64(sizeMiB) << 20,
		check: check, checkArchive: checkArchive,
	}, nil
}

func (w *checkedLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return 0, os.ErrClosed
	}
	if int64(len(p)) > w.limit {
		return 0, fmt.Errorf("log message of %d bytes exceeds rotation limit %d", len(p), w.limit)
	}
	var rotationErr error
	for w.size > w.limit-int64(len(p)) {
		rotationErr = w.rotate()
		if rotationErr == nil {
			continue
		}
		// Keep the record when rotation fails and the original destination is still safe.
		current, statErr := os.Stat(w.path)
		if statErr != nil || !os.SameFile(current, w.info) {
			return 0, rotationErr
		}
		if w.check != nil {
			if checkErr := w.check(w.path, current); checkErr != nil {
				return 0, errors.Join(rotationErr, checkErr)
			}
		}
		break
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, errors.Join(rotationErr, err)
}

func (w *checkedLog) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

func (w *checkedLog) rotate() error {
	path := w.path
	current, err := os.Lstat(path)
	if err == nil && current.Mode()&os.ModeSymlink != 0 {
		// The configured link can be retargeted between rotations.
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("resolve log path %q: %w", w.path, err)
		}
		current, err = os.Lstat(path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var next *os.File
	var backup string
	archive := os.SameFile(w.info, current)
	if archive || errors.Is(err, os.ErrNotExist) {
		if !archive {
			current, err = w.file.Stat()
			if err != nil {
				return err
			}
		}
		next, backup, err = installLogReplacement(path, current, archive)
		if err != nil {
			return err
		}
	}
	if next == nil {
		// External rotation supplied a replacement. Check the descriptor before writing.
		next, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
	}
	info, err := next.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("log path %q is not a regular file", path)
	}
	if err == nil && w.check != nil {
		err = w.check(path, info)
	}
	if err != nil {
		return errors.Join(err, next.Close())
	}
	old := w.file
	w.file, w.info, w.size = next, info, info.Size()
	err = old.Close()
	if backup != "" {
		err = errors.Join(err, w.pruneBackups(path, backup))
	}
	return err
}

// Prepare the replacement before moving the live log. In particular, a writer
// may be allowed to append to a log without being allowed to inherit its owner.
func installLogReplacement(path string, info os.FileInfo, archive bool) (replacement *os.File, backup string, err error) {
	dir, _ := filepath.Split(path)
	// Split retains symlink/.. components used by the kernel to resolve path.
	temp := dir + ".huatuo-log-" + rand.Text()
	next, err := os.OpenFile(temp, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("create replacement for %q: %w", path, err)
	}
	defer func() {
		if replacement == nil {
			err = errors.Join(err, next.Close(), os.Remove(temp))
		}
	}()

	owner := info.Sys().(*syscall.Stat_t)
	if err := next.Chown(int(owner.Uid), int(owner.Gid)); err != nil {
		return nil, "", fmt.Errorf("preserve owner of log %q: %w", path, err)
	}
	if err := next.Chmod(info.Mode().Perm()); err != nil {
		return nil, "", err
	}

	if archive {
		ext := filepath.Ext(path)
		prefix := strings.TrimSuffix(path, ext) + "-"
		// Two rotations in the same millisecond must not overwrite an existing file.
		for stamp := time.Now(); ; stamp = stamp.Add(time.Millisecond) {
			backup = prefix + stamp.Format(archiveTimeLayout) + ext
			err = unix.Renameat2(unix.AT_FDCWD, path, unix.AT_FDCWD, backup, unix.RENAME_NOREPLACE)
			if !errors.Is(err, os.ErrExist) {
				break
			}
		}
		if err != nil {
			return nil, "", fmt.Errorf("archive log %q: %w", path, err)
		}
	}
	err = unix.Renameat2(unix.AT_FDCWD, temp, unix.AT_FDCWD, path, unix.RENAME_NOREPLACE)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			// Keep a replacement installed by an external rotator.
			return nil, backup, nil
		}
		if backup != "" {
			restoreErr := unix.Renameat2(unix.AT_FDCWD, backup, unix.AT_FDCWD, path, unix.RENAME_NOREPLACE)
			if restoreErr != nil && !errors.Is(restoreErr, os.ErrExist) {
				return nil, "", errors.Join(err, fmt.Errorf("restore log %q: %w", path, restoreErr))
			}
		}
		return nil, "", err
	}
	return next, backup, nil
}

func (w *checkedLog) pruneBackups(path, keep string) error {
	dir, base := filepath.Split(path)
	if dir == "" {
		dir = "." + string(os.PathSeparator)
	}
	ext := filepath.Ext(base)
	prefix := strings.TrimSuffix(base, ext) + "-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == filepath.Base(keep) || entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		stamp, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		stamp, ok = strings.CutSuffix(stamp, ext)
		if !ok {
			continue
		}
		if _, err := time.Parse(archiveTimeLayout, stamp); err != nil {
			continue
		}
		// Split retains the separator. Join would collapse symlink/.. before lookup.
		archive := dir + name
		if w.checkArchive != nil {
			info, err := os.Stat(archive)
			if err != nil || w.checkArchive(archive, info) != nil {
				continue
			}
		}
		if err := os.Remove(archive); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

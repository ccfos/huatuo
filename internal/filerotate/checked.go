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
// The profiler keeps a single timestamped backup.
type checkedLog struct {
	mu                  sync.Mutex
	file                *os.File
	info                os.FileInfo
	size, limit         int64
	check, checkArchive func(string, os.FileInfo) error
}

// OpenLog validates the handle used for every write, including after rotation.
// A size of zero disables rotation. The archive check protects other outputs during retention.
func OpenLog(path string, sizeMiB int, check, checkArchive func(string, os.FileInfo) error) (io.WriteCloser, error) {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open log file %q: %w", path, err)
	}
	info, err := file.Stat()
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
		file: file, info: info, size: info.Size(), limit: int64(sizeMiB) << 20,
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
	var backup string
	for w.size > w.limit-int64(len(p)) {
		archived, err := w.rotate()
		if err != nil {
			return 0, err
		}
		if archived != "" {
			backup = archived
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	if backup != "" {
		err = errors.Join(err, w.pruneBackups(w.file.Name(), backup))
	}
	return n, err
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

func (w *checkedLog) rotate() (string, error) {
	path := w.file.Name()
	current, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var backup string
	if os.SameFile(w.info, current) {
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
			return "", fmt.Errorf("archive log %q: %w", path, err)
		}
	}
	// An external rotation can install an existing file at path. Open it without
	// truncation and check the descriptor before switching away from the old one.
	next, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_APPEND|os.O_WRONLY, w.info.Mode().Perm())
	if err == nil {
		owner := w.info.Sys().(*syscall.Stat_t)
		err = next.Chown(int(owner.Uid), int(owner.Gid))
	} else if errors.Is(err, os.ErrExist) {
		next, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	}
	if err != nil {
		if next != nil {
			return "", errors.Join(err, next.Close())
		}
		return "", err
	}
	info, err := next.Stat()
	if err == nil && w.check != nil {
		err = w.check(path, info)
	}
	if err != nil {
		return "", errors.Join(err, next.Close())
	}
	old := w.file
	w.file, w.info, w.size = next, info, info.Size()
	return backup, old.Close()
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
		if name == filepath.Base(keep) || entry.IsDir() {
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

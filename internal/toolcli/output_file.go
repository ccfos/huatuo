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

package toolcli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

// CheckOutputPaths prevents diagnostics from corrupting a result, including via existing aliases.
func CheckOutputPaths(outputPath string, diagnostics ...string) error {
	type entry struct {
		name     string
		absolute string
		info     os.FileInfo
	}
	stdout, _ := os.Stdout.Stat()
	var seen []entry
	for i, p := range append([]string{outputPath}, diagnostics...) {
		if p == "" {
			continue
		}
		if i > 0 && output.IsStdout(p) {
			return fmt.Errorf("diagnostic path %q refers to stdout", p)
		}
		path := p
		if output.IsStdout(p) {
			path = "/dev/stdout"
		}
		absolute := path
		if !filepath.IsAbs(path) {
			dir, err := os.Getwd()
			if err != nil {
				return err
			}
			absolute = dir + string(os.PathSeparator) + path //nolint:gocritic // Join collapses ".." before following a symlink.
		}
		// An inaccessible path has no observable identity. Its owner handles
		// the open error (standalone logging can fall back to stderr).
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			// Resolve existing parents so two names for a new file cannot mix logs and results.
			absolute, err = newFilePath(absolute)
			if err != nil {
				return err
			}
			// Creating an intermediate directory can make "new/../existing" reachable.
			info, _ = os.Stat(absolute)
		}
		if i > 0 && stdout != nil && info != nil && os.SameFile(stdout, info) {
			return fmt.Errorf("diagnostic path %q refers to stdout", p)
		}
		for _, prev := range seen {
			if absolute == prev.absolute || (info != nil && prev.info != nil && os.SameFile(info, prev.info)) {
				return fmt.Errorf("output paths %q and %q refer to the same destination", prev.name, p)
			}
		}
		seen = append(seen, entry{name: p, absolute: absolute, info: info})
	}
	return nil
}

func newFilePath(path string) (string, error) {
	if trimmed := strings.TrimRight(path, string(os.PathSeparator)); trimmed != "" {
		path = trimmed
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if _, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("output path %q contains a broken symlink", path)
	}
	dir, name := filepath.Split(path)
	parent, err := newFilePath(dir)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(parent, name)
	// A missing prefix followed by ".." may expose a link that the original lookup missed.
	info, err := os.Lstat(candidate)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return candidate, nil
	case err != nil:
		return "", err
	case info.Mode()&os.ModeSymlink != 0:
		resolved, err := filepath.EvalSymlinks(candidate)
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("output path %q contains a broken symlink", path)
		}
		return resolved, err
	default:
		return candidate, nil
	}
}

// OutputFiles serializes identity checks for outputs opened by a single command.
type OutputFiles struct{ mu sync.Mutex }

// OutputFile tracks the current descriptor for one result or diagnostic.
type OutputFile struct {
	Path string
	info os.FileInfo
}

// Check checks the opened inode and remembers it for files opened later.
// Pass nil for f to inspect an archive without changing the active file identity.
func (files *OutputFiles) Check(f *OutputFile, others ...*OutputFile) localfile.FileCheck {
	return func(path string, info os.FileInfo) error {
		files.mu.Lock()
		defer files.mu.Unlock()
		for _, other := range others {
			if other.Path == "" {
				continue
			}
			otherPath := other.Path
			if output.IsStdout(otherPath) {
				otherPath = "/dev/stdout"
			}
			current, err := os.Stat(otherPath)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("inspect output path %q: %w", other.Path, err)
			}
			if os.SameFile(info, other.info) || os.SameFile(info, current) {
				return fmt.Errorf("output paths %q and %q refer to the same destination", path, other.Path)
			}
		}
		if f != nil {
			f.info = info
		}
		return nil
	}
}

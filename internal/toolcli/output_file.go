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
	"sync"

	"github.com/ccfos/huatuo/internal/storage/localfile"
)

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
			if localfile.IsStdoutPath(otherPath) {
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

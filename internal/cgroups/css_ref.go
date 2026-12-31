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

package cgroups

import (
	"encoding/binary"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// DirectoryID reads the full kernfs ID, including its generation, from an open cgroup directory.
func DirectoryID(dir *os.File) (uint64, error) {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &fs); err != nil {
		return 0, err
	}
	if fs.Type != unix.CGROUP_SUPER_MAGIC && fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return 0, fmt.Errorf("%q is outside a cgroup mount", dir.Name())
	}
	handle, _, err := unix.NameToHandleAt(int(dir.Fd()), ".", 0)
	if err != nil {
		return 0, fmt.Errorf("read kernfs handle of %q: %w", dir.Name(), err)
	}
	key := handle.Bytes()
	if len(key) != 8 {
		return 0, fmt.Errorf("unexpected kernfs handle size %d for %q", len(key), dir.Name())
	}
	return binary.NativeEndian.Uint64(key), nil
}

// CSSRef identifies one cgroup subsystem state instance.
type CSSRef struct {
	CSSAddr  uint64
	CgroupID uint64
}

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

package output

const (
	Stdout = "stdout"
	Stderr = "stderr"
)

// IsStdout matches the raw argument so that ./stdout and stdout/ remain filesystem paths.
func IsStdout(path string) bool {
	switch path {
	case Stdout, "-", "/dev/stdout", "/dev/fd/1", "/proc/self/fd/1":
		return true
	}
	return false
}

// IsStderr matches explicit stderr aliases, leaving ./stderr available as a filename.
func IsStderr(path string) bool {
	switch path {
	case Stderr, "/dev/stderr", "/dev/fd/2", "/proc/self/fd/2":
		return true
	}
	return false
}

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

import "github.com/urfave/cli/v2"

const FileNameLineWithKernelFlagName = "file-name-line-with-kernel"

func FileNameLineWithKernelFlag() *cli.IntFlag {
	return &cli.IntFlag{
		Name:  FileNameLineWithKernelFlagName,
		Usage: "main kernel stacks (0 = symbols only, 1 = file and line, 2 = file, line and inline frames)",
	}
}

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
	"fmt"

	"github.com/urfave/cli/v2"
)

// ValidateRootArgs lets the CLI dispatch standalone subcommands and their aliases.
// With root flags set, any remaining positional argument is invalid for capture.
func ValidateRootArgs(c *cli.Context) error {
	if !c.Args().Present() {
		return nil
	}
	name := c.Args().First()
	if c.NumFlags() == 0 && c.Command.Command(name) != nil {
		return nil
	}
	return fmt.Errorf("unexpected positional argument %q", name)
}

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
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/config"
)

const (
	BPFPathFlagName    = "bpf-path"
	BPFPathDirFlagName = "bpf-path-dir"
)

func BPFPathFlag() *cli.StringFlag {
	return &cli.StringFlag{Name: BPFPathFlagName, Usage: "override the BPF object file"}
}

func BPFPathDirFlag() *cli.StringFlag {
	return &cli.StringFlag{Name: BPFPathDirFlagName, Value: config.CoreBpfDir, Usage: "directory containing the tool's BPF objects"}
}

func ValidateBPFPaths(c *cli.Context) error {
	if c.IsSet(BPFPathFlagName) && c.IsSet(BPFPathDirFlagName) {
		return errors.New("--bpf-path and --bpf-path-dir are mutually exclusive")
	}
	if c.IsSet(BPFPathFlagName) && strings.TrimSpace(c.String(BPFPathFlagName)) == "" {
		return errors.New("--bpf-path must name an object file")
	}
	if !c.IsSet(BPFPathFlagName) && strings.TrimSpace(c.String(BPFPathDirFlagName)) == "" {
		return errors.New("--bpf-path-dir must name a directory")
	}
	return nil
}

// BPFObjectPath resolves a tool-owned filename after ValidateBPFPaths.
func BPFObjectPath(c *cli.Context, name string) string {
	if c.IsSet(BPFPathFlagName) {
		return c.String(BPFPathFlagName)
	}
	return filepath.Join(c.String(BPFPathDirFlagName), name)
}

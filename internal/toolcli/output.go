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

// Package toolcli defines command-line options shared by diagnostic tools.
package toolcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/toolstream"
)

const (
	FormatFlag       = "output-format"
	PathFlag         = "output-path"
	SyncModeFlagName = "output-sync-mode"
)

type OutputSpec struct {
	Formats       []output.Format
	DefaultFormat output.Format
	AllowAsync    bool
}

func (s OutputSpec) formatNames() string {
	names := make([]string, len(s.Formats))
	for i, format := range s.Formats {
		names[i] = string(format)
	}
	return strings.Join(names, ", ")
}

var (
	EventOutput = OutputSpec{
		Formats:       []output.Format{output.Text, output.JSON, output.Stream},
		DefaultFormat: output.Text,
		AllowAsync:    true,
	}
	ProfileOutput = OutputSpec{
		Formats: []output.Format{
			output.Collapsed, output.SVG, output.FlameGraph, output.TUI,
			output.JSON, output.Speedscope, output.ChromeTrace, output.Stream,
		},
		DefaultFormat: output.Collapsed,
	}
	IRQOutput = OutputSpec{
		Formats: []output.Format{
			output.Collapsed, output.SVG, output.FlameGraph, output.TUI, output.JSON, output.Stream,
		},
		DefaultFormat: output.Collapsed,
	}
)

type OutputOptions struct {
	CheckFile localfile.FileCheck
	Format    output.Format
	Path      string
	SyncMode  toolstream.SyncMode
}

// OutputFlags returns fresh flags because urfave mutates them during registration.
func OutputFlags(spec OutputSpec) []cli.Flag {
	modes := "sync"
	if spec.AllowAsync {
		modes = "sync or async"
	}
	return []cli.Flag{
		&cli.StringFlag{Name: FormatFlag, Value: string(spec.DefaultFormat), Usage: "Observation output format: " + spec.formatNames()},
		&cli.StringFlag{Name: PathFlag, Value: "stdout", Usage: "Observation destination: stdout, file, directory, or Unix socket for stream"},
		&cli.StringFlag{Name: SyncModeFlagName, Value: "sync", Usage: "Stream storage acknowledgement: " + modes},
	}
}

func ParseOutput(c *cli.Context, spec OutputSpec) (OutputOptions, error) {
	o := OutputOptions{Format: output.Format(c.String(FormatFlag)), Path: c.String(PathFlag)}
	if !slices.Contains(spec.Formats, o.Format) {
		return o, fmt.Errorf("unsupported output format %q; expected %s", o.Format, spec.formatNames())
	}
	if strings.TrimSpace(o.Path) == "" {
		return o, errors.New("--output-path must not be empty")
	}
	if o.Format != output.Stream {
		if c.IsSet(SyncModeFlagName) {
			return o, errors.New("--output-sync-mode requires --output-format stream")
		}
		return o, nil
	}
	if !c.IsSet(PathFlag) || localfile.IsStdoutPath(o.Path) {
		return o, errors.New("--output-format stream requires --output-path to a Unix socket")
	}
	switch mode := c.String(SyncModeFlagName); mode {
	case "async":
		if !spec.AllowAsync {
			return o, errors.New("profiling stream requires --output-sync-mode sync")
		}
		o.SyncMode = toolstream.SyncModeAsync
	case "sync":
		o.SyncMode = toolstream.SyncModeSync
	default:
		return o, fmt.Errorf("invalid --output-sync-mode %q: expected sync or async", mode)
	}
	return o, nil
}

// OpenLocal binds the tool's naming and append policy to the selected destination.
func (o OutputOptions) OpenLocal(stdout io.Writer, tool string, mode localfile.WriteMode) (io.Writer, func() error, error) {
	ext := ".txt"
	if o.Format == output.JSON {
		ext = ".jsonl"
		if mode == localfile.Append {
			mode = localfile.AppendLines
		}
	}
	d, err := localfile.NewDestination(o.Path, tool, ext, mode, stdout)
	if err != nil {
		return nil, nil, err
	}
	d.CheckFile = o.CheckFile
	w, err := d.Open()
	return w, d.Close, err
}

// CheckOutputPaths prevents diagnostics from corrupting a result, including via existing aliases.
func CheckOutputPaths(output string, diagnostics ...string) error {
	type entry struct {
		name     string
		absolute string
		info     os.FileInfo
	}
	stdout, _ := os.Stdout.Stat()
	var seen []entry
	for i, p := range append([]string{output}, diagnostics...) {
		if p == "" {
			continue
		}
		if i > 0 && localfile.IsStdoutPath(p) {
			return fmt.Errorf("diagnostic path %q refers to stdout", p)
		}
		path := p
		if localfile.IsStdoutPath(p) {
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

// EndOutput finishes a successful capture. Async producers also send their legacy
// End on failure. The caller retains the collection error and closes the client.
func EndOutput(ctx context.Context, client *toolstream.Client, mode toolstream.SyncMode, captureErr error) error {
	if mode == toolstream.SyncModeSync && captureErr != nil {
		return nil
	}
	if mode != toolstream.SyncModeSync {
		return client.Send(ctx, nil, toolstream.SendOptions{End: true})
	}
	ack, err := client.Commit(ctx, nil)
	if err != nil {
		return err
	}
	return ack.Err()
}

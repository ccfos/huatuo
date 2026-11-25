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

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	info "github.com/google/cadvisor/info/v1"
	"github.com/google/cadvisor/utils/cpuload/netlink"
	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
)

type dloadTask struct {
	TID   int    `json:"tid"`
	State string `json:"state"`
	Stack string `json:"stack,omitempty"`
}

type dloadSample struct {
	ElapsedMS int64          `json:"elapsed_ms"`
	Stats     info.LoadStats `json:"stats"`
	Tasks     []dloadTask    `json:"tasks"`
}

func runDload(args []string) error {
	if len(args) == 0 {
		return errors.New("loadavg requires sample or paths")
	}
	switch args[0] {
	case "sample":
		return sampleDload(args[1:])
	case "paths":
		return convertDloadPaths(args[1:])
	default:
		return fmt.Errorf("unknown loadavg command %q; use sample or paths", args[0])
	}
}

func sampleDload(args []string) error {
	flags := flag.NewFlagSet("loadavg sample", flag.ContinueOnError)
	path := flags.String("cgroup", "", "CPU cgroup directory")
	duration := flags.Duration("duration", 0, "sampling duration; zero reads once")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *path == "" || *duration < 0 {
		return errors.New("sample requires a cgroup path and non-negative duration")
	}
	reader, err := netlink.New()
	if err != nil {
		return fmt.Errorf("open taskstats netlink connection: %w", err)
	}
	defer reader.Stop()
	start := time.Now()
	for {
		stats, err := reader.GetCpuLoad("dload-e2e", *path)
		if err != nil {
			return fmt.Errorf("read cgroup load %s: %w", *path, err)
		}
		tasks, err := readTasks(*path)
		if err != nil {
			return err
		}
		if err := json.NewEncoder(os.Stdout).Encode(dloadSample{
			ElapsedMS: time.Since(start).Milliseconds(),
			Stats:     stats,
			Tasks:     tasks,
		}); err != nil {
			return err
		}
		if time.Since(start) >= *duration {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func taskState(data string) (string, error) {
	for _, line := range strings.Split(data, "\n") {
		if strings.HasPrefix(line, "State:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && len(fields[1]) == 1 {
				return fields[1], nil
			}
			break
		}
	}
	return "", errors.New("task status has no valid State field")
}

func readTasks(path string) ([]dloadTask, error) {
	data, err := os.ReadFile(filepath.Join(path, "tasks"))
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(string(data))
	tasks := make([]dloadTask, 0, len(ids))
	for _, id := range ids {
		tid, err := strconv.Atoi(id)
		if err != nil {
			return nil, err
		}
		root := filepath.Join("/proc", id)
		data, err := os.ReadFile(filepath.Join(root, "status"))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err != nil {
			return nil, err
		}
		state, err := taskState(string(data))
		if err != nil {
			return nil, err
		}
		t := dloadTask{
			TID:   tid,
			State: state,
		}
		if state == "D" {
			stack, err := os.ReadFile(filepath.Join(root, "stack"))
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			if err != nil {
				return nil, err
			}
			t.Stack = string(stack)
		}
		tasks = append(tasks, t)
	}
	return tasks, nil
}

// convertDloadPaths only decodes input; the Shell case owns service assertions.
func convertDloadPaths(args []string) error {
	flags := flag.NewFlagSet("loadavg paths", flag.ContinueOnError)
	stackPath := flags.String("stack", "", "raw dload stack text")
	profilePath := flags.String("profile", "", "pprof JSON object")
	containerName := flags.String("container-name", "", "display root for container text stacks")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || (*stackPath == "") == (*profilePath == "") {
		return errors.New("paths requires exactly one of --stack or --profile")
	}
	var result struct {
		Paths     map[string]int64 `json:"paths"`
		TimeNanos string           `json:"time_nanos,omitempty"`
	}
	var err error
	if *stackPath != "" {
		if *containerName == "" {
			return errors.New("text stack conversion requires --container-name")
		}
		text, readErr := os.ReadFile(*stackPath)
		if readErr != nil {
			return fmt.Errorf("read stack text %s: %w", *stackPath, readErr)
		}
		result.Paths, err = textDloadPaths(string(text), *containerName)
	} else {
		var profile profilev1.Profile
		if err := readJSON(*profilePath, &profile); err != nil {
			return fmt.Errorf("read profile %s: %w", *profilePath, err)
		}
		result.Paths, err = profileDloadPaths(&profile)
		result.TimeNanos = strconv.FormatInt(profile.TimeNanos, 10)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func textDloadPaths(text, containerName string) (map[string]int64, error) {
	paths := make(map[string]int64)
	var scope string
	var frames []string
	flush := func() error {
		if len(frames) == 0 {
			return nil
		}
		if scope == "" {
			return errors.New("raw stack appears outside a target cgroup or host scope")
		}
		path := make([]string, len(frames)+1)
		path[0] = scope
		for i, frame := range frames {
			path[len(frames)-i] = frame + "_[k]"
		}
		paths[dloadPathKey(path)]++
		frames = frames[:0]
		return nil
	}
	for line := range strings.SplitSeq(text, "\n") {
		if line == "stacktrace of D task in cgroup:" || line == "stacktrace of D task in host:" || strings.HasPrefix(line, "Comm: ") {
			if err := flush(); err != nil {
				return nil, err
			}
			switch line {
			case "stacktrace of D task in cgroup:":
				scope = containerName
			case "stacktrace of D task in host:":
				scope = "host"
			}
		} else if line != "" {
			frames = append(frames, line)
		}
	}
	return paths, flush()
}

func profileDloadPaths(profile *profilev1.Profile) (map[string]int64, error) {
	functions := make(map[uint64]string, len(profile.Function))
	for _, function := range profile.Function {
		if function == nil || function.Id == 0 || function.Name < 0 || function.Name >= int64(len(profile.StringTable)) {
			return nil, errors.New("invalid profile function ID or string-table index")
		}
		if _, exists := functions[function.Id]; exists {
			return nil, fmt.Errorf("duplicate profile function ID %d", function.Id)
		}
		functions[function.Id] = profile.StringTable[function.Name]
	}
	locations := make(map[uint64]string, len(profile.Location))
	for _, location := range profile.Location {
		if location == nil || location.Id == 0 || len(location.Line) != 1 || location.Line[0] == nil {
			return nil, errors.New("profile location must have a nonzero ID and exactly one function line")
		}
		name, found := functions[location.Line[0].FunctionId]
		if !found {
			return nil, fmt.Errorf("profile location %d references missing function %d", location.Id, location.Line[0].FunctionId)
		}
		if _, exists := locations[location.Id]; exists {
			return nil, fmt.Errorf("duplicate profile location ID %d", location.Id)
		}
		locations[location.Id] = name
	}
	paths := make(map[string]int64)
	for _, sample := range profile.Sample {
		if sample == nil || len(sample.Value) != 1 || sample.Value[0] <= 0 || len(sample.LocationId) == 0 {
			return nil, errors.New("profile sample must have a stack and one positive integer task count")
		}
		frames := make([]string, len(sample.LocationId))
		for i, id := range sample.LocationId {
			name, found := locations[id]
			if !found {
				return nil, fmt.Errorf("profile sample references missing location %d", id)
			}
			frames[len(frames)-1-i] = name
		}
		key := dloadPathKey(frames)
		count := paths[key] + sample.Value[0]
		if count < paths[key] {
			return nil, errors.New("profile task count exceeds int64 range")
		}
		paths[key] = count
	}
	return paths, nil
}

func dloadPathKey(frames []string) string {
	// Quoting each frame preserves boundaries even when raw names contain separators.
	var key []byte
	for _, frame := range frames {
		key = strconv.AppendQuote(key, frame)
		key = append(key, '\n')
	}
	return string(key)
}

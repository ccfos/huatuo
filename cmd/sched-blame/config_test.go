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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/core/schedblame"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/css"
)

func TestStandaloneConfig(t *testing.T) {
	overrides := schedblame.Config{
		ExternalContentionP99Factor: 0,
		SliceDropPercent:            30,
		SliceBatchMaxSize:           32,
		PerfPerCPUBufferBytes:       65536,
		PerfWakeupWatermarkBytes:    2048,
		PerfQueueMaxRecords:         17,
		PerfQueueDrainIntervalMs:    25,
	}
	for _, tc := range []struct {
		name      string
		args      []string
		want      schedblame.Config
		wantError string
	}{
		{name: "defaults", want: schedblame.DefaultConfig()},
		{
			name: "overrides",
			args: []string{
				"--external-contention-p99-factor", "0",
				"--slice-drop-percent", "30",
				"--slice-batch-max-size", "32",
				"--perf-per-cpu-buffer-bytes", "65536",
				"--perf-wakeup-watermark-bytes", "2048",
				"--perf-queue-max-records", "17",
				"--perf-queue-drain-interval-ms", "25",
			},
			want: overrides,
		},
		{name: "invalid drop percent", args: []string{"--slice-drop-percent", "100"}, wantError: "slice drop percent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newApp()
			var got schedblame.Config
			app.Action = func(c *cli.Context) error {
				var err error
				got, err = parseConfig(c)
				return err
			}
			err := app.Run(append([]string{"sched-blame"}, tc.args...))
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

type directoryProbe map[string]cgroups.CSSRef

func (p directoryProbe) readCPU(path string) (cgroups.CSSRef, error) {
	if ref, ok := p[path]; ok {
		return ref, nil
	}
	return cgroups.CSSRef{}, os.ErrNotExist
}

const podUID = "12345678-abcd-abcd-abcd-123456789abc"

func TestStandaloneSelection(t *testing.T) {
	root := t.TempDir()
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	fs := filepath.Join("kubepods", "burstable", "pod"+podUID)
	systemd := filepath.Join("kubepods.slice", "kubepods-besteffort.slice", "kubepods-besteffort-pod"+strings.ReplaceAll(podUID, "-", "_")+".slice")
	mkdir := func(rel string) string {
		p := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(p, 0o750))
		return p
	}
	for _, invalid := range []string{
		filepath.Join("docker", a), filepath.Join("kubepods", "pod-not-a-uid", a),
		filepath.Join(fs, "nested", a), filepath.Join(fs, strings.ToUpper(a)), filepath.Join(fs, "docker-"+a+".scope"),
		filepath.Join(fs, a+"extra"), filepath.Join(fs, strings.Repeat("x", 64)), filepath.Join(systemd, a), filepath.Join(systemd, "cri-o-"+a+".scope"),
		filepath.Join(systemd, "docker-"+a+".scope.bak"), filepath.Join("kubepods.slice", "system.slice", a),
	} {
		mkdir(invalid)
	}
	probe := directoryProbe{}
	_, err := selectPaths(t.Context(), root, nil, probe.readCPU)
	require.ErrorContains(t, err, "no kubelet container")
	pa, pb, pc := mkdir(filepath.Join(fs, a)), mkdir(filepath.Join(systemd, "docker-"+b+".scope")), mkdir(filepath.Join(systemd, "cri-containerd-"+c+".scope"))
	for i, path := range []string{pa, pb, pc} {
		probe[path] = cgroups.CSSRef{CSSAddr: uint64(i + 1), CgroupID: uint64(i + 7)}
	}
	s, err := selectPaths(t.Context(), root, nil, probe.readCPU)
	require.NoError(t, err)
	require.Len(t, s.Groups, 3)
	require.Zero(t, s.DiagnosticRef)
	s, err = selectPaths(t.Context(), root, []string{strings.ToUpper(a[:12]), a}, func(path string) (cgroups.CSSRef, error) { require.Equal(t, pa, path); return probe.readCPU(path) })
	require.NoError(t, err)
	require.Len(t, s.Groups, 1)
	require.Equal(t, probe[pa], s.DiagnosticRef)
	_, err = selectPaths(t.Context(), root, []string{"abc"}, probe.readCPU)
	require.ErrorContains(t, err, "12-64")
	_, err = selectPaths(t.Context(), root, []string{strings.Repeat("d", 12)}, probe.readCPU)
	require.ErrorContains(t, err, "no kubelet container matches")
	mkdir(filepath.Join("kubepods", "pod"+strings.Repeat("e", 32), a))
	_, err = selectPaths(t.Context(), root, []string{a}, probe.readCPU)
	require.ErrorContains(t, err, "matches both")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = selectPaths(ctx, root, nil, probe.readCPU)
	require.ErrorIs(t, err, context.Canceled)
}

func TestStandaloneTargetCapacity(t *testing.T) {
	root := t.TempDir()
	probe := directoryProbe{}
	var ids []string
	for i := 1; i <= schedblame.MaxGroups+2; i++ {
		id := fmt.Sprintf("%064x", i)
		path := filepath.Join(root, "kubepods", "pod"+podUID, id)
		require.NoError(t, os.MkdirAll(path, 0o750))
		ids = append(ids, id)
		probe[path] = cgroups.CSSRef{CSSAddr: uint64(i), CgroupID: uint64(i)}
	}
	_, err := selectPaths(t.Context(), root, ids, probe.readCPU)
	require.ErrorContains(t, err, "84")
	noCPU := func(path string) (cgroups.CSSRef, error) { return cgroups.CSSRef{}, css.ErrControllerUnavailable }
	_, err = selectPaths(t.Context(), root, ids[:1], noCPU)
	require.ErrorIs(t, err, css.ErrControllerUnavailable)
	calls := 0
	s, err := selectPaths(t.Context(), root, nil, func(path string) (cgroups.CSSRef, error) {
		calls++
		switch calls {
		case 1:
			require.NoError(t, os.Remove(path))
			return cgroups.CSSRef{}, os.ErrNotExist
		case 2:
			return noCPU(path)
		}
		return probe.readCPU(path)
	})
	require.NoError(t, err)
	require.Len(t, s.Groups, schedblame.MaxGroups)
	require.Equal(t, ids[2], s.Groups[0].ContainerID)
	s, err = selectPaths(t.Context(), root, nil, probe.readCPU)
	require.NoError(t, err)
	require.Len(t, s.Groups, schedblame.MaxGroups)
	require.Equal(t, ids[schedblame.MaxGroups], s.Groups[len(s.Groups)-1].ContainerID)
	for _, failure := range []error{os.ErrPermission, os.ErrNotExist, errors.New("perf transport failure")} {
		_, err = selectPaths(t.Context(), root, nil, func(string) (cgroups.CSSRef, error) { return cgroups.CSSRef{}, failure })
		require.ErrorIs(t, err, failure)
	}
}

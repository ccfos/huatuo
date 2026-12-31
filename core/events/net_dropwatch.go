// Copyright 2025, 2026 The HuaTuo Authors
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

package events

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"

	internalconfig "github.com/ccfos/huatuo/internal/config"
	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/internal/utils/kernaddr"
	"github.com/ccfos/huatuo/pkg/types"
)

type dropWatchTracing struct{}

func init() {
	tracing.RegisterEventTracing(types.TracerNameDropwatch, newDropWatch)
	tracing.Register(types.TracerNameDropwatch, prepareDropwatch)
}

func newDropWatch() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &dropWatchTracing{},
		Interval:    10,
		Flag:        tracing.FlagTracing,
	}, nil
}

// Start launches dropwatch as a subprocess and waits for it to finish.
// The shared tracing receiver converts its native samples.
func (c *dropWatchTracing) Start(ctx context.Context) error {
	cfg := configSnapshot()
	args := []string{
		"--bpf-path", path.Join(internalconfig.CoreBpfDir, "net_dropwatch.o"),
		"--" + toolcli.FormatFlag, string(output.Stream),
		"--" + toolcli.PathFlag, toolstream.DefaultSockPath,
		"--" + toolcli.SyncModeFlagName, "async",
		"--filter", cfg.Dropwatch.Filter,
		"--max-events-per-second", strconv.FormatUint(cfg.Dropwatch.MaxEventsPerSecond, 10),
		"--tracer-type", types.TracerRunTypeEvent,
	}

	if cfg.Dropwatch.KernelLineMode.KernelLinesEnabled() {
		args = append(args, "--"+toolcli.FileNameLineWithKernelFlagName, strconv.Itoa(int(cfg.Dropwatch.KernelLineMode)))
	}
	result, err := executil.Run(ctx, executil.Spec{
		Path: path.Join(internalconfig.CoreBinDir, "dropwatch"),
		Args: args,
	})
	if err == nil || errors.Is(err, executil.ErrRunCanceled) {
		return nil
	}
	if len(result.Stderr) > 0 {
		return fmt.Errorf("run dropwatch: %w; stderr: %s", err, result.Stderr)
	}
	return fmt.Errorf("run dropwatch: %w", err)
}

func prepareDropwatch(meta tracing.OutputMeta, ev *types.DropWatchTracing) (tracing.PreparedOutput, error) {
	if meta.TracerType == types.TracerRunTypeEvent && ignoreDropwatch(ev) {
		return tracing.PreparedOutput{}, nil
	}

	if ev.ContainerID == "" {
		ev.ContainerID = pod.ContainerIDByCgroupNetNamespace(pod.ContainerCgroupNetNamespace{
			MemoryCgroupCSSAddr: kernaddr.ParseOrZero(ev.MemoryCgroupCSSAddr),
			NetNamespaceCookie:  ev.NetNamespaceCookie,
			NetNamespaceInum:    uint64(ev.NetNamespaceInum),
		})
	}

	if ev.ObservedTimestamp.IsZero() {
		return tracing.PreparedOutput{}, errors.New("dropwatch observed timestamp is required")
	}
	var kernelObservedTimestamp timeutil.Timestamp
	if ev.KernelObservedTimestamp != nil {
		kernelObservedTimestamp = *ev.KernelObservedTimestamp
	}
	tracerData := *ev
	tracerData.ObservedTimestamp = timeutil.Timestamp{}
	tracerData.KernelObservedTimestamp = nil
	return tracing.PreparedOutput{Event: &tracing.WriteRequest{
		TracerName:              types.TracerNameDropwatch,
		ContainerID:             ev.ContainerID,
		ObservedTimestamp:       ev.ObservedTimestamp,
		KernelObservedTimestamp: kernelObservedTimestamp,
		TracerData:              &tracerData,
	}}, nil
}

// ignoreDropwatch returns true for configured noisy events that should not be forwarded.
func ignoreDropwatch(data *types.DropWatchTracing) bool {
	rules := configSnapshot().IssuesList
	if len(rules) == 0 {
		return false
	}

	// Rules can span multiple physical frames. Inline names must not match.
	var stack strings.Builder
	for _, chain := range data.Stack {
		if len(chain) == 0 {
			continue
		}
		if stack.Len() > 0 {
			stack.WriteByte('\n')
		}
		stack.WriteString(chain[len(chain)-1].Name)
	}
	_, found := matcher.Classify(rules, stack.String())
	return found
}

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

package events

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"

	internalconfig "github.com/ccfos/huatuo/internal/config"
	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/internal/utils/kernaddr"
	"github.com/ccfos/huatuo/pkg/types"
)

type tcpRetransmitTracing struct{}

const tcpSharkToolName = "tcpshark"

func init() {
	tracing.RegisterEventTracing(types.TracerNameTCPRetransmit, newTCPRetransmit)
	tracing.Register(tcpSharkToolName, prepareTCPRetransmit)
}

func newTCPRetransmit() (*tracing.EventTracingAttr, error) {
	if err := configSnapshot().TCPRetransmit.validateLocalCorrelationFilter(); err != nil {
		return nil, err
	}
	return &tracing.EventTracingAttr{
		TracingData: &tcpRetransmitTracing{},
		Interval:    10,
		Flag:        tracing.FlagTracing,
	}, nil
}

// Start launches tcpshark in retransmit mode and waits for it to finish.
// The shared tracing receiver converts its native samples.
func (c *tcpRetransmitTracing) Start(ctx context.Context) error {
	result, err := executil.Run(ctx, executil.Spec{
		Path: path.Join(internalconfig.CoreBinDir, tcpSharkToolName),
		Args: tcpRetransmitArgs(configSnapshot().TCPRetransmit),
	})
	if err != nil {
		if errors.Is(err, executil.ErrRunCanceled) {
			return nil
		}
		if len(result.Stderr) > 0 {
			return fmt.Errorf("run tcpshark: %w; stderr: %s", err, result.Stderr)
		}
		return fmt.Errorf("run tcpshark: %w", err)
	}
	return nil
}

func tcpRetransmitArgs(config TCPRetransmitConfig) []string {
	args := []string{
		"--mode", "retransmit",
		"--" + toolcli.FormatFlag, string(output.Stream),
		"--" + toolcli.PathFlag, toolstream.DefaultSockPath,
		"--" + toolcli.SyncModeFlagName, "async",
		"--max-events-per-second", strconv.FormatUint(config.MaxEventsPerSecond, 10),
		"--tracer-type", types.TracerRunTypeEvent,
	}
	if config.EnableDropwatch {
		args = append(
			args,
			"--with-dropwatch",
			"--bpf-path-dir", internalconfig.CoreBpfDir,
		)
	} else {
		args = append(
			args,
			"--bpf-path", path.Join(internalconfig.CoreBpfDir, "tcp_retransmit.o"),
		)
	}
	if filter := config.effectiveFilter(); filter != "" {
		args = append(args, "--filter", filter)
	}
	if config.EnableTLP {
		args = append(args, "--enable-tlp")
	}
	return args
}

func prepareTCPRetransmit(_ tracing.OutputMeta, ev *types.TCPRetransmitTracing) (tracing.PreparedOutput, error) {
	if ev.ContainerID == "" {
		ev.ContainerID = pod.ContainerIDByCgroupNetNamespace(pod.ContainerCgroupNetNamespace{
			MemoryCgroupCSSAddr: kernaddr.ParseOrZero(ev.MemoryCgroupCSSAddr),
			NetNamespaceCookie:  ev.NetNamespaceCookie,
			NetNamespaceInum:    uint64(ev.NetNamespaceInum),
		})
	}

	if ev.ObservedTimestamp.IsZero() {
		return tracing.PreparedOutput{}, errors.New("tcp retransmit observed timestamp is required")
	}
	var kernelObservedTimestamp timeutil.Timestamp
	if ev.KernelObservedTimestamp != nil {
		kernelObservedTimestamp = *ev.KernelObservedTimestamp
	}
	tracerData := *ev
	tracerData.ObservedTimestamp = timeutil.Timestamp{}
	tracerData.KernelObservedTimestamp = nil
	return tracing.PreparedOutput{Event: &tracing.WriteRequest{
		TracerName:              types.TracerNameTCPRetransmit,
		ContainerID:             ev.ContainerID,
		ObservedTimestamp:       ev.ObservedTimestamp,
		KernelObservedTimestamp: kernelObservedTimestamp,
		TracerData:              &tracerData,
	}}, nil
}

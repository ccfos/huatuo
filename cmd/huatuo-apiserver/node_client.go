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
	"net"
	"strconv"
	"time"

	apiv1 "github.com/ccfos/huatuo/apis/v1"
	nodeapi "github.com/ccfos/huatuo/apis/v1/node"
	"github.com/ccfos/huatuo/client"
	"github.com/ccfos/huatuo/internal/job"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/tracing"
)

// nodeOperationClient keeps the Job hostname independent of Node Agent routing.
type nodeOperationClient struct {
	nodeClient *client.NodeClient
	port       string
}

func newNodeOperationClient(
	nodeClient *client.NodeClient,
	port int,
) *nodeOperationClient {
	return &nodeOperationClient{
		nodeClient: nodeClient,
		port:       strconv.Itoa(port),
	}
}

func (c *nodeOperationClient) StartOperation(ctx context.Context, input *job.ExecutionRequest) (*job.OperationSnapshot, error) {
	request := &nodeapi.StartOperationRequest{
		RequestID:               input.RequestID,
		ExecutionTimeoutSeconds: int64(input.ExecutionTimeout / time.Second),
		Scope:                   apiv1.ObservationScope(input.Scope),
		Kind:                    nodeapi.OperationKind(input.Kind),
	}
	if input.ContainerID != "" {
		request.ContainerID = &input.ContainerID
	}
	var buildErr error
	switch input.Kind {
	case job.KindProfiling:
		spec, err := profiling.DecodeExecutionSpec(input.Spec)
		if err != nil {
			return nil, &job.ExecutionError{
				Reason:  job.FailureReasonInvalidNodeRequest,
				Message: err.Error(),
			}
		}
		value := nodeapi.ProfilingOperationSpec{
			Type:            nodeapi.ProfilingType(spec.Type),
			Mode:            nodeapi.ProfilingMode(spec.Mode),
			DurationSeconds: spec.DurationSeconds,
		}
		if spec.Language != "" {
			v := nodeapi.ProfilingLanguage(spec.Language)
			value.Language = &v
		}
		if spec.BinaryMatchPath != "" {
			value.BinaryMatchPath = &spec.BinaryMatchPath
		}
		if spec.HostCPUList != "" {
			value.HostCPUList = &spec.HostCPUList
		}
		buildErr = request.Spec.FromProfilingOperationSpec(value)
	case job.KindTracing:
		spec, err := tracing.DecodeSpec(input.Spec)
		if err != nil {
			return nil, &job.ExecutionError{
				Reason:  job.FailureReasonInvalidNodeRequest,
				Message: err.Error(),
			}
		}
		buildErr = request.Spec.FromTracingOperationSpec(nodeapi.TracingOperationSpec{
			Cli:  spec.Cli,
			Args: spec.Args,
		})
	default:
		buildErr = fmt.Errorf("unsupported execution kind %q", input.Kind)
	}
	if buildErr != nil {
		return nil, &job.ExecutionError{
			Reason:  job.FailureReasonInvalidNodeRequest,
			Message: buildErr.Error(),
		}
	}
	result, err := c.nodeClient.StartOperation(ctx, c.address(input.Hostname), request)
	if err != nil {
		return nil, mapExecutionError(err)
	}
	return mapOperationSnapshot(result), nil
}

func (c *nodeOperationClient) GetOperation(ctx context.Context, host, requestID string) (*job.OperationSnapshot, error) {
	result, err := c.nodeClient.GetOperation(ctx, c.address(host), requestID)
	if err != nil {
		return nil, mapExecutionError(err)
	}
	return mapOperationSnapshot(result), nil
}

func (c *nodeOperationClient) StopOperation(ctx context.Context, host, requestID string) (*job.OperationSnapshot, error) {
	result, err := c.nodeClient.StopOperation(ctx, c.address(host), requestID)
	if err != nil {
		return nil, mapExecutionError(err)
	}
	return mapOperationSnapshot(result), nil
}

func mapOperationSnapshot(source *nodeapi.Operation) *job.OperationSnapshot {
	snapshot := &job.OperationSnapshot{
		RequestID:  source.RequestID,
		Kind:       job.Kind(source.Kind),
		Status:     job.Status(source.Status),
		CreatedAt:  source.CreatedAt,
		StartedAt:  source.StartedAt,
		FinishedAt: source.FinishedAt,
	}
	if source.Terminal != nil {
		terminal := &job.TerminalResult{Outcome: job.Outcome(source.Terminal.Outcome)}
		if source.Terminal.Outcome == nodeapi.OperationOutcomeFailed {
			code := ""
			if source.Terminal.Reason != nil {
				code = *source.Terminal.Reason
			}
			failure := mapExecutionError(&client.NodeError{Code: apiv1.ErrorCode(code)})
			var classified *job.ExecutionError
			if errors.As(failure, &classified) {
				terminal.Reason = classified.Reason
			}
			if source.Terminal.Message != nil {
				terminal.Message = *source.Terminal.Message
			}
		}
		snapshot.Terminal = terminal
	}
	return snapshot
}

func mapExecutionError(err error) error {
	var source *client.NodeError
	reason := job.FailureReasonProtocolError
	message := "Node execution protocol failed"
	if !errors.As(err, &source) || source == nil {
		return &job.ExecutionError{
			Reason:  reason,
			Message: message,
		}
	}
	message = source.Message
	switch source.Code {
	case nodeapi.ErrorCodeOperationNotFound:
		reason = job.FailureReasonOperationLost
	case client.NodeErrorCodeInvalidArgument, apiv1.ErrorCodeInvalidRequest, nodeapi.ErrorCodeRequestIDConflict:
		reason = job.FailureReasonInvalidNodeRequest
	case client.NodeErrorCodeTransport, apiv1.ErrorCodeInternal, apiv1.ErrorCodeServiceUnavailable:
		reason = job.FailureReasonNodeUnavailable
	case nodeapi.ErrorCodeOperationLimitExceeded:
		reason = job.FailureReasonExecutionCapacityExceeded
	case nodeapi.ErrorCodeExecutionEnvironmentUnsupported, nodeapi.ErrorCodeExecutionStartFailed, nodeapi.ErrorCodeLaunchTimeout:
		reason = job.FailureReasonExecutionStartFailed
	case nodeapi.ErrorCodeExecutionTimedOut:
		reason = job.FailureReasonExecutionTimedOut
	case nodeapi.ErrorCodeExecutionFailed, nodeapi.ErrorCodeExecutionStopFailed, nodeapi.ErrorCodeFinalizationFailed, nodeapi.ErrorCodeFinalizationTimeout:
		reason = job.FailureReasonExecutionFailed
	}
	return &job.ExecutionError{
		Reason:  reason,
		Message: message,
	}
}

func (c *nodeOperationClient) address(host string) client.NodeAddress {
	return client.NodeAddress{HostPort: net.JoinHostPort(host, c.port)}
}

var _ job.NodeClient = (*nodeOperationClient)(nil)

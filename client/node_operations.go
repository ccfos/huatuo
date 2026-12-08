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

package client

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	nodeapi "github.com/ccfos/huatuo/apis/v1/node"
)

// sendNodeOperationRequest adapts generated Operation methods with different
// arguments to the shared request execution lifecycle.
type sendNodeOperationRequest func(context.Context, *nodeapi.Client) (*http.Response, error)

// StartOperation sends one unified Node Operation start request.
func (c *NodeClient) StartOperation(
	ctx context.Context,
	address NodeAddress,
	request *nodeapi.StartOperationRequest,
) (*nodeapi.Operation, error) {
	if request == nil {
		return nil, &NodeError{
			Code:    NodeErrorCodeInvalidArgument,
			Message: "operation request is required",
		}
	}
	return c.executeOperation(
		ctx,
		address,
		"operation.start",
		request.RequestID,
		nodeSuccessResponseOKOrAccepted,
		func(ctx context.Context, generated *nodeapi.Client) (*http.Response, error) {
			return generated.StartOperation(ctx, *request)
		},
	)
}

// GetOperation sends one unified Node Operation get request.
func (c *NodeClient) GetOperation(
	ctx context.Context,
	address NodeAddress,
	requestID string,
) (*nodeapi.Operation, error) {
	return c.executeOperation(
		ctx,
		address,
		"operation.get",
		requestID,
		nodeSuccessResponseOK,
		func(ctx context.Context, generated *nodeapi.Client) (*http.Response, error) {
			return generated.GetOperation(ctx, requestID)
		},
	)
}

// StopOperation sends one unified Node Operation stop request.
func (c *NodeClient) StopOperation(
	ctx context.Context,
	address NodeAddress,
	requestID string,
) (*nodeapi.Operation, error) {
	return c.executeOperation(
		ctx,
		address,
		"operation.stop",
		requestID,
		nodeSuccessResponseOKOrAccepted,
		func(ctx context.Context, generated *nodeapi.Client) (*http.Response, error) {
			return generated.StopOperation(ctx, requestID)
		},
	)
}

// GetTracingCapabilities reads the node's deployed tracing commands.
func (c *NodeClient) GetTracingCapabilities(ctx context.Context, address NodeAddress) ([]nodeapi.TracingCapability, error) {
	var items []nodeapi.TracingCapability
	err := c.doNodeRequest(ctx, address, "tracing.capabilities",
		func(ctx context.Context, g *nodeapi.Client) (*http.Response, error) {
			return g.GetTracingCapabilities(ctx)
		},
		func(resp *http.Response) error {
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNotImplemented {
				return newNodeProtocolError(resp.StatusCode, "node version does not support tracing capability discovery")
			}
			limit := int64(maxNodeErrorBodyBytes)
			if resp.StatusCode == http.StatusOK {
				limit = maxNodeSuccessBodyBytes
			}
			body, err := readNodeResponseBody(resp, limit)
			if err != nil {
				return err
			}
			if resp.StatusCode != http.StatusOK {
				return parseNodeError(resp.StatusCode, body)
			}
			var env nodeapi.TracingCapabilitiesResponse
			if err := json.Unmarshal(body, &env); err != nil {
				return wrapNodeProtocolError(resp.StatusCode, "decode tracing capabilities", err)
			}
			if env.Data.Items == nil {
				return newNodeProtocolError(resp.StatusCode, "node tracing capabilities has no items array")
			}
			items = env.Data.Items
			return nil
		},
	)
	return items, err
}

func (c *NodeClient) executeOperation(ctx context.Context, address NodeAddress, operationName, requestID string, successMode nodeSuccessResponseMode, send sendNodeOperationRequest) (*nodeapi.Operation, error) {
	var result *nodeapi.Operation
	err := c.doNodeRequest(ctx, address, operationName, send, func(resp *http.Response) error {
		var parseErr error
		result, parseErr = parseNodeOperationResponse(resp, requestID, successMode)
		return parseErr
	})
	return result, err
}

func (c *NodeClient) doNodeRequest(ctx context.Context, address NodeAddress, operationName string, send sendNodeOperationRequest, parse func(*http.Response) error) (returnedErr error) {
	serverURL, err := address.serverURL()
	if err != nil {
		return err
	}

	// Start and Stop are not safely retryable when the response is lost.
	startedAt := time.Now()
	defer func() {
		if c.observe != nil {
			c.observe(operationName, time.Since(startedAt), returnedErr)
		}
	}()

	generated, err := c.generatedClient(serverURL)
	if err != nil {
		return err
	}
	requestCtx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()

	response, err := send(requestCtx, generated)
	if err != nil {
		return wrapNodeError(&NodeError{
			Code:    NodeErrorCodeTransport,
			Message: operationName + " Node API request",
		}, err)
	}
	defer response.Body.Close()
	return parse(response)
}

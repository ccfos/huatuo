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

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/types"
)

type (
	wireResultKey struct{}
	wireResult    struct{ original json.RawMessage }
)

// These declarations describe MCP output variants and discovery, not business decoding.
var tracingToolPayloads = [...]struct {
	runType string
	name    string
	typ     reflect.Type
}{
	{
		runType: types.TracerRunTypeEvent,
		name:    types.TracerNameDropwatch,
		typ:     reflect.TypeFor[types.DropWatchTracing](),
	},
	{
		runType: types.TracerRunTypeEvent,
		name:    types.TracerNameTCPRetransmit,
		typ:     reflect.TypeFor[types.TCPRetransmitTracing](),
	},
	{
		runType: types.TracerRunTypeEvent,
		name:    types.TracerNameBlkDeviceHealth,
		typ:     reflect.TypeFor[types.BlkDeviceHealthEvent](),
	},
	{
		runType: types.TracerRunTypeAutotracing,
		name:    types.TracerNameIOTracing,
		typ:     reflect.TypeFor[types.IOPayload](),
	},
}

// NewHandler exposes only capabilities with configured, implemented read sources.
func NewHandler(queries *Queries) http.Handler {
	server := sdk.NewServer(&sdk.Implementation{
		Name:    "huatuo",
		Version: "v1",
	}, &sdk.ServerOptions{Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}}})
	if len(queries.promBackends) > 0 || len(queries.esBackends) > 0 {
		addQueryTool(server, toolNames[0], "Find observed nodes by region and hostname. Choose at or window; historical Pod identity and lifecycle are unavailable.", queries.SearchObjects)
		addQueryTool(server, toolNames[1], "List observation types and their declared query labels for a node and window. Optional ids selects catalog entries. This does not run data queries or enumerate label values; declarations do not prove collection coverage.", queries.SearchObservations)
	}
	if len(queries.promBackends) > 0 {
		addQueryTool(server, toolNames[3], "Read region-scoped metrics in time_series, changes, summary, or comparison mode. Names are exact Prometheus names; empty means all. Raw counter changes include resets. Grid times are evaluation times, not observation times.", queries.QueryMetrics)
	}
	if len(queries.esBackends) > 0 {
		addQueryTool(server, toolNames[4], "Read stored event/autotracing documents, including actual event data in tracer_data. Default tracer_types is event. Only payload schemas listed by search_observations are supported. Windows are half-open; TracerID identifies a stored record, not a distributed trace.", queries.QueryEvents)
		addQueryTool(server, toolNames[5], "Read stored event/autotracing documents, including actual tracing data in tracer_data. Default tracer_types is autotracing. This does not collect new data or query distributed request traces. Use tracer_names from search_observations for supported payloads.", queries.QueryTraces)
		addQueryTool(server, toolNames[6], "Read a Profile summary and top function hotspots with an optional view_url. Select one node, a window, profile_type_id, and declared filters. top_n defaults to 10; sort_by is self or total.", queries.QueryProfiles)
		addQueryTool(server, toolNames[7], "Compare complete Profile inputs in one region. match_by=stack; normalization=none or total; method=absolute, relative, or both. Missing symbol identity can make results incomparable.", queries.CompareProfiles)
	}
	server.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, request sdk.Request) (sdk.Result, error) {
			state := &wireResult{}
			if method == "tools/call" {
				ctx = context.WithValue(ctx, wireResultKey{}, state)
			}
			result, err := next(ctx, method, request)
			if err != nil || method != "tools/call" {
				return result, err
			}
			if call, ok := result.(*sdk.CallToolResult); ok {
				// SDK schema validation re-encodes through map[string]any. Restore the
				// validated typed result so uint64 payloads retain their original digits.
				if !call.IsError && state.original != nil {
					call.StructuredContent = state.original
				}
				payload := call.StructuredContent
				if call.IsError {
					payload = call.Content
				}
				size, marshalErr := outputSize(payload)
				if marshalErr != nil {
					return nil, marshalErr
				}
				if size > queries.config.MaxOutputPerQuery {
					raw, err := json.Marshal(toolErrorPayload{
						Reason:  QueryReasonOutputLimitExceeded,
						Message: QueryReasonOutputLimitExceeded.Message(),
					})
					if err != nil {
						return nil, err
					}

					bounded := &sdk.CallToolResult{}
					bounded.SetError(errors.New(string(raw)))
					return bounded, nil
				}
			}
			return result, nil
		}
	})
	// Stateless transport preserves the request's authentication and cancellation
	// context without retaining cross-user protocol sessions.
	return sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
	})
}

type toolErrorPayload struct {
	Reason    QueryReason `json:"reason"`
	Retryable bool        `json:"retryable"`
	Message   string      `json:"message"`
}

func addQueryTool[In, Out any](server *sdk.Server, name, description string, invoke func(context.Context, *In) (Out, error)) {
	input, err := querySchema[In]()
	if err != nil {
		panic(err)
	}
	output, err := querySchema[Out]()
	if err != nil {
		panic(err)
	}
	destructive, openWorld := false, true
	sdk.AddTool(server, &sdk.Tool{
		Name:         name,
		Description:  description,
		InputSchema:  input,
		OutputSchema: output,
		Annotations: &sdk.ToolAnnotations{
			ReadOnlyHint:    true,
			DestructiveHint: &destructive,
			IdempotentHint:  true,
			OpenWorldHint:   &openWorld,
		},
	}, func(ctx context.Context, _ *sdk.CallToolRequest, input In) (*sdk.CallToolResult, Out, error) {
		output, err := invoke(ctx, &input)
		if err != nil {
			reason, retryable := classifyQueryError(err)
			message := reason.Message()
			if errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrUnsupported) {
				message = err.Error()
			}
			// Parameter errors can contain caller text; bound that diagnostic too.
			runes := []rune(message)
			if len(runes) > 512 {
				message = string(runes[:512]) + "..."
			}
			raw, marshalErr := json.Marshal(toolErrorPayload{
				Reason:    reason,
				Retryable: retryable,
				Message:   message,
			})
			if marshalErr != nil {
				return nil, output, marshalErr
			}
			return nil, output, errors.New(string(raw))
		}
		if state, ok := ctx.Value(wireResultKey{}).(*wireResult); ok {
			raw, err := json.Marshal(output)
			if err != nil {
				return nil, output, err
			}
			state.original = raw
		}
		// A non-nil empty list prevents the SDK from copying the JSON into text.
		return &sdk.CallToolResult{
			Content: []sdk.Content{},
		}, output, nil
	})
}

func querySchema[T any]() (*jsonschema.Schema, error) {
	valueVariants := []*jsonschema.Schema{}
	for kind, field := range map[string]string{
		"string":   "string",
		"integer":  "integer",
		"number":   "number",
		"boolean":  "boolean",
		"strings":  "strings",
		"integers": "integers",
	} {
		property := &jsonschema.Schema{Type: kind}
		if kind == "strings" {
			property = &jsonschema.Schema{
				Type:  "array",
				Items: &jsonschema.Schema{Type: "string"},
			}
		}
		if kind == "integers" {
			property = &jsonschema.Schema{
				Type:  "array",
				Items: &jsonschema.Schema{Type: "integer"},
			}
		}
		valueVariants = append(valueVariants, &jsonschema.Schema{
			Type:     "object",
			Required: []string{"kind", field},
			Properties: map[string]*jsonschema.Schema{
				"kind": {
					Type: "string",
					Enum: []any{kind},
				},
				field: property,
			},
			AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
		})
	}
	payloads := []*jsonschema.Schema{}
	for _, definition := range tracingToolPayloads {
		schema, err := jsonschema.ForType(definition.typ, &jsonschema.ForOptions{
			TypeSchemas: map[reflect.Type]*jsonschema.Schema{
				reflect.TypeFor[net.IP](): {
					Type: "string",
				},
				reflect.TypeFor[timeutil.Timestamp](): {
					Type:   "string",
					Format: "date-time",
				},
			},
		})
		if err != nil {
			return nil, fmt.Errorf("build %s payload schema: %w", definition.name, err)
		}
		// Readers preserve forward-compatible fields instead of silently dropping them.
		nodes := []*jsonschema.Schema{schema}
		for len(nodes) > 0 {
			current := nodes[len(nodes)-1]
			nodes = nodes[:len(nodes)-1]
			if current == nil {
				continue
			}
			if (current.Type == "object" || slices.Contains(current.Types, "object")) && current.Properties != nil {
				current.AdditionalProperties = &jsonschema.Schema{}
			}
			for _, property := range current.Properties {
				nodes = append(nodes, property)
			}
			nodes = append(nodes, current.Items, current.AdditionalProperties)
			nodes = append(nodes, current.AnyOf...)
			nodes = append(nodes, current.OneOf...)
			nodes = append(nodes, current.AllOf...)
		}
		payloads = append(payloads, schema)
	}
	pageSchema, err := jsonschema.For[PageRequest](nil)
	if err != nil {
		return nil, err
	}
	zeroItems := 0
	one := 1
	filterSchema := &jsonschema.Schema{
		Type:     "object",
		Required: []string{"name", "operator", "values"},
		Properties: map[string]*jsonschema.Schema{
			"name": {
				Type:      "string",
				MinLength: &one,
			},
			"operator": {
				Type: "string",
				Enum: []any{string(FilterOperatorEqual)},
			},
			"values": {
				Type:     "array",
				MinItems: &one,
				MaxItems: &one,
				Items: &jsonschema.Schema{
					Type:     "object",
					Required: []string{"kind", "string"},
					Properties: map[string]*jsonschema.Schema{
						"kind": {
							Type: "string",
							Enum: []any{string(ValueKindString)},
						},
						"string": {
							Type:      "string",
							MinLength: &one,
						},
					},
					AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
				},
			},
		},
		AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
	}
	zero, pageMaximum := 0.0, float64(maxPageLimit)
	pageSchema.Properties["limit"].Minimum = &zero
	pageSchema.Properties["limit"].Maximum = &pageMaximum
	issueReasons, issueImpacts := queryIssueEnums()
	issueSchema, err := jsonschema.For[QueryIssue](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[QueryReason]():      {Type: "string", Enum: issueReasons},
		reflect.TypeFor[QueryIssueImpact](): {Type: "string", Enum: issueImpacts},
	}})
	if err != nil {
		return nil, err
	}
	reasons := slices.Clone(issueReasons)
	for _, reason := range []QueryReason{QueryReasonComparisonDataMissing, QueryReasonComparisonAmbiguous, QueryReasonComparisonIncompatible, QueryReasonZeroBaseline} {
		reasons = append(reasons, string(reason))
	}
	schema, err := jsonschema.For[T](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[timeutil.Timestamp](): {
			Type:   "string",
			Format: "date-time",
		},
		reflect.TypeFor[json.RawMessage](): {},
		reflect.TypeFor[PageRequest]():     pageSchema,
		reflect.TypeFor[LabelFilter]():     filterSchema,
		reflect.TypeFor[Value](): {
			Type:  "object",
			OneOf: valueVariants,
		},
		reflect.TypeFor[ValueKind](): {
			Type: "string",
			Enum: []any{"string", "integer", "number", "boolean", "strings", "integers"},
		},
		reflect.TypeFor[ProfileSortBy](): {
			Type: "string",
			Enum: []any{"self", "total"},
		},
		reflect.TypeFor[ProfileComparisonMethod](): {
			Type: "string",
			Enum: []any{"absolute", "relative", "both"},
		},
		reflect.TypeFor[ProfileNormalization](): {
			Type: "string",
			Enum: []any{"none", "total"},
		},
		reflect.TypeFor[ProfileMatchBy](): {
			Type: "string",
			Enum: []any{"stack"},
		},
		reflect.TypeFor[QueryIssue]():  issueSchema,
		reflect.TypeFor[QueryReason](): {Type: "string", Enum: reasons},
		reflect.TypeFor[QueryMode](): {
			Type: "string",
			Enum: []any{"time_series", "changes", "comparison", "summary"},
		},
		reflect.TypeFor[ObjectKind]():  {Type: "string"},
		reflect.TypeFor[QueryStatus](): {Type: "string", Enum: []any{string(QueryStatusOK), string(QueryStatusPartial)}},
	}})
	if err != nil {
		return nil, err
	}
	switch reflect.TypeFor[T]() {
	case reflect.TypeFor[SearchObjectsRequest]():
		schema.OneOf = []*jsonschema.Schema{
			{
				Required: []string{"at"},
				Properties: map[string]*jsonschema.Schema{
					"at":     {Type: "string"},
					"window": {Type: "null"},
				},
			},
			{
				Required: []string{"window"},
				Properties: map[string]*jsonschema.Schema{
					"window": {Type: "object"},
					"at":     {Type: "null"},
				},
			},
		}
		one := 1
		schema.AllOf = []*jsonschema.Schema{{
			If: &jsonschema.Schema{
				Required:   []string{"object"},
				Properties: map[string]*jsonschema.Schema{"object": {Type: "object"}},
			},
			Then: &jsonschema.Schema{Not: &jsonschema.Schema{AnyOf: []*jsonschema.Schema{
				{
					Required: []string{"query"},
					Properties: map[string]*jsonschema.Schema{"query": {
						Type:      "string",
						MinLength: &one,
					}},
				},
				{
					Required: []string{"kinds"},
					Properties: map[string]*jsonschema.Schema{"kinds": {
						Type:     "array",
						MinItems: &one,
					}},
				},
			}}},
		}}
	case reflect.TypeFor[QueryMetricsRequest]():
		schema.Properties["max_series"].Minimum = &zero
		schema.Properties["step_seconds"].Minimum = &zero
		one := 1
		schema.AllOf = []*jsonschema.Schema{
			{
				If: &jsonschema.Schema{Properties: map[string]*jsonschema.Schema{"mode": {Enum: []any{"comparison"}}}},
				Then: &jsonschema.Schema{
					Required:   []string{"baselines"},
					Properties: map[string]*jsonschema.Schema{"baselines": {MinItems: &one}},
				},
				Else: &jsonschema.Schema{Properties: map[string]*jsonschema.Schema{"baselines": {MaxItems: &zeroItems}}},
			},
		}
	case reflect.TypeFor[QueryProfilesRequest]():
		maximum := 1000.0
		schema.Properties["top_n"].Minimum = &zero
		schema.Properties["top_n"].Maximum = &maximum
	case reflect.TypeFor[CompareProfilesRequest]():
		maximum := 1000.0
		schema.Properties["top_n"].Minimum = &zero
		schema.Properties["top_n"].Maximum = &maximum
	case reflect.TypeFor[QueryTracingResponse]():
		schema.Properties["documents"].Items.Properties["tracer_data"] = &jsonschema.Schema{
			Type:  "object",
			AnyOf: payloads,
		}
	}

	return schema, nil
}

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

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	apiv1 "github.com/ccfos/huatuo/apis/v1"
	serverapi "github.com/ccfos/huatuo/apis/v1/server"
	profilinghandler "github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/profiling"
	tracehandler "github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/trace"
	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/httpserver/response"
	"github.com/ccfos/huatuo/internal/job"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"

	"github.com/gin-gonic/gin"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"google.golang.org/protobuf/proto"
)

const maxRawProfileResponseBytes = 64 << 20

var errRawProfileResponseTooLarge = errors.New("profiling result response is too large")

// APIHandler implements the generated Apiserver Strict Server.
type APIHandler struct {
	profiling    *profilinghandler.Service
	tracing      *tracehandler.Service
	profileQuery profileQueryService
	openAPI      serverapi.GetOpenAPI200JSONResponse
}

type profileQueryService interface {
	SelectMergeStacktraces(
		ctx context.Context,
		request *querierv1.SelectMergeStacktracesRequest,
	) (*querierv1.SelectMergeStacktracesResponse, error)
	ProfileTypes(
		ctx context.Context,
		request *querierv1.ProfileTypesRequest,
	) (*querierv1.ProfileTypesResponse, error)
	LabelNames(
		ctx context.Context,
		request *typesv1.LabelNamesRequest,
	) (*typesv1.LabelNamesResponse, error)
	LabelValues(
		ctx context.Context,
		request *typesv1.LabelValuesRequest,
	) (*typesv1.LabelValuesResponse, error)
}

var _ serverapi.StrictServerInterface = (*APIHandler)(nil)

// NewAPIHandler constructs the generated Server API adapter.
func NewAPIHandler(
	profilingService *profilinghandler.Service,
	tracingService *tracehandler.Service,
	profileQuery profileQueryService,
) (*APIHandler, error) {
	if profilingService == nil {
		return nil, errors.New("create Server API handler: Profiling service is required")
	}
	if tracingService == nil {
		return nil, errors.New("create Server API handler: Tracing service is required")
	}
	var specification map[string]any
	if err := json.Unmarshal(serverapi.OpenAPIJSON(), &specification); err != nil {
		return nil, fmt.Errorf("create Server API handler: decode bundled OpenAPI: %w", err)
	}
	return &APIHandler{
		profiling:    profilingService,
		tracing:      tracingService,
		profileQuery: profileQuery,
		openAPI:      specification,
	}, nil
}

// GetOpenAPI returns the bundled Server API protocol document.
func (h *APIHandler) GetOpenAPI(
	context.Context,
	serverapi.GetOpenAPIRequestObject,
) (serverapi.GetOpenAPIResponseObject, error) {
	return h.openAPI, nil
}

// GetReadiness reports whether the HTTP server is ready to accept requests.
func (*APIHandler) GetReadiness(
	context.Context,
	serverapi.GetReadinessRequestObject,
) (serverapi.GetReadinessResponseObject, error) {
	return serverapi.GetReadiness204Response{}, nil
}

// CreateProfilingJob creates one independent Profiling Job.
func (h *APIHandler) CreateProfilingJob(
	ctx context.Context,
	request serverapi.CreateProfilingJobRequestObject,
) (serverapi.CreateProfilingJobResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	createdJob, err := h.profiling.Create(ctx, principal, &profilinghandler.CreateInput{
		Hostname:        request.Body.Hostname,
		DurationSeconds: request.Body.DurationSeconds,
		Scope:           observation.Scope(request.Body.Scope),
		ContainerID:     optionalValue(request.Body.ContainerID),
		Spec: profilingdomain.Spec{
			Type:            profilingdomain.Type(request.Body.Type),
			Language:        profilingdomain.Language(optionalValue(request.Body.Language)),
			Mode:            profilingdomain.Mode(request.Body.Mode),
			BinaryMatchPath: optionalValue(request.Body.BinaryMatchPath),
			HostCPUList:     optionalValue(request.Body.HostCPUList),
			ResultKind:      profilingdomain.ResultKind(optionalValue(request.Body.ResultKind)),
		},
	})
	if err != nil {
		return nil, serverAPIError(err)
	}
	payload := mapProfilingJob(createdJob)
	return serverapi.CreateProfilingJob201JSONResponse{
		Body: serverapi.ProfilingJobResponse{Data: payload},
		Headers: serverapi.CreateProfilingJob201ResponseHeaders{
			Location: "/v1/profiling/" + createdJob.ID,
		},
	}, nil
}

// ListProfilingJobs lists authorized Profiling Jobs.
func (h *APIHandler) ListProfilingJobs(
	ctx context.Context,
	request serverapi.ListProfilingJobsRequestObject,
) (serverapi.ListProfilingJobsResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	limit, offset := profilinghandler.NormalizePage(request.Params.Limit, request.Params.Offset)
	page, err := h.profiling.List(ctx, principal, limit, offset)
	if err != nil {
		return nil, serverAPIError(err)
	}
	result := serverapi.ProfilingJobListResponse{}
	result.Data.Items = make([]serverapi.ProfilingJob, len(page.Items))
	for i, item := range page.Items {
		result.Data.Items[i] = mapProfilingJob(item)
	}
	result.Data.HasMore = page.HasMore
	result.Data.Limit = limit
	result.Data.Offset = offset
	return serverapi.ListProfilingJobs200JSONResponse(result), nil
}

// GetProfilingCapabilities returns static product capabilities.
func (h *APIHandler) GetProfilingCapabilities(
	_ context.Context,
	_ serverapi.GetProfilingCapabilitiesRequestObject,
) (serverapi.GetProfilingCapabilitiesResponseObject, error) {
	capabilities := h.profiling.Capabilities()
	items := make([]serverapi.ProfilingCapability, len(capabilities))
	for i := range capabilities {
		items[i] = profilingCapability(&capabilities[i])
	}
	return serverapi.GetProfilingCapabilities200JSONResponse(
		serverapi.ProfilingCapabilitiesResponse{
			Data: serverapi.ProfilingCapabilities{Items: items},
		},
	), nil
}

// GetFlameGraphMetadata describes the default grouping for a profile type.
func (h *APIHandler) GetFlameGraphMetadata(
	ctx context.Context,
	request serverapi.GetFlameGraphMetadataRequestObject,
) (serverapi.GetFlameGraphMetadataResponseObject, error) {
	if err := h.authorizeProfileQuery(ctx); err != nil {
		return nil, err
	}

	keys, err := profilequery.DefaultFlameGraphGroupingLabelKeys(request.Params.ProfileType)
	if err != nil {
		return nil, profileQueryError(err)
	}

	return serverapi.GetFlameGraphMetadata200JSONResponse{
		DefaultGroupingLabelKeys: keys,
	}, nil
}

// SelectMergeStacktraces serves the Pyroscope-compatible flamegraph query.
func (h *APIHandler) SelectMergeStacktraces(
	ctx context.Context,
	request serverapi.SelectMergeStacktracesRequestObject,
) (serverapi.SelectMergeStacktracesResponseObject, error) {
	if err := h.authorizeProfileQuery(ctx); err != nil {
		return nil, err
	}
	data, err := invokeProfileQuery(
		ctx,
		request.Body,
		&querierv1.SelectMergeStacktracesRequest{},
		h.profileQuery.SelectMergeStacktraces,
	)
	if err != nil {
		return nil, err
	}
	return serverapi.SelectMergeStacktraces200ApplicationProtoResponse{
		ProtobufResponseApplicationProtoResponse: protobufResponse(data),
	}, nil
}

// GetProfileTypes serves the Pyroscope-compatible profile type query.
func (h *APIHandler) GetProfileTypes(
	ctx context.Context,
	request serverapi.GetProfileTypesRequestObject,
) (serverapi.GetProfileTypesResponseObject, error) {
	if err := h.authorizeProfileQuery(ctx); err != nil {
		return nil, err
	}
	data, err := invokeProfileQuery(
		ctx,
		request.Body,
		&querierv1.ProfileTypesRequest{},
		h.profileQuery.ProfileTypes,
	)
	if err != nil {
		return nil, err
	}
	return serverapi.GetProfileTypes200ApplicationProtoResponse{
		ProtobufResponseApplicationProtoResponse: protobufResponse(data),
	}, nil
}

// GetProfileLabelNames serves the Pyroscope-compatible label-name query.
func (h *APIHandler) GetProfileLabelNames(
	ctx context.Context,
	request serverapi.GetProfileLabelNamesRequestObject,
) (serverapi.GetProfileLabelNamesResponseObject, error) {
	if err := h.authorizeProfileQuery(ctx); err != nil {
		return nil, err
	}
	data, err := invokeProfileQuery(
		ctx,
		request.Body,
		&typesv1.LabelNamesRequest{},
		h.profileQuery.LabelNames,
	)
	if err != nil {
		return nil, err
	}
	return serverapi.GetProfileLabelNames200ApplicationProtoResponse{
		ProtobufResponseApplicationProtoResponse: protobufResponse(data),
	}, nil
}

// GetProfileLabelValues serves the Pyroscope-compatible label-value query.
func (h *APIHandler) GetProfileLabelValues(
	ctx context.Context,
	request serverapi.GetProfileLabelValuesRequestObject,
) (serverapi.GetProfileLabelValuesResponseObject, error) {
	if err := h.authorizeProfileQuery(ctx); err != nil {
		return nil, err
	}
	data, err := invokeProfileQuery(
		ctx,
		request.Body,
		&typesv1.LabelValuesRequest{},
		h.profileQuery.LabelValues,
	)
	if err != nil {
		return nil, err
	}
	return serverapi.GetProfileLabelValues200ApplicationProtoResponse{
		ProtobufResponseApplicationProtoResponse: protobufResponse(data),
	}, nil
}

// GetProfilingJob returns one authorized Profiling Job.
func (h *APIHandler) GetProfilingJob(
	ctx context.Context,
	request serverapi.GetProfilingJobRequestObject,
) (serverapi.GetProfilingJobResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	currentJob, err := h.profiling.Get(ctx, principal, request.RequestID)
	if err != nil {
		return nil, serverAPIError(err)
	}
	payload := mapProfilingJob(currentJob)
	payload.ResultURL, err = h.profiling.ResultURL(ctx, currentJob)
	if err != nil {
		return nil, serverAPIError(err)
	}
	return serverapi.GetProfilingJob200JSONResponse(
		serverapi.ProfilingJobResponse{Data: payload},
	), nil
}

// StopProfilingJob records one asynchronous user stop intent.
func (h *APIHandler) StopProfilingJob(
	ctx context.Context,
	request serverapi.StopProfilingJobRequestObject,
) (serverapi.StopProfilingJobResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	updatedJob, err := h.profiling.Stop(ctx, principal, request.RequestID)
	if err != nil {
		return nil, serverAPIError(err)
	}
	payload := mapProfilingJob(updatedJob)
	return serverapi.StopProfilingJob200JSONResponse(
		serverapi.ProfilingJobResponse{Data: payload},
	), nil
}

// GetRawProfiles returns one authorized published result page.
func (h *APIHandler) GetRawProfiles(
	ctx context.Context,
	request serverapi.GetRawProfilesRequestObject,
) (serverapi.GetRawProfilesResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	limit, offset := profilinghandler.NormalizeRawProfilePage(
		request.Params.Limit,
		request.Params.Offset,
	)
	page, err := h.profiling.RawProfiles(
		ctx,
		principal,
		request.RequestID,
		limit,
		offset,
	)
	if err != nil {
		return nil, serverAPIError(err)
	}
	items, err := rawProfiles(page.Items, maxRawProfileResponseBytes)
	if err != nil {
		return nil, serverAPIError(err)
	}
	return serverapi.GetRawProfiles200JSONResponse(serverapi.RawProfilePageResponse{
		Data: serverapi.RawProfilePage{
			Items:   items,
			Limit:   page.Limit,
			Offset:  page.Offset,
			HasMore: page.HasMore,
		},
	}), nil
}

// GetPublishedRecording writes the original trace only after full validation.
func (h *APIHandler) GetPublishedRecording(
	ctx context.Context,
	request serverapi.GetPublishedRecordingRequestObject,
) (serverapi.GetPublishedRecordingResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	data, err := h.profiling.PublishedRecording(ctx, principal, request.RequestID)
	if err != nil {
		return nil, serverAPIError(err)
	}
	return serverapi.GetPublishedRecording200ApplicationOctetStreamResponse{
		Body:          bytes.NewReader(data),
		ContentLength: int64(len(data)),
	}, nil
}

// GetRecordingFlameGraph serves a task-scoped Pyroscope response from recorded hits.
func (h *APIHandler) GetRecordingFlameGraph(
	ctx context.Context,
	request serverapi.GetRecordingFlameGraphRequestObject,
) (serverapi.GetRecordingFlameGraphResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	selection := profilequery.OnCPUSelection{
		TimeBasis: string(request.Params.TimeBasis),
		Start:     request.Params.Start,
		End:       request.Params.End,
	}
	if request.Params.MaxNodes != nil {
		selection.MaxNodes = *request.Params.MaxNodes
	}
	graph, err := h.profiling.RecordingFlameGraph(ctx, principal, request.RequestID, selection)
	if err != nil {
		return nil, serverAPIError(err)
	}
	data, err := proto.Marshal(graph)
	if err != nil {
		return nil, fmt.Errorf("encode recording flame graph: %w", err)
	}
	return serverapi.GetRecordingFlameGraph200ApplicationProtoResponse{
		ProtobufResponseApplicationProtoResponse: protobufResponse(data),
	}, nil
}

// CreateTracingJob creates one independent Tracing Job.
func (h *APIHandler) CreateTracingJob(
	ctx context.Context,
	request serverapi.CreateTracingJobRequestObject,
) (serverapi.CreateTracingJobResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	createdJob, err := h.tracing.Create(ctx, principal, tracehandler.CreateInput{
		Hostname:        request.Body.Hostname,
		DurationSeconds: request.Body.DurationSeconds,
		Scope:           observation.Scope(request.Body.Scope),
		ContainerID:     optionalValue(request.Body.ContainerID),
		Spec: tracingdomain.Spec{
			Type: tracingdomain.Type(request.Body.Type),
		},
	})
	if err != nil {
		return nil, serverAPIError(err)
	}
	payload := mapTracingJob(createdJob)
	return serverapi.CreateTracingJob201JSONResponse{
		Body: serverapi.TracingJobResponse{Data: payload},
		Headers: serverapi.CreateTracingJob201ResponseHeaders{
			Location: "/v1/tracing/" + createdJob.ID,
		},
	}, nil
}

// ListTracingJobs lists authorized Tracing Jobs.
func (h *APIHandler) ListTracingJobs(
	ctx context.Context,
	request serverapi.ListTracingJobsRequestObject,
) (serverapi.ListTracingJobsResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	limit, offset := tracehandler.NormalizePage(request.Params.Limit, request.Params.Offset)
	page, err := h.tracing.List(ctx, principal, limit, offset)
	if err != nil {
		return nil, serverAPIError(err)
	}
	result := serverapi.TracingJobListResponse{}
	result.Data.Items = make([]serverapi.TracingJob, len(page.Items))
	for i, item := range page.Items {
		result.Data.Items[i] = mapTracingJob(item)
	}
	result.Data.HasMore = page.HasMore
	result.Data.Limit = limit
	result.Data.Offset = offset
	return serverapi.ListTracingJobs200JSONResponse(result), nil
}

// GetTracingCapabilities returns static product capabilities.
func (h *APIHandler) GetTracingCapabilities(
	_ context.Context,
	_ serverapi.GetTracingCapabilitiesRequestObject,
) (serverapi.GetTracingCapabilitiesResponseObject, error) {
	capabilities := h.tracing.Capabilities()
	items := make([]serverapi.TracingCapability, len(capabilities))
	for i := range capabilities {
		items[i] = tracingCapability(&capabilities[i])
	}
	return serverapi.GetTracingCapabilities200JSONResponse(
		serverapi.TracingCapabilitiesResponse{
			Data: serverapi.TracingCapabilities{Items: items},
		},
	), nil
}

// GetTracingJob returns one authorized Tracing Job.
func (h *APIHandler) GetTracingJob(
	ctx context.Context,
	request serverapi.GetTracingJobRequestObject,
) (serverapi.GetTracingJobResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	currentJob, err := h.tracing.Get(ctx, principal, request.RequestID)
	if err != nil {
		return nil, serverAPIError(err)
	}
	payload := mapTracingJob(currentJob)
	return serverapi.GetTracingJob200JSONResponse(
		serverapi.TracingJobResponse{Data: payload},
	), nil
}

// StopTracingJob records one asynchronous user stop intent.
func (h *APIHandler) StopTracingJob(
	ctx context.Context,
	request serverapi.StopTracingJobRequestObject,
) (serverapi.StopTracingJobResponseObject, error) {
	ctx, principal := jobRequestContext(ctx)
	updatedJob, err := h.tracing.Stop(ctx, principal, request.RequestID)
	if err != nil {
		return nil, serverAPIError(err)
	}
	payload := mapTracingJob(updatedJob)
	return serverapi.StopTracingJob200JSONResponse(
		serverapi.TracingJobResponse{Data: payload},
	), nil
}

func mapProfilingJob(source *job.Job) serverapi.ProfilingJob {
	common := mapCommonJob(source)
	payload := serverapi.ProfilingJob{
		RequestID:       common.RequestID,
		Hostname:        common.Hostname,
		DurationSeconds: common.DurationSeconds,
		Scope:           common.Scope,
		ContainerID:     common.ContainerID,
		Status:          common.Status,
		Terminal:        common.Terminal,
		CreatedAt:       common.CreatedAt,
		UpdatedAt:       common.UpdatedAt,
		StartedAt:       common.StartedAt,
		EndedAt:         common.EndedAt,
		Type:            serverapi.ProfilingType(source.Spec.Profiling.Type),
		Language:        optionalString(serverapi.ProfilingLanguage(source.Spec.Profiling.Language)),
		Mode:            serverapi.ProfilingMode(source.Spec.Profiling.Mode),
		BinaryMatchPath: optionalString(source.Spec.Profiling.BinaryMatchPath),
		HostCPUList:     optionalString(source.Spec.Profiling.HostCPUList),
	}
	kind := serverapi.ProfilingResultKind(source.Spec.Profiling.ResultKind)
	if kind == "" {
		kind = serverapi.ProfilingResultKindSummary
	}
	payload.ResultKind = &kind
	return payload
}

func mapTracingJob(source *job.Job) serverapi.TracingJob {
	common := mapCommonJob(source)
	return serverapi.TracingJob{
		RequestID:       common.RequestID,
		Hostname:        common.Hostname,
		DurationSeconds: common.DurationSeconds,
		Scope:           common.Scope,
		ContainerID:     common.ContainerID,
		Status:          common.Status,
		Terminal:        common.Terminal,
		CreatedAt:       common.CreatedAt,
		UpdatedAt:       common.UpdatedAt,
		StartedAt:       common.StartedAt,
		EndedAt:         common.EndedAt,
		Type:            serverapi.TracingType(source.Spec.Tracing.Type),
	}
}

func mapCommonJob(source *job.Job) serverapi.Job {
	result := serverapi.Job{
		RequestID:       source.ID,
		Hostname:        source.Hostname,
		DurationSeconds: int64(source.Duration.Seconds()),
		Scope:           apiv1.ObservationScope(source.Scope),
		ContainerID:     optionalString(source.ContainerID),
		Status:          serverapi.JobStatus(source.Status),
		CreatedAt:       source.CreatedAt,
		UpdatedAt:       source.UpdatedAt,
		StartedAt:       optionalTime(source.StartedAt),
		EndedAt:         optionalTime(source.EndedAt),
	}
	if source.Status == job.StatusTerminal {
		result.Status = serverapi.JobStatusTerminal
		result.Terminal = mapJobTerminal(source)
	}
	return result
}

func mapJobTerminal(source *job.Job) *serverapi.JobTerminal {
	terminal := &serverapi.JobTerminal{}
	terminalResult := source.Terminal
	switch terminalResult.Outcome {
	case job.OutcomeCompleted:
		terminal.Outcome = serverapi.JobOutcomeCompleted
	case job.OutcomeFailed:
		terminal.Outcome = serverapi.JobOutcomeFailed
	case job.OutcomeStopped:
		terminal.Outcome = serverapi.JobOutcomeStopped
	case job.OutcomeUnknown:
		terminal.Outcome = serverapi.JobOutcomeUnknown
	}
	if terminalResult.Reason != "" {
		reason := string(terminalResult.Reason)
		message := terminalResult.Message
		terminal.Reason = &reason
		terminal.Message = &message
	}
	return terminal
}

func profilingCapability(capability *profilingdomain.Capability) serverapi.ProfilingCapability {
	modes := make([]serverapi.ProfilingMode, len(capability.Modes))
	for i, mode := range capability.Modes {
		modes[i] = serverapi.ProfilingMode(mode)
	}
	scopes := make([]apiv1.ObservationScope, len(capability.SupportedScopes))
	for i, scope := range capability.SupportedScopes {
		scopes[i] = apiv1.ObservationScope(scope)
	}
	return serverapi.ProfilingCapability{
		Type:                serverapi.ProfilingType(capability.Type),
		Language:            optionalString(serverapi.ProfilingLanguage(capability.Language)),
		Modes:               modes,
		SupportsBinaryMatch: capability.SupportsBinaryMatch,
		SupportedScopes:     scopes,
	}
}

func tracingCapability(capability *tracingdomain.Capability) serverapi.TracingCapability {
	scopes := make([]apiv1.ObservationScope, len(capability.SupportedScopes))
	for i, scope := range capability.SupportedScopes {
		scopes[i] = apiv1.ObservationScope(scope)
	}
	return serverapi.TracingCapability{
		Type:            serverapi.TracingType(capability.Type),
		SupportedScopes: scopes,
	}
}

func rawProfile(profile *profilinghandler.RawProfile) (serverapi.RawProfile, int, error) {
	data, err := json.Marshal(profile.Profile)
	if err != nil {
		return serverapi.RawProfile{}, 0, fmt.Errorf("map raw Profile: encode payload: %w", err)
	}
	var droppedSamples *map[string]uint64
	if len(profile.DroppedSamples) > 0 {
		droppedSamples = &profile.DroppedSamples
	}
	return serverapi.RawProfile{
		Hostname:          profile.Hostname,
		Region:            profile.Region,
		UploadedTimestamp: timeutil.Timestamp{Time: profile.UploadedTimestamp},
		StartedTimestamp:  timeutil.Timestamp{Time: profile.StartedTimestamp},
		ContainerID:       optionalString(profile.ContainerID),
		ContainerHostname: optionalString(profile.ContainerHostname),
		ContainerType:     optionalString(profile.ContainerType),
		ContainerQos:      optionalString(profile.ContainerQoS),
		ProfileType:       profile.ProfileType,
		DroppedSamples:    droppedSamples,
		Profile:           json.RawMessage(data),
	}, len(data), nil
}

func rawProfiles(
	profiles []*profilinghandler.RawProfile,
	maxResponseBytes int,
) ([]serverapi.RawProfile, error) {
	items := make([]serverapi.RawProfile, len(profiles))
	responseBytes := 0
	for i := range profiles {
		var profileBytes int
		var err error
		items[i], profileBytes, err = rawProfile(profiles[i])
		if err != nil {
			return nil, err
		}
		responseBytes += profileBytes
		if responseBytes > maxResponseBytes {
			return nil, fmt.Errorf(
				"%w: encoded payload exceeds %d bytes; reduce limit",
				errRawProfileResponseTooLarge,
				maxResponseBytes,
			)
		}
	}
	return items, nil
}

func (h *APIHandler) authorizeProfileQuery(ctx context.Context) error {
	principal, _ := auth.PrincipalFromContext(ctx)
	if !principal.IsAdmin {
		return response.NewAPIError(
			apiv1.ErrorCodePermissionDenied,
			"Profiling query access requires administrator permission",
		)
	}
	if h.profileQuery == nil {
		return response.NewAPIError(
			apiv1.ErrorCodeServiceUnavailable,
			"Profiling query service is unavailable",
		)
	}
	return nil
}

func readProtobufRequest(body io.Reader, request proto.Message) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return response.ErrInvalidRequest.WithMessage("read protobuf request: " + err.Error())
	}
	if err := proto.Unmarshal(data, request); err != nil {
		return response.ErrInvalidRequest.WithMessage("invalid protobuf request")
	}
	return nil
}

func invokeProfileQuery[Request, Result proto.Message](
	ctx context.Context,
	body io.Reader,
	request Request,
	invoke func(context.Context, Request) (Result, error),
) ([]byte, error) {
	if err := readProtobufRequest(body, request); err != nil {
		return nil, err
	}
	result, err := invoke(ctx, request)
	if err != nil {
		return nil, profileQueryError(err)
	}
	data, err := proto.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("encode protobuf response: %w", err)
	}
	return data, nil
}

func profileQueryError(err error) error {
	switch {
	case errors.Is(err, profilequery.ErrResultWindowExceeded):
		return response.ErrInvalidRequest.WithMessage("result_window_exceeded: narrow the time window or filters")
	case errors.Is(err, profilequery.ErrInvalidQuery):
		return response.ErrInvalidRequest.WithMessage(err.Error())
	case errors.Is(err, profilequery.ErrProfilesAbsent):
		return response.NewAPIError(serverapi.ErrorCodeResultNotFound, "profiles not found")
	case errors.Is(err, profilequery.ErrQueryTimeout), errors.Is(err, profilequery.ErrShardFailure),
		errors.Is(err, profilequery.ErrBackendAccessDenied), errors.Is(err, profilequery.ErrUnsupported),
		errors.Is(err, profilequery.ErrBackendUnavailable):
		return response.NewAPIError(apiv1.ErrorCodeServiceUnavailable, "Profile query is unavailable; retry or check server diagnostics")
	default:
		return err
	}
}

func protobufResponse(data []byte) serverapi.ProtobufResponseApplicationProtoResponse {
	return serverapi.ProtobufResponseApplicationProtoResponse{
		Body:          bytes.NewReader(data),
		ContentLength: int64(len(data)),
	}
}

// Strict Gin handlers receive a pooled *gin.Context. Database workers may
// still check cancellation after the handler returns and Gin reuses it.
// Authentication and cancellation both live on the underlying HTTP request.
func jobRequestContext(ctx context.Context) (context.Context, auth.Principal) {
	if c, ok := ctx.(*gin.Context); ok {
		ctx = c.Request.Context()
	}
	principal, _ := auth.PrincipalFromContext(ctx)
	return ctx, principal
}

func serverAPIError(err error) error {
	switch {
	case errors.Is(err, profilequery.ErrOutsideRecording):
		return response.NewAPIError(serverapi.ErrorCodeSelectionOutsideRecording, "Time range is outside the recording")
	case errors.Is(err, profilequery.ErrClockUncertain):
		return response.NewAPIError(serverapi.ErrorCodeRecordingClockUncertain, "Wall clock alignment is uncertain. Use elapsed_ns")
	case errors.Is(err, profilequery.ErrInvalidQuery):
		return response.ErrInvalidRequest.WithMessage(err.Error())
	case errors.Is(err, profilinghandler.ErrResultWindowExceeded):
		return response.ErrInvalidRequest.WithMessage("result_window_exceeded: narrow the time window or filters")
	case errors.Is(err, job.ErrNotFound):
		return response.NewAPIError(serverapi.ErrorCodeJobNotFound, "Job not found")
	case errors.Is(err, auth.ErrPermissionDenied):
		return response.NewAPIError(apiv1.ErrorCodePermissionDenied, "Job access is forbidden")
	case errors.Is(err, job.ErrQuotaExceeded):
		return response.NewAPIError(serverapi.ErrorCodeQuotaExceeded, "Job quota exceeded")
	case errors.Is(err, job.ErrJobTerminal), errors.Is(err, job.ErrConflict):
		return response.NewAPIError(serverapi.ErrorCodeJobConflict, "Job is already terminal")
	case errors.Is(err, job.ErrInvalidQuery):
		return response.ErrInvalidRequest.WithMessage(err.Error())
	case errors.Is(err, job.ErrShuttingDown):
		return response.NewAPIError(apiv1.ErrorCodeServiceUnavailable, "Job service is shutting down")
	case errors.Is(err, job.ErrJobNotSupervised):
		return response.NewAPIError(apiv1.ErrorCodeServiceUnavailable, "Job is temporarily unavailable")
	case errors.Is(err, profilinghandler.ErrResultNotReady):
		return response.NewAPIError(serverapi.ErrorCodeResultNotReady, "Profiling result is not ready")
	case errors.Is(err, profilinghandler.ErrResultNotFound):
		return response.NewAPIError(serverapi.ErrorCodeResultNotFound, "Profiling result not found")
	case errors.Is(err, profilinghandler.ErrResultUnavailable):
		return response.NewAPIError(
			serverapi.ErrorCodeResultUnavailable,
			"Job state does not provide a complete Profiling result",
		)
	case errors.Is(err, profilinghandler.ErrRecordingTooLarge):
		return response.NewAPIError(serverapi.ErrorCodeResultTooLarge, "Profiling recording exceeds the read limit")
	case errors.Is(err, errRawProfileResponseTooLarge):
		return response.NewAPIError(
			serverapi.ErrorCodeResultTooLarge,
			"Profiling result response is too large; reduce limit",
		)
	case errors.Is(err, profilinghandler.ErrResultStoreUnavailable):
		return response.NewAPIError(
			apiv1.ErrorCodeServiceUnavailable,
			"Profiling result Store is unavailable",
		)
	default:
		return err
	}
}

func optionalValue[T ~string](value *T) T {
	if value == nil {
		return ""
	}
	return *value
}

func optionalString[T ~string](value T) *T {
	if value == "" {
		return nil
	}
	result := value
	return &result
}

func optionalTime(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	result := value
	return &result
}

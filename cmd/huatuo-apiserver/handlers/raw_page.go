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
	"encoding/json"
	"errors"
	"fmt"

	serverapi "github.com/ccfos/huatuo/apis/v1/server"
	profilinghandler "github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/profiling"
	"github.com/ccfos/huatuo/internal/timeutil"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	maxRawResponseBytes = types.MaxPageBytes
	// Limit the number of large documents decoded before the consumer can stop the query.
	rawResultBatchSize = 2
)

var errRawResponseTooLarge = errors.New("raw result response is too large")

type rawPageSize struct {
	maxBytes   int
	itemsBytes int
	itemCount  int
}

func (s *rawPageSize) addItem(item any) error {
	encoded, err := json.Marshal(item)
	if err != nil {
		return err
	}
	if s.itemCount > 0 {
		s.itemsBytes++
	}
	s.itemsBytes += len(encoded)
	if s.itemsBytes > s.maxBytes {
		return errRawResponseTooLarge
	}
	s.itemCount++
	return nil
}

func (s *rawPageSize) checkEnvelope(emptyPage any) error {
	encoded, err := json.Marshal(emptyPage)
	if err != nil {
		return err
	}
	// The generated HTTP response uses json.Encoder, which appends a newline.
	if len(encoded)+1+s.itemsBytes > s.maxBytes {
		return errRawResponseTooLarge
	}
	return nil
}

func rawProfile(profile *profilinghandler.RawProfile) (serverapi.RawProfile, error) {
	data, err := json.Marshal(profile.Profile)
	if err != nil {
		return serverapi.RawProfile{}, fmt.Errorf("map raw Profile: encode payload: %w", err)
	}
	var droppedSamples *map[string]uint64
	if len(profile.DroppedSamples) > 0 {
		droppedSamples = &profile.DroppedSamples
	}
	result := serverapi.RawProfile{
		FlamegraphViewURL: profile.FlamegraphViewURL,
		Hostname:          profile.Hostname,
		TaskID:            optionalString(profile.TaskID),
		TracerID:          optionalString(profile.TracerID),
		TracerName:        optionalString(profile.TracerName),
		Region:            profile.Region,
		UploadedTimestamp: timeutil.Timestamp{Time: profile.UploadedTimestamp},
		StartedTimestamp:  timeutil.Timestamp{Time: profile.StartedTimestamp},
		ObservedTimestamp: timeutil.Timestamp{Time: profile.ObservedTimestamp},
		ContainerID:       optionalString(profile.ContainerID),
		ContainerHostname: optionalString(profile.ContainerHostname),
		ContainerType:     optionalString(profile.ContainerType),
		ContainerQos:      optionalString(profile.ContainerQoS),
		ProfileType:       profile.ProfileType,
		DroppedSamples:    droppedSamples,
		Profile:           json.RawMessage(data),
	}
	return result, nil
}

func rawTracingEvent(event *tracingstore.Document) (serverapi.RawTracingEvent, error) {
	data, err := json.Marshal(event.TracerData)
	if err != nil {
		return serverapi.RawTracingEvent{}, err
	}
	return serverapi.RawTracingEvent{
		TaskID:                  event.TaskID,
		TracerID:                event.TracerID,
		TracerName:              event.TracerName,
		Hostname:                event.Hostname,
		Region:                  event.Region,
		UploadedTimestamp:       event.UploadedTimestamp,
		StartedTimestamp:        *event.StartedTimestamp,
		ObservedTimestamp:       *event.ObservedTimestamp,
		KernelObservedTimestamp: event.KernelObservedTimestamp,
		ContainerID:             optionalString(event.ContainerID),
		ContainerHostname:       optionalString(event.ContainerHostname),
		ContainerType:           optionalString(event.ContainerType),
		ContainerQoS:            optionalString(event.ContainerQoS),
		TracerData:              data,
	}, nil
}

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

package cloudevents

import (
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestDocumentToWatchEvent(t *testing.T) {
	document := newTestDocument("cpu", types.TracerRunTypeEvent)
	document.TracerTaskID, document.TracerID = "d0000000000000000020", "d0000000000000000020"
	document.ContainerID = "container-a"
	document.ContainerName = "worker"
	document.ContainerHostname = "pod-a"
	document.ContainerNamespace = "production"
	document.ContainerType = "normal"
	document.ContainerQoS = "guaranteed"
	event := documentToWatchEvent(document)

	if event.SpecVersion != "1.0" || event.Type != "tech.huatuo.kernel.event" ||
		event.DataContentType != "application/json" {
		t.Errorf("documentToWatchEvent() envelope = %+v", event)
	}
	if event.ID == "" {
		t.Error("documentToWatchEvent() ID is empty")
	}
	if !strings.HasPrefix(event.Source, "/huatuo/node-1/cpu") {
		t.Errorf("documentToWatchEvent() source = %q", event.Source)
	}
	if event.Time != document.ObservedTimestamp.FormatUTC() {
		t.Errorf("documentToWatchEvent() time = %q", event.Time)
	}

	want := types.WatchEventData{
		ContainerID:        document.ContainerID,
		ContainerName:      document.ContainerName,
		ContainerHostname:  document.ContainerHostname,
		ContainerNamespace: document.ContainerNamespace,
		ContainerType:      document.ContainerType,
		ContainerQoS:       document.ContainerQoS,
		Hostname:           document.Hostname,
		Region:             document.Region,
		ObservedTimestamp:  document.ObservedTimestamp.FormatUTC(),
		TracerName:         document.TracerName,
		TracerTaskID:       document.TracerTaskID,
		TracerID:           document.TracerID,
		TracerRunType:      document.TracerRunType,
	}
	if diff := cmp.Diff(want, event.Data); diff != "" {
		t.Errorf("documentToWatchEvent() data mismatch (-want +got):\n%s", diff)
	}
	if event.ID == documentToWatchEvent(document).ID {
		t.Error("documentToWatchEvent() reused an event ID")
	}
}

func newTestDocument(tracerName, runType string) *tracingstore.Document {
	observedTimestamp := time.Unix(1_700_000_000, 0).UTC()
	var started *timeutil.Timestamp
	if runType != types.TracerRunTypeEvent {
		started = &timeutil.Timestamp{Time: observedTimestamp}
	}
	return &tracingstore.Document{TracerData: map[string]int{"count": 1}, Document: types.Document{
		Metadata: observation.Metadata{
			Hostname: "node-1",
			Region:   "cn",
		},
		StartedTimestamp:  started,
		ObservedTimestamp: &timeutil.Timestamp{Time: observedTimestamp},
		TracerName:        tracerName,
		TracerID:          "d0000000000000000010",
		TracerTaskID:      "d0000000000000000010",
		TracerRunType:     runType,
	}}
}

func TestWatchEventSeparatesKernelObservation(t *testing.T) {
	doc := newTestDocument("tcp_retransmit", types.TracerRunTypeEvent)
	kernel := doc.ObservedTimestamp.Add(-time.Second)
	doc.KernelObservedTimestamp = &timeutil.Timestamp{Time: kernel}
	event := documentToWatchEvent(doc)
	data, ok := event.Data.(types.WatchEventData)
	if !ok {
		t.Fatalf("unexpected payload %T", event.Data)
	}
	if data.KernelObservedTimestamp != timeutil.FormatUTC(kernel) {
		t.Fatalf("kernel timestamp = %q", data.KernelObservedTimestamp)
	}
	if data.ObservedTimestamp != doc.ObservedTimestamp.FormatUTC() || event.Time != data.ObservedTimestamp {
		t.Fatal("userspace observation time changed")
	}
}

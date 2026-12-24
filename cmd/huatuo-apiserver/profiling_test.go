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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/config"
)

func TestSetupProfileQueryServiceSkipsDisabledStorage(t *testing.T) {
	daemon := &Daemon{
		opts: &Options{Config: &config.Config{}},
	}

	cleanup, err := setupProfileQueryService(t.Context(), daemon)
	if err != nil {
		t.Fatalf("setupProfileQueryService() error = %v", err)
	}
	if cleanup != nil {
		t.Error("setupProfileQueryService() cleanup is not nil")
	}
	if daemon.profileQueryService != nil {
		t.Error("profileQueryService is initialized when storage is disabled")
	}
	if daemon.profileStorage != nil {
		t.Error("profileStorage is initialized when storage is disabled")
	}
}

func TestSetupProfileQueryServiceRecordingIndex(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Errorf("unexpected index request during startup: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"version":{"number":"8.15.5"}}`)); err != nil {
			t.Error(err)
		}
	}))
	defer backend.Close()

	for _, tc := range []struct {
		name, index string
		enabled     bool
	}{
		{"omitted", "", false},
		{"same as summary", " events ", false},
		{"separate", "recordings", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Elasticsearch.Address = backend.URL
			cfg.Elasticsearch.Username = "user"
			cfg.Elasticsearch.Password = "test"
			cfg.Elasticsearch.Index = "events"
			cfg.Elasticsearch.FineGrainedRecordingIndex = tc.index
			daemon := &Daemon{opts: &Options{Config: cfg}}
			cleanup, err := setupProfileQueryService(t.Context(), daemon)
			if err != nil {
				t.Fatal(err)
			}
			if daemon.profileStorage == nil || daemon.profileQueryService == nil || daemon.tracingStorage == nil {
				t.Error("missing primary storage services")
			}
			if (daemon.recordingStorage != nil) != tc.enabled {
				t.Errorf("recording storage enabled = %t, want %t", daemon.recordingStorage != nil, tc.enabled)
			}
			if err := cleanup(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

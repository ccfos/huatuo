// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mcp

import (
	"encoding/json"
	"fmt"

	"github.com/ccfos/huatuo/internal/grafana"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/pkg/types"
)

func addAutotracingView(baseURL string, document *TracingDocument) error {
	cpuTrace := false
	switch document.TracerName {
	case types.TracerNameCPUIdle, types.TracerNameCPUSys:
		cpuTrace = true
	case types.TracerNameDLoad, types.TracerNameIRQTracing, types.TracerNameIOTracing:
	default:
		return nil
	}

	var fields map[string]json.RawMessage
	if cpuTrace {
		raw, ok := document.TracerData.(json.RawMessage)
		if !ok || json.Unmarshal(raw, &fields) != nil {
			return nil
		}
		var tool string
		if err := json.Unmarshal(fields["profile_tool"], &tool); err != nil || (tool != types.ProfileToolPerf && tool != types.ProfileToolProfiler) {
			return nil
		}
	}

	base, err := grafana.ParseDashboardBaseURL(baseURL)
	if err != nil {
		return err
	}
	viewURL, viewErr := profilequery.BuildTraceViewURL(base, document.Document)

	if _, ok := fields["flamedata"]; ok {
		delete(fields, "flamedata")
		data, err := json.Marshal(fields)
		if err != nil {
			return fmt.Errorf("encode CPU trace data: %w", err)
		}

		responseDocument := *document.Document
		responseDocument.TracerData = json.RawMessage(data)
		document.Document = &responseDocument
	}

	document.FlamegraphViewURL = viewURL
	return viewErr
}

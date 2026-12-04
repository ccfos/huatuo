#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Verify profile queries, comparisons, sample filters, and data quality.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_mcp_fixtures.sh"

require_commands curl jq ss

require_mcp_docker
mcp_prepare
storage_start
mcp_seed_documents "${ROOT_DIR}/integration/testdata/test_mcp_events.ndjson"
integration_huatuo_apiserver_start write_config_apiserver_mcp
mcp_object="$(mcp_discover_node)" \
	|| fatal "MCP did not discover node-a. Inspect ${MCP_RESPONSE}"

mcp_selector="$(mcp_profile_selector "${mcp_object}" "${MCP_WINDOW}")" \
	|| fatal "Cannot construct the MCP profile selector"
mcp_profile_request="$(jq -nc --argjson selector "${mcp_selector}" '{selector: $selector}')" \
	|| fatal "Cannot construct the MCP profile request"

# The event-only index has no Profile fields.
assert_mcp_tool query_profiles "${mcp_profile_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP Profile query rejected an event-only index"
jq -e '
  .result.structuredContent
  | .meta.status == "ok"
    and (.profile | .summary.sample_count == 0 and .hotspots == [])
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP fabricated Profile data before collection"

mcp_seed_documents "${ROOT_DIR}/integration/testdata/test_mcp_profiles.ndjson"
mcp_seed_documents \
	"${ROOT_DIR}/integration/testdata/test_mcp_profile_quality.ndjson"

assert_mcp_tool query_profiles "${mcp_profile_request}" "${MCP_RESPONSE}" \
	|| fatal "query_profiles returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '
  .result.structuredContent.profile
  | .summary.sample_count == 2
    and .summary.total_weight == 300
    and .summary.unit == "nanoseconds"
    and .summary.kind == "cpu"
    and .summary.mode == "oncpu"
    and (.hotspots | length) == 1
    and .hotspots[0].total_ratio == 1
    and .view_url == null
    and (has("format") | not)
    and (has("flamegraph") | not)
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP Profile summary or hotspot contract is incorrect"
mcp_request="$(jq -nc --argjson selector "${mcp_selector}" '
  {
    selector: ($selector | .filters = [{name: "comm", operator: "eq", values: [{kind: "string", string: "worker"}]}]),
    sort_by: "self",
    top_n: 1
  }
')" \
	|| fatal "Cannot construct query_profiles request"
assert_mcp_tool query_profiles "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_profiles returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '
  .result.structuredContent.profile
  | .summary.sample_count == 1
    and .summary.total_weight == 100
    and .hotspots[0].self_weight == 100
    and (.summary.filters | length) == 1
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP sample labels were not applied before aggregation"
jq -e '.result.structuredContent.profile.view_url == null' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP linked observation time to an upload-time page"
mcp_request="$(jq -nc --argjson selector "${mcp_selector}" '{ selector: ($selector | .filters = [{name: "comm", operator: "eq", values: [{kind: "string", string: "absent"}]}]) }')" \
	|| fatal "Cannot construct query_profiles request"
assert_mcp_tool query_profiles "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_profiles returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '
  .result.structuredContent
  | .meta.status == "ok"
    and (.profile | .summary.sample_count == 0 and .hotspots == [] and .view_url == null)
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP fabricated hotspots or a view link for an empty selection"
mcp_request="$(jq -nc --argjson selector "${mcp_selector}" '{ selector: ($selector | .filters = [{name: "hostname", operator: "eq", values: [{kind: "string", string: "node-b"}]}]) }')" \
	|| fatal "Cannot construct query_profiles request"
assert_mcp_tool_error query_profiles "${mcp_request}" invalid_argument "${MCP_RESPONSE}" \
	|| fatal "Unexpected query_profiles error. Inspect ${MCP_RESPONSE}"
mcp_request="$(jq -nc --argjson selector "${mcp_selector}" '{ selector: ($selector | .filters = [{name: "undeclared", operator: "eq", values: [{kind: "string", string: "value"}]}]) }')" \
	|| fatal "Cannot construct query_profiles request"
assert_mcp_tool_error query_profiles "${mcp_request}" unsupported "${MCP_RESPONSE}" \
	|| fatal "Unexpected query_profiles error. Inspect ${MCP_RESPONSE}"
mcp_request="$(jq -nc --argjson selector "${mcp_selector}" '
  {
    selector: (
      $selector
      | .profile_type_id = "process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds"
      | .filters = [{name: "offcpu_reason", operator: "eq", values: [{kind: "string", string: "blocked"}]}]
    )
  }
')" \
	|| fatal "Cannot construct query_profiles request"
assert_mcp_tool query_profiles "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_profiles returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.profile | .summary.sample_count == 1 and .summary.total_weight == 100 and .summary.mode == "offcpu"' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP off-CPU sample query used document-level matching"

mcp_request="$(jq -nc --argjson selector "${mcp_selector}" '
  {
    baseline: ($selector | .window.end = "2025-01-01T00:04:00Z"),
    target: ($selector | .window.start = "2025-01-01T00:04:00Z"),
    method: "both",
    normalization: "none",
    match_by: "stack",
    top_n: 1
  }
')" \
	|| fatal "Cannot construct compare_profiles request"
assert_mcp_tool compare_profiles "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "Invalid compare_profiles response. Inspect ${MCP_RESPONSE}"
jq -e '
  .result.structuredContent
  | .comparable == true
    and .differences[0].delta == 100 and .differences[0].change_ratio == 1
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP Profile comparison is incorrect"

for mcp_quality in top unresolved loss; do
	mcp_request="$(jq -nc --argjson selector "${mcp_selector}" \
		--arg quality "${mcp_quality}" '
  {selector: (
    $selector
    | .window = (
      if $quality == "top" then {start: "2025-01-01T00:08:00Z", end: "2025-01-01T00:10:00Z"}
      elif $quality == "unresolved" then {start: "2025-01-01T00:10:00Z", end: "2025-01-01T00:11:00Z"}
      else {start: "2025-01-01T00:11:00Z", end: "2025-01-01T00:12:00Z"}
      end
    )
    | .filters = [{name: "comm", operator: "eq", values: [{kind: "string", string: $quality}]}]
  ), top_n: 1}
')" \
		|| fatal "Cannot construct query_profiles request"
	assert_mcp_tool query_profiles "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP quality Profile query failed"
	case ${mcp_quality} in
	top)
		jq -e '
  .result.structuredContent
  | .profile.summary.sample_count == 2
    and (.profile.hotspots | length) == 1
    and .profile.hotspots[0].total_ratio < 1
    and .meta.status == "ok"
    and (.meta | has("issues") | not)
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP requested Top N became incomplete"
		;;
	unresolved)
		jq -e '
  .result.structuredContent.meta
  | .status == "ok"
    and (.issues | length) == 1
    and .issues[0] == {
      path: "/profile", reason: "stack_frame_unresolved", impact: "limitation"
    }
' "${MCP_RESPONSE}" > /dev/null \
			|| fatal "MCP unresolved frames did not remain a limitation"
		;;
	loss)
		jq -e '
  .result.structuredContent
  | .profile.summary.sample_count == 1
    and .meta.status == "partial"
    and (.meta.issues | length) == 1
    and .meta.issues[0] == {
      path: "/profile", reason: "sample_loss_detected", impact: "incomplete"
    }
' "${MCP_RESPONSE}" > /dev/null \
			|| fatal "MCP reported sample loss was not incomplete"
		;;
	esac
done

for mcp_literal in 'worker|other' ' worker ' WORKER; do
	mcp_request="$(jq -nc --argjson selector "${mcp_selector}" \
		--arg value "${mcp_literal}" '{ selector: ($selector | .filters = [{name: "comm", operator: "eq", values: [{kind: "string", string: $value}]}]) }')" \
		|| fatal "Cannot construct query_profiles request"
	assert_mcp_tool query_profiles "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP rejected a literal Profile sample filter"
	jq -e '.result.structuredContent | .meta.status == "ok" and .profile.summary.sample_count == 0' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP changed Profile label whitespace, case, or regex meaning"
done
mcp_request="$(jq -nc --argjson selector "${mcp_selector}" '
  {
    baseline: ($selector | .filters = [{name: "comm", operator: "eq", values: [{kind: "string", string: "worker"}]}]),
    target: ($selector | .filters = [{name: "comm", operator: "eq", values: [{kind: "string", string: "other"}]}]),
    method: "both",
    normalization: "none",
    match_by: "stack"
  }
')" \
	|| fatal "Cannot construct compare_profiles request"
assert_mcp_tool compare_profiles "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP rejected equality filters on Profile comparison sides"
jq -e '
  .result.structuredContent
  | .comparable == true
    and .baseline.total_weight == 100
    and .target.total_weight == 200
    and .differences[0].delta == 100
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP did not apply both Profile comparison filters"

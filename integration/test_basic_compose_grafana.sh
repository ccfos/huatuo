#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
# SPDX-License-Identifier: Apache-2.0

# Check dashboard filters, event layout and Compose defaults without starting Grafana or its data sources.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"

readonly GRAFANA_DOCKER_DIR="$(realpath "${ROOT_DIR}/build/docker")"
readonly GRAFANA_SOURCE="$GRAFANA_DOCKER_DIR/grafana/dashboards"

require_commands jq

for grafana_name in autotracing-event continuous-profiling metrics-host metrics-container; do
	jq -e --arg dashboard "$grafana_name" '
		INDEX(.templating.list[]; .name) as $vars
		| def query($name): $vars[$name].query | .query? // .;
		def first_option($name; $multi):
			($vars[$name] | .type == "query" and .multi == $multi and .includeAll == false
				and .sort == 1 and .current == {} and .skipUrlSync != true and (.refresh == 1 or .refresh == 2))
			or error("\($name) must select the first option in ascending order with multi=\($multi)");
		def metric($expected):
			($vars.metric | .multi == false and .includeAll == false and .current.value == $expected)
			or error("expected single metric \($expected)");
		def metric_region($source):
			(query("region") | gsub("\\s+"; "") == "label_values(\($source),region)")
			or error("expected regions from \($source)");
		# A filter on one operand cannot constrain a different selector in the same expression.
		def matches_labels($multi; $io_labels):
			. as $expr
			| (($multi | map("\(.)=~\"$\(.)\"")) + ($io_labels | map("\(.)=\"$blk_iotrace_\(.)\""))) as $expected
			| [scan("\\{([^{}]*=[^{}]*)\\}") | .[0] | gsub("\\s+"; "") | split(",")] as $selectors
			| ($selectors != [] or error("missing label selector in \($expr)"))
			and all($selectors[]; ($expected - .) as $missing
				| $missing == [] or error("missing \($missing) in \($expr)"));
		def label_values($name; $multi; $io_labels):
			($name | ltrimstr("blk_iotrace_")) as $key
			| query($name)
			| (test("^label_values\\(.*,\\s*\($key)\\s*\\)$") or error("expected label \($key) in \(.)"))
			and matches_labels($multi; $io_labels);
		def es_hostname($region):
			((query("region") | fromjson | .field) == "region.keyword" or error("expected region.keyword"))
			and (query("hostname") | fromjson
				| (.field == "hostname.keyword" and (.query | split(" AND ") | index("region.keyword:" + $region) != null))
				or error("hostname must filter on region.keyword:\($region)"));
		def below($upper): .gridPos.y == $upper.gridPos.y + $upper.gridPos.h;
		def event_group($section):
			. as [$heading, $count, $trend, $events]
			| (map(.type) == ["text", "stat", "timeseries", "table"] and ($heading.title | length > 0)
				and [$count.title, $trend.title, $events.title] == ["count", "trend", "events"]
				or error("expected a heading, count, trend and events in \($section), got \(map([.type, .title]))"))
			and ($heading.gridPos.h == 1 and ($count | below($heading)) and ($trend | below($heading))
				and map([.gridPos.x, .gridPos.w]) == [[0, 24], [0, 3], [3, 21], [0, 24]]
				and ($events | below($count)) and ($events | below($trend))
				or error("expected a one-row heading, 3/21-column charts and a full-width table for \($section) / \($heading.title)"))
			and (($heading.description | length > 0) and all(.[]; (.description // "" | test("\\p{Han}") | not))
				or error("use English descriptions for \($section) / \($heading.title)"))
			and ($heading.title != "blk_device_health" or
				([$trend.targets[].alias] == ["Block", "NVMe", "SCSI", "MD"]
				and [$events.targets[].query] == [$trend.targets[].query]
				and any($events.transformations[]; .id == "merge"))
				or error("expected one events table covering all four device health series"));
		def event_layout:
			[.panels[] | select(.type == "row" and (.panels | length > 0))
				| .panels |= sort_by(.gridPos.y, .gridPos.x)] as $rows
			| (any($rows[].panels[]; .type == "text" and .title == "tcp_retransmit")
				or error("missing tcp_retransmit heading"))
			and (all(.panels[]; .title != "blk_device_health")
				and [$rows[] | .title as $section | .panels[] | select(.title == "blk_device_health") | $section] == ["🐳 IO"]
				or error("expected blk_device_health only in the IO row"))
			and all($rows[];
				.title as $section | .panels as $panels
				| all(range(0; $panels | length; 4); $panels[.:. + 4] | event_group($section)));
		def expressions:
			[.panels | .. | objects | .expr? // empty]
			| if length == 0 then error("missing PromQL queries") else . end;
		def container_io: contains("huatuo_bamai_blk_iotrace_container_");

		($dashboard == "continuous-profiling") as $profiling
		| all("host", "ns", "blk_iotrace_namespace", "blk_iotrace_container_host", "blk_iotrace_node";
			. as $old | ($vars | has($old) | not) or error("obsolete variable \($old)"))
		# IO type and QoS are derived from the selected container.
		and all($vars[] | select(.type == "query" or .type == "custom" or .type == "adhoc");
			.hide != 2 or .name == "blk_iotrace_container_type" or .name == "blk_iotrace_container_qos"
			or error("\(.name) must be visible"))
		and first_option("region"; $profiling | not)
		and if $dashboard == "metrics-container" then
			["region", "container_namespace", "container_hostname"] as $top
			| ($top + ["container_name", "container_type", "container_qos", "hostname", "disk"]) as $io
			| expressions as $queries
			| metric_region("huatuo_bamai_cpu_util_container_usr")
			and first_option("container_namespace"; true) and label_values("container_namespace"; ["region"]; [])
			and first_option("container_hostname"; true) and label_values("container_hostname"; $top[:2]; [])
			and metric("huatuo_bamai_sockstat_container_TCP_tw")
			# IO narrows the top-level selection one label at a time.
			and all(range($io | length); . as $i
				| ("blk_iotrace_" + $io[$i]) as $name
				| first_option($name; false)
				and label_values($name; $top[$i:]; $io[:$i]))
			# A bookmarked IO target can fall outside the current top-level selection.
			and (any($queries[]; container_io | not) or error("missing general container metrics"))
			and ([$queries[] | select(container_io)] | length >= 3 or error("expected all three container IO queries"))
			and all($queries[]; matches_labels($top; if container_io then $io + ["operation"] else [] end))
		else
			first_option("hostname"; $profiling | not)
			and if $profiling then
				es_hostname("${region:lucene}")
				and all("container_id", "tracer_task_id", "tracer_id"; . as $id
						| ($vars[$id] | .type == "query" and .multi == false and .includeAll == true
						and .allValue == "*" and .current.value == "$__all")
					or error("\($id) must default to All and allow one ID"))
			elif $dashboard == "metrics-host" then
				metric_region("huatuo_bamai_cpu_util_usr")
				and label_values("hostname"; ["region"]; [])
				and metric("huatuo_bamai_sockstat_TCP_tw")
				and all(expressions[]; matches_labels(["region", "hostname"]; []))
			else es_hostname("$region") and event_layout end
		end
	' "$GRAFANA_SOURCE/$grafana_name.json" > /dev/null || fatal "unexpected dashboard filters or layout in $grafana_name.json"
done

if ! docker compose version > /dev/null 2>&1; then
	skip "Dashboard checks passed, but Docker Compose is required to verify mounts and the home URL"
fi

require_commands make
grafana_down=$(make -n --no-print-directory -C "$ROOT_DIR" compose-dev-down) || fatal "cannot inspect compose-dev-down"
if [[ $grafana_down =~ (^|[[:space:]])(-v|--volumes)([[:space:]]|$) ]]; then
	fatal "compose-dev-down must keep the development data volume"
fi

grafana_compose=(docker compose --project-directory "$GRAFANA_DOCKER_DIR" -f "$GRAFANA_DOCKER_DIR/docker-compose.yml")
{
	"${grafana_compose[@]}" config --format json
	"${grafana_compose[@]}" -f "$GRAFANA_DOCKER_DIR/docker-compose.dev.yml" config --format json
} | jq -es --arg source "$GRAFANA_SOURCE" --slurpfile events "$GRAFANA_SOURCE/autotracing-event.json" '
	def shared_dashboards:
		"/etc/grafana/provisioning/dashboards" as $target
		| [.services.grafana.volumes[] | select(.target | startswith($target)) | {source, target, read_only}]
			== [{source: $source, target: $target, read_only: true}];
	def data_mount($target):
		any(.volumes[]; .type == "volume" and .source == "huatuo-data" and .target == $target
			and .volume.nocopy and .volume.subpath == null and (.read_only | not));
	def waits_for($name; $condition):
		.depends_on[$name] | .condition == $condition and .required != false;
	def dev_data:
		.services as $services
		| (.volumes["huatuo-data"] != null and .volumes["huatuo-data"].external != true
			or error("Compose must create huatuo-data on first startup"))
		and ($services["data-init"] | .image == $services["huatuo-bamai"].image
			and .network_mode == "none"
			and .command == ["chmod", "1777", "/data"] and data_mount("/data")
			or error("data-init must prepare the shared volume with the development image"))
		and all({elasticsearch:"/usr/share/elasticsearch/data", prometheus:"/prometheus", grafana:"/var/lib/grafana"}
			| to_entries[];
			.value as $target | .key as $name | $services[$name]
			| (data_mount($target) and waits_for("data-init"; "service_completed_successfully"))
				or error("\($name) must wait for data-init and mount huatuo-data at \($target)"));
	def dev_readiness:
		.services as $services
		| (any($services.prometheus.healthcheck.test[]?; endswith("/-/ready"))
			or error("Prometheus must probe /-/ready before serving queries"))
		and all("grafana", "huatuo-apiserver", "huatuo-bamai";
			. as $name | $services[$name]
			| (waits_for("elasticsearch"; "service_healthy") and waits_for("prometheus"; "service_healthy"))
				or error("\($name) must wait for healthy Elasticsearch and Prometheus"))
		and ($services["huatuo-bamai"] | waits_for("grafana"; "service_healthy")
			or error("huatuo-bamai must also wait for Grafana"));
	.[1].services["huatuo-bamai"] as $agent
	| length == 2 and all(.[]; shared_dashboards)
	and (.[0].services["data-init"] == null and .[0].volumes["huatuo-data"] == null
		or error("shared development data must stay out of the base Compose file"))
	and (.[1] | dev_data and dev_readiness)
	and .[0].services.grafana.environment.GF_USERS_HOME_PAGE == null
	and $agent.hostname == "huatuo-dev-node"
	and ($agent.command | index(["--region", "pre-test"]) != null)
	and .[1].services.grafana.environment.GF_USERS_HOME_PAGE ==
		"/d/\($events[0].uid)?var-region=pre-test&var-hostname=\($agent.hostname)"
' > /dev/null || fatal "check Compose dashboard mounts, development data initialization and the Grafana home URL"

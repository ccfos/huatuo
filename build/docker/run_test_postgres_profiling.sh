#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# CPU trials use read-only transactions; memory trials allocate across fresh backends.
set -euo pipefail

ROOT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
readonly ROOT_DIR
source "${ROOT_DIR}/build/docker/lib_profiling.sh"
readonly POSTGRES_IMAGE='docker.io/ubuntu/postgres:18-26.04_edge'
readonly POSTGRES_PGBENCH_IMAGE='m.daocloud.io/docker.io/library/postgres:18.7-bookworm'
readonly POSTGRES_DURATION=60
readonly POSTGRES_CPU_LIMIT=2
readonly POSTGRES_IDLE_PERCENT=10
readonly POSTGRES_API_BASE='http://127.0.0.1:12740'
readonly POSTGRES_API_TOKEN='huatuo-dev-api-token'
readonly POSTGRES_NODE_BASE='http://127.0.0.1:19704'
readonly POSTGRES_NODE_TOKEN='huatuo-dev-node-token'
readonly POSTGRES_GRAFANA_BASE='http://127.0.0.1:3000'
readonly POSTGRES_GRAFANA_AUTH='admin:admin'
readonly POSTGRES_TARGET_HOST='huatuo-dev-node'
readonly POSTGRES_REGION='pre-test'
readonly POSTGRES_CRI_ENDPOINT=${CONTAINER_RUNTIME_ENDPOINT:-unix:///run/containerd/containerd.sock}

write_config_postgres_pod() {
	jq -n --arg node "$1" --arg image "$POSTGRES_IMAGE" --arg cpu_limit "$POSTGRES_CPU_LIMIT" '{
 apiVersion:"v1",kind:"Pod",metadata:{name:"postgres"},
 spec:{nodeName:$node,restartPolicy:"Never",terminationGracePeriodSeconds:5,securityContext:{runAsUser:584792,runAsGroup:584792,fsGroup:584792},
 containers:[{name:"postgres",image:$image,imagePullPolicy:"Never",
 env:[{name:"PGDATA",value:"/pgdata/db"},{name:"POSTGRES_PASSWORD",value:"huatuo-benchmark"}],
 command:["sh","-ec"],args:["
 umask 077
 printf \"%s\\n\" \"$POSTGRES_PASSWORD\" > /tmp/pg-password
 initdb -A scram-sha-256 --pwfile=/tmp/pg-password -U postgres
 printf \"%s\\n\" \"host all all all scram-sha-256\" >> \"$PGDATA/pg_hba.conf\"
 exec postgres -c listen_addresses=\"*\" -c unix_socket_directories=/tmp"],
 resources:{requests:{cpu:"100m",memory:"256Mi"},limits:{cpu:$cpu_limit,memory:"1Gi"}},
 startupProbe:{exec:{command:["pg_isready","-h","127.0.0.1","-U","postgres","-d","postgres"]},periodSeconds:2,failureThreshold:150},
 volumeMounts:[{name:"data",mountPath:"/pgdata"}]}],volumes:[{name:"data",emptyDir:{sizeLimit:"2Gi"}}]}}
 '
}

write_config_pgbench_pod() {
	local mode=$3 setup options launcher='' clients=8 hold=0.25 progress=1 duration=$POSTGRES_DURATION
	if [[ $mode != load_only ]]; then
		# Keep the load running through profiling readiness and API deadlines.
		duration=$((duration + 600))
	fi
	if [[ $mode == physical_usage ]]; then
		# Staggered holds bound backend history without synchronizing all frees.
		hold='2 + :client_id * 0.1'
		progress=3
	fi
	case $mode in
	oncpu | offcpu | irq | load_only)
		setup='pgbench -i -s 10'
		options='-S -M prepared'
		;;
	virtual_alloc | physical_alloc | physical_usage)
		# Reconnecting avoids allocator reuse; materialization holds touched pages for snapshots.
		setup="cat > /tmp/memory.sql <<'SQL'
BEGIN;
SET LOCAL work_mem = '16MB';
WITH allocation AS MATERIALIZED (
 SELECT repeat(md5(i::text), 8192) AS payload FROM generate_series(1, 4) AS i
)
SELECT sum(octet_length(payload)), pg_sleep(${hold}) FROM allocation;
COMMIT;
SQL"
		options='-C -f /tmp/memory.sql'
		clients=4
		;;
	esac
	if [[ $mode == irq ]]; then
		# Select a CPU allowed by the Pod and report it for host IRQ collection.
		setup+='
cpu_list=$(taskset -pc "$$")
cpu_list=${cpu_list##*: }
irq_cpu=${cpu_list%%[-,]*}
printf "pgbench CPU: %s\n" "$irq_cpu"'
		launcher='taskset -c "$irq_cpu" '
	fi
	jq -n --arg node "$1" --arg address "$2" --arg image "$POSTGRES_PGBENCH_IMAGE" --argjson duration "$duration" \
		--arg setup "$setup" --arg launcher "$launcher" --arg options "$options" --argjson clients "$clients" --argjson progress "$progress" '{
 apiVersion:"v1",kind:"Pod",metadata:{name:"pgbench"},
 spec:{nodeName:$node,restartPolicy:"Never",terminationGracePeriodSeconds:2,
 containers:[{name:"pgbench",image:$image,imagePullPolicy:"Never",
 env:[{name:"PGHOST",value:$address},{name:"PGUSER",value:"postgres"},{name:"PGDATABASE",value:"postgres"},
 {name:"PGPASSWORD",value:"huatuo-benchmark"},{name:"PGCONNECT_TIMEOUT",value:"5"},{name:"LC_ALL",value:"C"}],
 command:["bash","-euo","pipefail","-c"],args:[
 "\($setup)
 \($launcher)pgbench -n \($options) -c \($clients) -j 2 --exit-on-abort -P \($progress) --progress-timestamp -T \($duration) 2>&1 | tee /tmp/pgbench.log"],
 resources:{requests:{cpu:"100m",memory:"64Mi"},limits:{cpu:"2",memory:"512Mi"}},
 startupProbe:{exec:{command:["grep","-q","^progress:","/tmp/pgbench.log"]},periodSeconds:2,failureThreshold:150}}]}}
 '
}

assert_pgbench_progress() {
	local output_dir=$1 namespace=$2
	kubectl --request-timeout=10s -n "$namespace" get pod pgbench -o json > "${output_dir}/benchmark.response.json" || {
		printf 'Cannot read pgbench progress; inspect %s/benchmark.response.json and benchmark.log.\n' "$output_dir" >&2
		return 1
	}
	kubectl --request-timeout=10s -n "$namespace" logs pgbench > "${output_dir}/benchmark.log" || {
		printf 'Cannot read pgbench progress; inspect %s/benchmark.response.json and benchmark.log.\n' "$output_dir" >&2
		return 1
	}
	jq -e '.status.phase == "Running" and all(.status.containerStatuses[]; .ready and .restartCount == 0)' \
		"${output_dir}/benchmark.response.json" > /dev/null || {
		printf 'Expected running pgbench without restarts; inspect %s/benchmark.response.json and benchmark.log.\n' "$output_dir" >&2
		return 1
	}
	awk -v since="$(($(date +%s) - 5))" '
 /^progress:/ { latest=$2; if ($4+0 <= 0 || $0 !~ /, 0 failed$/) failed=1 }
 END { exit (failed || latest+0 < since) }
 ' "${output_dir}/benchmark.log" || {
		printf 'Expected recent pgbench progress with positive TPS and no failed transactions; inspect %s/benchmark.log.\n' "$output_dir" >&2
		return 1
	}
}

assert_postgres_irq_profile() {
	local output_dir=$1 cpu=$2
	assert_profile_windows "${output_dir}/raw.json" 1 'irqtracing:irq:count:irq:count' || return 1
	jq -e --arg cpu "$cpu" '
 [.items[].profile | . as $p | .sample[]? | {value:.value,labels:
   [.label[]? | {key:$p.string_table[.key],value:$p.string_table[.str]}] | from_entries}] as $samples
 |
 (.has_more|not) and (.items|length)==1 and all(.items[];
   (.container_id // "")=="" and .profile.duration_nanos>0 and
   ((.dropped_samples // {}) | type=="object" and all(.[]; type=="number" and .>=0 and floor==.))) and
 all($samples[];
   (.value|length>0 and all(.[];.>0)) and .labels.cpu==$cpu and .labels.irq_type=="softirq" and
   (.labels.irq_context|IN("source","victim")) and
   (.labels.irq_vector|type=="string" and length>0) and
   (.labels.pid|type=="string" and test("^(0|[1-9][0-9]*)$")) and (.labels.comm|type=="string")) and
 any($samples[];
   .labels.comm=="pgbench" and .labels.irq_context=="source" and .labels.irq_vector=="3")' \
		"${output_dir}/raw.json" > /dev/null || {
		printf 'Expected a valid host IRQ window for CPU %s with NET_RX raised by pgbench; inspect %s/raw.json.\n' "$cpu" "$output_dir" >&2
		return 1
	}
}

pgbench_report_save() {
	local output_dir=$1 namespace=$2 timeout=$((POSTGRES_DURATION + 30))
	kubectl --request-timeout="$((timeout + 10))s" -n "$namespace" wait --for=jsonpath='{.status.phase}'=Succeeded pod/pgbench --timeout="${timeout}s" -o json \
		> "${output_dir}/benchmark-at-exit.json" 2> "${output_dir}/benchmark-completion.log" || {
		printf 'pgbench did not complete successfully; inspect %s/benchmark-completion.log and benchmark.log.\n' "$output_dir" >&2
		return 1
	}
	kubectl --request-timeout=10s -n "$namespace" logs pgbench > "${output_dir}/benchmark.log"
	awk -F ': *' '
 /^number of transactions actually processed:/ { processed=$2+0 }
 /^number of failed transactions:/ && $2 ~ /^[0-9]+([[:space:]]|$)/ { failures=$2+0; has_failures=1 }
 END { exit (!(processed > 0 && has_failures && failures == 0)) }
 ' "${output_dir}/benchmark.log" || {
		printf 'Expected pgbench to complete transactions with zero failures; inspect %s/benchmark.log.\n' "$output_dir" >&2
		return 1
	}
}

postgres_result_write() {
	local output_dir=$1 status=$2 job_id=$3 elapsed=$4 result='{}' metadata
	if [[ $postgres_mode == load_only ]]; then
		metadata='{"scope":"container","mode":"load_only"}'
	else
		metadata=$(profiling_mode_metadata "$postgres_mode") || return 1
	fi
	if ((status == 0)) && [[ $postgres_mode == load_only ]]; then
		# Include the last second of pgbench activity in the half-open MCP window.
		result=$(jq -e --arg region "$POSTGRES_REGION" --arg hostname "$POSTGRES_TARGET_HOST" \
			--slurpfile benchmark "${output_dir}/benchmark-at-exit.json" '
 $benchmark[0].status as $pod
 | ($pod.containerStatuses[] | select(.name == "pgbench") | .state.terminated.finishedAt | fromdateiso8601) as $finished
 | select(($pod.startTime | fromdateiso8601) <= $finished)
 | {status:"passed",region:$region,hostname:$hostname,container_id,
    window:{start:$pod.startTime,end:($finished + 1 | todateiso8601)}}' \
			"${output_dir}/target.json") || return 1
	elif ((status == 0)); then
		result=$(profiling_result_write "$output_dir" "$POSTGRES_GRAFANA_BASE" "$POSTGRES_REGION") || return 1
	fi
	jq -n --argjson status "$status" --argjson result "$result" --arg id "$job_id" --argjson metadata "$metadata" \
		--arg image "$POSTGRES_IMAGE" --arg tool "$POSTGRES_PGBENCH_IMAGE" --argjson duration "$POSTGRES_DURATION" \
		--argjson elapsed "$elapsed" --arg output "$output_dir" --rawfile error "${output_dir}/stderr.log" '
 {scope:$metadata.scope,service:"postgres",type:$metadata.type,mode:$metadata.mode,service_image:$image,benchmark_image:$tool,duration_seconds:$duration,
 elapsed_seconds:$elapsed,output_dir:$output,benchmark_log:($output+"/benchmark.log"),request_id:$id,grafana_url:null}
 + (if $status==0 then $result
 else {status:"failed",error:("PostgreSQL "+$metadata.mode+" failed; inspect "+$output+"/*.log. "+($error|rtrimstr("\n")))} end)'
}

cleanup() {
	local status=$?
	trap '' INT TERM
	trap - EXIT
	local pods=(postgres)
	set +e
	if ! profiling_task_stop_if_active "$postgres_run_dir" "$POSTGRES_API_BASE" "$POSTGRES_API_TOKEN" "$postgres_job_id" >> "${postgres_run_dir}/cleanup.log" 2>&1; then status=1; fi
	[[ $postgres_benchmark_saved == true ]] || pods+=(pgbench:benchmark)
	if ! kubernetes_namespace_cleanup "$postgres_run_dir" "$postgres_namespace" "${pods[@]}"; then status=1; fi
	if ! postgres_result_write "$postgres_run_dir" "$status" "$postgres_job_id" "$((SECONDS - postgres_started))" > "${postgres_run_dir}/result.json"; then
		status=1
		printf 'Failed to write result to %s/result.json.\n' "$postgres_run_dir" >&4
	elif ! cat "${postgres_run_dir}/result.json" >&3; then
		status=1
		printf 'Failed to print result from %s/result.json.\n' "$postgres_run_dir" >&4
	fi
	((status == 0)) || tail -n 20 "${postgres_run_dir}/stderr.log" >&4
	exit "$status"
}

main() {
	local output_dir=$1 node address namespace container_id cpu='' pod_file
	local endpoints=("${POSTGRES_NODE_BASE}/readyz")
	require_commands kubectl ip curl crictl
	if [[ $postgres_mode != load_only ]]; then
		endpoints+=("${POSTGRES_API_BASE}/readyz")
	fi
	require_endpoints_ready "$output_dir" "${endpoints[@]}"
	node=$(require_local_kubernetes_node "$output_dir")
	cri_images_ensure_present "$output_dir" "$POSTGRES_CRI_ENDPOINT" "$POSTGRES_IMAGE" "$POSTGRES_PGBENCH_IMAGE"
	namespace="huatuo-postgres-${output_dir##*.}"
	namespace=${namespace,,}
	kubectl --request-timeout=10s create namespace "$namespace" > "${output_dir}/namespace.log"
	# Register ownership only after creation succeeds so EXIT never removes an unrelated namespace.
	postgres_namespace=$namespace
	write_config_postgres_pod "$node" > "${output_dir}/service.request.json"
	kubernetes_pod_create "$output_dir" "$namespace" "${output_dir}/service.request.json"
	pod_file=$(kubernetes_pod_wait_ready "$output_dir" "$namespace" postgres)
	kubernetes_pod_container_get "$pod_file" postgres > "${output_dir}/target.json"
	container_id=$(jq -er .container_id "${output_dir}/target.json")
	address=$(jq -er .pod_ip "${output_dir}/target.json")
	node_container_wait_discovered "$output_dir" "$POSTGRES_NODE_BASE" "$POSTGRES_NODE_TOKEN" "$container_id"
	if ((postgres_idle_seconds > 0)); then
		cri_container_wait_idle "$output_dir" "$POSTGRES_CRI_ENDPOINT" "$container_id" "$postgres_idle_seconds" \
			"$POSTGRES_CPU_LIMIT" "$POSTGRES_IDLE_PERCENT"
	fi
	write_config_pgbench_pod "$node" "$address" "$postgres_mode" > "${output_dir}/benchmark.request.json"
	kubernetes_pod_create "$output_dir" "$namespace" "${output_dir}/benchmark.request.json"
	kubernetes_pod_wait_ready "$output_dir" "$namespace" pgbench > /dev/null
	if [[ $postgres_mode == load_only ]]; then
		pgbench_report_save "$output_dir" "$namespace"
		postgres_benchmark_saved=true
		return 0
	fi
	assert_pgbench_progress "$output_dir" "$namespace" || return 1
	if [[ $postgres_mode == irq ]]; then
		cpu=$(awk '/^pgbench CPU: [0-9]+$/ { print $3; exit }' "${output_dir}/benchmark.log")
		if [[ -z $cpu ]]; then
			printf 'Cannot determine the pgbench CPU for IRQ profiling; inspect %s/benchmark.log.\n' "$output_dir" >&2
			return 1
		fi
	fi
	write_config_profiling_request "$POSTGRES_TARGET_HOST" "$container_id" "$POSTGRES_DURATION" "$postgres_mode" "$cpu" > "${output_dir}/create.request.json"
	postgres_job_id=$(profiling_task_create "$output_dir" "$POSTGRES_API_BASE" "$POSTGRES_API_TOKEN" "${output_dir}/create.request.json" | jq -er .request_id)
	profiling_task_wait_completed "$output_dir" "$POSTGRES_API_BASE" "$POSTGRES_API_TOKEN" "$postgres_job_id" "$((POSTGRES_DURATION + 120))" > "${output_dir}/task.json"
	assert_pgbench_progress "$output_dir" "$namespace" || return 1
	kubectl --request-timeout=10s -n "$namespace" get pod pgbench -o json > "${output_dir}/benchmark-at-exit.json"
	postgres_benchmark_saved=true
	kubernetes_pod_delete "$output_dir" "$namespace" pgbench
	profiling_raw_query_all "$output_dir" "$POSTGRES_API_BASE" "$POSTGRES_API_TOKEN" "$postgres_job_id" > "${output_dir}/raw.json"
	if [[ $postgres_mode == irq ]]; then
		assert_postgres_irq_profile "$output_dir" "$cpu"
	else
		assert_native_profile "$output_dir" "$container_id" "$postgres_mode" 3
	fi
	write_config_profile_query "${output_dir}/task.json" "$postgres_mode" > "${output_dir}/profile.json"
	grafana_flamegraph_query "$output_dir" "$POSTGRES_GRAFANA_BASE" "$POSTGRES_GRAFANA_AUTH" "$POSTGRES_REGION" "${output_dir}/profile.json" > "${output_dir}/flamegraph.json"
	assert_grafana_flamegraph "${output_dir}/flamegraph.json" || {
		printf 'Invalid PostgreSQL %s profiling results; inspect %s/raw.json and flamegraph.json.\n' "$postgres_mode" "$output_dir" >&2
		return 1
	}
}

usage() {
	printf '%s\n' \
		'Usage: run_test_postgres_profiling.sh [--load-only | MODE...] [--with-idle-time SECONDS]' \
		'Modes: --oncpu --offcpu --virtual-alloc --physical-alloc --physical-usage --irq' \
		'Default: --oncpu, 60s per mode. Modes can be combined.' \
		'--load-only runs read-only pgbench for 60s. --with-idle-time waits for a low CPU baseline before pgbench.' \
		'Scope: --irq = host (one CPU); others = container.' \
		'Setup: make compose-dev-up'
}

postgres_options_parse() {
	local -a mode_flags=()
	local load_only=0 selection
	while (($#)); do
		case $1 in
		--load-only)
			load_only=1
			shift
			;;
		--with-idle-time)
			if [[ ! ${2:-} =~ ^[1-9][0-9]{0,8}$ ]]; then
				printf '%s requires a positive number of seconds.\n' "$1" >&2
				return 2
			fi
			postgres_idle_seconds=$2
			shift 2
			;;
		*)
			mode_flags+=("$1")
			shift
			;;
		esac
	done
	if ((load_only)); then
		if ((${#mode_flags[@]})); then
			printf '%s cannot be combined with profiling mode flags.\n' --load-only >&2
			return 2
		fi
		postgres_modes=(load_only)
		return 0
	fi
	selection=$(profiling_native_modes_parse "${mode_flags[@]}") || return 2
	mapfile -t postgres_modes <<< "$selection"
}

postgres_batch_cancel() {
	# A trial still being launched must inherit default signal handlers.
	trap ':' INT TERM
	postgres_status=$1
	if [[ -n $postgres_trial_pid ]]; then
		kill -TERM -- "-$postgres_trial_pid" 2> /dev/null || true
		postgres_trial_pid=''
	fi
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
	for postgres_argument in "$@"; do
		case $postgres_argument in --help | -h)
			usage
			exit 0
			;;
		esac
	done
	postgres_idle_seconds=0 postgres_modes=()
	if ! postgres_options_parse "$@"; then
		usage >&2
		exit 2
	fi
	if ! command -v jq > /dev/null; then
		printf '{"status":"failed","grafana_url":null,"error":"Install jq before running this script."}\n'
		exit 1
	fi
	mkdir -p "${ROOT_DIR}/_output/profiling"
	if ((${#postgres_modes[@]} > 1)); then
		postgres_output_dir=$(mktemp -d "${ROOT_DIR}/_output/profiling/postgres.XXXXXX")
		postgres_status=0 postgres_trial_pid=''
		trap 'postgres_batch_cancel 130' INT
		trap 'postgres_batch_cancel 143' TERM
		postgres_batch_started=$SECONDS
		postgres_results=()
		postgres_idle_args=()
		if ((postgres_idle_seconds > 0)); then
			postgres_idle_args=(--with-idle-time "$postgres_idle_seconds")
		fi
		# Isolate each trial with its commands so cancellation can interrupt a blocking wait.
		set -m
		for postgres_mode in "${postgres_modes[@]}"; do
			((postgres_status < 128)) || break
			postgres_results+=("${postgres_output_dir}/${postgres_mode}.json")
			bash "${BASH_SOURCE[0]}" "--${postgres_mode//_/-}" "${postgres_idle_args[@]}" > "${postgres_output_dir}/${postgres_mode}.json" &
			postgres_wait_pid=$!
			postgres_trial_pid=$postgres_wait_pid
			# A signal may arrive between starting the trial and recording its PID.
			if ((postgres_status >= 128)); then postgres_batch_cancel "$postgres_status"; fi
			if ! wait -f "$postgres_wait_pid"; then
				if ((postgres_status == 0)); then postgres_status=1; fi
			fi
			postgres_trial_pid=''
			if ((postgres_status >= 128)); then
				# A trapped signal can interrupt wait before the trial's cleanup finishes.
				trap '' INT TERM
				wait -f "$postgres_wait_pid" 2> /dev/null || true
				break
			fi
		done
		profiling_results_write "$postgres_output_dir" "$((SECONDS - postgres_batch_started))" "$postgres_status" "$POSTGRES_GRAFANA_BASE" "$POSTGRES_REGION" false "${postgres_results[@]}" > "${postgres_output_dir}/result.json"
		cat "${postgres_output_dir}/result.json"
		exit "$postgres_status"
	fi
	postgres_mode=${postgres_modes[0]}
	postgres_run_dir=$(mktemp -d "${ROOT_DIR}/_output/profiling/postgres.XXXXXX")
	postgres_started=$SECONDS postgres_namespace='' postgres_job_id='' postgres_benchmark_saved=false
	: > "${postgres_run_dir}/stderr.log"
	# Preserve result output when a signal interrupts the redirected main function.
	exec 3>&1 4>&2
	trap cleanup EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
	printf 'PostgreSQL mode: %s; logs: %s\n' "$postgres_mode" "$postgres_run_dir" >&2
	main "$postgres_run_dir" > "${postgres_run_dir}/execution.log" 2> "${postgres_run_dir}/stderr.log"
fi

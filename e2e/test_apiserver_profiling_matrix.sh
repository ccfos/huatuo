#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

APISERVER_PROFILE_INTERVAL=2
source "${ROOT_DIR}/integration/lib_apiserver.sh"
source "${ROOT_DIR}/integration/lib_container_image.sh"

# Replace the runner baseline with the kubelet-enabled profiling daemon.
huatuo_bamai_stop

CURRENT_CASE=matrix-environment
require_commands kubectl ip crictl python3 timeout
require_readable "$KUBELET_CERT" "$KUBELET_KEY"
ip -j address > "${HUATUO_BAMAI_TEST_TMPDIR}/addresses.json"
kubectl --request-timeout=30s get nodes -o json > "${HUATUO_BAMAI_TEST_TMPDIR}/nodes.json"
TEST_APISERVER_NODE=$(
	python3 - "$HUATUO_BAMAI_TEST_TMPDIR" "${TEST_APISERVER_NODE:-}" << 'PYTHON'
import json, sys
from pathlib import Path
root = Path(sys.argv[1])
nodes = json.loads((root / 'nodes.json').read_text())['items']
local = {a['local'] for i in json.loads((root / 'addresses.json').read_text()) for a in i['addr_info']}
matches = [n['metadata']['name'] for n in nodes
           if any(a['address'] in local for a in n['status'].get('addresses', []) if a['type'] == 'InternalIP')
           and (not sys.argv[2] or n['metadata']['name'] == sys.argv[2])]
if len(matches) != 1:
    sys.exit('expected exactly one local Kubernetes node; check TEST_APISERVER_NODE and node InternalIP')
print(matches[0])
PYTHON
) || fatal 'cannot identify the local Kubernetes node'
log_info "profiling matrix node: $TEST_APISERVER_NODE"

native_image=$(bash "${ROOT_DIR}/e2e/prepare_apiserver_matrix_native_image.sh" "${HUATUO_BAMAI_TEST_TMPDIR}/image-pull-native.log") \
	|| fatal 'cannot prepare the native profiling image'
go_image=${TEST_APISERVER_GO_IMAGE:-golang:1.24}
java_image=${TEST_APISERVER_JAVA_IMAGE:-eclipse-temurin:17-jdk}
python_image=${TEST_APISERVER_PYTHON_IMAGE:-python:3.11-slim}
mapfile -t images < <(printf '%s\n' "$go_image" "$java_image" "$python_image" | sort -u)
for i in "${!images[@]}"; do
	image=${images[$i]}
	cri_image_prepare "${HUATUO_BAMAI_TEST_TMPDIR}/image-pull-${i}.log" "$image" > /dev/null \
		|| fatal "cannot prepare matrix image: $image"
done
GO_WORKLOAD="$(cd "${ROOT_DIR}/_output/tests" && pwd)/profiling-workload"
[[ -x $GO_WORKLOAD ]] || fatal 'missing Go workload; run make test-build'
for tool in "${TEST_PROFILER_TOOL_DIR}/bin/asprof" "${TEST_PROFILER_TOOL_DIR}/py-spy"; do
	[[ -f $tool && -x $tool ]] || fatal "profiling tool missing or not executable: $tool; run make install-tools"
done
[[ -f "${TEST_PROFILER_TOOL_DIR}/lib/libasyncProfiler.so" && -r "${TEST_PROFILER_TOOL_DIR}/lib/libasyncProfiler.so" ]] \
	|| fatal "profiling library missing or not readable: ${TEST_PROFILER_TOOL_DIR}/lib/libasyncProfiler.so; run make install-tools"
POD_NAMESPACE="huatuo-apiserver-$(date +%s)-$$"
kubectl --request-timeout=30s create namespace "$POD_NAMESPACE"
kubectl --request-timeout=30s -n "$POD_NAMESPACE" create configmap workloads \
	--from-file="workload.c=${ROOT_DIR}/integration/testdata/test_profiling_workload.c" \
	--from-file="${ROOT_DIR}/integration/testdata/TestProfilerJavaMemory.java" \
	--from-file="${ROOT_DIR}/integration/testdata/test_profiler_python_cpu.py"

assert_matrix_oncpu_samples() {
	local file=$1 invalid
	invalid=$(jq -r '
		.data.items | to_entries[] |
		select(((.value.profile.sample | length) > 0 and
			any(.value.profile.sample[]?.value[]?; type == "number" and . > 0)) | not) |
		"window=\(.key) started=\(.value.started_timestamp) samples=\(.value.profile.sample | length): expected positive CPU samples"
	' "$file") || fatal "cannot inspect oncpu samples in $file"
	[[ -z $invalid ]] || fatal "oncpu windows lack valid samples in $file: $invalid"
}

for language in c c++ go java python; do
	case "$language" in
	c)
		image=$native_image
		matrix_prepare='gcc -O2 -g -fno-omit-frame-pointer -pthread /src/workload.c -o /work/load'
		command='exec /work/load --cpu-worker'
		;;
	c++)
		image=$native_image
		matrix_prepare='g++ -O2 -g -fno-omit-frame-pointer -pthread -x c++ /src/workload.c -o /work/load'
		command='exec /work/load --cpu-worker'
		;;
	go)
		image=$go_image
		matrix_prepare="test -x /fixtures/${GO_WORKLOAD##*/}"
		command="exec /fixtures/${GO_WORKLOAD##*/} --cpu-worker"
		;;
	java)
		image=$java_image
		matrix_prepare='javac -d /work /src/TestProfilerJavaMemory.java'
		command='exec java -Xmx256m -cp /work TestProfilerJavaMemory'
		;;
	python)
		image=$python_image
		matrix_prepare='command -v python3'
		command='exec python3 /src/test_profiler_python_cpu.py independent'
		;;
	esac
	CURRENT_CASE="matrix-${language}-prepare"
	matrix_pod="workload-${language//+/p}"
	# Preparation may overlap storage startup; only one workload is activated at a time.
	command="$matrix_prepare && mkfifo /work/start && touch /work/prepared && read -r start < /work/start && $command"
	jq -n --arg pod "$matrix_pod" --arg image "$image" --arg command "$command" --arg node "$TEST_APISERVER_NODE" --arg fixtures "$(dirname "$GO_WORKLOAD")" \
		'{apiVersion:"v1",kind:"Pod",metadata:{name:$pod,labels:{app:"apiserver-profiling"}},spec:{nodeName:$node,restartPolicy:"Never",terminationGracePeriodSeconds:2,
		containers:[{name:"workload",image:$image,imagePullPolicy:"Never",command:["sh","-c",$command],
		readinessProbe:{exec:{command:["test","-f","/work/prepared"]},periodSeconds:1},
		volumeMounts:[{name:"source",mountPath:"/src",readOnly:true},{name:"work",mountPath:"/work"},{name:"fixtures",mountPath:"/fixtures",readOnly:true}]}],
		volumes:[{name:"source",configMap:{name:"workloads"}},{name:"work",emptyDir:{}},{name:"fixtures",hostPath:{path:$fixtures,type:"Directory"}}]}}' \
		> "${HUATUO_BAMAI_TEST_TMPDIR}/pod-${language}.json"
	kubectl --request-timeout=30s -n "$POD_NAMESPACE" create -f "${HUATUO_BAMAI_TEST_TMPDIR}/pod-${language}.json"
done

start_test_storage
start_node
start_server
kubectl --request-timeout=310s -n "$POD_NAMESPACE" wait pod -l app=apiserver-profiling --for=condition=Ready --timeout=300s

for language in c c++ go java python; do
	CURRENT_CASE="matrix-${language}-setup"
	matrix_pod="workload-${language//+/p}"
	container_id=$(kubectl --request-timeout=30s -n "$POD_NAMESPACE" get pod "$matrix_pod" -o jsonpath='{.status.containerStatuses[0].containerID}')
	container_id=${container_id#*://}
	container_visible() {
		curl -fsS "${CURL_TIMEOUT[@]}" -H 'Authorization: Bearer integration-node-token' \
			"${HUATUO_BAMAI_ADDR}/v1/containers/$container_id" \
			> "${HUATUO_BAMAI_TEST_TMPDIR}/container-${language}.json"
	}
	wait_until 90 2 container_visible || fatal "bamai did not discover container $container_id"
	# Each idle container must be discovered before its target process is released.
	kubectl --request-timeout=30s -n "$POD_NAMESPACE" exec "$matrix_pod" -- sh -c 'printf "start\n" > /work/start'
	workload_ready() {
		kubectl --request-timeout=5s -n "$POD_NAMESPACE" logs "$matrix_pod" > "${HUATUO_BAMAI_TEST_TMPDIR}/workload-${language}.log" \
			&& grep -qx ready "${HUATUO_BAMAI_TEST_TMPDIR}/workload-${language}.log"
	}
	wait_until 30 0.2 workload_ready || fatal "$language workload did not start"
	matrix_minimum_windows=3
	case "$language" in
	c | c++ | go)
		# Leave startup and final-window margin beyond three aggregation intervals.
		matrix_duration=10
		combinations=('cpu oncpu' 'cpu offcpu' 'memory virtual_alloc' 'memory physical_alloc' 'memory physical_usage')
		;;
	java)
		matrix_duration=8
		combinations=('cpu oncpu' 'memory object_alloc' 'memory object_usage')
		;;
	python)
		matrix_duration=5
		matrix_minimum_windows=1 # Python publishes a single profile at natural completion.
		combinations=('cpu oncpu')
		;;
	esac
	for combination in "${combinations[@]}"; do
		read -r typ mode <<< "$combination"
		CURRENT_CASE="matrix-${language}-${typ}-${mode}"
		extra=$(jq -nc --arg language "$language" --arg type "$typ" --arg mode "$mode" --arg id "$container_id" \
			'{language:$language,type:$type,mode:$mode,scope:"container",container_id:$id}')
		create "$matrix_duration" "$extra"
		case "$typ/$mode" in
		cpu/oncpu) expected_type=process_cpu:cpu:nanoseconds:cpu:nanoseconds ;;
		cpu/offcpu) expected_type=process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds ;;
		memory/virtual_alloc | memory/physical_alloc | memory/physical_usage | memory/object_alloc | memory/object_usage)
			expected_type="memory:${mode}:bytes:space:bytes"
			;;
		esac
		wait_job "$JOB_ID" completed
		profiling_results_fetch "$JOB_ID" "$HUATUO_BAMAI_TEST_TMPDIR" "$expected_type" \
			|| fatal "failed to fetch profiling results"
		jq -e .data "$HUATUO_BAMAI_TEST_TMPDIR/raw-$JOB_ID.json" | assert_profile_windows - "$matrix_minimum_windows" "$expected_type" \
			|| fatal "invalid profiling windows; inspect $HUATUO_BAMAI_TEST_TMPDIR/raw-$JOB_ID.json"
		assert_profile_flamegraph "$HUATUO_BAMAI_TEST_TMPDIR/flamegraph-$JOB_ID.json" \
			|| fatal "profiling flamegraph validation failed"
		if [[ $typ == cpu ]]; then
			jq -e --arg mode "$mode" --arg language "$language" '
				.flamegraph as $graph | $graph.levels[1].values as $roots |
				$graph.names[$graph.levels[0].values[3] | tonumber] == "total" and
				any(range(0; $roots | length; 4); $graph.names[$roots[. + 3] | tonumber] |
					startswith("[comm=") and endswith("]") and contains(",pid=") and
					($mode != "offcpu" or contains(",offcpu_reason=")) and
					($language != "java" or contains(",java_entry=")))' \
				"$HUATUO_BAMAI_TEST_TMPDIR/flamegraph-$JOB_ID.json" > /dev/null \
				|| fatal "CPU flamegraph grouping did not match $language/$mode"
		fi
		if [[ $typ == memory ]]; then
			jq -e --arg mode "$mode" '
				all(.data.items[].profile; . as $profile |
					any(.sample_type[]?; $profile.string_table[.type] == $mode and
						$profile.string_table[.unit] == "bytes"))' \
				"$HUATUO_BAMAI_TEST_TMPDIR/raw-$JOB_ID.json" > /dev/null \
				|| fatal "expected pprof sample type $mode in bytes for task $JOB_ID"
		fi
		if [[ $typ/$mode == cpu/oncpu ]]; then
			assert_matrix_oncpu_samples "${HUATUO_BAMAI_TEST_TMPDIR}/raw-${JOB_ID}.json"
		fi
		jq -e --arg id "$container_id" 'all(.data.items[]; .container_id == $id)' \
			"${HUATUO_BAMAI_TEST_TMPDIR}/raw-${JOB_ID}.json" > /dev/null || fatal 'raw result belongs to another container'
		pass
	done
	kubectl --request-timeout=30s -n "$POD_NAMESPACE" logs "$matrix_pod" > "${HUATUO_BAMAI_TEST_TMPDIR}/workload-${language}.log"
	kubectl --request-timeout=70s -n "$POD_NAMESPACE" delete pod "$matrix_pod" --wait=true --timeout=60s
done

assert_log_has_no_failure "${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.log" apiserver
cat "$SUMMARY"

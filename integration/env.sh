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

set -euo pipefail

# prevent multiple loading
if [[ -n "${__HUATUO_ENV_SH_LOADED:-}" ]]; then
	return 0
fi
export __HUATUO_ENV_SH_LOADED=1

# Keep command output and sorting reproducible across integration environments.
if [[ ${TEST_LOG_TAG:-INTEGRATION} == INTEGRATION ]]; then
	export LC_ALL=C
fi

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/.."
export ROOT_DIR

HUATUO_BAMAI_BIN="${ROOT_DIR}/_output/bin/huatuo-bamai"
export HUATUO_BAMAI_BIN
HUATUO_APISERVER_BIN="${ROOT_DIR}/_output/bin/huatuo-apiserver"
export HUATUO_APISERVER_BIN
HUATUO_BAMAI_TEST_TMPDIR=${RUNNER_OUTPUT_DIR:-$(realpath -e -- "$(mktemp -d --tmpdir huatuo-test.XXXXXX)")}
export HUATUO_BAMAI_TEST_TMPDIR
HUATUO_BAMAI_TEST_FIXTURES="${ROOT_DIR}/integration/fixtures"
export HUATUO_BAMAI_TEST_FIXTURES
HUATUO_BAMAI_TEST_EXPECTED="${ROOT_DIR}/integration/testdata/expected_metrics"
export HUATUO_BAMAI_TEST_EXPECTED
unset HUATUO_BAMAI_DEFAULT_ADDR
HUATUO_BAMAI_ADDR=""
export HUATUO_BAMAI_ADDR
HUATUO_BAMAI_METRICS_API=""
export HUATUO_BAMAI_METRICS_API
WAIT_HUATUO_BAMAI_TIMEOUT=120 # second
export WAIT_HUATUO_BAMAI_TIMEOUT
WAIT_HUATUO_BAMAI_INTERVAL=0.1 # second
export WAIT_HUATUO_BAMAI_INTERVAL
WAIT_HUATUO_APISERVER_TIMEOUT=120 # second
export WAIT_HUATUO_APISERVER_TIMEOUT
WAIT_HUATUO_APISERVER_INTERVAL=0.1 # second
export WAIT_HUATUO_APISERVER_INTERVAL
TEST_PROFILER_TOOL_DIR=${TEST_PROFILER_TOOL_DIR:-${ROOT_DIR}/_output/tools}
export TEST_PROFILER_TOOL_DIR
# Standalone runs can use a common image or override each runtime independently.
TEST_PROFILER_JAVA_CONTAINER_IMAGE=${TEST_PROFILER_JAVA_CONTAINER_IMAGE:-eclipse-temurin:17-jdk}
TEST_PROFILER_NATIVE_CONTAINER_IMAGE=${TEST_PROFILER_NATIVE_CONTAINER_IMAGE:-busybox:1.36.1}
export TEST_PROFILER_JAVA_DOCKER_IMAGE=${TEST_PROFILER_JAVA_DOCKER_IMAGE:-$TEST_PROFILER_JAVA_CONTAINER_IMAGE}
export TEST_PROFILER_JAVA_CONTAINERD_IMAGE=${TEST_PROFILER_JAVA_CONTAINERD_IMAGE:-$TEST_PROFILER_JAVA_CONTAINER_IMAGE}
export TEST_PROFILER_NATIVE_DOCKER_IMAGE=${TEST_PROFILER_NATIVE_DOCKER_IMAGE:-$TEST_PROFILER_NATIVE_CONTAINER_IMAGE}
export TEST_PROFILER_NATIVE_CONTAINERD_IMAGE=${TEST_PROFILER_NATIVE_CONTAINERD_IMAGE:-$TEST_PROFILER_NATIVE_CONTAINER_IMAGE}
export TEST_PROFILER_NATIVE_CONTAINERD_ENABLED=${TEST_PROFILER_NATIVE_CONTAINERD_ENABLED:-1}
export TEST_PROFILER_NATIVE_REQUIRE_SPLIT_CGROUP_V1=${TEST_PROFILER_NATIVE_REQUIRE_SPLIT_CGROUP_V1:-0}
PPROF_TOOL_BIN=${PPROF_TOOL_BIN:-${ROOT_DIR}/_output/tools/pprof-tool}
export PPROF_TOOL_BIN
SYSBENCH_BIN=${SYSBENCH_BIN:-${ROOT_DIR}/_output/tests/sysbench}
export SYSBENCH_BIN

# k8s: metadata.name == pod-name, ct-hostname
# huatuo-bamai: name == ct-hostname, hostname == pod-name == metadata.name
BUSINESS_POD_NS="default"
export BUSINESS_POD_NS
BUSINESS_POD_IMAGE="docker.io/library/busybox:1.36.1"
export BUSINESS_POD_IMAGE
BUSINESS_DEFAULT_POD_NAME="busybox-business"
export BUSINESS_DEFAULT_POD_NAME
BUSINESS_DEFAULT_POD_NAME_REGEX="^${BUSINESS_DEFAULT_POD_NAME}$"
export BUSINESS_DEFAULT_POD_NAME_REGEX
BUSINESS_DEFAULT_POD_COUNT=1 # default only one pod
export BUSINESS_DEFAULT_POD_COUNT

KUBELET_PODS_API="https://127.0.0.1:10250/pods"
export KUBELET_PODS_API
# Match huatuo-bamai.conf: the kubelet's own client identity cannot query /pods
# with kubeadm's Node authorization. Allow custom clusters to supply credentials.
KUBELET_CERT=${KUBELET_CERT:-/etc/kubernetes/pki/apiserver-kubelet-client.crt}
export KUBELET_CERT
KUBELET_KEY=${KUBELET_KEY:-/etc/kubernetes/pki/apiserver-kubelet-client.key}
export KUBELET_KEY

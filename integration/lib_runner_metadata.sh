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

# Declare each case's execution and resource policy in one place.
set -euo pipefail

# Unreviewed tests run alone. A group serializes cases sharing kernel resources.
# nodeps cases each get their own group so they can run alongside other cases.
# Network tests share traffic and devices.
# Host-wide API profiles need CPU and storage for collection and finalization.
declare -A runner_test_groups=(
	["integration/test_apiserver_continuous_profiling_api.sh"]=exclusive
	["integration/test_apiserver_continuous_profiling_concurrent_jobs.sh"]=exclusive
	["integration/test_apiserver_continuous_profiling_control.sh"]=exclusive
	["integration/test_apiserver_job_recovery.sh"]=exclusive
	["integration/test_apiserver_profile_disabled.sh"]=nodeps
	["integration/test_apiserver_profile_filters.sh"]=nodeps
	["integration/test_apiserver_readiness_metrics.sh"]=nodeps
	["integration/test_autotracing_cpusys.sh"]=nodeps
	["integration/test_autotracing_memburst_window_fill.sh"]=nodeps
	["integration/test_autotracing_iotracing.sh"]=nodeps
	["integration/test_autotracing_irqtracing.sh"]=nodeps
	["integration/test_basic_bpf_debug_macro.sh"]=nodeps
	["integration/test_basic_dockerfile_check.sh"]=nodeps
	["integration/test_basic_helm_config.sh"]=nodeps
	["integration/test_basic_storage_elasticsearch_values.sh"]=nodeps
	["integration/test_basic_storage_opensearch_elasticsearch.sh"]=network
	["integration/test_basic_startup_log.sh"]=nodeps
	["integration/test_dropwatch_devlink.sh"]=network
	["integration/test_dropwatch_icmpv6.sh"]=network
	["integration/test_dropwatch_ipv4_options.sh"]=network
	["integration/test_dropwatch_netdevsim.sh"]=network
	["integration/test_dropwatch_reason.sh"]=network
	["integration/test_events_net_rx_latency.sh"]=network
	["integration/test_events_tcp_retransmit.sh"]=network
	["integration/test_metrics.sh"]=nodeps
	["integration/test_metrics_exclude_filter.sh"]=nodeps
	["integration/test_metrics_include_filter.sh"]=nodeps
	["integration/test_metrics_memory_host.sh"]=nodeps
	["integration/test_metrics_netdev_qdisc.sh"]=nodeps
	["integration/test_node_cloud_events_api.sh"]=nodeps
	["integration/test_node_config_api.sh"]=nodeps
	["integration/test_node_sched_blame_disable.sh"]=nodeps
	["integration/test_profiler_config.sh"]=nodeps
	["integration/test_profiler_java_cpu_container.sh"]=profiler-java
	["integration/test_profiler_java_cpu_multi_pid.sh"]=profiler-java
	["integration/test_profiler_java_memory_usage_alloc.sh"]=profiler-java
	["integration/test_profiler_native_cpu.sh"]=profiler
	["integration/test_profiler_native_cpu_container.sh"]=profiler
	["integration/test_profiler_native_cpu_container_pid_filter.sh"]=profiler
	["integration/test_profiler_native_cpu_cpp_symbols.sh"]=profiler
	["integration/test_profiler_native_cpu_rust_symbols.sh"]=profiler
	["integration/test_profiler_native_cpu_thread_group.sh"]=profiler
	["integration/test_profiler_native_memory_thread_group.sh"]=nodeps
	["integration/test_profiler_native_memory_physical_usage.sh"]=exclusive
	["integration/test_profiler_native_memory_virtual_alloc.sh"]=nodeps
	["integration/test_profiler_output_flags.sh"]=nodeps
	["integration/test_profiler_output_paths.sh"]=nodeps
	["integration/test_profiler_python_cpu_multi_pid.sh"]=profiler
	["integration/test_profiler_python_cpu_unlinked_executable.sh"]=profiler
	["integration/test_profiler_python_cpu_container_unlinked_executable.sh"]=profiler
	["integration/test_profiler_user_kernel_frames.sh"]=nodeps
	["integration/test_tcp_retransmit_ratelimit.sh"]=network
	["integration/test_tcp_retransmit_syn.sh"]=network
	["integration/test_tcp_retransmit_synack.sh"]=network
	["integration/test_tcp_retransmit_tlp.sh"]=network
	["integration/test_tcpshark_retransmit_dropwatch_correlation.sh"]=network
	["integration/test_tcpshark_retransmit_fast.sh"]=network
)

# Execution isolation is independent of scheduling/resource exclusion.
declare -A runner_test_namespaces=(
	["integration/test_metrics_netdev_qdisc.sh"]="mount net"
	["integration/test_events_netdev_events.sh"]="mount net"
	["integration/test_events_netdev_bonding_lacp.sh"]="mount net"
	["integration/test_events_net_rx_latency.sh"]="mount net"
	["integration/test_dropwatch_ratelimit.sh"]="mount net"
	["integration/test_autotracing_memburst.sh"]="mount pid"
	["integration/test_autotracing_memburst_window_fill.sh"]="mount pid"
	["integration/test_autotracing_memburst_mapped_paths.sh"]="mount pid"
	["integration/test_tcpshark_output_cancellation_blocked.sh"]="mount net"
	["integration/test_tcpshark_output_cancellation_healthy.sh"]="mount net"
	["integration/test_tcpshark_output_cancellation_timeout.sh"]="mount net"
)

# E2E defaults to a runner-owned baseline. Cases owning configuration or lifecycle
# opt out before any daemon starts, including prerequisite/skip paths.
declare -A runner_test_bamai_startup=(
	["e2e/test_autotracing_cpuidle.sh"]=script-self-managed
	["e2e/test_autotracing_dload.sh"]=script-self-managed
	["e2e/test_autotracing_dload_debug.sh"]=script-self-managed
	["e2e/test_autotracing_dload_profiling.sh"]=script-self-managed
	["e2e/test_autotracing_dload_recovery.sh"]=script-self-managed
	["e2e/test_autotracing_memburst.sh"]=script-self-managed
	["e2e/test_autotracing_memory_threshold_snapshot_lifecycle.sh"]=script-self-managed
	["e2e/test_autotracing_memory_threshold_snapshot_runtimes.sh"]=script-self-managed
	["e2e/test_metrics_cpu_runqlat_tracing.sh"]=script-self-managed
	["e2e/test_metrics_cpu_stat.sh"]=script-self-managed
	["e2e/test_metrics_cpu_util.sh"]=script-self-managed
	["e2e/test_metrics_system_softirq.sh"]=script-self-managed
	["e2e/test_node_container_css_startup.sh"]=script-self-managed
	["e2e/test_node_container_lifecycle.sh"]=script-self-managed
)

declare -A runner_shared_storage_tests=(
	["integration/test_apiserver_continuous_profiling_api.sh"]=1
	["integration/test_apiserver_continuous_profiling_concurrent_jobs.sh"]=1
	["integration/test_apiserver_job_recovery.sh"]=1
	["integration/test_apiserver_profile_filters.sh"]=1
	["integration/test_autotracing_iotracing_profile.sh"]=1
	["integration/test_autotracing_iotracing_profile_container.sh"]=1
	["integration/test_autotracing_irqtracing.sh"]=1
	["integration/test_basic_storage_elasticsearch_values.sh"]=1
)

runner_validate_test_metadata() {
	local table key value
	for table in runner_test_groups runner_test_namespaces runner_test_bamai_startup runner_shared_storage_tests; do
		local -n entries=$table
		for key in "${!entries[@]}"; do
			[[ $key == integration/test_*.sh || $key == e2e/test_*.sh ]] && [[ ${key#*/} != */* && -f $ROOT_DIR/$key ]] \
				|| fatal "$table references an unknown test: $key"
			value=${entries[$key]}
			case $table:$value in
			runner_test_bamai_startup:runner | runner_test_bamai_startup:script-self-managed) ;;
			runner_test_groups:exclusive | runner_test_groups:nodeps | runner_test_groups:network | runner_test_groups:profiler | runner_test_groups:profiler-java | runner_test_namespaces:mount | "runner_test_namespaces:mount net" | "runner_test_namespaces:mount pid" | runner_shared_storage_tests:1) ;;
			*) fatal "unsupported $table value for $key: $value" ;;
			esac
		done
	done
}

runner_test_group() {
	local name=${1##*/} group
	group=${runner_test_groups["${runner_suite}/${name}"]:-exclusive}
	if [[ ${group} == nodeps || ${group} == profiler ]]; then group=${name}; fi
	printf '%s\n' "${group}"
}

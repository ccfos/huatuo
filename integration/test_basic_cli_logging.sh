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

# Exercise command startup and local files without starting node services.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

readonly CLI_LOG_BIN_DIR="${ROOT_DIR}/_output/bin"
require_commands flock setpriv timeout truncate

# A positional argument stops both services after configuration and before daemon startup.
assert_service_error() {
	local expected=$1 status=0
	shift
	timeout 10 "$@" probe > service.out 2> service.err || status=$?
	[[ ${status} == 1 ]] && grep -Fq -- "${expected}" service.err || fatal "$1 startup: $(< service.err)"
}

assert_logging_flags() {
	local tool flag option
	for tool in dropwatch tcpshark iotracing irqtracing sched-blame profiler perf huatuo-bamai huatuo-apiserver; do
		for flag in --help --version; do
			timeout 10 "${CLI_LOG_BIN_DIR}/${tool}" --log-level debug --log-size 0 --log-file unused.log "${flag}" > flags.out
			[[ ! -e unused.log ]] || fatal "${tool} opened its log for ${flag}"
			if [[ ${flag} == --help ]]; then
				for option in log-level log-size log-file; do
					grep -Fq -- "--${option} " flags.out || fatal "${tool} missing --${option}"
				done
			fi
		done
	done
}

assert_config_log_paths() {
	local source_config=$1 log_file=$2
	shift 2
	# An input matching the archive pattern must also survive retention.
	local config="${log_file%.log}-2000-01-01T00-00-00.000.log"
	local alias
	{
		cat "${source_config}"
		printf '[Log]\nFile = "%s"\n' "${config}"
	} > "${config}"
	cp "${config}" expected.conf
	ln -s "${config}" "${config}.symlink"
	ln "${config}" "${config}.hardlink"

	assert_service_error 'same destination' "$@" --config "${config}"
	cmp expected.conf "${config}" || fatal "TOML log path changed ${config}"
	for alias in "${config}" "${config}.symlink" "${config}.hardlink"; do
		assert_service_error 'same destination' "$@" --config "${config}" --log-file "${alias}" --log-size 0
		cmp expected.conf "${config}" || fatal "log destination ${alias} changed ${config}"
	done
	truncate -s 1M "${log_file}"
	assert_service_error 'unexpected positional' "$@" --config "${config}" --log-file "${log_file}" --log-size 1
	[[ -s ${log_file} ]] && (($(stat -c %s "${log_file}") < 1048576)) || fatal "log override did not rotate ${log_file}"
	cmp expected.conf "${config}" || fatal "log rotation changed or removed ${config}"
}

assert_log_link_rotation() {
	local directory=$1
	shift
	mkdir -p "${directory}/logs"
	local target="${directory}/logs/active.log" link="${directory}/service.log"
	ln -s logs/active.log "${link}"
	truncate -s 1M "${target}"
	assert_service_error 'unexpected positional' "$@" --log-file "${link}" --log-size 1
	[[ -L ${link} && ${link} -ef ${target} ]] || fatal "rotation replaced log link ${link}"
	grep -Fq 'level=' "${target}" || fatal "new logs missing from ${target}"
	local -a archives=("${directory}"/logs/active-*.log)
	[[ ${#archives[@]} == 1 && -f ${archives[0]} && ! -L ${archives[0]} ]] || fatal "missing regular archive for ${target}"
	[[ $(stat -c %s "${archives[0]}") == 1048576 ]] || fatal "archived the wrong log for ${target}"
}

assert_service_logging() {
	local service config log_file
	local -a command
	for service in huatuo-bamai huatuo-apiserver; do
		config="${service}.conf"
		log_file="${service}.log"
		command=("${CLI_LOG_BIN_DIR}/${service}" --config-dir "${PWD}")
		if [[ ${service} == huatuo-bamai ]]; then
			command+=(--region test --disable-storage)
			write_config_bamai_auth > "${config}"
		else
			{
				write_config_apiserver_agent "${HUATUO_BAMAI_ADDR##*:}" "${INTEGRATION_NODE_API_TOKEN}"
				write_config_apiserver_admin "fixture-user"
			} > "${config}"
		fi
		assert_config_log_paths "${config}" "protected-${log_file}" "${command[@]}"
		command+=(--config "${config}")
		assert_log_link_rotation "${service}-links" "${command[@]}"
		assert_service_error 'unexpected positional' "${command[@]}"
		[[ -s service.out ]] || fatal "${service} omitted default stdout logging"
		printf '[Log]\nLevel = "Info"\nFile = "%s"\nRotationSizeMiB = 1\n' "${log_file}" >> "${config}"
		truncate -s 1M "${log_file}"
		assert_service_error 'unexpected positional' "${command[@]}" --log-size 0
		(($(stat -c %s "${log_file}") > 1048576)) || fatal "${service} failed to override TOML rotation with zero"
		assert_service_error 'unexpected positional' "${command[@]}"
		(($(stat -c %s "${log_file}") < 1048576)) && compgen -G "${service}-*.log" > /dev/null || fatal "${service} ignored TOML file rotation"
		# The worker owns /var/run. Holding the service lock fails the first real startup step.
		: > "${log_file}"
		local status=0
		flock -n "/var/run/${service}.pid" timeout 10 "${command[@]}" --log-level error > service.out 2> service.err || status=$?
		[[ ${status} == 1 ]] && grep -Fq 'lock pid file: already running' service.err || fatal "${service} startup: $(< service.err)"
		[[ $(wc -l < "${log_file}") == 1 ]] && grep -Eq 'level="?error"?.*lock pid file: already running' "${log_file}" || fatal "startup error missing from ${log_file}"
		cp "${log_file}" original.log
		assert_service_error 'unexpected positional' "${command[@]}" --log-file stderr
		grep -q 'level=' service.err && cmp "${log_file}" original.log || fatal "${service} ignored stderr override"
		[[ $(grep -Fc 'unexpected positional' service.err) == 1 ]] || fatal "${service} duplicated the error on stderr"
		assert_service_error 'open log file' "${command[@]}" --log-file missing/diagnostic.log
		[[ ! -s service.out ]] || fatal "${service} fell back to stdout after open failure"
	done
}

test_log_rotation_without_chown() {
	local file=owner.log identity
	local -a command=("${CLI_LOG_BIN_DIR}/huatuo-apiserver" --config-dir "${PWD}" --config huatuo-apiserver.conf --log-file "${file}" --log-size 1)
	truncate -s 1M "${file}"
	chown 65534 "${file}"
	identity=$(stat -c '%d:%i:%u:%g:%a' "${file}")

	# The writer can append to the existing log but cannot transfer its owner.
	assert_service_error 'unexpected positional' setpriv --bounding-set=-chown "${command[@]}"
	grep -Fq 'preserve owner' service.err || fatal "missing rotation failure: $(< service.err)"
	[[ $(stat -c '%d:%i:%u:%g:%a' "${file}") == "${identity}" ]] || fatal "failed rotation replaced ${file}"
	grep -aFq 'configured log level' "${file}" && grep -aFq 'unexpected positional' "${file}" || fatal "rotation discarded log records"
	if compgen -G 'owner-*.log' > /dev/null || compgen -G '.huatuo-log-*' > /dev/null; then
		fatal "failed rotation left an archive or temporary file"
	fi

	assert_service_error 'unexpected positional' "${command[@]}"
	local -a archives=(owner-*.log)
	[[ ${#archives[@]} == 1 && $(stat -c '%d:%i:%u:%g:%a' "${archives[0]}") == "${identity}" ]] || fatal "rotation did not archive the original inode"
	[[ $(stat -c %u "${file}") == 65534 ]] && grep -aFq 'configured log level' "${file}" || fatal "rotation did not recover"
}

assert_distinct_output_files() {
	local tool format
	local -a args
	for tool in dropwatch tcpshark iotracing irqtracing sched-blame profiler; do
		args=()
		case ${tool} in
		tcpshark) args=(--mode retransmit) ;;
		irqtracing) args=(--bpf-path unused.o) ;;
		profiler) args=(--type cpu --language c --pid "$$") ;;
		esac
		printf 'keep\n' > observation
		ln observation "${tool}.other"
		format=json
		[[ ${tool} != sched-blame ]] || format=csv
		if timeout 10 "${CLI_LOG_BIN_DIR}/${tool}" "${args[@]}" --output-format "${format}" --output-path observation --log-file "${tool}.other" > capture.out 2> capture.err; then
			fatal "${tool} accepted a hard link to its result"
		fi
		grep -Fq 'same destination' capture.err && [[ $(< observation) == keep ]] || fatal "${tool}: $(< capture.err)"
	done
}

cd "${HUATUO_BAMAI_TEST_TMPDIR}"
assert_logging_flags
assert_service_logging
test_log_rotation_without_chown
assert_distinct_output_files

# A missing container stops perf before sampling; opening the requested log is independent of level.
if timeout 10 "${CLI_LOG_BIN_DIR}/perf" --container-id invalid --log-file perf.log > perf.out 2> perf.err; then
	fatal "perf accepted an invalid container ID"
fi
[[ -f perf.log && ! -s perf.out ]] || fatal "perf did not open the log or mixed diagnostics into stdout"

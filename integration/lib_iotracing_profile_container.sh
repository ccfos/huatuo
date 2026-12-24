#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# Both the container fixture and its parent runner reclaim only the writers created by this run.
remove_test_docker_container() {
	local workspace=$1 id=$2 remaining
	if [[ ! ${id} =~ ^[0-9a-f]{64}$ ]]; then
		log_error "invalid test Docker container ID: ${id}"
		return 1
	fi
	if timeout --foreground --kill-after=2 15 docker rm -fv "${id}" >> "${workspace}/docker-cleanup.log" 2>&1; then
		return 0
	fi
	if remaining=$(timeout --foreground --kill-after=2 10 docker ps -a --filter "id=${id}" --quiet) && [[ -z ${remaining} ]]; then
		return 0
	fi
	log_error "cannot remove owned Docker container ${id}; see ${workspace}/docker-cleanup.log"
	return 1
}

# Return success to stop polling on either completed cleanup or a hard error.
cleanup_test_docker_containers_step() {
	local workspace=$1 marker=$2 deadline=$3 pending rows id name
	local -n outcome=$4
	local remaining=$((deadline - SECONDS))

	((remaining > 0)) || return 1
	pending=$(< "${marker}")
	if ! rows=$(timeout --kill-after=2 "${remaining}" docker ps -a --no-trunc \
		--format '{{.ID}} {{.Names}}' --filter "label=huatuo.integration.owner=${workspace}" 2>> "${workspace}/docker-cleanup.log"); then
		log_error "cannot list owned Docker containers; see ${workspace}/docker-cleanup.log"
		outcome=1
		return 0
	fi
	while IFS=' ' read -r id name; do
		[[ -n ${id} ]] || continue
		if [[ ${name} == "${pending}" ]]; then
			pending=""
			: > "${marker}" || outcome=1
		fi
		remove_test_docker_container "${workspace}" "${id}" || outcome=1
	done <<< "${rows}"
	((outcome == 0)) || return 0
	[[ -z ${pending} ]] || return 1
	rm -f "${marker}" || outcome=1
}

# The marker holds a name only if the create call did not confirm its result.
cleanup_test_docker_containers() {
	local workspace=$1 status=0
	local marker="${workspace}/docker-cleanup.pending"
	[[ -f ${marker} ]] || return 0

	if wait_until 10 0.2 cleanup_test_docker_containers_step "${workspace}" "${marker}" "$((SECONDS + 10))" status; then
		return "${status}"
	fi
	log_error "Docker create result for $(< "${marker}") is still unknown; retained ${marker}"
	return 1
}

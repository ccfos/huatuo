#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

source "$(dirname "${BASH_SOURCE[0]}")/../integration/lib_container_image.sh"

# VM prefetch and the profiling matrix must resolve the same GCC manifest.
readonly APISERVER_MATRIX_GCC_DIGEST=sha256:6afe6f6b109bb84ff37dd4dc3ceee69cb617a2a99083cafff96d1efd62fb0b6d
readonly APISERVER_MATRIX_GCC_ECR="public.ecr.aws/docker/library/gcc@${APISERVER_MATRIX_GCC_DIGEST}"
readonly APISERVER_MATRIX_GCC_HUB="docker.io/library/gcc@${APISERVER_MATRIX_GCC_DIGEST}"

native_image=${APISERVER_TEST_NATIVE_IMAGE:-${APISERVER_MATRIX_GCC_ECR}}
native_images=("${native_image}")
if [[ ${native_image} == "${APISERVER_MATRIX_GCC_ECR}" ]]; then
	native_images+=("${APISERVER_MATRIX_GCC_HUB}")
fi

# Recheck the image cache after the VM's background pull has finished.
if [[ -n ${APISERVER_MATRIX_NATIVE_IMAGE_LOCK_FILE:-} ]]; then
	exec {image_lock}>> "${APISERVER_MATRIX_NATIVE_IMAGE_LOCK_FILE}"
	flock -x "${image_lock}"
fi

cri_image_prepare "$1" "${native_images[@]}"

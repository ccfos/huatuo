#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# VM prefetch and the profiling matrix must resolve the same GCC manifest.
readonly APISERVER_MATRIX_GCC_DIGEST=sha256:6afe6f6b109bb84ff37dd4dc3ceee69cb617a2a99083cafff96d1efd62fb0b6d
readonly APISERVER_MATRIX_GCC_ECR="public.ecr.aws/docker/library/gcc@${APISERVER_MATRIX_GCC_DIGEST}"
readonly APISERVER_MATRIX_GCC_HUB="docker.io/library/gcc@${APISERVER_MATRIX_GCC_DIGEST}"

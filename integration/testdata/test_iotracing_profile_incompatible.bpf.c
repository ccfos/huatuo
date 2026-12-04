// Copyright 2026 The HuaTuo Authors.
// SPDX-License-Identifier: Apache-2.0

/* Simulate an old profile object missing the last drop counter. */
#include "vmlinux.h"
#include "bpf_common.h"
#include "abi/iotracing_types.h"

#define IOTRACING_PROFILE_DROP_MAX 1
#include "../../bpf/iotracing.c"

// Copyright 2026 The HuaTuo Authors.
// SPDX-License-Identifier: Apache-2.0

/* Trigger profile-only startup errors with real diagnostic probes. */
#include "vmlinux.h"
#include "bpf_common.h"
#include "abi/iotracing_types.h"

#ifdef IO_FIXTURE_MISSING_CONTROL
#define io_profile_control fixture_control
#else
#define IOTRACING_PROFILE_DROP_MAX 1
#endif
#include "../../bpf/iotracing.c"

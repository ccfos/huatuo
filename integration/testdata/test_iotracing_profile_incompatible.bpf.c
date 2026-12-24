// Copyright 2026 The HuaTuo Authors.
// SPDX-License-Identifier: Apache-2.0

/* A missing sampling constant must prevent the whole capture from starting. */
#define io_profile_every fixture_every
#include "../../bpf/iotracing.c"

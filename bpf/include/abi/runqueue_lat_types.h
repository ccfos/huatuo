// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

#ifndef __BPF_ABI_RUNQUEUE_LAT_H__
#define __BPF_ABI_RUNQUEUE_LAT_H__

#include <bpf/bpf_helpers.h>

#include "bpf_abi.h"

/* Bucket indices also identify the exported latency zones. */
enum runqueue_lat_wait_bucket {
	RUNQUEUE_LAT_WAIT_LT_10_MS,
	RUNQUEUE_LAT_WAIT_10_TO_20_MS,
	RUNQUEUE_LAT_WAIT_20_TO_50_MS,
	RUNQUEUE_LAT_WAIT_GE_50_MS,
	RUNQUEUE_LAT_WAIT_BUCKET_COUNT,
};

struct runqueue_lat_counters {
	u64 voluntary_switches;
	u64 involuntary_switches;
	u64 wait_buckets[RUNQUEUE_LAT_WAIT_BUCKET_COUNT];
};

/* Emit BTF anchors without allocating a read-only map for them. */
SEC(".discard") BPF_ABI_EXPORT(runqueue_lat_counters);
SEC(".discard") BPF_ABI_EXPORT_ENUM(runqueue_lat_wait_bucket);

#endif /* __BPF_ABI_RUNQUEUE_LAT_H__ */

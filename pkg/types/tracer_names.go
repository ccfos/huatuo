// Copyright 2026, 2027 The HuaTuo Authors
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

package types

// Names identify persisted observations independently of collector registration.
const (
	TracerNameNetdevEvents            = "netdev_events"
	TracerNameMemoryOOMKill           = "memory_oom_kill"
	TracerNameRAS                     = "ras"
	TracerNameNetRXLatency            = "net_rx_latency"
	TracerNameSoftLockup              = "softlockup"
	TracerNameLACP                    = "lacp"
	TracerNameHungTask                = "hungtask"
	TracerNameSchedTick               = "sched_tick"
	TracerNameNetdevTXQueueTimeout    = "netdev_txqueue_timeout"
	TracerNameMthreadsXID             = "mthreads_xid"
	TracerNameMemoryReclaim           = "memory_reclaim"
	TracerNameSchedBlameExternal      = "sched_blame_external"
	TracerNameCPUIdle                 = "cpuidle"
	TracerNameCPUSys                  = "cpusys"
	TracerNameIRQTracing              = "irqtracing"
	TracerNameDLoad                   = "dload"
	TracerNameMemBurst                = "memburst"
	TracerNameMemoryThresholdSnapshot = "memory_threshold_snapshot"
)

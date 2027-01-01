// Copyright 2025, 2026 The HuaTuo Authors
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

package collector

import (
	"fmt"

	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/matcher"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/internal/utils/parseutil"
	"github.com/ccfos/huatuo/pkg/metric"
)

type memoryVmStat struct {
	cgroup cgroups.Cgroup
}

// vmstat mixes page counts, KiB and events; its fields cannot share one unit.
// https://github.com/torvalds/linux/blob/v6.6/mm/vmstat.c
var hostVmstatFieldHelp = map[string]string{
	"allocstall":                    "cumulative host allocation stalls requiring direct reclaim.",
	"balloon_deflate":               "cumulative host pages released by the memory balloon.",
	"balloon_inflate":               "cumulative host pages given to the memory balloon.",
	"balloon_migrate":               "cumulative host memory-balloon pages migrated.",
	"compact_fail":                  "cumulative host failed memory compactions.",
	"compact_stall":                 "cumulative host memory compaction stalls.",
	"compact_success":               "cumulative host successful memory compactions.",
	"nr_active_anon":                "current host pages on the active anonymous LRU list.",
	"nr_active_file":                "current host pages on the active file LRU list.",
	"nr_anon_pages":                 "current host anonymous memory in pages.",
	"nr_boost_pages":                "host nr_boost_pages from a kernel vmstat extension; raw value, kernel-defined units.",
	"nr_dirty":                      "current host dirty memory awaiting writeback in pages.",
	"nr_dirty_background_threshold": "current host background dirty-memory threshold in pages.",
	"nr_dirty_threshold":            "current host foreground dirty-memory threshold in pages.",
	"nr_file_pages":                 "current host file-cache memory in pages.",
	"nr_free_cma":                   "current host free contiguous-memory-allocator memory in pages.",
	"nr_free_pages":                 "current host free physical memory in pages.",
	"nr_inactive_anon":              "current host pages on the inactive anonymous LRU list.",
	"nr_inactive_file":              "current host pages on the inactive file LRU list; includes MADV_FREE anonymous pages.",
	"nr_isolated_anon":              "current host anonymous memory isolated for reclaim in pages.",
	"nr_isolated_file":              "current host file memory isolated for reclaim in pages.",
	"nr_kernel_stack":               "current host kernel-stack memory in KiB.",
	"nr_kswapd_boost":               "host nr_kswapd_boost from a kernel vmstat extension; raw value, kernel-defined units.",
	"nr_mapped":                     "current host mapped file-backed memory in pages.",
	"nr_mlock":                      "current host mlocked memory in pages.",
	"nr_page_table_pages":           "current host page-table memory in pages.",
	"nr_shmem":                      "current host shared memory and tmpfs in pages.",
	"nr_slab_reclaimable":           "current host reclaimable slab memory in pages.",
	"nr_slab_unreclaimable":         "current host unreclaimable slab memory in pages.",
	"nr_unevictable":                "current host unevictable memory in pages.",
	"nr_writeback":                  "current host memory under writeback in pages.",
	"nr_writeback_temp":             "current host temporary writeback memory in pages.",
	"numa_foreign":                  "cumulative pages allocated elsewhere although this NUMA node was preferred.",
	"numa_hit":                      "cumulative pages allocated on the preferred NUMA node.",
	"numa_local":                    "cumulative pages allocated on the requesting CPU's NUMA node.",
	"numa_miss":                     "cumulative pages allocated on a nonpreferred NUMA node.",
	"numa_other":                    "cumulative pages allocated outside the requesting CPU's NUMA node.",
	"numa_pages_migrated":           "cumulative host pages migrated by automatic NUMA balancing.",
	"oom_kill":                      "cumulative host OOM-killer process kills.",
	"pageoutrun":                    "cumulative host kswapd reclaim runs.",
	"pgactivate":                    "cumulative host pages moved to active LRU lists.",
	"pgdeactivate":                  "cumulative host pages moved to inactive LRU lists.",
	"pgfault":                       "cumulative host page faults, including minor and major faults.",
	"pgfree":                        "cumulative host pages freed.",
	"pgmajfault":                    "cumulative host major page faults requiring I/O.",
	"pgmigrate_fail":                "cumulative host pages that could not be migrated.",
	"pgmigrate_success":             "cumulative host pages successfully migrated.",
	"pgpgin":                        "cumulative host data read from block devices in KiB.",
	"pgpgout":                       "cumulative host data written to block devices in KiB.",
	"pgrefill":                      "cumulative host pages examined during LRU aging and refill.",
	"pgscan_direct":                 "cumulative host pages scanned by direct reclaim.",
	"pgscan_khugepaged":             "cumulative host pages scanned by khugepaged.",
	"pgscan_kswapd":                 "cumulative host pages scanned by kswapd.",
	"pgsteal_direct":                "cumulative host pages reclaimed by direct reclaim.",
	"pgsteal_khugepaged":            "cumulative host pages reclaimed by khugepaged.",
	"pgsteal_kswapd":                "cumulative host pages reclaimed by kswapd.",
	"pswpin":                        "cumulative host pages swapped in.",
	"pswpout":                       "cumulative host pages swapped out.",
	"swap_ra":                       "cumulative host pages read by swap readahead.",
	"swap_ra_hit":                   "cumulative host swap-readahead pages used by a fault.",
	"thp_collapse_alloc":            "cumulative host successful transparent-huge-page collapse allocations.",
	"thp_collapse_alloc_failed":     "cumulative host failed transparent-huge-page collapse allocations.",
	"thp_fault_alloc":               "cumulative host transparent-huge-page fault allocations.",
	"thp_fault_fallback":            "cumulative host transparent-huge-page faults falling back to base pages.",
	"thp_split_pmd":                 "cumulative host transparent-huge-page PMD splits.",
	"thp_split_pud":                 "cumulative host transparent-huge-page PUD splits.",
	"thp_swpout":                    "cumulative host transparent huge pages swapped out without splitting.",
	"thp_swpout_fallback":           "cumulative host transparent huge pages split before swap-out.",
	"thp_zero_page_alloc":           "cumulative host huge zero-page allocations.",
	"thp_zero_page_alloc_failed":    "cumulative host failed huge zero-page allocations.",
}

// memory.stat uses bytes for memory sizes and events for v1 charge accounting.
// https://www.kernel.org/doc/html/v6.6/admin-guide/cgroup-v1/memory.html
var cgroupMemoryStatFieldHelp = map[string]string{
	"active_anon":                   "current cgroup memory on the active anonymous LRU list, in bytes.",
	"active_file":                   "current cgroup memory on the active file LRU list, in bytes.",
	"anon":                          "current cgroup anonymous memory in bytes.",
	"cache":                         "current cgroup page-cache memory in bytes.",
	"dirty":                         "current cgroup dirty file-cache memory in bytes.",
	"file":                          "current cgroup file-cache memory in bytes.",
	"file_dirty":                    "current cgroup dirty file-cache memory in bytes.",
	"file_writeback":                "current cgroup file-cache memory under writeback in bytes.",
	"inactive_anon":                 "current cgroup memory on the inactive anonymous LRU list, in bytes.",
	"inactive_file":                 "current cgroup memory on the inactive file LRU list, in bytes; includes MADV_FREE anonymous pages.",
	"kernel":                        "current cgroup kernel memory in bytes.",
	"kernel_stack":                  "current cgroup kernel-stack memory in bytes.",
	"mapped_file":                   "current cgroup mapped file-backed memory in bytes.",
	"pagetables":                    "current cgroup page-table memory in bytes.",
	"pgactivate":                    "cumulative cgroup pages moved to active LRU lists.",
	"pgdeactivate":                  "cumulative cgroup pages moved to inactive LRU lists.",
	"pgfault":                       "cumulative cgroup page faults, including minor and major faults.",
	"pgmajfault":                    "cumulative cgroup major page faults requiring I/O.",
	"pgpgin":                        "cumulative memory charge events in the cgroup; one large-page charge is one event.",
	"pgpgout":                       "cumulative memory uncharge events in the cgroup; one large-page uncharge is one event.",
	"pgrefill":                      "cumulative cgroup pages examined during LRU aging and refill.",
	"pgscan":                        "cumulative cgroup pages scanned for reclaim.",
	"pgscan_cswapd":                 "cgroup pgscan_cswapd from a kernel memory.stat extension; raw value, kernel-defined units.",
	"pgscan_direct":                 "cumulative cgroup pages scanned by direct reclaim.",
	"pgscan_globaldirect":           "cgroup pgscan_globaldirect from a kernel memory.stat extension; raw value, kernel-defined units.",
	"pgscan_globalkswapd":           "cgroup pgscan_globalkswapd from a kernel memory.stat extension; raw value, kernel-defined units.",
	"pgscan_khugepaged":             "cumulative cgroup pages scanned by khugepaged.",
	"pgscan_kswapd":                 "cumulative cgroup pages scanned by kswapd.",
	"pgsteal":                       "cumulative cgroup pages reclaimed.",
	"pgsteal_cswapd":                "cgroup pgsteal_cswapd from a kernel memory.stat extension; raw value, kernel-defined units.",
	"pgsteal_direct":                "cumulative cgroup pages reclaimed by direct reclaim.",
	"pgsteal_globaldirect":          "cgroup pgsteal_globaldirect from a kernel memory.stat extension; raw value, kernel-defined units.",
	"pgsteal_globalkswapd":          "cgroup pgsteal_globalkswapd from a kernel memory.stat extension; raw value, kernel-defined units.",
	"pgsteal_khugepaged":            "cumulative cgroup pages reclaimed by khugepaged.",
	"pgsteal_kswapd":                "cumulative cgroup pages reclaimed by kswapd.",
	"rss":                           "current cgroup anonymous resident memory in bytes.",
	"rss_huge":                      "current cgroup anonymous transparent-huge-page memory in bytes.",
	"shmem":                         "current cgroup shared memory and tmpfs in bytes.",
	"slab":                          "current cgroup slab memory in bytes.",
	"slab_reclaimable":              "current cgroup reclaimable slab memory in bytes.",
	"slab_unreclaimable":            "current cgroup unreclaimable slab memory in bytes.",
	"sock":                          "current cgroup socket-buffer memory in bytes.",
	"swap":                          "current cgroup swap usage in bytes.",
	"total_active_anon":             "current cgroup memory on the active anonymous LRU list, in bytes; includes descendants.",
	"total_active_file":             "current cgroup memory on the active file LRU list, in bytes; includes descendants.",
	"total_cache":                   "current cgroup page-cache memory in bytes; includes descendants.",
	"total_dirty":                   "current cgroup dirty file-cache memory in bytes; includes descendants.",
	"total_inactive_anon":           "current cgroup memory on the inactive anonymous LRU list, in bytes; includes descendants.",
	"total_inactive_file":           "current cgroup memory on the inactive file LRU list, in bytes; includes MADV_FREE anonymous pages; includes descendants.",
	"total_mapped_file":             "current cgroup mapped file-backed memory in bytes; includes descendants.",
	"total_pgfault":                 "cumulative cgroup page faults, including minor and major faults; unit: events; includes descendants.",
	"total_pgmajfault":              "cumulative cgroup major page faults requiring I/O; unit: events; includes descendants.",
	"total_pgpgin":                  "cumulative cgroup memory charge events, including descendants; one large-page charge is one event.",
	"total_pgpgout":                 "cumulative cgroup memory uncharge events, including descendants; one large-page uncharge is one event.",
	"total_rss":                     "current cgroup anonymous resident memory in bytes; includes descendants.",
	"total_rss_huge":                "current cgroup anonymous transparent-huge-page memory in bytes; includes descendants.",
	"total_shmem":                   "current cgroup shared memory and tmpfs in bytes; includes descendants.",
	"total_swap":                    "current cgroup swap usage in bytes; includes descendants.",
	"total_unevictable":             "current cgroup unevictable memory in bytes; includes descendants.",
	"total_workingset_refault_anon": "cumulative cgroup anonymous pages refaulted into the workingset; includes descendants.",
	"total_workingset_refault_file": "cumulative cgroup file pages refaulted into the workingset; includes descendants.",
	"total_writeback":               "current cgroup file-cache memory under writeback in bytes; includes descendants.",
	"unevictable":                   "current cgroup unevictable memory in bytes.",
	"workingset_activate_anon":      "cumulative cgroup anonymous pages activated after refault into the workingset.",
	"workingset_activate_file":      "cumulative cgroup file pages activated after refault into the workingset.",
	"workingset_refault_anon":       "cumulative cgroup anonymous pages refaulted into the workingset.",
	"workingset_refault_file":       "cumulative cgroup file pages refaulted into the workingset.",
	"workingset_restore_anon":       "cumulative cgroup anonymous pages restored after refault into the workingset.",
	"workingset_restore_file":       "cumulative cgroup file pages restored after refault into the workingset.",
	"writeback":                     "current cgroup file-cache memory under writeback in bytes.",
}

func init() {
	tracing.RegisterEventTracing("memory_vmstat", newMemoryVmStat)
}

func newMemoryVmStat() (*tracing.EventTracingAttr, error) {
	cgroup, err := cgroups.NewManager()
	if err != nil {
		return nil, err
	}

	return &tracing.EventTracingAttr{
		TracingData: &memoryVmStat{
			cgroup: cgroup,
		},
		Flag: tracing.FlagMetric,
	}, nil
}

func (c *memoryVmStat) Update() ([]*metric.Data, error) {
	return collectMemoryVmstat(c.containerVmstat, c.hostVmstat)
}

func collectMemoryVmstat(
	containerCollector func() ([]*metric.Data, error),
	hostCollector func() ([]*metric.Data, error),
) ([]*metric.Data, error) {
	container, err := containerCollector()
	if err != nil {
		return nil, err
	}

	host, err := hostCollector()
	if err != nil {
		return container, err
	}

	return append(container, host...), nil
}

func (c *memoryVmStat) containerVmstat() ([]*metric.Data, error) {
	cfg := configSnapshot()
	f, err := matcher.NewValueMatcher(cfg.Vmstat.IncludedOnContainer, cfg.Vmstat.ExcludedOnContainer)
	if err != nil {
		return nil, fmt.Errorf("vmstat container filter: %w", err)
	}

	containers, err := pod.NormalContainers()
	if err != nil {
		return nil, err
	}

	var metrics []*metric.Data
	for _, container := range containers {
		raw, err := c.cgroup.MemoryStatRaw(container.CgroupPath)
		if err != nil {
			log.Infof("parse %s memory.stat %v", container.CgroupPath, err)
			continue
		}

		for m, v := range raw {
			if !f.Match(m) {
				log.Debugf("Ignoring the cgroup memory.stat: %s", m)
				continue
			}

			metrics = append(metrics, metric.NewContainerGaugeData(container, m, float64(v), cgroupMemoryStatHelp(m), nil))
		}
	}

	return metrics, nil
}

func (c *memoryVmStat) hostVmstat() ([]*metric.Data, error) {
	cfg := configSnapshot()
	f, err := matcher.NewValueMatcher(cfg.Vmstat.IncludedOnHost, cfg.Vmstat.ExcludedOnHost)
	if err != nil {
		return nil, fmt.Errorf("vmstat host filter: %w", err)
	}

	raw, err := parseutil.RawKV(procfs.Path("vmstat"))
	if err != nil {
		return nil, err
	}

	var metrics []*metric.Data
	for m, v := range raw {
		if !f.Match(m) {
			log.Debugf("Ignoring the host vmstat: %s", m)
			continue
		}

		metrics = append(metrics,
			metric.NewGaugeData(m, float64(v), hostVmstatHelp(m), nil))
	}

	return metrics, nil
}

func hostVmstatHelp(field string) string {
	if help, ok := hostVmstatFieldHelp[field]; ok {
		return help
	}
	return fmt.Sprintf("host /proc/vmstat field %s; raw value, kernel-defined units and accounting.", field)
}

func cgroupMemoryStatHelp(field string) string {
	if help, ok := cgroupMemoryStatFieldHelp[field]; ok {
		return help
	}
	return fmt.Sprintf("cgroup memory.stat field %s; raw value, kernel-defined units and accounting.", field)
}

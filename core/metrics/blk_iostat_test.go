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

package collector

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ccfos/huatuo/internal/procfs"
	metricpkg "github.com/ccfos/huatuo/pkg/metric"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testDiskstats = `   8       0 sda 1000 200 50000 3000 2000 400 80000 6000 50 9000 15125 0 0 0 0 100 500
   8       1 sda1 800 100 40000 2000 1500 300 60000 4000 30 6000 10000 0 0 0 0 80 300
`

func newTestCollector(t testing.TB, diskstats string) (*blkIOStatCollector, string) {
	t.Helper()

	tmpRoot := t.TempDir()
	procDir := filepath.Join(tmpRoot, "proc")
	require.NoError(t, os.MkdirAll(procDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(procDir, "diskstats"),
		[]byte(diskstats),
		0o600,
	))

	originalPrefix := filepath.Dir(procfs.DefaultPath())
	t.Cleanup(func() { procfs.RootPrefix(originalPrefix) })
	procfs.RootPrefix(tmpRoot)

	attr, err := newBlkIOStat()
	require.NoError(t, err)
	collector, ok := attr.TracingData.(*blkIOStatCollector)
	require.True(t, ok)
	return collector, procDir
}

func TestBlkIOStatCollector_MetricContract(t *testing.T) {
	collector, _ := newTestCollector(t, testDiskstats)

	// The configured prefix contains only proc/diskstats.
	metrics, err := collector.Update()
	require.NoError(t, err)

	expected := []struct {
		name      string
		disk      float64
		partition float64
	}{
		{name: "read_requests_total", disk: 1000, partition: 800},
		{name: "write_requests_total", disk: 2000, partition: 1500},
		{name: "read_bytes_total", disk: 25_600_000, partition: 20_480_000},
		{name: "written_bytes_total", disk: 40_960_000, partition: 30_720_000},
		{name: "read_time_seconds_total", disk: 3, partition: 2},
		{name: "write_time_seconds_total", disk: 6, partition: 4},
		{name: "weighted_io_time_seconds_total", disk: 15.125, partition: 10},
	}

	require.Len(t, metrics, 2*len(expected))
	for i, want := range expected {
		diskMetric := metrics[i]
		partitionMetric := metrics[len(expected)+i]
		assert.Equal(t, want.name, diskMetric.Name())
		assert.Equal(
			t,
			"huatuo_bamai_blk_iostat_"+want.name,
			prometheus.BuildFQName(metricpkg.DefaultNamespace, "blk_iostat", diskMetric.Name()),
		)
		assert.Equal(t, metricpkg.MetricTypeCounter, diskMetric.Type())
		assert.Equal(t, "sda", diskMetric.Labels()["disk"])
		assert.Equal(t, want.disk, diskMetric.Value)
		assert.NotEmpty(t, diskMetric.Help())

		assert.Equal(t, want.name, partitionMetric.Name())
		assert.Equal(t, metricpkg.MetricTypeCounter, partitionMetric.Type())
		assert.Equal(t, "sda1", partitionMetric.Labels()["disk"])
		assert.Equal(t, want.partition, partitionMetric.Value)
	}
}

func TestBlkIOStatCollector_Update_ZeroTicks(t *testing.T) {
	const diskstats = "8 0 sda 1000 0 50000 0 2000 0 80000 0 0 0 0\n"
	collector, _ := newTestCollector(t, diskstats)

	metrics, err := collector.Update()
	require.NoError(t, err)
	require.Len(t, metrics, 7)
	for _, data := range metrics[4:] {
		assert.Zero(t, data.Value, data.Name())
	}
}

func TestBlkIOStatCollector_Update_EmptyDiskstats(t *testing.T) {
	collector, _ := newTestCollector(t, "")

	metrics, err := collector.Update()
	require.ErrorIs(t, err, metricpkg.ErrNoData)
	assert.Empty(t, metrics)
}

func TestBlkIOStatCollector_Update_PropagatesReadError(t *testing.T) {
	collector, procDir := newTestCollector(t, testDiskstats)
	require.NoError(t, os.Remove(filepath.Join(procDir, "diskstats")))

	metrics, err := collector.Update()
	require.ErrorContains(t, err, "collect diskstats")
	assert.Empty(t, metrics)
}

func BenchmarkBlkIOStatCollector_Update(b *testing.B) {
	collector, _ := newTestCollector(b, testDiskstats)

	b.ReportAllocs()
	for b.Loop() {
		if _, err := collector.Update(); err != nil {
			b.Fatal(err)
		}
	}
}

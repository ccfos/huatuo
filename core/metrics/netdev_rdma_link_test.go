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
	"bytes"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/pkg/observation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
)

func TestNetstatContainerExit(t *testing.T) {
	root := t.TempDir()
	previousPrefix := filepath.Dir(procfs.DefaultPath())
	procfs.RootPrefix(root)
	t.Cleanup(func() { procfs.RootPrefix(previousPrefix) })
	filter, err := matcher.NewValueMatcher("", "")
	if err != nil {
		t.Fatal(err)
	}

	for _, file := range []string{"netstat", "snmp"} {
		t.Run("missing "+file, func(t *testing.T) {
			directory := filepath.Join(root, "proc/123/net")
			if err := os.MkdirAll(directory, 0o755); err != nil {
				t.Fatal(err)
			}
			if file == "snmp" {
				if err := os.WriteFile(filepath.Join(directory, "netstat"), []byte("TcpExt: ListenDrops\nTcpExt: 1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			metrics, err := buildNetAndSnmpStat(&pod.Container{InitPid: 123}, filter)
			if err != nil || len(metrics) != 0 {
				t.Fatalf("exited container: metrics=%v error=%v", metrics, err)
			}
		})
	}

	if _, err := buildNetAndSnmpStat(nil, filter); err == nil {
		t.Fatal("missing host procfs must remain an error")
	}
	if err := os.WriteFile(filepath.Join(root, "proc/123/net/snmp"), []byte("Tcp: InSegs OutSegs\nTcp: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildNetAndSnmpStat(&pod.Container{InitPid: 123}, filter); err == nil {
		t.Fatal("malformed container procfs must remain an error")
	}
}

func BenchmarkNetstatContainer(b *testing.B) {
	root := b.TempDir()
	previousPrefix := filepath.Dir(procfs.DefaultPath())
	procfs.RootPrefix(root)
	b.Cleanup(func() { procfs.RootPrefix(previousPrefix) })
	directory := filepath.Join(root, "proc/123/net")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		b.Fatal(err)
	}
	for _, file := range []string{"netstat", "snmp"} {
		if err := os.WriteFile(filepath.Join(directory, file), []byte("Tcp: InSegs\nTcp: 1\n"), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	filter, err := matcher.NewValueMatcher("", "")
	if err != nil {
		b.Fatal(err)
	}
	container := &pod.Container{
		InitPid: 123,
		Labels:  map[string]any{observation.FieldContainerNamespace: "test"},
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := buildNetAndSnmpStat(container, filter); err != nil {
			b.Fatal(err)
		}
	}
}

// TestRdmaPortMetricsKeepPortIdentity is the regression for multi-port RDMA
// devices: RdmaStatistic returns one counter set per port, so dropping the
// port index collapses every port onto the same series and loses values.
func TestRdmaPortMetricsKeepPortIdentity(t *testing.T) {
	t.Parallel()

	link := &netlink.RdmaLink{
		Attrs: netlink.RdmaLinkAttrs{
			Index:    7,
			Name:     "mlx5_0",
			NodeGuid: "0a:0b:0c:0d:0e:0f:10:11",
			NumPorts: 2,
		},
	}
	stats := &netlink.RdmaDeviceStatistic{
		RdmaPortStatistics: []*netlink.RdmaPortStatistic{
			{PortIndex: 1, Statistics: map[string]uint64{"rx_packets": 10}},
			{PortIndex: 2, Statistics: map[string]uint64{"rx_packets": 20}},
		},
	}

	metrics := rdmaPortMetrics(link, stats)
	require.Len(t, metrics, 2)

	byPort := make(map[string]map[string]string, len(metrics))
	values := make(map[string]float64, len(metrics))
	for _, data := range metrics {
		labels := data.Labels()
		port := labels["port"]
		require.NotContains(t, byPort, port, "port %q must identify a single series", port)
		byPort[port] = labels
		values[port] = data.Value

		assert.Equal(t, "mlx5_0", labels["device"])
		assert.Equal(t, "cumulative RDMA packets received on the port, as reported by the driver.", data.Help())
		assert.Equal(t, "0a:0b:0c:0d:0e:0f:10:11", labels["nodeguid"])
		assert.Equal(t, "7", labels["index"])
		assert.Equal(t, "2", labels["num_ports"])
	}

	require.Contains(t, byPort, "1")
	require.Contains(t, byPort, "2")
	assert.Equal(t, float64(10), values["1"])
	assert.Equal(t, float64(20), values["2"])
}

func TestRdmaPortMetricsWithoutPorts(t *testing.T) {
	t.Parallel()

	link := &netlink.RdmaLink{Attrs: netlink.RdmaLinkAttrs{Name: "mlx5_0"}}
	assert.Empty(t, rdmaPortMetrics(link, &netlink.RdmaDeviceStatistic{}))
}

func TestNetworkMetricHelpQuantities(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		got  string
		want string
	}{
		{
			name: "TCP TIME-WAIT scope",
			got:  sockstatHelp("TCP", "tw"),
			want: "current TCP TIME-WAIT sockets; namespace scope depends on kernel version.",
		},
		{
			name: "TCP IPv4 socket scope",
			got:  sockstatHelp("TCP", "inuse"),
			want: "current IPv4 TCP sockets in use in the network namespace.",
		},
		{
			name: "failed receive pruning",
			got:  netstatHelp("TcpExt_RcvPruned"),
			want: "cumulative receive-memory reclaim attempts that left the socket over its limit.",
		},
		{
			name: "reset transmission attempts",
			got:  netstatHelp("Tcp_OutRsts"),
			want: "cumulative TCP reset transmission attempts, including failed attempts.",
		},
		{
			name: "TCP current state",
			got:  netstatHelp("Tcp_CurrEstab"),
			want: "current TCP connections in ESTABLISHED or CLOSE-WAIT.",
		},
		{
			name: "TCP duration",
			got:  netstatHelp("TcpExt_TCPMemoryPressuresChrono"),
			want: "cumulative time TCP spent under memory pressure in milliseconds.",
		},
		{
			name: "TCP accumulated window",
			got:  netstatHelp("TcpExt_TCPHystartDelayCwnd"),
			want: "cumulative congestion-window sizes at HyStart delay detections; unit: segments (sum, not current window size).",
		},
		{
			name: "unknown TCP field",
			got:  netstatHelp("TcpExt_FutureField"),
			want: "network namespace statistic TcpExt_FutureField; raw value, kernel-defined units and accounting.",
		},
		{
			name: "TCP pages",
			got:  sockstatHelp("TCP", "mem"),
			want: "current TCP socket memory allocation in pages; kernel-wide count.",
		},
		{
			name: "TCP bytes",
			got:  sockstatHelp("TCP", "mem_bytes"),
			want: "current TCP socket memory allocation in bytes, converted from pages; kernel-wide count.",
		},
		{
			name: "fragment bytes",
			got:  sockstatHelp("FRAG", "memory"),
			want: "current IPv4 fragment reassembly memory in bytes.",
		},
		{
			name: "fragment queues",
			got:  sockstatHelp("FRAG", "inuse"),
			want: "current IPv4 fragment reassembly queues.",
		},
		{
			name: "RDMA data",
			got:  rdmaPortCounterHelp("port_rcv_data"),
			want: "cumulative RDMA data received on the port in units of four octets.",
		},
		{
			name: "unknown RDMA field",
			got:  rdmaPortCounterHelp("vendor_counter"),
			want: "RDMA port counter vendor_counter; raw cumulative value, driver-defined units and resets.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Errorf("HELP = %q, want %q", tt.got, tt.want)
			}
		})
	}
}

func readMetricHelpCatalog(t *testing.T) map[string]string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "reference", "metrics_help.csv"))
	if err != nil {
		t.Fatalf("read metric HELP catalog: %v", err)
	}
	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil || len(rows) < 2 {
		t.Fatalf("parse metric HELP catalog: rows=%d error=%v", len(rows), err)
	}
	nameColumn, helpColumn := -1, -1
	for i, column := range rows[0] {
		switch column {
		case "metric":
			nameColumn = i
		case "help":
			helpColumn = i
		}
	}
	if nameColumn < 0 || helpColumn < 0 {
		t.Fatal("metric HELP catalog requires metric and help columns")
	}

	catalog := make(map[string]string, len(rows)-1)
	for _, row := range rows[1:] {
		name, help := row[nameColumn], row[helpColumn]
		if name == "" || help == "" {
			t.Fatal("metric HELP catalog contains an empty name or HELP")
		}
		if _, exists := catalog[name]; exists {
			t.Fatalf("metric HELP catalog repeats %s", name)
		}
		catalog[name] = help
	}

	return catalog
}

func TestNetworkMetricHelpCatalog(t *testing.T) {
	t.Parallel()

	checked := 0
	for name, want := range readMetricHelpCatalog(t) {
		var got string
		switch {
		case strings.HasPrefix(name, "huatuo_bamai_netstat_"):
			field := strings.TrimPrefix(strings.TrimPrefix(name, "huatuo_bamai_netstat_"), "container_")
			got = netstatHelp(field)
		case strings.HasPrefix(name, "huatuo_bamai_sockstat_"):
			field := strings.TrimPrefix(strings.TrimPrefix(name, "huatuo_bamai_sockstat_"), "container_")
			if field == "sockets_used" {
				continue
			}
			protocol, field, ok := strings.Cut(field, "_")
			if !ok {
				t.Fatalf("sockstat catalog name has no protocol: %s", name)
			}
			got = sockstatHelp(protocol, field)
		case strings.HasPrefix(name, "huatuo_bamai_netdev_rdma_link_"):
			got = rdmaPortCounterHelp(strings.TrimPrefix(name, "huatuo_bamai_netdev_rdma_link_"))
		case strings.HasPrefix(name, "huatuo_bamai_netdev_"):
			field := strings.TrimPrefix(strings.TrimPrefix(name, "huatuo_bamai_netdev_"), "container_")
			var ok bool
			got, ok = netdevFieldHelp[strings.TrimSuffix(field, "_total")]
			if !ok {
				continue
			}
		default:
			continue
		}
		checked++
		if got != want {
			t.Errorf("%s HELP = %q, catalog = %q", name, got, want)
		}
	}
	if checked == 0 {
		t.Fatal("metric HELP catalog contains no network fields")
	}
}

var metricHelpBenchmark string

func BenchmarkMetricFieldHelp(b *testing.B) {
	tests := []struct {
		name     string
		field    string
		format   string
		describe func(string) string
	}{
		{
			name:     "host_vmstat",
			field:    "nr_free_pages",
			format:   "/proc/vmstat %s",
			describe: hostVmstatHelp,
		},
		{
			name:     "cgroup_memory",
			field:    "active_anon",
			format:   "cgroup memory.stat %s",
			describe: cgroupMemoryStatHelp,
		},
		{
			name:     "memory_event",
			field:    "oom_kill",
			format:   "memory events %s",
			describe: memoryEventHelp,
		},
		{
			name:     "tcp_statistic",
			field:    "TcpExtTCPTimeouts",
			format:   "statistic %s.",
			describe: func(string) string { return netstatHelp("TcpExt_TCPTimeouts") },
		},
		{
			name:     "rdma",
			field:    "rx_packets",
			format:   "rdma device statistic %s.",
			describe: rdmaPortCounterHelp,
		},
	}
	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			b.Run("previous_format", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					metricHelpBenchmark = fmt.Sprintf(tt.format, tt.field)
				}
			})
			b.Run("field_definition", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					metricHelpBenchmark = tt.describe(tt.field)
				}
			})
		})
	}
}

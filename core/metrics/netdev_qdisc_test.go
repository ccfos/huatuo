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
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"

	"github.com/ccfos/huatuo/internal/qdisc"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestQdiscCollectorUpdate(t *testing.T) {
	originalConfig := configSnapshot()
	t.Cleanup(func() { Set(originalConfig) })
	testConfig := &Config{}
	testConfig.Qdisc.DeviceIncluded = `^eth[01]$`
	testConfig.Qdisc.DeviceExcluded = `^eth1$`
	Set(testConfig)

	attr, err := newQdiscCollector()
	if err != nil {
		t.Fatalf("create qdisc collector: %v", err)
	}
	collector, ok := attr.TracingData.(*qdiscCollector)
	if !ok {
		t.Fatalf("tracing data type = %T, want *qdiscCollector", attr.TracingData)
	}
	collector.readStats = func() ([]qdisc.Stats, error) {
		return []qdisc.Stats{
			{
				Netdev:       "eth0",
				Parent:       math.MaxUint32,
				Kind:         "fq_codel",
				Bytes:        1,
				Packets:      2,
				Drops:        3,
				Requeues:     4,
				Overlimits:   5,
				QueueLength:  6,
				BacklogBytes: 7,
			},
			{Netdev: "eth1", Parent: math.MaxUint32, Kind: "fq"},
			{Netdev: "eth0", Parent: 1, Kind: "fq"},
			{Netdev: "eth0", Parent: math.MaxUint32, Kind: "noqueue"},
			{Netdev: "lo", Parent: math.MaxUint32, Kind: "fq"},
		}, nil
	}

	metrics, err := collector.Update()
	if err != nil {
		t.Fatalf("update qdisc metrics: %v", err)
	}
	want := []qdiscMetric{
		{Name: "bytes_total", Value: 1, Device: "eth0", Kind: "fq_codel"},
		{Name: "packets_total", Value: 2, Device: "eth0", Kind: "fq_codel"},
		{Name: "drops_total", Value: 3, Device: "eth0", Kind: "fq_codel"},
		{Name: "requeues_total", Value: 4, Device: "eth0", Kind: "fq_codel"},
		{Name: "overlimits_total", Value: 5, Device: "eth0", Kind: "fq_codel"},
		{Name: "current_queue_length", Value: 6, Device: "eth0", Kind: "fq_codel"},
		{Name: "backlog", Value: 7, Device: "eth0", Kind: "fq_codel"},
	}
	if diff := cmp.Diff(want, summarizeQdiscMetrics(metrics)); diff != "" {
		t.Fatalf("qdisc metrics mismatch (-want +got):\n%s", diff)
	}
}

func TestQdiscCollectorUpdateReadError(t *testing.T) {
	wantErr := errors.New("netlink unavailable")
	collector := &qdiscCollector{
		readStats: func() ([]qdisc.Stats, error) { return nil, wantErr },
	}

	_, err := collector.Update()
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want wrapping %v", err, wantErr)
	}
}

func TestNewQdiscCollectorRejectsInvalidDeviceFilter(t *testing.T) {
	originalConfig := configSnapshot()
	t.Cleanup(func() { Set(originalConfig) })
	testConfig := &Config{}
	testConfig.Qdisc.DeviceIncluded = "["
	Set(testConfig)

	_, err := newQdiscCollector()
	if err == nil || !strings.Contains(err.Error(), "qdisc device filter") {
		t.Fatalf("error = %v, want invalid qdisc device filter", err)
	}
}

func BenchmarkQdiscCollectorUpdate(b *testing.B) {
	stats := make([]qdisc.Stats, 128)
	for i := range stats {
		stats[i] = qdisc.Stats{
			Netdev:       "eth0",
			Parent:       math.MaxUint32,
			Kind:         "fq_codel",
			Bytes:        1_024,
			Packets:      128,
			Drops:        1,
			QueueLength:  2,
			BacklogBytes: 4_096,
		}
	}
	collector := &qdiscCollector{
		readStats: func() ([]qdisc.Stats, error) { return stats, nil },
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, err := collector.Update(); err != nil {
			b.Fatalf("update qdisc metrics: %v", err)
		}
	}
}

type qdiscMetric struct {
	Name   string
	Value  float64
	Device string
	Kind   string
}

func summarizeQdiscMetrics(metrics []*metric.Data) []qdiscMetric {
	summary := make([]qdiscMetric, 0, len(metrics))
	for _, data := range metrics {
		labels := data.Labels()
		summary = append(summary, qdiscMetric{
			Name:   data.Name(),
			Value:  data.Value,
			Device: labels["device"],
			Kind:   labels["kind"],
		})
	}
	return summary
}

func setupIPv6Proc(t testing.TB, pid int, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "proc", fmt.Sprint(pid), "net", "dev_snmp6")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := filepath.Dir(procfs.DefaultPath())
	t.Cleanup(func() { procfs.RootPrefix(old) })
	procfs.RootPrefix(root)
	return dir
}

func TestNetdevIPv6HostAndDeviceFilters(t *testing.T) {
	setupIPv6Proc(t, 1, map[string]string{
		"eth0": "ifIndex 2\nIp6ReasmTimeout 60\nIp6InDiscards 7\nIcmp6InErrors 0\n",
		"lo":   "ifIndex 1\nIp6InDiscards 3\n",
	})
	filter, err := matcher.NewValueMatcher("eth0", "")
	if err != nil {
		t.Fatal(err)
	}
	data, err := (&netdevIPv6Collector{}).namespaceStats(nil, filter)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 2 {
		t.Fatalf("metrics=%d want 2", len(data))
	}
	values := map[string]float64{}
	for _, d := range data {
		if d.Type() != metric.MetricTypeCounter || d.Labels()["device"] != "eth0" {
			t.Fatalf("unexpected metric %+v", d)
		}
		values[d.Name()] = d.Value
	}
	if values["Ip6InDiscards_total"] != 7 || values["Icmp6InErrors_total"] != 0 || len(values) != 2 {
		t.Fatalf("values=%v", values)
	}
	filter, err = matcher.NewValueMatcher("eth0", "eth0")
	if err != nil {
		t.Fatal(err)
	}
	data, err = (&netdevIPv6Collector{}).namespaceStats(nil, filter)
	if err != nil || len(data) != 0 {
		t.Fatalf("excluded device: %v %v", data, err)
	}
}

func ipTestContainer() *pod.Container {
	return &pod.Container{
		ID:       "container-test",
		InitPid:  42,
		Hostname: "pod-test",
		Name:     "app",
		Type:     pod.ContainerTypeNormal,
		Labels:   map[string]any{observation.FieldContainerNamespace: "test-ns"},
	}
}

func TestNetdevIPv6ContainerNamespace(t *testing.T) {
	setupIPv6Proc(t, 42, map[string]string{"eth0": "ifIndex 2\nIp6OutNoRoutes 9\n"})
	filter, err := matcher.NewValueMatcher("", "")
	if err != nil {
		t.Fatal(err)
	}
	container := ipTestContainer()
	data, err := (&netdevIPv6Collector{}).namespaceStats(container, filter)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 1 || data[0].Name() != "container_Ip6OutNoRoutes_total" || data[0].Value != 9 {
		t.Fatalf("container metrics=%v", data)
	}
	labels := data[0].Labels()
	if labels["container_hostname"] != "pod-test" || labels["container_namespace"] != "test-ns" {
		t.Fatalf("labels=%v", labels)
	}
}

func TestNetdevIPv6UnavailableAndMalformed(t *testing.T) {
	dir := setupIPv6Proc(t, 1, map[string]string{})
	if _, err := newNetdevIPv6Collector(); err != nil {
		t.Fatalf("empty supported directory: %v", err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := newNetdevIPv6Collector(); !errors.Is(err, types.ErrNotSupported) {
		t.Fatalf("unsupported=%v", err)
	}
	filter, err := matcher.NewValueMatcher("", "")
	if err != nil {
		t.Fatal(err)
	}
	data, err := (&netdevIPv6Collector{}).namespaceStats(nil, filter)
	if err != nil || len(data) != 0 {
		t.Fatalf("IPv6 disabled: %v %v", data, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "eth0"), []byte("Ip6InDiscards invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (&netdevIPv6Collector{}).namespaceStats(nil, filter); err == nil {
		t.Fatal("invalid counter was silently accepted")
	}
}

func BenchmarkNetdevIPv6Namespace(b *testing.B) {
	files := map[string]string{}
	for i := range 32 {
		files[fmt.Sprintf("eth%d", i)] = "ifIndex 2\nIp6InReceives 123\nIp6InDiscards 7\nIcmp6InErrors 0\n"
	}
	setupIPv6Proc(b, 1, files)
	filter, err := matcher.NewValueMatcher("", "")
	if err != nil {
		b.Fatal(err)
	}
	c := &netdevIPv6Collector{}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := c.namespaceStats(nil, filter); err != nil {
			b.Fatal(err)
		}
	}
}

func TestNetdevIPv6DisappearingDevice(t *testing.T) {
	dir := setupIPv6Proc(t, 1, map[string]string{"lo": "Ip6InReceives 17\n"})
	// Simulate an entry visible to ReadDir that returns ENOENT on open.
	if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "a0")); err != nil {
		t.Fatal(err)
	}
	collector := &netdevIPv6Collector{}
	for _, excluded := range []string{"", "^a0$"} {
		filter, err := matcher.NewValueMatcher("", excluded)
		if err != nil {
			t.Fatal(err)
		}
		data, err := collector.namespaceStats(nil, filter)
		if excluded == "" && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing interface must report partial failure: %v", err)
		}
		if excluded != "" && err != nil {
			t.Fatalf("excluded interface was opened: %v", err)
		}
		if len(data) != 1 || data[0].Value != 17 || data[0].Labels()["device"] != "lo" {
			t.Fatalf("healthy interface lost: %v", data)
		}
	}
}

func TestNetdevIPv6BoundedFiles(t *testing.T) {
	// Keep the low process limit local to this test.
	const child = "HUATUO_TEST_NETDEV_LOW_FD"
	if os.Getenv(child) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNetdevIPv6BoundedFiles$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("low FD collector: %v\n%s", err, out)
		}
		return
	}
	files := make(map[string]string)
	for i := range 128 {
		files[fmt.Sprintf("eth%d", i)] = "Ip6InReceives 1\n"
	}
	setupIPv6Proc(t, 1, files)
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	limit.Cur = min(limit.Cur, 32)
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	for included, want := range map[string]int{"": len(files), "^eth99$": 1} {
		filter, err := matcher.NewValueMatcher(included, "")
		if err != nil {
			t.Fatal(err)
		}
		data, err := (&netdevIPv6Collector{}).namespaceStats(nil, filter)
		if err != nil || len(data) != want {
			t.Fatalf("include %q: %d of %d metrics, err=%v", included, len(data), want, err)
		}
	}
}

const ipv4SNMP = "Ip: Forwarding DefaultTTL InReceives ReasmTimeout OutNoRoutes\n" +
	"Ip: 2 64 23 60 0\n" +
	"Icmp: InMsgs OutErrors\nIcmp: 3 1\n" +
	"IcmpMsg: InType3\nIcmpMsg: 2\n" +
	"Tcp: MaxConn ActiveOpens\nTcp: -1 17\n"

func setupIPv4Proc(t testing.TB, pid int) string {
	t.Helper()
	dir := setupIPv6Proc(t, pid, nil)
	path := filepath.Join(filepath.Dir(dir), "snmp")
	if err := os.WriteFile(path, []byte(ipv4SNMP), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNetdevIPv4Namespace(t *testing.T) {
	path := setupIPv4Proc(t, 1)
	if _, err := newNetdevIPv4Collector(); err != nil {
		t.Fatal(err)
	}
	c := &netdevIPv4Collector{}
	data, err := c.namespaceStats(nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, sample := range data {
		if _, hasDevice := sample.Labels()["device"]; hasDevice || sample.Type() != metric.MetricTypeCounter {
			t.Fatalf("unexpected IPv4 metric: %+v", sample)
		}
		got[sample.Name()] = sample.Value
	}
	want := map[string]float64{
		"IpInReceives_total":   23,
		"IpOutNoRoutes_total":  0,
		"IcmpInMsgs_total":     3,
		"IcmpOutErrors_total":  1,
		"IcmpMsgInType3_total": 2,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("IPv4 (-want +got): %s", diff)
	}
	tcp, err := parseNetStat(path, "Tcp", "TcpExt")
	if err != nil || len(tcp) != 1 || tcp["Tcp"]["ActiveOpens"] != "17" {
		t.Fatalf("existing TCP selection: %v, %v", tcp, err)
	}
	for _, malformed := range []string{"Ip: InReceives\n", "Ip: InReceives\nIcmp: 7\n", "Ip: InReceives\nIp: 2 3\n", "Ip: InReceives\nIp: nope\n"} {
		if err := os.WriteFile(path, []byte(malformed), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.namespaceStats(nil); err == nil {
			t.Fatalf("accepted malformed SNMP pair %q", malformed)
		}
	}
}

func TestNetdevIPv4ContainerNamespace(t *testing.T) {
	setupIPv4Proc(t, 42)
	container := ipTestContainer()
	data, err := (&netdevIPv4Collector{}).namespaceStats(container)
	if err != nil || len(data) != 5 {
		t.Fatalf("container IPv4 counters: %v, %v", data, err)
	}
	for _, sample := range data {
		if !strings.HasPrefix(sample.Name(), "container_") || sample.Labels()["container_hostname"] != "pod-test" {
			t.Fatalf("container metadata: %s %v", sample.Name(), sample.Labels())
		}
	}
}

func BenchmarkNetdevIPv4Namespace(b *testing.B) {
	setupIPv4Proc(b, 1)
	c := &netdevIPv4Collector{}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := c.namespaceStats(nil); err != nil {
			b.Fatal(err)
		}
	}
}

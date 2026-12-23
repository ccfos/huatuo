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
	"strconv"

	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"

	"github.com/vishvananda/netlink"
)

// RDMA counter names and units are driver-defined; data counters can use four-octet units.
var rdmaPortCounterFieldHelp = map[string]string{
	"port_rcv_data":     "cumulative RDMA data received on the port in units of four octets.",
	"port_rcv_packets":  "cumulative RDMA data packets received on the port.",
	"port_xmit_data":    "cumulative RDMA data transmitted on the port in units of four octets.",
	"port_xmit_packets": "cumulative RDMA data packets transmitted on the port.",
	"rx_bytes":          "cumulative RDMA bytes received on the port, as reported by the driver.",
	"rx_packets":        "cumulative RDMA packets received on the port, as reported by the driver.",
	"tx_bytes":          "cumulative RDMA bytes transmitted on the port, as reported by the driver.",
	"tx_packets":        "cumulative RDMA packets transmitted on the port, as reported by the driver.",
}

func init() {
	tracing.RegisterEventTracing("netdev_rdma_link", newRdmaLink)
}

type rdmaLink struct {
	rdmaList []*netlink.RdmaLink
}

func newRdmaLink() (*tracing.EventTracingAttr, error) {
	lists, err := netlink.RdmaLinkList()
	if err != nil {
		return nil, err
	}

	return &tracing.EventTracingAttr{
		TracingData: &rdmaLink{rdmaList: lists},
		Flag:        tracing.FlagMetric,
	}, nil
}

func (r *rdmaLink) Update() ([]*metric.Data, error) {
	var data []*metric.Data

	for _, rdma := range r.rdmaList {
		stats, err := netlink.RdmaStatistic(rdma)
		if err != nil {
			continue
		}
		data = append(data, rdmaPortMetrics(rdma, stats)...)
	}

	return data, nil
}

// rdmaPortMetrics converts one device's per-port counters into metric series.
// RdmaStatistic returns one entry per port, so the port index is part of the
// series identity: without it, two ports on the same device emit the same
// metric name and labels, and one port's values overwrite the other.
func rdmaPortMetrics(rdma *netlink.RdmaLink, stats *netlink.RdmaDeviceStatistic) []*metric.Data {
	var data []*metric.Data

	for _, port := range stats.RdmaPortStatistics {
		tags := map[string]string{
			"device":    rdma.Attrs.Name,
			"nodeguid":  rdma.Attrs.NodeGuid,
			"index":     strconv.FormatUint(uint64(rdma.Attrs.Index), 10),
			"num_ports": strconv.FormatUint(uint64(rdma.Attrs.NumPorts), 10),
			"port":      strconv.FormatUint(uint64(port.PortIndex), 10),
		}

		for name, value := range port.Statistics {
			data = append(data, metric.NewCounterData(name, float64(value),
				rdmaPortCounterHelp(name), tags))
		}
	}

	return data
}

func rdmaPortCounterHelp(field string) string {
	if help, ok := rdmaPortCounterFieldHelp[field]; ok {
		return help
	}
	return fmt.Sprintf("RDMA port counter %s; raw cumulative value, driver-defined units and resets.", field)
}

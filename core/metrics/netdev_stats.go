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

// ref: https://github.com/prometheus/node_exporter/tree/master/collector
//	- netdev_common.go
//	- netdev_linuxt.go

import (
	"fmt"
	"os"
	"strconv"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"

	"github.com/jsimonetti/rtnetlink"
	"github.com/mdlayher/netlink"
)

var netdevFieldHelp = map[string]string{
	"receive_bytes":             "cumulative bytes received by the network device.",
	"receive_compressed":        "cumulative compressed packets received by the network device.",
	"receive_crc_errors":        "cumulative network-device receive CRC errors.",
	"receive_dropped":           "cumulative receive packets dropped or missed by the network device.",
	"receive_errors":            "cumulative network-device receive errors.",
	"receive_fifo_errors":       "cumulative network-device receive FIFO errors.",
	"receive_frame_errors":      "cumulative receive length, overrun, CRC and frame-alignment errors, matching the proc frame aggregate.",
	"receive_length_errors":     "cumulative network-device receive frame-length errors.",
	"receive_missed_errors":     "cumulative receive packets missed because of insufficient device resources.",
	"receive_multicast":         "cumulative multicast packets received by the network device.",
	"receive_nohandler":         "cumulative receive packets dropped because no protocol handler was available.",
	"receive_over_errors":       "cumulative network-device receive buffer-overrun errors.",
	"receive_packets":           "cumulative packets received by the network device.",
	"transmit_aborted_errors":   "cumulative network-device aborted-transmission errors.",
	"transmit_bytes":            "cumulative bytes transmitted by the network device.",
	"transmit_carrier_errors":   "cumulative transmit carrier, abort, window and heartbeat errors, matching the proc carrier aggregate.",
	"transmit_collisions":       "cumulative network-device transmit collisions.",
	"transmit_compressed":       "cumulative compressed packets transmitted by the network device.",
	"transmit_dropped":          "cumulative network-device transmit packet drops.",
	"transmit_errors":           "cumulative network-device transmit errors.",
	"transmit_fifo_errors":      "cumulative network-device transmit FIFO errors.",
	"transmit_heartbeat_errors": "cumulative network-device transmit heartbeat errors.",
	"transmit_packets":          "cumulative packets transmitted by the network device.",
	"transmit_window_errors":    "cumulative network-device late-collision window errors.",
}

type (
	netdevStats     map[string]map[string]uint64
	netdevCollector struct{}
)

func init() {
	tracing.RegisterEventTracing("netdev", newNetdevCollector)
}

func newNetdevCollector() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &netdevCollector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func (c *netdevCollector) Update() ([]*metric.Data, error) {
	// normal containers
	containers, err := pod.NormalContainers()
	if err != nil {
		return nil, fmt.Errorf("GetNormalContainers: %w", err)
	}

	// support the empty container
	if containers == nil {
		containers = make(map[string]*pod.Container)
	}

	// append host into containers
	containers[""] = nil

	var metrics []*metric.Data
	for _, container := range containers {
		devStats, err := c.getStats(container)
		if err != nil {
			return nil, fmt.Errorf("couldn't get netdev statistic for container %v: %w", container, err)
		}

		for dev, stats := range devStats {
			for key, val := range stats {
				tags := map[string]string{"device": dev}
				if container != nil {
					metrics = append(metrics,
						metric.NewContainerCounterData(container, key+"_total", float64(val), netdevFieldHelp[key], tags))
				} else {
					metrics = append(metrics,
						metric.NewCounterData(key+"_total", float64(val), netdevFieldHelp[key], tags))
				}
			}
		}
	}

	return metrics, nil
}

func (c *netdevCollector) getStats(container *pod.Container) (netdevStats, error) {
	cfg := configSnapshot()
	f, err := matcher.NewValueMatcher(cfg.NetdevStats.DeviceIncluded, cfg.NetdevStats.DeviceExcluded)
	if err != nil {
		return nil, fmt.Errorf("netdev device filter: %w", err)
	}

	if cfg.NetdevStats.EnableNetlink {
		return c.netlinkStats(container, f)
	}
	return c.procStats(container, f)
}

func (c *netdevCollector) netlinkStats(container *pod.Container, f *matcher.ValueMatcher) (netdevStats, error) {
	pid := container.InitPidOrInitnsPid()
	path := procfs.Path(strconv.Itoa(pid), "ns/net")

	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	conn, err := rtnetlink.Dial(&netlink.Config{NetNS: int(file.Fd())})
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	links, err := conn.Link.List()
	if err != nil {
		return nil, err
	}

	return netdevStatsFromNetlink(links, f), nil
}

func netdevStatsFromNetlink(links []rtnetlink.LinkMessage, f *matcher.ValueMatcher) netdevStats {
	metrics := netdevStats{}
	for _, msg := range links {
		if msg.Attributes == nil {
			log.Debug("No netlink attributes, skipping")
			continue
		}
		name := msg.Attributes.Name
		stats := msg.Attributes.Stats64
		if stats32 := msg.Attributes.Stats; stats == nil && stats32 != nil {
			stats = &rtnetlink.LinkStats64{
				RXPackets:          uint64(stats32.RXPackets),
				TXPackets:          uint64(stats32.TXPackets),
				RXBytes:            uint64(stats32.RXBytes),
				TXBytes:            uint64(stats32.TXBytes),
				RXErrors:           uint64(stats32.RXErrors),
				TXErrors:           uint64(stats32.TXErrors),
				RXDropped:          uint64(stats32.RXDropped),
				TXDropped:          uint64(stats32.TXDropped),
				Multicast:          uint64(stats32.Multicast),
				Collisions:         uint64(stats32.Collisions),
				RXLengthErrors:     uint64(stats32.RXLengthErrors),
				RXOverErrors:       uint64(stats32.RXOverErrors),
				RXCRCErrors:        uint64(stats32.RXCRCErrors),
				RXFrameErrors:      uint64(stats32.RXFrameErrors),
				RXFIFOErrors:       uint64(stats32.RXFIFOErrors),
				RXMissedErrors:     uint64(stats32.RXMissedErrors),
				TXAbortedErrors:    uint64(stats32.TXAbortedErrors),
				TXCarrierErrors:    uint64(stats32.TXCarrierErrors),
				TXFIFOErrors:       uint64(stats32.TXFIFOErrors),
				TXHeartbeatErrors:  uint64(stats32.TXHeartbeatErrors),
				TXWindowErrors:     uint64(stats32.TXWindowErrors),
				RXCompressed:       uint64(stats32.RXCompressed),
				TXCompressed:       uint64(stats32.TXCompressed),
				RXNoHandler:        uint64(stats32.RXNoHandler),
				RXOtherhostDropped: 0,
			}
		}
		if !f.Match(name) {
			log.Debugf("Ignoring device: %s", name)
			continue
		}

		// Make sure we don't panic when accessing `stats` attributes below.
		if stats == nil {
			log.Debug("No netlink stats, skipping")
			continue
		}

		// Match the proc aggregates so switching backends preserves metric meaning.
		// https://github.com/torvalds/linux/blob/v6.6/net/core/net-procfs.c#L72-L92
		metrics[name] = map[string]uint64{
			"receive_packets":     stats.RXPackets,
			"receive_bytes":       stats.RXBytes,
			"receive_dropped":     stats.RXDropped + stats.RXMissedErrors,
			"receive_errors":      stats.RXErrors,
			"receive_multicast":   stats.Multicast,
			"transmit_collisions": stats.Collisions,
			"transmit_packets":    stats.TXPackets,
			"transmit_bytes":      stats.TXBytes,
			"transmit_dropped":    stats.TXDropped,
			"transmit_errors":     stats.TXErrors,

			// Receive errors include the proc frame aggregate.
			"receive_length_errors": stats.RXLengthErrors,
			"receive_over_errors":   stats.RXOverErrors,
			"receive_crc_errors":    stats.RXCRCErrors,
			"receive_frame_errors": stats.RXLengthErrors + stats.RXOverErrors +
				stats.RXCRCErrors + stats.RXFrameErrors,
			"receive_fifo_errors":   stats.RXFIFOErrors,
			"receive_missed_errors": stats.RXMissedErrors,

			// Transmit errors include the proc carrier aggregate.
			"transmit_aborted_errors": stats.TXAbortedErrors,
			"transmit_carrier_errors": stats.TXCarrierErrors + stats.TXAbortedErrors +
				stats.TXWindowErrors + stats.TXHeartbeatErrors,
			"transmit_fifo_errors":      stats.TXFIFOErrors,
			"transmit_heartbeat_errors": stats.TXHeartbeatErrors,
			"transmit_window_errors":    stats.TXWindowErrors,

			// for cslip etc
			"receive_compressed":  stats.RXCompressed,
			"transmit_compressed": stats.TXCompressed,
			"receive_nohandler":   stats.RXNoHandler,
		}
	}

	return metrics
}

func (c *netdevCollector) procStats(container *pod.Container, f *matcher.ValueMatcher) (netdevStats, error) {
	pid := container.InitPidOrInitnsPid()

	fs, err := procfs.NewProc(pid)
	if err != nil {
		return nil, fmt.Errorf("failed to open procfs: %w", err)
	}

	netdev, err := fs.NetDev()
	if err != nil {
		return nil, fmt.Errorf("failed to parse /proc/[%d]/net/dev: %w", pid, err)
	}

	metrics := netdevStats{}
	for name := range netdev {
		stats := netdev[name]
		if !f.Match(name) {
			log.Debugf("Ignoring device: %s", name)
			continue
		}

		metrics[name] = map[string]uint64{
			"receive_bytes":           stats.RxBytes,
			"receive_packets":         stats.RxPackets,
			"receive_errors":          stats.RxErrors,
			"receive_dropped":         stats.RxDropped,
			"receive_fifo_errors":     stats.RxFIFO,
			"receive_frame_errors":    stats.RxFrame,
			"receive_compressed":      stats.RxCompressed,
			"receive_multicast":       stats.RxMulticast,
			"transmit_bytes":          stats.TxBytes,
			"transmit_packets":        stats.TxPackets,
			"transmit_errors":         stats.TxErrors,
			"transmit_dropped":        stats.TxDropped,
			"transmit_fifo_errors":    stats.TxFIFO,
			"transmit_collisions":     stats.TxCollisions,
			"transmit_carrier_errors": stats.TxCarrier,
			"transmit_compressed":     stats.TxCompressed,
		}
	}

	return metrics, nil
}

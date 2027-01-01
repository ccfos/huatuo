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
//	- netstat_linux.go

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
)

type netstatCollector struct{}

// TcpExt also contains ARP and IP counters; its prefix does not identify the protocol.
// https://www.kernel.org/doc/html/v6.6/networking/snmp_counter.html
var netstatFieldHelp = map[string]string{
	"TcpExt_ArpFilter":                 "cumulative ARP reply suppressions when the reply route uses a different interface.",
	"TcpExt_BusyPollRxPackets":         "cumulative packets received through busy polling.",
	"TcpExt_DelayedACKLocked":          "cumulative delayed-ACK timer events deferred because the socket was locked.",
	"TcpExt_DelayedACKLost":            "cumulative duplicate segments received below the next expected sequence number.",
	"TcpExt_DelayedACKs":               "cumulative delayed ACK timer expirations that trigger an ACK.",
	"TcpExt_EmbryonicRsts":             "cumulative connection requests reset while in SYN-RECEIVED.",
	"TcpExt_IPReversePathFilter":       "cumulative IP packets rejected by reverse-path filtering.",
	"TcpExt_ListenDrops":               "cumulative packets dropped by TCP listening sockets.",
	"TcpExt_ListenOverflows":           "cumulative listening accept-queue overflows.",
	"TcpExt_LockDroppedIcmps":          "cumulative ICMP messages discarded because the socket was locked.",
	"TcpExt_OfoPruned":                 "cumulative out-of-order queue discard attempts under receive-memory pressure.",
	"TcpExt_OutOfWindowIcmps":          "cumulative ICMP errors rejected because the quoted sequence was outside the send window.",
	"TcpExt_PAWSActive":                "cumulative PAWS timestamp rejections in SYN-SENT.",
	"TcpExt_PAWSEstab":                 "cumulative PAWS timestamp rejections outside SYN-SENT.",
	"TcpExt_PFMemallocDrop":            "cumulative packets dropped because reserve memory could not be used by the socket.",
	"TcpExt_PruneCalled":               "cumulative receive-memory pruning attempts.",
	"TcpExt_RcvPruned":                 "cumulative receive-memory reclaim attempts that left the socket over its limit.",
	"TcpExt_SyncookiesFailed":          "cumulative invalid SYN cookies received.",
	"TcpExt_SyncookiesRecv":            "cumulative valid SYN cookies received.",
	"TcpExt_SyncookiesSent":            "cumulative SYN cookies sent.",
	"TcpExt_TCPACKSkippedChallenge":    "cumulative challenge ACKs suppressed by ACK rate limiting.",
	"TcpExt_TCPACKSkippedFinWait2":     "cumulative ACKs suppressed in FIN-WAIT-2 by ACK rate limiting.",
	"TcpExt_TCPACKSkippedPAWS":         "cumulative ACKs suppressed after timestamp validation failures.",
	"TcpExt_TCPACKSkippedSeq":          "cumulative ACKs suppressed for invalid sequence numbers.",
	"TcpExt_TCPACKSkippedSynRecv":      "cumulative ACKs suppressed in SYN-RECEIVED by ACK rate limiting.",
	"TcpExt_TCPACKSkippedTimeWait":     "cumulative ACKs suppressed in TIME-WAIT by ACK rate limiting.",
	"TcpExt_TCPAbortFailed":            "cumulative attempts to send an aborting reset that failed.",
	"TcpExt_TCPAbortOnClose":           "cumulative connections aborted on close with unread data.",
	"TcpExt_TCPAbortOnData":            "cumulative TCP aborts due to zero SO_LINGER or data arriving after receive shutdown.",
	"TcpExt_TCPAbortOnLinger":          "cumulative FIN-WAIT-2 connections aborted by TCP_LINGER2 policy.",
	"TcpExt_TCPAbortOnMemory":          "cumulative TCP aborts due to orphan-socket memory or count limits.",
	"TcpExt_TCPAbortOnTimeout":         "cumulative TCP connections aborted after timer or retry limits.",
	"TcpExt_TCPAckCompressed":          "cumulative ACKs suppressed by ACK compression.",
	"TcpExt_TCPAutoCorking":            "cumulative TCP auto-corking events that defer small-packet transmission.",
	"TcpExt_TCPBacklogDrop":            "cumulative packets dropped because a socket backlog was full.",
	"TcpExt_TCPChallengeACK":           "cumulative challenge ACKs sent.",
	"TcpExt_TCPDSACKIgnoredNoUndo":     "cumulative invalid DSACK blocks ignored without an undo marker.",
	"TcpExt_TCPDSACKIgnoredOld":        "cumulative invalid DSACK blocks ignored while an undo marker was set.",
	"TcpExt_TCPDSACKOfoRecv":           "cumulative DSACK blocks received for out-of-order duplicate data.",
	"TcpExt_TCPDSACKOfoSent":           "cumulative DSACKs sent for out-of-order duplicate data.",
	"TcpExt_TCPDSACKOldSent":           "cumulative DSACKs sent for duplicate data below the receive sequence.",
	"TcpExt_TCPDSACKRecv":              "cumulative DSACK blocks received for already acknowledged duplicate data.",
	"TcpExt_TCPDSACKUndo":              "cumulative congestion-window reductions undone using DSACK.",
	"TcpExt_TCPDeferAcceptDrop":        "cumulative ACKs dropped while deferred accept waited for data.",
	"TcpExt_TCPDelivered":              "cumulative data packets reported delivered by ACK or SACK.",
	"TcpExt_TCPDeliveredCE":            "cumulative delivered data packets reported with ECN congestion experienced.",
	"TcpExt_TCPFastOpenActive":         "cumulative successful active TCP Fast Open operations.",
	"TcpExt_TCPFastOpenActiveFail":     "cumulative failed active TCP Fast Open operations.",
	"TcpExt_TCPFastOpenBlackhole":      "cumulative active Fast Open disablements after suspected black holes.",
	"TcpExt_TCPFastOpenCookieReqd":     "cumulative client requests for a TCP Fast Open cookie received by the server.",
	"TcpExt_TCPFastOpenListenOverflow": "cumulative TCP Fast Open listen-queue overflows.",
	"TcpExt_TCPFastOpenPassive":        "cumulative successful passive TCP Fast Open operations.",
	"TcpExt_TCPFastOpenPassiveFail":    "cumulative failed passive TCP Fast Open operations.",
	"TcpExt_TCPFastRetrans":            "cumulative queued TCP segments retransmitted outside the Loss congestion-control state.",
	"TcpExt_TCPFromZeroWindowAdv":      "cumulative advertised receive-window transitions from zero.",
	"TcpExt_TCPFullUndo":               "cumulative congestion-window reductions fully undone.",
	"TcpExt_TCPHPAcks":                 "cumulative ACKs processed through the TCP header-prediction fast path.",
	"TcpExt_TCPHPHits":                 "cumulative data packets processed through the TCP header-prediction fast path.",
	"TcpExt_TCPHystartDelayCwnd":       "cumulative congestion-window sizes at HyStart delay detections; unit: segments (sum, not current window size).",
	"TcpExt_TCPHystartDelayDetect":     "cumulative HyStart delay-based congestion detections.",
	"TcpExt_TCPHystartTrainCwnd":       "cumulative congestion-window sizes at HyStart ACK-train detections; unit: segments (sum, not current window size).",
	"TcpExt_TCPHystartTrainDetect":     "cumulative HyStart ACK-train congestion detections.",
	"TcpExt_TCPKeepAlive":              "cumulative TCP keepalive probes sent.",
	"TcpExt_TCPLossFailures":           "cumulative first retransmission timeouts in the Loss congestion-control state.",
	"TcpExt_TCPLossProbeRecovery":      "cumulative tail-loss probes that recovered a loss.",
	"TcpExt_TCPLossProbes":             "cumulative tail-loss probes sent.",
	"TcpExt_TCPLossUndo":               "cumulative loss-state congestion-window reductions undone.",
	"TcpExt_TCPLostRetransmit":         "cumulative retransmitted packets considered lost again.",
	"TcpExt_TCPMD5Failure":             "cumulative TCP segments rejected because MD5 validation failed.",
	"TcpExt_TCPMD5NotFound":            "cumulative TCP segments rejected because a required MD5 signature was missing.",
	"TcpExt_TCPMD5Unexpected":          "cumulative TCP segments rejected because an unexpected MD5 signature was present.",
	"TcpExt_TCPMTUPFail":               "cumulative failed TCP MTU probes.",
	"TcpExt_TCPMTUPSuccess":            "cumulative successful TCP MTU probes.",
	"TcpExt_TCPMemoryPressures":        "cumulative TCP entries into memory-pressure state.",
	"TcpExt_TCPMemoryPressuresChrono":  "cumulative time TCP spent under memory pressure in milliseconds.",
	"TcpExt_TCPMinTTLDrop":             "cumulative TCP packets dropped because their TTL was below the socket minimum.",
	"TcpExt_TCPOFODrop":                "cumulative out-of-order packets dropped because of receive-memory limits.",
	"TcpExt_TCPOFOMerge":               "cumulative out-of-order packets merged with existing queued data.",
	"TcpExt_TCPOFOQueue":               "cumulative packets added to the out-of-order receive queue.",
	"TcpExt_TCPOrigDataSent":           "cumulative original TCP data segments sent, excluding retransmissions.",
	"TcpExt_TCPPartialUndo":            "cumulative congestion-window reductions partially undone.",
	"TcpExt_TCPPureAcks":               "cumulative pure ACKs processed outside the header-prediction fast path.",
	"TcpExt_TCPRcvCoalesce":            "cumulative TCP receive socket buffers coalesced, excluding GRO coalescing.",
	"TcpExt_TCPRcvCollapsed":           "cumulative socket buffers freed by TCP receive-queue or out-of-order queue collapse.",
	"TcpExt_TCPRenoFailures":           "cumulative first TCP timeouts in Disorder or with duplicate ACKs, with SACK disabled.",
	"TcpExt_TCPRenoRecovery":           "cumulative Reno fast-recovery entries.",
	"TcpExt_TCPRenoRecoveryFail":       "cumulative first retransmission timeouts during Reno recovery.",
	"TcpExt_TCPRenoReorder":            "cumulative packet reordering detections using Reno duplicate ACKs.",
	"TcpExt_TCPReqQFullDoCookies":      "cumulative SYN-flood handling events that select SYN cookies, including forced-cookie mode.",
	"TcpExt_TCPReqQFullDrop":           "cumulative connection requests dropped because the SYN queue was full.",
	"TcpExt_TCPRetransFail":            "cumulative TCP retransmission attempts that failed locally.",
	"TcpExt_TCPSACKDiscard":            "cumulative invalid SACK blocks discarded, excluding blocks ignored after ACK reordering.",
	"TcpExt_TCPSACKReneging":           "cumulative detections that a receiver discarded previously SACKed data.",
	"TcpExt_TCPSACKReorder":            "cumulative packet reordering detections using SACK.",
	"TcpExt_TCPSYNChallenge":           "cumulative SYN-triggered challenge ACK requests, including requests later rate-limited.",
	"TcpExt_TCPSackFailures":           "cumulative first TCP timeouts in Disorder or with SACKed data, with SACK enabled.",
	"TcpExt_TCPSackMerged":             "cumulative socket-buffer merges during SACK processing.",
	"TcpExt_TCPSackRecovery":           "cumulative SACK fast-recovery entries.",
	"TcpExt_TCPSackRecoveryFail":       "cumulative first retransmission timeouts during SACK recovery.",
	"TcpExt_TCPSackShiftFallback":      "cumulative SACK shift or merge operations that fell back to regular processing.",
	"TcpExt_TCPSackShifted":            "cumulative socket-buffer shifts during SACK processing.",
	"TcpExt_TCPSlowStartRetrans":       "cumulative queued TCP segments retransmitted in the Loss congestion-control state.",
	"TcpExt_TCPSpuriousRTOs":           "cumulative spurious retransmission timeouts detected by F-RTO.",
	"TcpExt_TCPSpuriousRtxHostQueues":  "cumulative retransmissions avoided because packets remained in host queues.",
	"TcpExt_TCPSynRetrans":             "cumulative SYN or SYN-ACK segments retransmitted.",
	"TcpExt_TCPTSReorder":              "cumulative packet reordering detections using TCP timestamps.",
	"TcpExt_TCPTimeWaitOverflow":       "cumulative TCP TIME-WAIT allocations that failed or exceeded the limit.",
	"TcpExt_TCPTimeouts":               "cumulative TCP retransmission timeout events.",
	"TcpExt_TCPToZeroWindowAdv":        "cumulative advertised receive-window transitions to zero.",
	"TcpExt_TCPWantZeroWindowAdv":      "cumulative receive-window updates that wanted to advertise zero but could not.",
	"TcpExt_TCPWinProbe":               "cumulative TCP zero-window probes sent.",
	"TcpExt_TCPWqueueTooBig":           "cumulative retransmission-buffer splits refused because the write queue used too much memory.",
	"TcpExt_TW":                        "cumulative normal-timeout TCP TIME-WAIT accounting events; counting point depends on kernel version.",
	"TcpExt_TWKilled":                  "cumulative short-timeout TCP TIME-WAIT accounting events; counting point depends on kernel version.",
	"TcpExt_TWRecycled":                "cumulative TIME-WAIT sockets reused by a new connection.",
	"Tcp_ActiveOpens":                  "cumulative TCP active connection-open attempts; unit: connections.",
	"Tcp_AttemptFails":                 "cumulative failed TCP connection attempts; unit: connections.",
	"Tcp_CurrEstab":                    "current TCP connections in ESTABLISHED or CLOSE-WAIT.",
	"Tcp_EstabResets":                  "cumulative TCP connections reset from ESTABLISHED or CLOSE-WAIT; unit: connections.",
	"Tcp_InCsumErrors":                 "cumulative TCP segments with invalid checksums.",
	"Tcp_InErrs":                       "cumulative TCP segments received with errors.",
	"Tcp_InSegs":                       "cumulative TCP segments received after GRO aggregation, including erroneous segments.",
	"Tcp_MaxConn":                      "maximum TCP connections supported; -1 means a dynamic limit.",
	"Tcp_OutRsts":                      "cumulative TCP reset transmission attempts, including failed attempts.",
	"Tcp_OutSegs":                      "cumulative TCP segments sent, including control segments but excluding retransmissions; counts GSO segments.",
	"Tcp_PassiveOpens":                 "cumulative TCP passive connection-open attempts; unit: connections.",
	"Tcp_RetransSegs":                  "cumulative TCP segments retransmitted.",
	"Tcp_RtoAlgorithm":                 "TCP retransmission-timeout algorithm code: 1 other, 2 constant, 3 RSRE, 4 Van Jacobson.",
	"Tcp_RtoMax":                       "maximum TCP retransmission timeout in milliseconds.",
	"Tcp_RtoMin":                       "minimum TCP retransmission timeout in milliseconds.",
}

func init() {
	tracing.RegisterEventTracing("netstat", newNetstatCollector)
}

func newNetstatCollector() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &netstatCollector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func (c *netstatCollector) Update() ([]*metric.Data, error) {
	containers, err := pod.NormalContainers()
	if err != nil {
		return nil, err
	}

	// support the host metrics
	if containers == nil {
		containers = make(map[string]*pod.Container)
	}

	// append init namespace into containers
	containers[""] = nil

	cfg := configSnapshot()
	f, err := matcher.NewValueMatcher(cfg.Netstat.Included, cfg.Netstat.Excluded)
	if err != nil {
		return nil, fmt.Errorf("netstat filter: %w", err)
	}

	var metrics []*metric.Data
	for _, container := range containers {
		m, err := buildNetAndSnmpStat(container, f)
		if err != nil {
			log.Errorf("netstat/snmp metrics for container %v: %v", container, err)
			continue
		}
		metrics = append(metrics, m...)
	}
	log.Debugf("Updated netstat metrics by filter %v: %v", f, metrics)
	return metrics, nil
}

func buildNetAndSnmpStat(container *pod.Container, f *matcher.ValueMatcher) ([]*metric.Data, error) {
	pid := container.InitPidOrInitnsPid()

	netStats, err := parseNetStat(procfs.Path(strconv.Itoa(pid), "net", "netstat"))
	if err != nil {
		// Runtime metadata can outlive the container's process.
		if container != nil && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	snmpStats, err := parseNetStat(procfs.Path(strconv.Itoa(pid), "net", "snmp"))
	if err != nil {
		if container != nil && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	// Merge the results of snmpStats into netStats (collisions are possible, but
	// we know that the keys are always unique for the given use case).
	for k, v := range snmpStats {
		netStats[k] = v
	}

	var metrics []*metric.Data
	for protocol, protocolStats := range netStats {
		for name, value := range protocolStats {
			v, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return nil, err
			}

			key := protocol + "_" + name
			if !f.Match(key) {
				log.Debugf("Ignoring netstat metric %s", key)
				continue
			}

			if container != nil {
				metrics = append(metrics,
					metric.NewContainerGaugeData(container, key, v, netstatHelp(key), nil))
			} else {
				metrics = append(metrics,
					metric.NewGaugeData(key, v, netstatHelp(key), nil))
			}
		}
	}

	return metrics, nil
}

func parseNetStat(fileName string) (map[string]map[string]string, error) {
	file, err := os.Open(fileName)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var (
		stats   = map[string]map[string]string{}
		scanner = bufio.NewScanner(file)
	)

	for scanner.Scan() {
		nameParts := strings.Split(scanner.Text(), " ")

		// Guard against an empty or malformed header line (e.g. trailing
		// empty line in /proc/net/netstat) to avoid a slice-bounds panic on
		// nameParts[0][:len(nameParts[0])-1] when nameParts[0] is empty.
		if len(nameParts) == 0 || nameParts[0] == "" {
			continue
		}

		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("netstat: missing value line after header in %s", fileName)
		}
		valueParts := strings.Split(scanner.Text(), " ")

		// remove trailing ":"
		protocol := nameParts[0][:len(nameParts[0])-1]
		if protocol != "Tcp" && protocol != "TcpExt" {
			continue
		}

		stats[protocol] = map[string]string{}
		if len(nameParts) != len(valueParts) {
			return nil, fmt.Errorf("mismatch: %s:%s", fileName, protocol)
		}

		for i := 1; i < len(nameParts); i++ {
			stats[protocol][nameParts[i]] = valueParts[i]
		}
	}

	return stats, scanner.Err()
}

func netstatHelp(field string) string {
	if help, ok := netstatFieldHelp[field]; ok {
		return help
	}
	return fmt.Sprintf("network namespace statistic %s; raw value, kernel-defined units and accounting.", field)
}

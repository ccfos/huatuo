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

//go:build !didi

package pcapfilter

import (
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"testing"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/log"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	cbpf "golang.org/x/net/bpf"
	"golang.org/x/sys/unix"
)

var debug = flag.Bool("debug", false, "dump pcapfilter test program details")

const devlinkTrapReportSection = "raw_tracepoint/devlink_trap_report"

func TestMain(m *testing.M) {
	log.SetLevel("debug")

	if os.Getuid() == 0 {
		if err := bpf.Init(nil); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "initialize BPF resources: %v\n", err)
			os.Exit(1)
		}
	}

	os.Exit(m.Run())
}

func dumpPrograms(t *testing.T, spec *ebpf.CollectionSpec, prefix string) {
	if !*debug || spec == nil {
		return
	}

	for name, prog := range spec.Programs {
		t.Logf("========== %s: %s ==========", prefix, name)
		if prog == nil {
			t.Log("nil program")
			continue
		}

		t.Logf("Type: %v", prog.Type)
		t.Logf("Section: %s", prog.SectionName)
		t.Logf("Instructions:\n%s", prog.Instructions)
	}
}

func TestExcludeProgramSections(t *testing.T) {
	t.Parallel()

	spec := &ebpf.CollectionSpec{Programs: map[string]*ebpf.ProgramSpec{
		"software": {SectionName: "tracepoint/skb/kfree_skb"},
		"hardware": {SectionName: devlinkTrapReportSection},
	}}

	excludeProgramSections(spec, []string{devlinkTrapReportSection})

	if _, ok := spec.Programs["hardware"]; ok {
		t.Fatal("hardware program was not excluded")
	}
	if _, ok := spec.Programs["software"]; !ok {
		t.Fatal("software program was excluded")
	}
}

func TestApply(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("Skipping: requires root")
	}

	origELF, err := os.ReadFile("../../bpf/net_dropwatch.o")
	if err != nil {
		t.Fatalf("Read error: %v", err)
	}

	specs, err := ebpf.LoadCollectionSpecFromReader(bytes.NewReader(origELF))
	if err != nil {
		t.Fatalf("Load spec: %v", err)
	}

	filterExpr := "ip and src net 192.168.1.0/24 and tcp dst port 3306"
	if err := Apply(specs, filterExpr); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	dumpPrograms(t, specs, "Program")

	excludeProgramSections(specs, []string{devlinkTrapReportSection})
	obj, err := bpf.LoadWithOptions(bpf.LoadOptions{ObjectSource: bpf.FromSpec("dropwatch-spec.o", specs)})
	if err != nil {
		t.Fatalf("load bpf: %v", err)
	}
	if err := obj.Close(); err != nil {
		t.Fatalf("close bpf: %v", err)
	}
}

func TestApplyRejectsNilCollectionSpec(t *testing.T) {
	if err := Apply(nil, "tcp"); err == nil {
		t.Fatal("Apply(nil) error = nil, want collection-spec error")
	}
}

func TestCompileL2L3L2Predicates(t *testing.T) {
	l2Insts, l3Insts, err := buildL2L3FilterInsts("arp")
	if err != nil {
		t.Fatalf("compile L2/L3 filters: %v", err)
	}

	if len(l2Insts) == 0 {
		t.Fatalf("expected L2 instructions for arp filter")
	}
	if len(l3Insts) == 0 {
		t.Fatalf("expected L3 instructions for arp filter")
	}
}

func TestRawIPFilterPreservesL2PredicateNegation(t *testing.T) {
	packet := make([]byte, 40)
	packet[0] = 4<<4 | 5
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	packet[8] = 64
	packet[9] = unix.IPPROTO_TCP
	packet[32] = 5 << 4

	tests := []struct {
		expr string
		want bool
	}{
		{expr: "arp"},
		{expr: "rarp"},
		{expr: "not arp", want: true},
		{expr: "not rarp", want: true},
		{expr: "arp or tcp", want: true},
		{expr: "arp and tcp"},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			insts, err := compileCBPF(tt.expr, true)
			if err != nil {
				t.Fatalf("compileCBPF: %v", err)
			}
			vm, err := cbpf.NewVM(insts)
			if err != nil {
				t.Fatalf("NewVM: %v", err)
			}
			verdict, err := vm.Run(packet)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if got := verdict != 0; got != tt.want {
				t.Fatalf("filter accepted = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestApplyPatchesEveryProgram(t *testing.T) {
	t.Parallel()

	const originalInstructionCount = 4
	newProgram := func() *ebpf.ProgramSpec {
		return &ebpf.ProgramSpec{
			Instructions: asm.Instructions{
				asm.Mov.Imm(asm.R0, 0).WithSymbol(L3StubSymbol),
				asm.Return(),
				asm.Mov.Imm(asm.R0, 0).WithSymbol(L2StubSymbol),
				asm.Return(),
			},
		}
	}
	spec := &ebpf.CollectionSpec{Programs: map[string]*ebpf.ProgramSpec{
		"retrans_skb":    newProgram(),
		"retrans_synack": newProgram(),
		"retrans_tlp":    newProgram(),
	}}

	l2Insts, l3Insts, err := buildL2L3FilterInsts("tcp and port 443")
	if err != nil {
		t.Fatalf("build filters: %v", err)
	}
	if err := Apply(spec, "tcp and port 443"); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	wantInstructions := originalInstructionCount + len(l2Insts) + len(l3Insts)
	for name, prog := range spec.Programs {
		if got := len(prog.Instructions); got != wantInstructions {
			t.Errorf("program %q instruction count = %d, want %d", name, got, wantInstructions)
		}
	}
}

func TestRawIPFilterMatchesSyntheticTCPHeader(t *testing.T) {
	const port = 19997
	insts, err := compileCBPF("tcp and port 19997", true)
	if err != nil {
		t.Fatalf("compileCBPF: %v", err)
	}
	vm, err := cbpf.NewVM(insts)
	if err != nil {
		t.Fatalf("NewVM: %v", err)
	}

	ipv4 := make([]byte, 40)
	ipv4[0] = 4<<4 | 5
	binary.BigEndian.PutUint16(ipv4[2:4], uint16(len(ipv4)))
	ipv4[8] = 64
	ipv4[9] = unix.IPPROTO_TCP
	binary.BigEndian.PutUint16(ipv4[20:22], port)
	binary.BigEndian.PutUint16(ipv4[22:24], 40000)
	ipv4[32] = 5 << 4
	ipv4[33] = 0x10

	ipv4Options := make([]byte, 44)
	ipv4Options[0] = 4<<4 | 6
	binary.BigEndian.PutUint16(ipv4Options[2:4], uint16(len(ipv4Options)))
	ipv4Options[8] = 64
	ipv4Options[9] = unix.IPPROTO_TCP
	binary.BigEndian.PutUint16(ipv4Options[24:26], 40000)
	binary.BigEndian.PutUint16(ipv4Options[26:28], port)
	ipv4Options[36] = 5 << 4
	ipv4Options[37] = 0x10

	ipv6 := make([]byte, 60)
	ipv6[0] = 6 << 4
	binary.BigEndian.PutUint16(ipv6[4:6], 20)
	ipv6[6] = unix.IPPROTO_TCP
	ipv6[7] = 64
	binary.BigEndian.PutUint16(ipv6[40:42], 40000)
	binary.BigEndian.PutUint16(ipv6[42:44], port)
	ipv6[52] = 5 << 4
	ipv6[53] = 0x10

	wrongPort := append([]byte(nil), ipv4...)
	binary.BigEndian.PutUint16(wrongPort[20:22], 1234)

	tests := []struct {
		name   string
		packet []byte
		want   bool
	}{
		{name: "IPv4", packet: ipv4, want: true},
		{name: "IPv4 options", packet: ipv4Options, want: true},
		{name: "IPv6", packet: ipv6, want: true},
		{name: "wrong port", packet: wrongPort},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verdict, err := vm.Run(tt.packet)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if got := verdict != 0; got != tt.want {
				t.Fatalf("filter accepted = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestRawIPFilterKeepsPortAndEthertypeComparisonsDistinct(t *testing.T) {
	packet := make([]byte, 40)
	packet[0] = 4<<4 | 5
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	packet[8] = 64
	packet[9] = unix.IPPROTO_TCP
	binary.BigEndian.PutUint16(packet[20:22], etherTypeIPv4)
	binary.BigEndian.PutUint16(packet[22:24], 40000)
	packet[32] = 5 << 4

	insts, err := compileCBPF("tcp and port 2048", true)
	if err != nil {
		t.Fatalf("compileCBPF: %v", err)
	}
	vm, err := cbpf.NewVM(insts)
	if err != nil {
		t.Fatalf("NewVM: %v", err)
	}
	verdict, err := vm.Run(packet)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if verdict == 0 {
		t.Fatal("port 2048 comparison was rewritten as an IPv4 version test")
	}
}

func TestCompileMalformedNetReturnsInvalidFilter(t *testing.T) {
	for _, expr := range []string{
		"udp or net 1.2.3.4/33",
		"udp or net 1.2.3/8",
		"udp or net 1.2.3.4/",
		"port 80 or net 999.0.0.0/8",
	} {
		t.Run(expr, func(t *testing.T) {
			_, _, err := buildL2L3FilterInsts(expr)
			if !errors.Is(err, ErrInvalidFilter) {
				t.Fatalf("buildL2L3FilterInsts(%q) error = %v, want ErrInvalidFilter", expr, err)
			}
		})
	}
}

func dumpExpr(n *exprNode) string {
	if n == nil {
		return "<nil>"
	}
	switch n.op {
	case exprLeaf:
		return n.text
	case exprNot:
		return "not(" + dumpExpr(n.left) + ")"
	case exprAnd:
		return "and(" + dumpExpr(n.left) + "," + dumpExpr(n.right) + ")"
	case exprOr:
		return "or(" + dumpExpr(n.left) + "," + dumpExpr(n.right) + ")"
	default:
		return "<unknown>"
	}
}

func TestParseFilterExpression(t *testing.T) {
	tests := []struct {
		expr string
		want string
	}{
		{
			expr: "tcp",
			want: "tcp",
		},
		{
			expr: "tcp and port 80",
			want: "and(tcp,port 80)",
		},
		{
			expr: "tcp or udp",
			want: "or(tcp,udp)",
		},
		{
			expr: "tcp or udp and port 53",
			want: "and(or(tcp,udp),port 53)",
		},
		{
			expr: "tcp and port 80 or port 443",
			want: "or(and(tcp,port 80),port 443)",
		},
		{
			expr: "not tcp",
			want: "not(tcp)",
		},
		{
			expr: "not not tcp", //nolint:dupword // input under test
			want: "not(not(tcp))",
		},
		{
			expr: "not (ip or arp)",
			want: "not(or(ip,arp))",
		},
		{
			expr: "(ip or arp) and (tcp or udp)",
			want: "and(or(ip,arp),or(tcp,udp))",
		},
		{
			expr: "ip and src net 10.0.0.0/8 and tcp dst port 3306",
			want: "and(and(ip,src net 10.0.0.0/8),tcp dst port 3306)",
		},
		{
			expr: "src and dst host 10.9.9.9",
			want: "src and dst host 10.9.9.9",
		},
		{
			expr: "src or dst port 80",
			want: "src or dst port 80",
		},
		{
			expr: "tcp and (port 80 or port 443)",
			want: "and(tcp,or(port 80,port 443))",
		},
		{
			expr: "not host 10.9.9.9 and port 80",
			want: "and(not(host 10.9.9.9),port 80)",
		},
		{
			expr: "tcp not port 80",
			want: "tcp not port 80",
		},
		{
			expr: "src not host 10.0.0.1",
			want: "src not host 10.0.0.1",
		},
		{
			expr: "host not 10.0.0.1",
			want: "host not 10.0.0.1",
		},
		{
			expr: "tcp not udp",
			want: "tcp not udp",
		},
		{
			expr: "tcp and not port 80",
			want: "and(tcp,not(port 80))",
		},
		{
			expr: "tcp dst port 80 or 443",
			want: "or(tcp dst port 80,tcp dst port 443)",
		},
		{
			expr: "tcp not port 80 or 443",
			want: "or(tcp not port 80,tcp port 443)",
		},
		{
			expr: "host 10.0.0.1 or 10.0.0.2",
			want: "or(host 10.0.0.1,host 10.0.0.2)",
		},
		{
			expr: "port 80 or 443",
			want: "or(port 80,port 443)",
		},
		{
			expr: "src host 10.0.0.1 or 10.0.0.2",
			want: "or(src host 10.0.0.1,src host 10.0.0.2)",
		},
		{
			expr: "tcp and (dst port 80 or 443)",
			want: "and(tcp,or(dst port 80,dst port 443))",
		},
		{
			expr: "ip proto tcp or udp",
			want: "or(ip proto tcp,udp)",
		},
		{
			expr: "(host 10.0.0.1) or 10.0.0.2",
			want: "or(host 10.0.0.1,host 10.0.0.2)",
		},
		{
			expr: "(host 10.0.0.1 or host 10.0.0.2) or 10.0.0.3",
			want: "or(or(host 10.0.0.1,host 10.0.0.2),host 10.0.0.3)",
		},
		{
			expr: "src host 10.0.0.1 or (10.0.0.2 or 10.0.0.3)",
			want: "or(src host 10.0.0.1,or(src host 10.0.0.2,src host 10.0.0.3))",
		},
		{
			expr: "dst host 10.0.0.1 or (10.0.0.2 or 10.0.0.3)",
			want: "or(dst host 10.0.0.1,or(dst host 10.0.0.2,dst host 10.0.0.3))",
		},
		{
			expr: "tcp dst port 80 or (443 or 8080)",
			want: "or(tcp dst port 80,or(tcp dst port 443,tcp dst port 8080))",
		},
		{
			expr: "tcp and (80 or 443)",
			want: "and(tcp,or(80,443))",
		},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			node, err := parseFilterExpression(tt.expr)
			if err != nil {
				t.Fatalf("parseFilterExpression: %v", err)
			}
			if got := dumpExpr(node); got != tt.want {
				t.Fatalf("parsed = %q, want %q", got, tt.want)
			}
		})
	}

	errTests := []struct {
		expr string
		want error
	}{
		{
			expr: "",
			want: ErrEmptyFilter,
		},
		{
			expr: "   ",
			want: ErrEmptyFilter,
		},
		{
			expr: "tcp and",
			want: ErrInvalidFilter,
		},
		{
			expr: "tcp or",
			want: ErrInvalidFilter,
		},
		{
			expr: "not",
			want: ErrInvalidFilter,
		},
		{
			expr: "tcp and not",
			want: ErrInvalidFilter,
		},
		{
			expr: "(tcp or udp",
			want: ErrInvalidFilter,
		},
		{
			expr: "tcp )",
			want: ErrInvalidFilter,
		},
		{
			expr: "()",
			want: ErrInvalidFilter,
		},
	}
	for _, tt := range errTests {
		t.Run("err/"+tt.expr, func(t *testing.T) {
			_, err := parseFilterExpression(tt.expr)
			if !errors.Is(err, tt.want) {
				t.Fatalf("parseFilterExpression(%q) error = %v, want %v",
					tt.expr, err, tt.want)
			}
		})
	}
}

func filterTestEthernet(etherType uint16, payload []byte) []byte {
	p := make([]byte, 14+len(payload))
	binary.BigEndian.PutUint16(p[12:14], etherType)
	copy(p[14:], payload)
	return p
}

func filterTestIPv4(proto byte, src, dst [4]byte, sport, dport uint16) []byte {
	p := make([]byte, 24)
	p[0] = 4<<4 | 5
	binary.BigEndian.PutUint16(p[2:4], uint16(len(p)))
	p[8] = 64
	p[9] = proto
	copy(p[12:16], src[:])
	copy(p[16:20], dst[:])
	binary.BigEndian.PutUint16(p[20:22], sport)
	binary.BigEndian.PutUint16(p[22:24], dport)
	return p
}

func filterTestIPv6(next byte, src, dst [16]byte, sport, dport uint16) []byte {
	p := make([]byte, 44)
	p[0] = 6 << 4
	p[6] = next
	p[7] = 64
	copy(p[8:24], src[:])
	copy(p[24:40], dst[:])
	binary.BigEndian.PutUint16(p[40:42], sport)
	binary.BigEndian.PutUint16(p[42:44], dport)
	return p
}

func filterTestARP() []byte {
	p := make([]byte, 28)
	binary.BigEndian.PutUint16(p[0:2], 1)
	binary.BigEndian.PutUint16(p[2:4], 0x0800)
	p[4], p[5] = 6, 4
	binary.BigEndian.PutUint16(p[6:8], 1)
	copy(p[8:14], []byte{0x02, 0, 0, 0, 0, 1})
	copy(p[14:18], []byte{10, 1, 2, 3})
	copy(p[18:24], []byte{0x02, 0, 0, 0, 0, 2})
	copy(p[24:28], []byte{10, 1, 2, 4})
	return p
}

func runFilterProgram(t *testing.T, expr string, l3 bool, pkt []byte) bool {
	t.Helper()

	insts, err := compileCBPF(expr, l3)
	if err != nil {
		t.Fatalf("compileCBPF(%q): %v", expr, err)
	}
	vm, err := cbpf.NewVM(insts)
	if err != nil {
		t.Fatalf("NewVM(%q): %v", expr, err)
	}
	verdict, err := vm.Run(pkt)
	if err != nil {
		t.Fatalf("Run(%q): %v", expr, err)
	}
	return verdict != 0
}

func TestCompoundFilterSemantics(t *testing.T) {
	tcpToHost := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 40000, 443))
	tcpToOther := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 1, 1, 1}, 40000, 443))
	udpToHost := filterTestEthernet(0x0800, filterTestIPv4(17,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 40000, 443))
	icmpPacket := filterTestEthernet(0x0800, filterTestIPv4(1,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 0, 0))
	tcp3306 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{192, 168, 1, 5}, [4]byte{10, 9, 9, 9}, 40000, 3306))
	udp3306 := filterTestEthernet(0x0800, filterTestIPv4(17,
		[4]byte{192, 168, 1, 5}, [4]byte{10, 9, 9, 9}, 40000, 3306))
	tcpWrongSrc := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 0, 0, 1}, [4]byte{10, 9, 9, 9}, 40000, 3306))
	tcpWrongPort := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{192, 168, 1, 5}, [4]byte{10, 9, 9, 9}, 40000, 80))
	tcp53 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 40000, 53))
	tcp80 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 40000, 80))
	tcpOther80 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 1, 1, 1}, 40000, 80))
	tcp8080 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 40000, 8080))
	tcpToHost1 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 0, 0, 1}, 40000, 443))
	tcpToHost2 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 0, 0, 2}, 40000, 443))
	tcpSrcHost1 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 0, 0, 1}, [4]byte{10, 9, 9, 9}, 40000, 443))
	tcpSrcHost2 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 0, 0, 2}, [4]byte{10, 9, 9, 9}, 40000, 443))
	udp80 := filterTestEthernet(0x0800, filterTestIPv4(17,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 40000, 80))
	udp53 := filterTestEthernet(0x0800, filterTestIPv4(17,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 40000, 53))
	tcpSameSrcDst := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 9, 9, 9}, [4]byte{10, 9, 9, 9}, 40000, 443))
	arpPacket := filterTestEthernet(0x0806, filterTestARP())
	rarpPacket := filterTestEthernet(0x8035, filterTestARP())
	ipv6Packet := filterTestEthernet(0x86dd, filterTestIPv6(6,
		[16]byte{0xfe, 0x80}, [16]byte{0xfe, 0x80, 0, 1}, 40000, 443))

	cases := []struct {
		name string
		expr string
		l3   bool
		pkt  []byte
		want bool
	}{
		{
			name: "tcp-and-host/tcp",
			expr: "tcp and host 10.9.9.9",
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "tcp-and-host/udp",
			expr: "tcp and host 10.9.9.9",
			l3:   false,
			pkt:  udpToHost,
			want: false,
		},
		{
			name: "tcp-and-host/other",
			expr: "tcp and host 10.9.9.9",
			l3:   false,
			pkt:  tcpToOther,
			want: false,
		},
		{
			name: "ip-or-arp/ipv4",
			expr: "ip or arp",
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "ip-or-arp/arp",
			expr: "ip or arp",
			l3:   false,
			pkt:  arpPacket,
			want: true,
		},
		{
			name: "ip-or-arp/ipv6",
			expr: "ip or arp",
			l3:   false,
			pkt:  ipv6Packet,
			want: false,
		},
		{
			name: "tcp-and-not-host/other",
			expr: "tcp and not host 10.9.9.9",
			l3:   false,
			pkt:  tcpToOther,
			want: true,
		},
		{
			name: "tcp-and-not-host/host",
			expr: "tcp and not host 10.9.9.9",
			l3:   false,
			pkt:  tcpToHost,
			want: false,
		},
		{
			name: "tcp-and-not-host/udp",
			expr: "tcp and not host 10.9.9.9",
			l3:   false,
			pkt:  udpToHost,
			want: false,
		},
		{
			name: "not-not-tcp/tcp",
			expr: "not not tcp", //nolint:dupword // input under test
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "not-not-tcp/udp",
			expr: "not not tcp", //nolint:dupword // input under test
			l3:   false,
			pkt:  udpToHost,
			want: false,
		},
		{
			name: "tcp-or-arp-or-rarp/tcp",
			expr: "tcp or (arp or rarp)",
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "tcp-or-arp-or-rarp/arp",
			expr: "tcp or (arp or rarp)",
			l3:   false,
			pkt:  arpPacket,
			want: true,
		},
		{
			name: "tcp-or-arp-or-rarp/rarp",
			expr: "tcp or (arp or rarp)",
			l3:   false,
			pkt:  rarpPacket,
			want: true,
		},
		{
			name: "not-ip-or-arp/ipv6",
			expr: "not (ip or arp)",
			l3:   false,
			pkt:  ipv6Packet,
			want: true,
		},
		{
			name: "not-ip-or-arp/ipv4",
			expr: "not (ip or arp)",
			l3:   false,
			pkt:  tcpToHost,
			want: false,
		},
		{
			name: "not-ip-or-arp/arp",
			expr: "not (ip or arp)",
			l3:   false,
			pkt:  arpPacket,
			want: false,
		},
		{
			name: "ip-arp-and-tcp-udp/tcp",
			expr: "(ip or arp) and (tcp or udp)",
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "ip-arp-and-tcp-udp/udp",
			expr: "(ip or arp) and (tcp or udp)",
			l3:   false,
			pkt:  udpToHost,
			want: true,
		},
		{
			name: "ip-arp-and-tcp-udp/ipv6",
			expr: "(ip or arp) and (tcp or udp)",
			l3:   false,
			pkt:  ipv6Packet,
			want: false,
		},
		{
			name: "ip-arp-and-tcp-udp/arp",
			expr: "(ip or arp) and (tcp or udp)",
			l3:   false,
			pkt:  arpPacket,
			want: false,
		},
		{
			name: "tcp-port-or-ports/443",
			expr: "tcp and (port 80 or port 443)",
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "tcp-port-or-ports/80",
			expr: "tcp and (port 80 or port 443)",
			l3:   false,
			pkt:  tcp80,
			want: true,
		},
		{
			name: "tcp-port-or-ports/udp",
			expr: "tcp and (port 80 or port 443)",
			l3:   false,
			pkt:  udpToHost,
			want: false,
		},
		{
			name: "net-and-port/match",
			expr: "ip and src net 192.168.1.0/24 and tcp dst port 3306",
			l3:   false,
			pkt:  tcp3306,
			want: true,
		},
		{
			name: "net-and-port/udp",
			expr: "ip and src net 192.168.1.0/24 and tcp dst port 3306",
			l3:   false,
			pkt:  udp3306,
			want: false,
		},
		{
			name: "net-and-port/wrong-src",
			expr: "ip and src net 192.168.1.0/24 and tcp dst port 3306",
			l3:   false,
			pkt:  tcpWrongSrc,
			want: false,
		},
		{
			name: "net-and-port/wrong-port",
			expr: "ip and src net 192.168.1.0/24 and tcp dst port 3306",
			l3:   false,
			pkt:  tcpWrongPort,
			want: false,
		},
		{
			name: "left-assoc/tcp53",
			expr: "tcp or udp and port 53",
			l3:   false,
			pkt:  tcp53,
			want: true,
		},
		{
			name: "left-assoc/tcp80",
			expr: "tcp or udp and port 53",
			l3:   false,
			pkt:  tcp80,
			want: false,
		},
		{
			name: "left-assoc/udp53",
			expr: "tcp or udp and port 53",
			l3:   false,
			pkt:  udp53,
			want: true,
		},
		{
			name: "left-assoc/icmp",
			expr: "tcp or udp and port 53",
			l3:   false,
			pkt:  icmpPacket,
			want: false,
		},
		{
			name: "src-and-dst/match",
			expr: "src and dst host 10.9.9.9",
			l3:   false,
			pkt:  tcpSameSrcDst,
			want: true,
		},
		{
			name: "src-and-dst/mismatch",
			expr: "src and dst host 10.9.9.9",
			l3:   false,
			pkt:  tcpToHost,
			want: false,
		},
		{
			name: "not-tcp-or-udp/icmp",
			expr: "not (tcp or udp)",
			l3:   false,
			pkt:  icmpPacket,
			want: true,
		},
		{
			name: "not-tcp-or-udp/tcp",
			expr: "not (tcp or udp)",
			l3:   false,
			pkt:  tcpToHost,
			want: false,
		},
		{
			name: "not-ports/80",
			expr: "tcp and not (port 80 or port 443)",
			l3:   false,
			pkt:  tcpWrongPort,
			want: false,
		},
		{
			name: "not-ports/3306",
			expr: "tcp and not (port 80 or port 443)",
			l3:   false,
			pkt:  tcp3306,
			want: true,
		},
		{
			name: "not-host-and-port/other",
			expr: "not host 10.9.9.9 and port 80",
			l3:   false,
			pkt:  tcpOther80,
			want: true,
		},
		{
			name: "not-host-and-port/host",
			expr: "not host 10.9.9.9 and port 80",
			l3:   false,
			pkt:  tcp80,
			want: false,
		},
		{
			name: "not-host-and-port/wrong-port",
			expr: "not host 10.9.9.9 and port 80",
			l3:   false,
			pkt:  tcpToHost,
			want: false,
		},
		{
			name: "not-ports-and-tcp/3306",
			expr: "not (port 80 or port 443) and tcp",
			l3:   false,
			pkt:  tcp3306,
			want: true,
		},
		{
			name: "not-ports-and-tcp/80",
			expr: "not (port 80 or port 443) and tcp",
			l3:   false,
			pkt:  tcp80,
			want: false,
		},
		{
			name: "not-ports-and-tcp/443",
			expr: "not (port 80 or port 443) and tcp",
			l3:   false,
			pkt:  tcpToHost,
			want: false,
		},
		{
			name: "shorthand-port/80",
			expr: "tcp dst port 80 or 443",
			l3:   false,
			pkt:  tcp80,
			want: true,
		},
		{
			name: "shorthand-port/443",
			expr: "tcp dst port 80 or 443",
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "shorthand-port/8080",
			expr: "tcp dst port 80 or 443",
			l3:   false,
			pkt:  tcp8080,
			want: false,
		},
		{
			name: "shorthand-port/udp",
			expr: "tcp dst port 80 or 443",
			l3:   false,
			pkt:  udpToHost,
			want: false,
		},
		{
			name: "shorthand-host/a",
			expr: "host 10.0.0.1 or 10.0.0.2",
			l3:   false,
			pkt:  tcpToHost1,
			want: true,
		},
		{
			name: "shorthand-host/b",
			expr: "host 10.0.0.1 or 10.0.0.2",
			l3:   false,
			pkt:  tcpToHost2,
			want: true,
		},
		{
			name: "shorthand-host/other",
			expr: "host 10.0.0.1 or 10.0.0.2",
			l3:   false,
			pkt:  tcpToHost,
			want: false,
		},
		{
			name: "shorthand-group-port/80",
			expr: "tcp and (dst port 80 or 443)",
			l3:   false,
			pkt:  tcp80,
			want: true,
		},
		{
			name: "shorthand-group-port/443",
			expr: "tcp and (dst port 80 or 443)",
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "shorthand-group-port/8080",
			expr: "tcp and (dst port 80 or 443)",
			l3:   false,
			pkt:  tcp8080,
			want: false,
		},
		{
			name: "shorthand-group-port/udp",
			expr: "tcp and (dst port 80 or 443)",
			l3:   false,
			pkt:  udpToHost,
			want: false,
		},
		{
			name: "shorthand-port-only/443",
			expr: "port 80 or 443",
			l3:   false,
			pkt:  udpToHost,
			want: true,
		},
		{
			name: "shorthand-src-host/a",
			expr: "src host 10.0.0.1 or 10.0.0.2",
			l3:   false,
			pkt:  tcpSrcHost1,
			want: true,
		},
		{
			name: "shorthand-src-host/b",
			expr: "src host 10.0.0.1 or 10.0.0.2",
			l3:   false,
			pkt:  tcpSrcHost2,
			want: true,
		},
		{
			name: "shorthand-src-host/other",
			expr: "src host 10.0.0.1 or 10.0.0.2",
			l3:   false,
			pkt:  tcpToHost,
			want: false,
		},
		{
			name: "shorthand-inner-not/80",
			expr: "tcp not port 80 or 443",
			l3:   false,
			pkt:  tcp80,
			want: false,
		},
		{
			name: "shorthand-inner-not/443",
			expr: "tcp not port 80 or 443",
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "shorthand-inner-not/8080",
			expr: "tcp not port 80 or 443",
			l3:   false,
			pkt:  tcp8080,
			want: true,
		},
		{
			name: "shorthand-inner-not/udp80",
			expr: "tcp not port 80 or 443",
			l3:   false,
			pkt:  udp80,
			want: true,
		},
		{
			name: "inner-not/tcp-80",
			expr: "tcp not port 80",
			l3:   false,
			pkt:  tcp80,
			want: false,
		},
		{
			name: "inner-not/tcp-443",
			expr: "tcp not port 80",
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "inner-not/udp-80",
			expr: "tcp not port 80",
			l3:   false,
			pkt:  udp80,
			want: true,
		},
		{
			name: "inner-not/src-host/src",
			expr: "src not host 10.0.0.1",
			l3:   false,
			pkt:  tcpSrcHost1,
			want: false,
		},
		{
			name: "inner-not/src-host/other",
			expr: "src not host 10.0.0.1",
			l3:   false,
			pkt:  tcpToHost,
			want: true,
		},
		{
			name: "inner-not/src-host/dst",
			expr: "src not host 10.0.0.1",
			l3:   false,
			pkt:  tcpToHost1,
			want: true,
		},
		{
			name: "l3/tcp-and-host/tcp",
			expr: "tcp and host 10.9.9.9",
			l3:   true,
			pkt:  tcpToHost[14:],
			want: true,
		},
		{
			name: "l3/tcp-and-host/udp",
			expr: "tcp and host 10.9.9.9",
			l3:   true,
			pkt:  udpToHost[14:],
			want: false,
		},
		{
			name: "l3/ip-or-arp/ipv4",
			expr: "ip or arp",
			l3:   true,
			pkt:  tcpToHost[14:],
			want: true,
		},
		{
			name: "l3/ip-or-arp/ipv6",
			expr: "ip or arp",
			l3:   true,
			pkt:  ipv6Packet[14:],
			want: false,
		},
		{
			name: "l3/not-not-tcp/tcp",
			expr: "not not tcp", //nolint:dupword // input under test
			l3:   true,
			pkt:  tcpToHost[14:],
			want: true,
		},
		{
			name: "l3/not-not-tcp/udp",
			expr: "not not tcp", //nolint:dupword // input under test
			l3:   true,
			pkt:  udpToHost[14:],
			want: false,
		},
		{
			name: "l3/not-ip-or-arp/ipv6",
			expr: "not (ip or arp)",
			l3:   true,
			pkt:  ipv6Packet[14:],
			want: true,
		},
		{
			name: "l3/not-ip-or-arp/ipv4",
			expr: "not (ip or arp)",
			l3:   true,
			pkt:  tcpToHost[14:],
			want: false,
		},
		{
			name: "l3/tcp-port-or-ports/443",
			expr: "tcp and (port 80 or port 443)",
			l3:   true,
			pkt:  tcpToHost[14:],
			want: true,
		},
		{
			name: "l3/tcp-port-or-ports/udp",
			expr: "tcp and (port 80 or port 443)",
			l3:   true,
			pkt:  udpToHost[14:],
			want: false,
		},
		{
			name: "l3/tcp-or-arp-or-rarp/tcp",
			expr: "tcp or (arp or rarp)",
			l3:   true,
			pkt:  tcpToHost[14:],
			want: true,
		},
		{
			name: "l3/shorthand-port/443",
			expr: "tcp dst port 80 or 443",
			l3:   true,
			pkt:  tcpToHost[14:],
			want: true,
		},
		{
			name: "l3/shorthand-port/8080",
			expr: "tcp dst port 80 or 443",
			l3:   true,
			pkt:  tcp8080[14:],
			want: false,
		},
		{
			name: "l3/shorthand-host/a",
			expr: "host 10.0.0.1 or 10.0.0.2",
			l3:   true,
			pkt:  tcpToHost1[14:],
			want: true,
		},
		{
			name: "l3/inner-not/tcp-80",
			expr: "tcp not port 80",
			l3:   true,
			pkt:  tcp80[14:],
			want: false,
		},
		{
			name: "l3/inner-not/tcp-443",
			expr: "tcp not port 80",
			l3:   true,
			pkt:  tcpToHost[14:],
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runFilterProgram(t, tc.expr, tc.l3, tc.pkt); got != tc.want {
				t.Fatalf("filter accepted = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCompoundFilterGroupQualifierInheritance(t *testing.T) {
	src1 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 0, 0, 1}, [4]byte{10, 9, 9, 9}, 40000, 443))
	src2 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 0, 0, 2}, [4]byte{10, 9, 9, 9}, 40000, 443))
	src3 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 0, 0, 3}, [4]byte{10, 9, 9, 9}, 40000, 443))
	dst1 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 0, 0, 1}, 40000, 443))
	dst2 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 0, 0, 2}, 40000, 443))
	dst3 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 0, 0, 3}, 40000, 443))
	other := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 40000, 443))

	srcShorthand := "src host 10.0.0.1 or (10.0.0.2 or 10.0.0.3)"
	srcExplicit := "src host 10.0.0.1 or (src host 10.0.0.2 or src host 10.0.0.3)"
	dstShorthand := "dst host 10.0.0.1 or (10.0.0.2 or 10.0.0.3)"
	dstExplicit := "dst host 10.0.0.1 or (dst host 10.0.0.2 or dst host 10.0.0.3)"

	tests := []struct {
		name      string
		shorthand string
		explicit  string
		pkt       []byte
		l3        bool
		want      bool
	}{
		{
			name:      "src/host1",
			shorthand: srcShorthand,
			explicit:  srcExplicit,
			pkt:       src1,
			l3:        false,
			want:      true,
		},
		{
			name:      "src/host2",
			shorthand: srcShorthand,
			explicit:  srcExplicit,
			pkt:       src2,
			l3:        false,
			want:      true,
		},
		{
			name:      "src/host3",
			shorthand: srcShorthand,
			explicit:  srcExplicit,
			pkt:       src3,
			l3:        false,
			want:      true,
		},
		{
			name:      "src/dst1",
			shorthand: srcShorthand,
			explicit:  srcExplicit,
			pkt:       dst1,
			l3:        false,
			want:      false,
		},
		{
			name:      "src/dst2",
			shorthand: srcShorthand,
			explicit:  srcExplicit,
			pkt:       dst2,
			l3:        false,
			want:      false,
		},
		{
			name:      "src/dst3",
			shorthand: srcShorthand,
			explicit:  srcExplicit,
			pkt:       dst3,
			l3:        false,
			want:      false,
		},
		{
			name:      "src/other",
			shorthand: srcShorthand,
			explicit:  srcExplicit,
			pkt:       other,
			l3:        false,
			want:      false,
		},
		{
			name:      "dst/host1",
			shorthand: dstShorthand,
			explicit:  dstExplicit,
			pkt:       dst1,
			l3:        false,
			want:      true,
		},
		{
			name:      "dst/host2",
			shorthand: dstShorthand,
			explicit:  dstExplicit,
			pkt:       dst2,
			l3:        false,
			want:      true,
		},
		{
			name:      "dst/host3",
			shorthand: dstShorthand,
			explicit:  dstExplicit,
			pkt:       dst3,
			l3:        false,
			want:      true,
		},
		{
			name:      "dst/src1",
			shorthand: dstShorthand,
			explicit:  dstExplicit,
			pkt:       src1,
			l3:        false,
			want:      false,
		},
		{
			name:      "dst/src2",
			shorthand: dstShorthand,
			explicit:  dstExplicit,
			pkt:       src2,
			l3:        false,
			want:      false,
		},
		{
			name:      "dst/src3",
			shorthand: dstShorthand,
			explicit:  dstExplicit,
			pkt:       src3,
			l3:        false,
			want:      false,
		},
		{
			name:      "dst/other",
			shorthand: dstShorthand,
			explicit:  dstExplicit,
			pkt:       other,
			l3:        false,
			want:      false,
		},
		{
			name:      "l3/src/host2",
			shorthand: srcShorthand,
			explicit:  srcExplicit,
			pkt:       src2[14:],
			l3:        true,
			want:      true,
		},
		{
			name:      "l3/src/dst2",
			shorthand: srcShorthand,
			explicit:  srcExplicit,
			pkt:       dst2[14:],
			l3:        true,
			want:      false,
		},
		{
			name:      "l3/dst/host2",
			shorthand: dstShorthand,
			explicit:  dstExplicit,
			pkt:       dst2[14:],
			l3:        true,
			want:      true,
		},
		{
			name:      "l3/dst/src2",
			shorthand: dstShorthand,
			explicit:  dstExplicit,
			pkt:       src2[14:],
			l3:        true,
			want:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shorthand := runFilterProgram(t, tc.shorthand, tc.l3, tc.pkt)
			explicit := runFilterProgram(t, tc.explicit, tc.l3, tc.pkt)
			if shorthand != tc.want || explicit != tc.want {
				t.Fatalf("shorthand=%t explicit=%t, want %t",
					shorthand, explicit, tc.want)
			}
		})
	}
}

func TestCompoundFilterErrors(t *testing.T) {
	tests := []struct {
		name string
		expr string
		want error
	}{
		{
			name: "empty",
			expr: "",
			want: ErrEmptyFilter,
		},
		{
			name: "blank",
			expr: "   ",
			want: ErrEmptyFilter,
		},
		{
			name: "dangling-and",
			expr: "tcp and",
			want: ErrInvalidFilter,
		},
		{
			name: "unclosed",
			expr: "(tcp and port 80",
			want: ErrInvalidFilter,
		},
		{
			name: "empty-group",
			expr: "()",
			want: ErrInvalidFilter,
		},
		{
			name: "protocol-only-group",
			expr: "tcp and (80 or 443)",
			want: ErrInvalidFilter,
		},
		{
			name: "bad-net",
			expr: "udp or net 1.2.3.4/33",
			want: ErrInvalidFilter,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := compileCBPF(tt.expr, false)
			if !errors.Is(err, tt.want) {
				t.Fatalf("compileCBPF(%q) error = %v, want %v", tt.expr, err, tt.want)
			}
		})
	}

	t.Run("zero-value-node", func(t *testing.T) {
		_, err := compileNode(&exprNode{})
		if !errors.Is(err, ErrInvalidFilter) {
			t.Fatalf("compileNode(zero value) error = %v, want ErrInvalidFilter", err)
		}
	})
}

func TestCompileLeafAcceptsNegatedLayout(t *testing.T) {
	program, err := compileLeaf("src not host 10.0.0.1")
	if err != nil {
		t.Fatalf("compileLeaf(negated): %v", err)
	}
	if program.keepIdx <= program.dropIdx {
		t.Fatalf("negated leaf keepIdx=%d dropIdx=%d, want keep after drop",
			program.keepIdx, program.dropIdx)
	}
}

func TestCompoundFilterAcceptsLegacyPrimitiveSyntax(t *testing.T) {
	exprs := []string{
		"tcp dst port 80 or 443",
		"tcp dst port 80 or 443 or 8080",
		"host 10.0.0.1 or 10.0.0.2",
		"tcp and (dst port 80 or 443)",
		"port 80 or 443",
		"net 10.0.0.0/8 or 192.168.0.0/16",
		"src host 10.0.0.1 or 10.0.0.2",
		"src and dst host 10.0.0.1 or 10.0.0.2",
		"tcp port 80 or 443",
		"tcp or 443",
		"tcp not udp",
		"tcp not port 80",
		"tcp not port 80 or 443",
		"src not host 10.0.0.1",
		"host not 10.0.0.1",
		"host not 10.0.0.1 or 10.0.0.2",
		"ip proto tcp or udp",
		"(host 10.0.0.1) or 10.0.0.2",
		"(host 10.0.0.1 or host 10.0.0.2) or 10.0.0.3",
	}
	for _, expr := range exprs {
		t.Run(expr, func(t *testing.T) {
			if _, err := compileCBPF(expr, false); err != nil {
				t.Fatalf("compileCBPF(%q): %v", expr, err)
			}
		})
	}
}

func TestCompoundFilterLongChain(t *testing.T) {
	expr := "tcp"
	for port := 80; port < 100; port++ {
		expr += fmt.Sprintf(" and not port %d", port)
	}

	tcp443 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 40000, 443))
	tcp80 := filterTestEthernet(0x0800, filterTestIPv4(6,
		[4]byte{10, 1, 2, 3}, [4]byte{10, 9, 9, 9}, 40000, 80))

	if !runFilterProgram(t, expr, false, tcp443) {
		t.Fatal("long AND chain rejected matching TCP packet")
	}
	if runFilterProgram(t, expr, false, tcp80) {
		t.Fatal("long AND chain accepted excluded port")
	}
}

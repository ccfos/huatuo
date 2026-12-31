---
title: 网络丢包
type: docs
description: ""
author: HUATUO Team
date: 2026-06-05
weight: 4
---

## 概述

dropwatch 是 HUATUO 提供的网络丢包观测工具。它通过 `tracepoint/skb/kfree_skb` 采集软件丢包，并通过 `raw_tracepoint/devlink_trap_report` 采集支持 devlink trap 的硬件丢包，输出协议类型、IP 五元组、网络设备、丢包原因和内核调用栈。

dropwatch 使用内置的 `internal/pcapfilter` 编译 tcpdump 风格表达式，在内核侧过滤报文，仅将匹配的事件上报到用户态。

此外，dropwatch 支持设备白名单/黑名单过滤、全局上报限速，并可与 huatuo-bamai 集成，将丢包事件存储至 Elasticsearch 进行长期分析。

## 适用场景

- 按协议、地址、端口或设备筛选丢包，排查业务连接异常。
- 结合调用栈和丢包原因，分析网络延迟或吞吐变化。
- 将记录接入 HUATUO 存储，与资源指标和应用异常按时间关联。

丢包记录提供观测位置和上下文，不能单独确定业务故障根因。硬件可见性受内核、驱动和 devlink trap 配置限制，详见“硬件丢包”。

## 过滤表达式

过滤表达式支持 tcpdump 语法的子集，在加载时编译为 eBPF 字节码。只有匹配的报文才会上报到用户态。

### 支持的表达式

支持以下过滤原语：

**协议**

```text
ip   ip6   tcp   udp   icmp   icmp6   igmp   pim   esp   ah   vrrp   arp   rarp
ip proto tcp      ip6 proto udp        （仅协议名，不支持数字协议号）
```

**主机地址**

```text
host 10.0.0.1
src host 10.0.0.1
dst host 10.0.0.1
```

**端口**

```text
port 80
src port 443
dst port 8080
```

**网段（CIDR）**

```text
net 10.0.0.0/8
src net 192.168.1.0/24
dst net 172.16.0.0/12
```

**组播与以太地址**

```text
ip multicast    ip6 multicast    multicast    ether multicast
ether host 00:11:22:33:44:55
```

**布尔运算与分组**

```text
tcp and port 80
tcp or udp
not arp
tcp and (port 80 or port 443)
ip and src net 192.168.1.0/24 and tcp dst port 3306
```

`and` 与 `or` 优先级相同，按从左到右结合（tcpdump 语义）；混用时请加括号。

### 不支持的表达式

下列表达式**不支持**，使用后会导致编译失败或产生错误的匹配结果：

| 表达式                                              | 原因                                                        |
| --------------------------------------------------- | ----------------------------------------------------------- |
| `tcp[tcpflags] & tcp-syn != 0`、`ip[8]`、`tcp[0:4]` | 字节偏移表达式（`proto[offset:size]`）未实现                |
| `ip proto 6`、`ip6 proto 17`                        | 不支持数字协议号，请改用协议名（如 `ip proto tcp`）         |
| `ether proto 0x0800`                                | 不支持十六进制 EtherType，请改用名字（如 `ether proto ip`） |
| `sctp`                                              | 关键字未识别                                                |
| `portrange 80-90`、`tcp portrange 1-100`            | 不支持端口范围                                              |
| `less N`、`greater N`                               | 不支持按报文长度过滤                                        |
| `ip broadcast`、`ether broadcast`                   | 不支持广播匹配                                              |
| `vlan`、`mpls`、`pppoes`                            | 不支持隧道/封装关键字                                       |
| `gateway`                                           | 不支持                                                      |

### 推荐写法示例

```bash
# 监控所有 TCP 丢包（默认值——L2 和 L3 上下文均可靠）
--filter "tcp"

# TCP 和 UDP
--filter "tcp or udp"

# 指定目标主机（TCP 和 UDP 均适用）
--filter "dst host 10.0.0.1"

# 指定端口
--filter "tcp and port 443"

# 排除噪声主机
--filter "tcp and not host 169.254.169.254"

# 指定子网 + 指定端口
--filter "src net 192.168.1.0/24 and tcp dst port 3306"

# 监控非 TCP 的丢包（仅 UDP 和 ICMP——不要用 "not tcp"，会捕获到未知 L3 事件）
--filter "udp or icmp"

# 仅监控 ARP 丢包（仅 L2 上下文有效，L3 永远不匹配）
--filter "arp"
```

> **`--filter "ip"` / `--filter "ip6"` 匹配对应 IP 协议族**（L2 按 EtherType、L3 按版本 nibble）。若只关心特定传输层或主机，仍建议用更精确的 `tcp`、`udp`、`host` 或 `ip proto <name>`。

## 运行 dropwatch

```bash
dropwatch [flags]
```

| 参数                          | 默认值 | 说明                                                         |
| ----------------------------- | ------ | ------------------------------------------------------------ |
| `--bpf-path <path>` | 可选 | 指定 `net_dropwatch.o` 文件 |
| `--bpf-path-dir <dir>` | 可执行文件目录下的 `../bpf` | 对象目录，与 `--bpf-path` 互斥 |
| `--filter <expr>`             | （无） | tcpdump 风格过滤表达式                                       |
| `--device <names>`            | （无） | 设备白名单：只采集这些设备的丢包，多个设备用逗号分隔（如 `eth0,eth1`） |
| `--device-excluded <names>`   | （无） | 设备黑名单：排除这些设备的丢包；与 `--device` 互斥           |
| `--file-name-line-with-kernel <n>` | `0` | 主内核栈。`0` 只查符号，`1` 补充文件和行号，`2` 再展开可用的内联帧。源码查询仅支持 x86-64 内核，且需要 GNU Build ID 匹配的本地 `vmlinux`。其他架构保留符号名或原始地址。 |
| `--duration <n>`              | 0      | 运行 N 秒后退出（0 表示持续运行直至 Ctrl-C）                 |
| `--output-format` | `text` | 观测格式为 `text`、`json` 或 `stream`。 |
| `--output-path` | `stdout` | 普通文件、目录或标准输出。stream 需指定 Unix socket。 |
| `--output-sync-mode` | `sync` | stream 支持 sync 或 async。 |
| `--tracer-task-id <id>` | （无） | 需同时指定 `--output-format stream`，用于关联一次按需采集中的所有丢包。常驻 `event` 模式为每次丢包独立分配 ID，禁止指定此参数。 |
| `--max-events-per-second <n>` | 0      | 全局上报限速，0 表示不限速；在 `--device` / `--filter` 后生效 |
| `--enable-pprof` | `false` | 在 `127.0.0.1:6000` 暴露工具自身的 Go runtime profile。 |

标准流别名及 `./stderr` 等同名文件的写法见[观测输出路径](/docs/reference/profiler-cli_zh.md#观测输出路径)。

`--filter` 与设备过滤相互正交，同时指定时两者均生效（AND 语义）。不指定 `--device` / `--device-excluded` 时采集所有设备。`--device` 和 `--device-excluded` 不能同时使用；白名单模式会丢弃没有 `net_device` 的 SKB，黑名单模式会放行没有 `net_device` 的 SKB。

dropwatch 启动时自动检测 `devlink:devlink_trap_report`。内核支持时同时加载软硬件丢包探针；不支持时记录 warning 并仅加载软件丢包探针。硬件丢包采集还要求网卡驱动注册 devlink drop trap，并将目标 trap action 配置为 `trap`。action 为 `drop` 时硬件不会向 CPU 提供报文副本，dropwatch 无法获取报文。

pprof 默认关闭；传入 `--enable-pprof` 后监听 `127.0.0.1:6000`，端口被占用时启动失败。采集的是本工具进程，不是 huatuo-bamai 或被追踪的目标进程。

### 硬件丢包

dropwatch 无需额外启动参数。使用前确认内核、驱动和目标 trap 均满足条件：

```bash
# 1. 确认内核提供 devlink trap tracepoint
test -e /sys/kernel/tracing/events/devlink/devlink_trap_report/id || \
  test -e /sys/kernel/debug/tracing/events/devlink/devlink_trap_report/id

# 2. 查看 devlink 设备及驱动注册的 trap
sudo devlink dev show
sudo devlink trap show <bus/device>

# 3. 为目标 DROP trap 启用报文上报
sudo devlink trap set <bus/device> trap <trap-name> action trap

# 4. 启动 dropwatch，并只查看硬件丢包
sudo dropwatch --bpf-path bpf/net_dropwatch.o --output-format json 2>/dev/null | \
  jq -c 'select(.drop_source == "hardware")'
```

`<bus/device>` 使用 `devlink dev show` 返回的设备标识，例如 `pci/0000:03:00.0`。诊断结束后应将 trap 恢复为变更前的 action。

该能力只采集驱动通过 `DEVLINK_TRAP_TYPE_DROP` 上报的报文，不会采集所有硬件报文，也不等同于网卡硬件丢包计数器。硬件队列满等丢包只有在驱动将其实现为 devlink drop trap 并上报时才可见；`exception` 和 `control` 类型的 trap 不会上报为丢包事件。

`--filter`、`--device`、`--device-excluded` 和 `--max-events-per-second` 同时作用于软件与硬件事件。文本输出将硬件原因表示为 `reason=<group>/<trap> drop_source=hardware`；JSON 输出使用独立的 `drop_reason_group`、`drop_reason` 和 `drop_source` 字段。

`tcpshark --with-dropwatch` 复用相同的来源分类和 reason 解析，也自动启用可用的硬件采集；成功关联时保留相同的 `drop_source`、`drop_reason` 和 `drop_reason_group`。参见 [重传关联说明](/docs/best-practice/tcpshark_zh.md)。

### 常用命令

```bash
# 文本格式输出，监控所有设备的 TCP 丢包
sudo dropwatch --bpf-path bpf/net_dropwatch.o --filter "tcp"

# 只监控 eth0 上的丢包
sudo dropwatch --bpf-path bpf/net_dropwatch.o --device eth0 --output-format json

# 排除 loopback
sudo dropwatch --bpf-path bpf/net_dropwatch.o --device-excluded lo --output-format json

# 设备过滤与协议过滤组合
sudo dropwatch --bpf-path bpf/net_dropwatch.o --device eth0 --filter "tcp and port 443" --output-format json

# 抓取 60 秒后退出
sudo dropwatch --bpf-path bpf/net_dropwatch.o --filter "tcp and port 443" --duration 60 --output-format json

# 转发 60 秒的事件，结束时等待存储确认
sudo dropwatch --bpf-path bpf/net_dropwatch.o --filter "tcp" --duration 60 --output-format stream --output-path /var/run/huatuo-toolstream.sock

# 采集 10 秒 JSON 输出，并排除调用栈包含 ip_finish_output 的事件
sudo dropwatch --output-format json --duration 10 --bpf-path bpf/net_dropwatch.o | jq -c 'select([.stack[]? | .[-1].name] | join("\n") | test("ip_finish_output") | not)'

# 采集 10 秒 JSON 输出，只打印除 stack 之外的字段
sudo dropwatch --output-format json --duration 10 --bpf-path bpf/net_dropwatch.o | jq -c 'del(.stack)'
```

过滤规则只匹配每组最后一帧的 `name`，用换行符连接。上例排除包含 `ip_finish_output` 的物理栈，去掉 `| not` 即可只保留匹配事件。

`del(.stack)` 只从 jq 输出中删除 `stack` 字段，适合只查看时间、设备、进程、`packet_*` 元数据和 `layers` 协议字段。如需在存储前由用户态按调用栈过滤，可通过 huatuo-bamai 配置 `EventTracing.IssuesList` 实现（见“与 huatuo-bamai 集成”）。

## 事件字段

每条丢包事件以 NDJSON 对象（`types.DropWatchTracing`）表示。

| 字段                     | 类型     | 说明                                          |
| ------------------------ | -------- | --------------------------------------------- |
| `observed_timestamp`     | string   | 用户态接收/格式化事件时生成的 UTC 时间（RFC3339Nano），不是内核 hook 时间 |
| `kernel_observed_timestamp` | string | 内核观测事件的 UTC 时间（RFC3339Nano），由原始单调时钟转换。 |
| `type`                   | string   | 预留 TCP 事件类型，当前未设置（`1` 普通丢包、`2` SYN flood、`3`/`4` listen overflow） |
| `drop_source`            | string   | 丢包来源：`software` 表示内核协议栈，`hardware` 表示 devlink DROP trap |
| `drop_reason`            | string   | 软件丢包为 `SKB_DROP_REASON_*`；无法从内核 BTF 解析时记录 warning 并回退为数字。硬件丢包为 devlink trap 名称 |
| `drop_reason_group`      | string   | devlink trap 分组名称，用于归类硬件丢包；软件丢包不输出该字段 |
| `drop_location`          | string   | 软件丢包的 `kfree_skb` 调用地址（十六进制）；硬件丢包不输出该字段 |
| `comm`                   | string   | 丢包时的进程名                                |
| `pid`                    | uint64   | 进程 TGID                                     |
| `container_id`           | string   | 容器 ID（由 huatuo-bamai 解析填充，omitempty）|
| `memory_cgroup_css_addr` | string   | 内存 cgroup CSS 地址，用于容器归属解析        |
| `net_namespace_cookie`   | uint64   | 网络命名空间 cookie，用于容器归属解析         |
| `net_namespace_inum`    | uint32   | 网络命名空间 inum，用于容器归属解析           |
| `netdev_name`            | string   | 网络设备名（如 `eth0`）                       |
| `netdev_ifindex`         | uint32   | 网络接口索引                                  |
| `netdev_queue_mapping`   | uint32   | TX 队列映射                                   |
| `netdev_linkstatus`      | []string | 网络设备链路标志                              |
| `packet_skb_addr`        | string   | SKB 地址（十六进制，omitempty）              |
| `packet_eth_proto`       | string   | 原始 EtherType（十六进制，如 `0x0800`）       |
| `packet_len_bytes`       | uint32   | 内核 `skb->len` 快照；表示 SKB 逻辑长度，可能与线上帧长度不同 |
| `layers`                 | object   | 分层协议解析结果，缺失的层会省略              |
| `stack` | 二维数组 | 每个采样地址对应一组帧，内联帧从内向外排列，最后一帧的 `name` 为物理函数名或地址。无源码时只保留 `name`，无采样地址时省略整个字段。 |

`stack` 的类型从字符串改为按采样地址分组的二维帧数组。请同步升级 `dropwatch` 和 `huatuo-bamai`。历史事件仍使用原来的类型。

升级前请将所有写入方一起切换到新索引。旧索引的 `tracer_data.stack` 和 `tracer_data.io_schedule_timeout_stacks.stack` 文本映射会拒绝对象数组。新版本的 Dropwatch 和 `sched_tick` 共用分组栈格式，dload 使用 `task_stacks`。保留旧索引用于查询历史事件。

硬件事件的 `stack` 表示驱动调用 devlink trap 上报接口时的内核调用栈，不代表 ASIC 内部的实际丢弃位置。定位硬件原因时应以 `drop_reason_group`、`drop_reason`、设备信息和驱动文档为主。

`layers` 使用固定字段表达协议栈，不再依赖单独的协议枚举：

| 字段           | 说明                                                         |
| -------------- | ------------------------------------------------------------ |
| `layers.label` | 协议组合标签，如 `IPv4/TCP`、`IPv6/UDP`、`ARP`、`unknown`    |
| `layers.ether` | 存在真实 Ethernet header 时输出二层字段：`saddr`、`daddr`、`type`、`len`；仅 IEEE 802.3 framing 的 `len` 非零 |
| `layers.ipv4`  | IPv4 字段：`version`、`ihl`、`tos`、`len`、`id`、`flags`、`frag_offset`、`ttl`、`protocol`、`checksum`、`saddr`、`daddr` |
| `layers.ipv6`  | IPv6 字段：`version`、`traffic_class`、`flow_label`、`len`、`next_header`、`hop_limit`、`saddr`、`daddr` |
| `layers.tcp`   | TCP 字段：`sport`、`dport`、`seq`、`ack_seq`、`data_offset`、`window`、`checksum`、`urgent`、`sk_state` |
| `layers.udp`   | UDP 字段：`sport`、`dport`、`len`、`checksum`                |
| `layers.icmp`  | ICMP/ICMPv6 字段：`type`、`code`、`checksum`、`id`、`seq`；ICMPv6 Echo 请求/应答包含标识符和序号，其他 ICMPv6 消息省略这两个字段 |
| `layers.arp`   | ARP 字段：`addr_type`、`protocol`、`hw_address_size`、`prot_address_size`、`operation`、`sender_mac`、`sender_ip`、`target_mac`、`target_ip` |

ICMPv6 Echo Request/Reply（类型 128/129）仅在捕获完整四字节 Echo 字段时
填充 `id`、`seq`。Echo 字段截断时保留通用 ICMPv6 字段，ID/Seq 为零；
通用头也被截断时仍保留已解码的 IPv6 层，`layers.icmp` 不存在。
其他 ICMPv6 消息类型不填充 Echo 字段。

JSON 分别省略值为零的 `id`、`seq`；文本仅在两者都为零时省略它们。
因此，输出字段缺失无法区分未包含或截断的 Echo 字段与合法的零值。

## 与 huatuo-bamai 集成

huatuo-bamai 以子进程形式启动 `dropwatch`，并通过 `--output-format stream` 将事件发送到内置处理流程，并最终存储到 Elasticsearch。典型参数如下：

```bash
dropwatch \
  --bpf-path <CoreBpfDir>/net_dropwatch.o \
  --output-format stream --output-path /var/run/huatuo-toolstream.sock \
  --output-sync-mode async --tracer-type event \
  --filter "tcp"
```

### 配置项

```toml
[EventTracing]
    # huatuo-bamai 取 stack 每个非空组最后一帧的 name，用换行符拼成物理调用栈。
    # 物理调用栈匹配 IssuesList 中的正则时，huatuo-bamai 丢弃该事件。单独运行 dropwatch 时不应用这些规则。
    # 默认值: []
    IssuesList = []

[EventTracing.Dropwatch]
    # 主内核默认只查符号（0）。1 补充文件和行号，2 再展开可用的内联帧。
    KernelLineMode = 0

    # standalone dropwatch 使用的 tcpdump filter。
    # 默认值: "tcp"
    Filter = "tcp"

    # 转发给 dropwatch --max-events-per-second。
    # 默认值: 100
    MaxEventsPerSecond = 100

[EventTracing.TCPRetransmit]
    # 使用 tcpshark 私有的 embedded dropwatch source。
    EnableDropwatch = false
```

standalone dropwatch 始终输出 raw `DropWatchTracing`。TCP 重传 local 关联会加载另一份 `net_dropwatch.o`，两个输入统一使用 `EventTracing.TCPRetransmit.Filter`，并且只输出定型后的 `TCPRetransmitTracing` 结果。两种模式可以并行；embedded drop 不会重复保存成 raw event。

### 噪声过滤

默认不启用任何调用栈噪声过滤。配置 `EventTracing.IssuesList` 后，huatuo-bamai 才会丢弃匹配事件。下表是可由运维人员配置的候选模式；启用前应结合本机内核和工作负载验证：

| 模式                                  | 调用栈帧前缀                       | 原因                                                         |
| ------------------------------------- | ---------------------------------- | ------------------------------------------------------------ |
| ARP/邻居表到期                        | `neigh_invalidate/`                | 邻居表项到期清理，不影响任何活跃数据流。可从 `EventTracing.IssuesList` 移除对应规则以关闭过滤。 |
| bnxt 网卡 TX 完成                     | `bnxt_tx_int/` 或 `__bnxt_tx_int/` | Broadcom bnxt 网卡驱动在 DMA 发送完成后调用 `kfree_skb` 释放 SKB，此为正常行为，非丢包。 |

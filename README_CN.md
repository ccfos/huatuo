<p align="center">
  <img src="docs/img/huatuo-logo-v4.png" alt="Cube Sandbox Logo" width="140" />
</p>

<h1 align="center">HUATUO 华佗</h1>

<p align="center">
  <strong>Kernel-wide Insight, Instant Observability, AutoTracing, Continuous Profiling</strong>
</p>

<p align="center">
  <a href="https://github.com/ccfos/huatuo/stargazers"><img src="https://img.shields.io/github/stars/ccfos/huatuo?style=social" alt="GitHub Stars" /></a>
  <a href="https://hub.docker.com/u/huatuo"><img alt="Docker Pulls" src="https://img.shields.io/docker/pulls/huatuo/huatuo-bamai?style=social"/></a>
  <a href="https://github.com/ccfos/huatuo/issues"><img src="https://img.shields.io/github/issues/ccfos/huatuo" alt="GitHub Issues" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-green" alt="Apache 2.0 License" /></a>
  <a href="./CONTRIBUTING.md"><img src="https://img.shields.io/badge/PRs-welcome-brightgreen" alt="PRs Welcome" /></a>
  <a href="https://landscape.cncf.io/?item=observability-and-analysis--observability--huatuo"><img src="https://img.shields.io/badge/CNCF-Landscape-0C66E4" alt="CNCF Landscape" /></a>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/⚡_eBPF-Zero_Instrumentation-blue" alt="Fast startup" />
  <img src="https://img.shields.io/badge/🔒_Observability-Agent_Sandbox,_Linux_Kernel,_Hardware_Level-critical" alt="Hardware-level observability" />
  <img src="https://img.shields.io/badge/📦_Deploy-Large_Scale-orange" alt="large scale" />
</p>

<p align="center">
  <a href="./README.md"><strong>English README</strong></a> ·
  <a href="https://docs.huatuo.tech/en/latest/quick-start/"><strong>Quick Start</strong></a> ·
  <a href="https://docs.huatuo.tech/"><strong>Documentation</strong></a> ·
</p>

---

## 什么是 HUATUO

**HUATUO（华佗）** 是由滴滴开源并依托中国计算机学会（CCF）孵化的操作系统内核深度观测项目。它应用于通用计算、AI 计算、智驾系统以及裸金属基础服务等场景。
通过整合 **kprobe**、**tracepoint**、**ftrace** 和 **eBPF** 等 Linux 内核动态追踪技术，HUATUO 提供了多维度的内核洞察力：更精细化的指标、异常事件驱动的内核运行时上下文捕获，以及智能化的自动追踪。项目已构建起一套完整的 Linux 内核深度可观测体系架构。
HUATUO 已在滴滴生产环境中实现规模化部署，在诸多故障场景中发挥作用，有效保障了云原生操作系统的高可用性和性能优化。通过持续演进，HUATUO 旨在将 eBPF 可观测性技术推向更细粒度、更低开销和更高效率。

HUATUO 已进入 [CNCF Landscape](https://landscape.cncf.io/?item=observability-and-analysis--observability--huatuo).

## 核心特性

- **内核全景观测**：基于 BPF 技术，保持性能损耗低于 1%，实现对内存管理、CPU 调度、网络及块 I/O 等核心子系统的全栈、全维度、全景观测。
- **异常事件诊断**：构建事件驱动的运行时上下文捕获机制，精准埋点内核慢速、异常路径。当发生缺页异常、调度延迟、锁竞争等关键事件时自动触发，即刻生成包含寄存器状态、调用堆栈、资源占用等详细诊断信息。
- **全自动化追踪**：采用启发式追踪算法，解决云原生复杂环境下典型的性能毛刺故障。针对 CPU idle 掉底、CPU sys 突增、I/O 突增、Loadavg 突增等棘手问题，实现自动化快照留存与根因诊断。
- **持续性能剖析**：持续对操作系统内核，业务应用进行全方位性能剖析，涉及 CPU、内存、I/O、 锁、以及各种解释性编程语言，力助业务持续的优化迭代更新。在全链路压测、故障注入、容灾演练等场景中发挥作用。
- **异构硬件观测**：全面覆盖 CPU、内存、PCIe、网卡、存储等通用基础设施，并深度扩展至 GPU、NPU 等 AI 加速器。
- **开源技术生态融合**：无缝对接 Prometheus、Grafana、Pyroscope、Elasticsearch 等主流开源可观测技术栈。支持物理机与云原生部署，自动感知 K8S 容器资源/标签/注解。通过零侵扰、内核可编程的 eBPF 技术，实现兼容主流硬件平台与 Linux 发行版。

## MCP 支持

HUATUO 通过 [Model Context Protocol（MCP）](./docs/reference/mcp_zh.md) 将内核观测融入 AI 诊断流程，连接指标异常、故障现场与性能剖析，为故障定位和性能优化提供可追溯的依据。

- **异常洞察**：结合指标趋势、变化检测与基线对比，识别异常特征，聚焦关键排查范围。
- **现场追溯**：通过 AutoTracing 记录，回溯 CPU idle 掉底、CPU sys 突增、Dload 异常等场景，深入分析异常发生时的故障上下文。
- **瓶颈分析**：结合函数热点、采样权重与调用栈差异，揭示性能开销分布，支撑瓶颈定位与性能回退分析。
- **证据复核**：配置 Grafana 后，对接指标看板及火焰图，将 AI 分析与可视化观测结果衔接，便于验证诊断依据。

```json
{
  "mcpServers": {
    "huatuo": {
      "url": "http://127.0.0.1:12740/v1/mcp",
      "headers": {
        "Authorization": "Bearer <token>"
      }
    }
  }
}
```

## 整体大图

![](/docs/img/huatuo-arch-vendor.svg)

## 开源生态

![](/docs/img/huatuo-ecosystem.svg)

## 快速上手

- **HuaTuo 在线演示** (<http://console.huatuo.tech:3000/dashboards>)

- **极速体验**

  使用 Docker 一键启动华佗核心服务：
    ```bash
    $ docker run --privileged --pid=host --cgroupns=host --network=host -v /sys:/sys -v /run:/run huatuo/huatuo-bamai:latest
    ```

  在另一终端获取指标：
    ```bash
    $ curl -s localhost:19704/metrics
    ```

- **快速搭建**

  使用 Docker Compose 一键启动 Elasticsearch、Prometheus、Grafana 和 huatuo 全栈服务：
    ```bash
    $ make compose-dev-up
    ```
  服务启动后，通过浏览器访问 http://localhost:3000 即可查看监控大盘。

    ![](/docs/img/quickstart-components.png)
  
    <div style="text-align: center; margin: 8px 0 20px 0; color: #777;">
    <small>
    HUATUO 组件运行示意图<br>
    </small>
    </div>

    ![](/docs/img/quickstart-continuous-profiling.png)

    ![HuaTuo AutoTracing Event](/docs/img/quickstart-autotracing-event.png)

- **注意**
  请勿将 latest 标签的镜像部署至生产环境，此为开发测试分支。请使用正式发版的镜像或二进制文件。

## 内核版本

支持 4.18 及之后的所有内核版本。以下为主要测试过的内核与操作系统发行版。

| HUATUO | Kernel | OS |
| :--- | :--- | :--- |
| 1.0.0 | 4.18.x | CentOS 8.x |
| 2.4.0 | 4.18.x | Rocky Linux 8.10 |
| 1.0.0 | 5.4.x | OpenCloudOS V8 |
| 1.0.0 | 5.4.x | Ubuntu 20.04.6 LTS |
| 1.0.0 | 5.10.x | Anolis OS 8.10 |
| 1.0.0 | 5.10.x | openEuler 22.03 LTS-SP4 |
| 2.4.0 | 5.14.x | Rocky Linux 9.8 |
| 1.0.0 | 5.15.x | Ubuntu 22.04.5 LTS |
| 2.4.0 | 6.1.x | Debian 12 (bookworm) |
| 1.0.0 | 6.6.x | Anolis OS 23.3 |
| 1.0.0 | 6.6.x | OpenCloudOS V9 |
| 1.0.0 | 6.6.x | openEuler 24.03 LTS-SP4 |
| 1.0.0 | 6.8.x | Ubuntu 24.04.4 LTS |
| 2.4.0 | 6.12.x | Debian 13 (trixie) |
| 1.0.0 | 6.14.x | Fedora 42 |
| 2.4.0 | 6.19.x | Fedora Linux 44 |
| 2.3.0 | 7.0.x | Ubuntu 26.04 LTS |


## 社区维护者

| 姓名 | 社区角色 | 技术方向 |
| :--- | :--- | :--- |
| [Tonghao Zhang](https://x.com/hao_0022) | 维护者 | Linux 内核开发者，eBPF、网络、OVS 和 DPDK 贡献者。 |
| [Jason Xing](https://www.linkedin.com/in/jasonxing/) | TOC 成员 | Linux 内核 Netdev 审阅者、Netdev Conf 程序委员会成员、LPC Observability 微型会议组织者、IETF TCP RST Diagnostic Payload 发起人。 |
| [Lance Yang](https://github.com/ioworker0) | TOC 成员 | Linux 内核开发者、THP 与 RMAP 审阅者、hung task detector 维护者。 |
| [Leon Hwang](https://github.com/Asphaltt) | TOC 成员 | Linux 内核开发者、eBPF 子系统贡献者、bpfsnoop 作者。 |
| [Menglong Dong](https://www.linkedin.com/in/menglong-dong) | TOC 成员 | Linux 内核开发者、eBPF 与网络子系统贡献者、nettrace 作者。 |
| [Nan Li](https://github.com/lanenson) | 维护者 | Linux 内核开发者、RAID 子系统审阅者。 |

## 社区共建
- ❇️ 真诚欢迎每一位用户、开发者、公司以及组织，使用华佗监控、积极反馈 Bug、提交功能需求、分享最佳实践，共建专业、活跃的华佗开源社区。
- ❤️ 贡献者
<a href="https://github.com/ccfos/huatuo/graphs/contributors">
  <img src="https://contrib.rocks/image?repo=ccfos/huatuo" />
</a>

## Go 客户端

对外提供的 Go 客户端位于 `client/`。Node 客户端文件使用 `node_` 前缀。

```go
package main

import (
	"context"
	"encoding/json"

	nodeapi "github.com/ccfos/huatuo/apis/v1/node"
	"github.com/ccfos/huatuo/client"
)

func updateNodeConfig(ctx context.Context, address client.NodeAddress) error {
	nodeClient, err := client.NewNode(&client.NodeConfig{
		BearerToken: "node-token",
	})
	if err != nil {
		return err
	}
	return nodeClient.UpdateConfig(ctx, address, &nodeapi.UpdateConfigRequest{
		Config: map[string]json.RawMessage{
			"Runtime.CPULimitCores": json.RawMessage("1.5"),
		},
	})
}
```

## 文档

完整文档请访问: [https://docs.huatuo.tech/](https://docs.huatuo.tech/)

## 联系我们
- 微信群（备注姓名+单位）和公众号：

![](/docs/img/contact-weixin.png)


## 开源协议
该项目采用 Apache License 2.0 协议开源，BPF 代码采用 GPL 协议。

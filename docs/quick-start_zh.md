---
title: 快速开始
description: 
date: 2026-07-27
type: docs
weight: 1
---

你可以选择[在线体验](#在线体验)、[运行容器](#运行容器)或[源码构建](#源码构建)。在本机运行采集器需要 Linux 环境。容器方式还需安装 Docker，并具备示例所需的权限。

## 在线体验

访问 [console.huatuo.tech:3000](http://console.huatuo.tech:3000)，在线体验 HuaTuo 的实际运行效果，查看主机和容器的内核指标、异常事件及火焰图。

使用 Grafana 默认账号登录，用户名为 `admin`，密码为 `admin`。

- [HuaTuo AutoTracing Event](http://console.huatuo.tech:3000/d/huatuo-autotracing-and-events)

  ![HuaTuo AutoTracing Event](/docs/img/quickstart-autotracing-event.png)

- [HuaTuo Host Metrics](http://console.huatuo.tech:3000/d/huatuo-metrics-for-hosts)

  ![HuaTuo Host Metrics](/docs/img/quickstart-metrics-host.png)

- [HuaTuo Container Metrics](http://console.huatuo.tech:3000/d/huatuo-metrics-for-containers)

  ![HuaTuo Container Metrics](/docs/img/quickstart-metrics-container.png)

## 运行容器

![HUATUO 组件数据流](/docs/img/quickstart-data-flow.png)

### Docker

以下镜像默认关闭容器信息获取和 Elasticsearch 存储。启动采集器：

```bash
$ docker run --privileged --pid=host --cgroupns=host --network=host -v /sys:/sys -v /proc:/proc -v /run:/run huatuo/huatuo-bamai:latest
```

在另一个终端获取指标：

```bash
$ curl -s localhost:19704/metrics
```

接口返回 Prometheus 格式的指标时，说明指标服务可访问。事件和自动追踪结果写入容器内的 `huatuo-local` 目录；未触发采集时，目录可能没有记录。可在测试环境构造目标活动或调整对应阈值，再检查记录。

### Docker Compose

在仓库根目录执行以下命令，启动 [Elasticsearch](https://www.elastic.co)、[Prometheus](https://prometheus.io)、[Grafana](https://grafana.com) 和 HUATUO 组件：

```bash
$ docker compose --project-directory ./build/docker up
```

服务启动后访问 [Grafana](http://localhost:3000)，默认管理员账户和密码均为 `admin`。**HuaTuo AutoTracing Event** 的各面板在采集到对应结果后显示数据。数据源和仪表盘配置见[数据源配置](/docs/best-practice/datasource_zh.md)。

![huatuo-bamai 运行流程](/docs/img/quickstart-components.png)

## 源码构建

### 构建镜像

在项目根目录构建包含 `huatuo-bamai`、BPF 对象及工具的镜像：

```bash
$ docker build --network host -t huatuo/huatuo-bamai:latest .
```

### 运行采集器

运行构建出的镜像：

```bash
$ docker run --privileged --pid=host --cgroupns=host --network=host -v /sys:/sys -v /proc:/proc -v /run:/run huatuo/huatuo-bamai:latest
```

也可复制容器 `/home/huatuo-bamai` 下的文件后，在本地运行：

```bash
$ ./huatuo-bamai --region example --config huatuo-bamai.conf
```

长期运行时，按环境选择 [systemd](/docs/deployment/systemd_zh.md) 或 [Kubernetes](/docs/deployment/kubernetes_zh.md) 部署。

## 配置

完整字段、默认值和生效条件见[节点配置](/docs/configuration/huatuo-bamai-configuration_zh.md)。

### 容器信息

华佗通过 kubelet 同步 Pod 和容器信息。在 `[Pod.KubeletSync]` 下选择同步方式。要关闭同步，将 `Mode` 设为 `"Disabled"`，并清空或删除 `CredentialFile`。

```toml
[Pod.KubeletSync]
    Mode = "ClientCertificate"
    CredentialFile = "/etc/kubernetes/pki/apiserver-kubelet-client.crt,/etc/kubernetes/pki/apiserver-kubelet-client.key"
```

### 存储

指标由 `:19704/metrics` 暴露，需配置 Prometheus 抓取和保存。事件与自动追踪结果按已启用的存储后端写入。以下分别为 Elasticsearch 和本地文件配置示例：

```toml
[Storage.Elasticsearch]
    Address = "http://127.0.0.1:9200"
    Username = "elastic"
    Password = "huatuo-bamai"
    Index = "huatuo_bamai"
```

```toml
# tracer's record data
# Path: all but the last element of path for per tracer
# RotationSizeMiB：单个记录文件轮转前的最大容量
# MaxRotatedFiles：保留的轮转文件数量上限
[Storage.LocalFile]
    Path = "huatuo-local"
    RotationSizeMiB = 100
    MaxRotatedFiles = 10
```

### 事件阈值

按业务负载调整 `huatuo-bamai.conf` 中支持配置的事件和自动追踪阈值。触发条件、适用范围及默认值因采集器而异，应在目标环境验证。

### 资源限制

Kubernetes 和 systemd 部署默认由 kubelet 或 systemd 管理 HUATUO 的 cgroup，HUATUO 不会迁移自身 PID。只有直接运行且没有外部管理器时，才使用 `--enable-cgroup` 并配置：

```toml
[Runtime]
    StartupCPULimitCores = 0.5
    CPULimitCores = 2.0
    MemoryLimitMiB = 2048
```

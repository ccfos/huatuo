---
title: 容器部署
type: docs
description: 
author: HUATUO Team, hao022
date: 2026-01-11
weight: 1
---

本文说明使用 Docker 运行采集器，或通过 Compose 启动完整环境。镜像版本见[镜像仓库](https://hub.docker.com/r/huatuo/huatuo-bamai/tags)。

## Docker

```bash
docker run --detach \
  --name huatuo-bamai \
  --restart unless-stopped \
  --privileged \
  --pid=host \
  --cgroupns=host \
  --network=host \
  --cpus=2 \
  --memory=2g \
  --volume /sys:/sys \
  --volume /proc:/proc \
  --volume /run:/run \
  huatuo/huatuo-bamai:latest
```

> 注意：容器内置的默认配置不会连接 kubelet 和 Elasticsearch。

生产环境应限制 CPU 和内存，避免异常采集任务影响宿主机业务。Docker 的容器 cgroup
负责资源限制；Huatuo 默认不创建自身 cgroup，也不要在 Docker 部署中传入
`--enable-cgroup`。

通过以下命令确认限制已经生效，并观察实际使用量：

```bash
docker inspect huatuo-bamai \
  --format 'NanoCPUs={{.HostConfig.NanoCpus}} Memory={{.HostConfig.Memory}}'
docker stats huatuo-bamai
```

示例值为初始基线，应根据节点规格、采集任务和资源峰值调整。

## Docker Compose

通过 [Docker Compose](https://docs.docker.com/compose/) 可在本地快速搭建一套完整环境，自行管理采集器、Elasticsearch、Prometheus、Grafana 等组件。

```bash
$ docker compose --project-directory ./build/docker up
```

Docker Compose 安装方法见[安装说明](https://docs.docker.com/compose/install/linux/)。

Compose 自动安装 IO 周期总览和性能剖析标签过滤使用的 Business Charts（`volkovlabs-echarts-panel`）；
使用已有 Grafana 实例时，需自行安装该插件。

### 开发栈持续性能剖析

已有开发栈首次切换到共享卷前，请备份需要保留的 Elasticsearch 索引、Prometheus 指标和 Grafana 数据。
Compose 不会自动迁移旧容器或其他卷中的数据。

在仓库根目录启动已配置 ES 存储、API 鉴权和 Grafana 数据源的开发栈：

```bash
make compose-dev-up
```

Elasticsearch、Prometheus 和 Grafana 共用当前 Compose 项目中 `huatuo-data` 卷的根目录。
`data-init` 将根目录权限设为 `1777`，各服务可以使用各自的用户身份创建文件。
该共享目录仅适用于本地开发。

Grafana、API Server 和采集器会等待 Elasticsearch 的 HTTP 检查和 Prometheus 的
`/-/ready` 检查通过。采集器还会等待 Grafana 就绪。Elasticsearch 的 HTTP 检查通过后，
仍可能存在无法写入的索引。

开发栈通过 `GF_USERS_HOME_PAGE` 在 Grafana 首页打开自动追踪事件仪表盘，预选地域
`pre-test` 和采集器容器的主机名 `huatuo-dev-node`。从仪表盘列表直接打开时，
筛选器按名称升序选择首个可用值。

开发栈的 `cpuidle` 和 `cpusys` 自动追踪默认使用 `profiler` 采集 CPU 剖析数据。

固定凭据仅用于开发环境；修改 `build/docker/.env` 的 ES 密码时，同步修改
`build/docker/devconf/` 下两份服务配置和 Grafana ES 数据源。

采集脚本需要 Bash、`curl`、`jq`、`kubectl`、`ip`、`crictl` 以及本机 Kubernetes 节点。
容器模式需要 `gcc:14` 镜像，每次采集 20 秒。IRQ 模式使用下文的 PostgreSQL 和 pgbench 镜像，采集 60 秒。
启动成功后，在仓库根目录选择采集模式。

```bash
# 默认采集临时容器的 on-CPU
./build/docker/run_test_cpu_profiling.sh
# 采集容器的 off-CPU 等待时间
./build/docker/run_test_cpu_profiling.sh --offcpu
# 采集宿主机 softirq 计数
./build/docker/run_test_cpu_profiling.sh --irq
# 按顺序运行六种模式
./build/docker/run_test_cpu_profiling.sh --oncpu --offcpu \
  --virtual-alloc --physical-alloc --physical-usage --irq
```

IRQ 仅采集宿主机，其余五种模式仅采集容器；不接受 `--with-host`、`--with-container`。
六种模式开关可组合，顺序不限，重复开关只生效一次；省略模式时选择 on-CPU。
`--virtual-alloc`、`--physical-alloc` 分别观测虚拟地址空间和物理页分配，
`--physical-usage` 观测本次采样跟踪的存活物理页，不是进程总 RSS。
容器模式使用独立负载 Pod。IRQ 采集 pgbench 所在 CPU 的 softirq，验证样本中包含 pgbench 触发的 `NET_RX`，
并输出一个计数窗口和 `irq_context`、`irq_type`、`irq_vector` 等标签。IRQ 采集受节点端采样限流影响。
`raw.json` 中的 `dropped_samples` 记录丢弃样本，火焰图计数不代表中断总次数。
两类模式均验证原始数据和 Grafana 火焰图。

Grafana 的 **Profile type** 分别显示两种分配模式，类型为
`memory:virtual_alloc:bytes:space:bytes` 和 `memory:physical_alloc:bytes:space:bytes`。

完成后打开输出中的 Grafana 地址查看火焰图，首次登录为 `admin / admin`。
每个采集任务的结果和诊断文件保存在 `results` 中该任务的 `output_dir`。
容器临时负载在退出时清理，已采集结果仍可查询。标签过滤操作见
[查看火焰图](/docs/best-practice/continuous-profiling_zh.md#5-查看火焰图)。

脚本用于默认开发栈；自定义采集请求见 [Profiling API](/docs/reference/profiling-api_zh.md)。

也可以直接部署并压测 Redis 或 PostgreSQL，采集服务容器的火焰图：

```bash
./build/docker/run_test_redis_profiling.sh
./build/docker/run_test_postgres_profiling.sh
./build/docker/run_test_postgres_profiling.sh --offcpu
./build/docker/run_test_postgres_profiling.sh --oncpu --offcpu
./build/docker/run_test_postgres_profiling.sh --virtual-alloc --physical-alloc --physical-usage
./build/docker/run_test_postgres_profiling.sh --irq
```

运行前先执行 `make compose-dev-up` 启动开发栈。脚本需要 `curl`、`jq`、`kubectl`、`ip`、`crictl`
和本机 Kubernetes 节点，以及本机 containerd 的访问权限。脚本通过 `crictl` 预拉取缺少的业务镜像，
默认运行时地址为 `unix:///run/containerd/containerd.sock`，可通过 `CONTAINER_RUNTIME_ENDPOINT` 修改。
Redis 使用 `redis` 和 `redislabs/memtier_benchmark` 镜像。
PostgreSQL 服务端使用 `ubuntu/postgres:18-26.04_edge`，压测端使用
`postgres:18.7-bookworm` 中的 pgbench。
无需在宿主机安装压测工具。Redis 使用混合读写，采样 30 秒；PostgreSQL 每种模式采样 60 秒，
CPU 模式初始化临时数据后执行只读查询，内存模式通过重连和物化查询持续分配、触碰并短暂保留内存。
采样任务由 apiserver 创建，完成后停止压测，再生成火焰图地址。
采样成功时退出码为 0，输出 JSON 的 `grafana_url` 为火焰图地址，`output_dir` 为结果和压测日志目录。
失败时退出码非 0，`grafana_url` 为 `null`。退出时清理临时服务、数据和压测容器，保留开发栈和采集结果。
PostgreSQL 同时选择多种模式时，输出 `results` 数组，每项有独立的 `output_dir` 和 `grafana_url`；
任一模式失败时退出码非 0。PostgreSQL 的 `--irq` 将 pgbench 绑定到一个可用 CPU，在 TCP 压测期间采集该 CPU 的宿主机 softirq。
结果也包含同一 CPU 上的其他宿主机活动。off-CPU 沿用只读 pgbench 负载，不保证出现特定等待原因。

PostgreSQL 支持在启动 pgbench 前等待容器 CPU 持续处于低负载。以下命令等待 30 秒的空闲基线，再运行 60 秒只读压测。

```bash
./build/docker/run_test_postgres_profiling.sh --load-only --with-idle-time 30
```

`--load-only` 仅运行压测，`grafana_url` 为 `null`。成功输出中的 `region`、`hostname`、`container_id` 和 `window` 可用于 MCP 查询。
`--with-idle-time` 也可与采样模式一起使用，多模式运行时每轮都会等待。

试用结束后运行 `make compose-dev-down` 删除容器和开发镜像，保留数据卷。
在同一项目中再次运行 `make compose-dev-up` 会复用这些数据卷。

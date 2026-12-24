---
title: 数据源配置
type: docs
description:
author: HUATUO Team
date: 2026-05-05
weight: 2
---

Prometheus 抓取 HUATUO 暴露的指标，Elasticsearch 保存事件数据。本文介绍 Docker Compose 和 Kubernetes 环境下的数据源与仪表盘配置方法。

> 不要在同一节点同时运行 Docker Compose、systemd 和 Kubernetes 版本的
> huatuo-bamai。它们会争用 `19704` 端口和
> `/var/run/huatuo-toolstream.sock`。

## Docker Compose

`build/docker/` 提供已配置完成的 Prometheus、Elasticsearch、Grafana 和 HUATUO 组件。

```bash
export ELASTIC_PASSWORD=huatuo-bamai
docker compose --project-directory ./build/docker up -d
```

服务使用宿主机网络：

| 服务 | 地址 | 用途 |
|---|---|---|
| Elasticsearch | `http://localhost:9200` | 事件存储 |
| Prometheus | `http://localhost:9090` | 指标采集 |
| Grafana | `http://localhost:3000` | 可视化 |
| huatuo-apiserver | `http://localhost:12740` | Profiling/Tracing 任务接口与火焰图查询 |
| huatuo-bamai | `http://localhost:19704` | 指标和事件采集 |

Grafana 默认账号为 `admin/admin`。首次登录后应立即修改密码。

### 已预配置的数据源

数据源由 `build/docker/grafana/datasources/` 自动加载：

| 名称 | 类型 | UID |
|---|---|---|
| `huatuo-bamai-prom` | Prometheus | `huatuo-bamai-prom` |
| `huatuo-bamai-es` | Elasticsearch | `huatuo-bamai-es` |
| `huatuo-bamai-infinity` | Infinity | `huatuo-bamai-infinity-auto-flamegraph` |
| `huatuo-apiserver-pyroscope` | Pyroscope | `huatuo-apiserver-pyroscope` |
| `huatuo-apiserver` | Infinity | `huatuo-apiserver` |
| `huatuo-profile-options` | Infinity | `huatuo-profile-options` |
| `HuaTuo MCP Metrics` | Infinity | `huatuo-mcp-metrics` |

### 已预配置的仪表盘

仪表盘由 `build/docker/grafana/dashboards/` 自动加载：

- **v2.3.0 Metric Dashboard - Host View**，**IO** 分组包含磁盘 I/O 持续监控
- **v2.3.0 Metric Dashboard - Container View**
- **v2.3.0 HuaTuo AutoTracing Event**
- **Continuous Profiling**，通过 **Scope** 在宿主机和容器之间切换
- **MCP**
- AutoTracing Flame Redirect

在 **Metric Dashboard - Host View** 中，磁盘趋势和 `blk_iotrace` 共用顶部的 **region** 和 **hostname** 筛选项。**blk_iotrace** 分组将区间、延时、大小三张图及其共用筛选栏放在一起。磁盘列表随区域、主机和时间范围更新。

Compose 自动加载仪表盘和上表中的数据源。启动 Grafana 前，请在
`build/docker/grafana/datasources/pyroscope.yaml` 中配置 API 令牌。
即使只查看汇总，仪表盘也需要通过 `huatuo-profile-options` 查询主机、剖析类型和任务。
该数据源的令牌需要 `GET /v1/grafana/profiling/options` 权限。

**可选的 OnCPU 录制。** [配置录制存储和访问权限](/docs/reference/profiling-api_zh.md#在-grafana-拖选时间范围)后，
将 `build/docker/grafana/recording/datasource.yaml` 作为单独的文件挂载到 Grafana 容器的
`/etc/grafana/provisioning/datasources/` 目录，并向容器传入 `HUATUO_RECORDING_TOKEN`。
这样会增加一个 UID 为 `huatuo-oncpu-recordings` 的 Pyroscope 数据源。
该数据源与 `huatuo-profile-options` 使用同一个非管理员任务所有者的身份。
汇总和 AutoTracing 数据源的凭据单独配置。

## Kubernetes

Prometheus 可以通过 Pod 注解或 ServiceMonitor 采集 HUATUO 指标。两种方式选择一种即可，避免重复采集。

### Pod 注解

`build/huatuo-daemonset.minimal.yaml` 默认包含以下注解：

```yaml
template:
  metadata:
    annotations:
      prometheus.io/scrape: "true"
      prometheus.io/port: "19704"
      prometheus.io/path: "/metrics"
```

Helm Chart 根据 `build/charts/values.yaml` 中的以下配置生成注解：

```yaml
metrics:
  enabled: true
  port: 19704
  path: /metrics
```

Prometheus 需要启用 Kubernetes Pod 服务发现，并通过 relabel 读取注解：

```yaml
scrape_configs:
  - job_name: k8s-pods
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_annotation_prometheus_io_scrape]
        action: keep
        regex: "true"
      - source_labels:
          [__address__, __meta_kubernetes_pod_annotation_prometheus_io_port]
        action: replace
        regex: ([^:]+)(?::\d+)?;(\d+)
        replacement: $1:$2
        target_label: __address__
      - source_labels: [__meta_kubernetes_pod_annotation_prometheus_io_path]
        action: replace
        regex: (.+)
        target_label: __metrics_path__
      - source_labels: [__meta_kubernetes_namespace]
        action: replace
        target_label: kubernetes_namespace
      - source_labels: [__meta_kubernetes_pod_name]
        action: replace
        target_label: kubernetes_pod_name
```

### ServiceMonitor

ServiceMonitor 仅适用于安装了 Prometheus Operator 和 ServiceMonitor CRD 的集群。以下示例假设 Helm release 名和命名空间均为 `huatuo`。如果实际名称不同，需要同步修改命名空间和 `app.kubernetes.io/instance` 标签。

创建 `huatuo-service.yaml`：

```yaml
apiVersion: v1
kind: Service
metadata:
  name: huatuo
  namespace: huatuo
  labels:
    app.kubernetes.io/name: huatuo
    app.kubernetes.io/instance: huatuo
spec:
  clusterIP: None
  selector:
    app.kubernetes.io/name: huatuo
    app.kubernetes.io/instance: huatuo
  ports:
    - name: metrics
      port: 19704
      targetPort: 19704
      protocol: TCP
```

创建 `huatuo-servicemonitor.yaml`：

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: huatuo
  namespace: huatuo
  labels:
    release: prometheus
spec:
  namespaceSelector:
    matchNames:
      - huatuo
  selector:
    matchLabels:
      app.kubernetes.io/name: huatuo
      app.kubernetes.io/instance: huatuo
  endpoints:
    - port: metrics
      path: /metrics
      interval: 30s
      scrapeTimeout: 10s
```

`release: prometheus` 必须匹配 Prometheus 实例的 `spec.serviceMonitorSelector`。不同 Prometheus Operator 安装方式可能使用不同标签。

如果使用 `build/huatuo-daemonset.minimal.yaml`，Pod 标签是 `app: huatuo`，需要将 Service 的 `spec.selector` 改为：

```yaml
selector:
  app: huatuo
```

ServiceMonitor 选择的是 Service 的 `metadata.labels`，不是 Pod 标签。

应用配置：

```bash
kubectl apply -f huatuo-service.yaml
kubectl apply -f huatuo-servicemonitor.yaml
```

## Grafana 数据源

不使用 Docker Compose 时，在 Grafana 中手动添加数据源。

### Prometheus

- URL：`http://<prometheus-host>:9090`
- Access：Server (proxy)
- UID：`huatuo-bamai-prom`

### Elasticsearch

- URL：`http://<elasticsearch-host>:9200`
- Authentication：Basic Authentication
- Username：`elastic`
- Password：`<password>`
- Index name：`huatuo_bamai*`
- Time field name：`uploaded_timestamp`
- UID：`huatuo-bamai-es`

Provisioning 配置示例见 `build/docker/grafana/datasources/`。

## 导入仪表盘

Docker Compose 会自动加载仓库内置仪表盘。外部 Grafana 按以下步骤导入：

1. 打开 Grafana 的 **Dashboards** -> **Import**
2. 上传或粘贴 `build/docker/grafana/dashboards/*.json`
3. 点击 **Load**
4. 核对数据源 UID 与仪表盘一致。使用 Continuous Profiling 时，安装 Infinity 插件，
   按 `pyroscope.yaml` 配置数据源，将 URL 指向实际的 apiserver。
   查看 **OnCPU · Recording** 时还需配置上述可选录制数据源。
5. 点击 **Import**

也可以从 HUATUO 控制台导出仪表盘：

1. 访问 `http://console.huatuo.tech/dashboards`
2. 登录并选择仪表盘
3. 点击 **Export** -> **Export as JSON**
4. 勾选 "Export the dashboard to use in another instance"
5. 复制 JSON 并导入目标 Grafana

控制台登录凭证由部署管理员提供，不应保存在公开文档中。

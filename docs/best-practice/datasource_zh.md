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

### 已预配置的仪表盘

仪表盘由 `build/docker/grafana/dashboards/` 自动加载：

- **HuaTuo Host Metrics**，**IO** 分组包含磁盘 I/O 持续监控
- **HuaTuo Container Metrics**
- **HuaTuo AutoTracing Event**
- **HuaTuo Continuous Profiling**（宿主机和容器共用）
- AutoTracing Flame Redirect

如果复用的 Grafana 数据库中仍有上述四个 HuaTuo 仪表盘的旧 UID，请先备份数据库。
将这四个 JSON 文件暂时移出预配置目录，等 Grafana 移除旧仪表盘后再放入新版文件。
同时升级 huatuo-apiserver，并更新旧书签。

普通部署中，事件、宿主机指标和持续剖析仪表盘的地域和节点筛选器默认选择按名称升序排列的第一项。
容器视图依次选择 `region`、`container_namespace` 和 `container_hostname` 的首个可用值。
链接中指定的有效变量值优先。

在 **HuaTuo Host Metrics** 中，磁盘趋势和 `blk_iotrace` 共用顶部的 **region** 和 **hostname** 筛选项。**blk_iotrace** 分组将区间、延时、大小三张图及其共用筛选栏放在一起。磁盘列表随区域、主机和时间范围更新。

在 **HuaTuo Container Metrics** 中，普通指标显示所选地域、命名空间和容器主机名在各节点上的匹配序列。
IO 筛选器在此范围内单选目标，使用 **IO Node** 和 **IO Disk** 定位节点和磁盘。
如果书签中的 IO 目标超出顶部筛选范围，IO 图表会显示无数据。请重新选择范围内的 IO 目标。

更新已有书签时，按下表替换 URL 参数名。要恢复首项预选，请删除地域、节点、容器命名空间或容器主机名中值为 `$__all` 的参数（如 `var-region=$__all`）。保留这些参数仍会查询全部候选值。

| 原参数 | 新参数 |
| --- | --- |
| `var-host` | `var-hostname` |
| `var-ns` | `var-container_namespace` |
| `var-blk_iotrace_namespace` | `var-blk_iotrace_container_namespace` |
| `var-blk_iotrace_container_host` | `var-blk_iotrace_container_hostname` |
| `var-blk_iotrace_node` | `var-blk_iotrace_hostname` |

使用 Docker Compose 时不需要手动配置数据源或导入仪表盘。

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
4. 选择 `huatuo-bamai-prom` 和 `huatuo-bamai-es` 数据源
5. 点击 **Import**

也可以从 HUATUO 控制台导出仪表盘：

1. 打开[仪表盘列表](http://console.huatuo.tech:3000/dashboards)
2. 使用[在线体验](/docs/quick-start_zh.md#在线体验)中的账号登录并选择仪表盘
3. 点击 **Export** -> **Export as JSON**
4. 勾选 "Export the dashboard to use in another instance"
5. 复制 JSON 并导入目标 Grafana

自建 Grafana 的登录凭证由部署管理员提供，不应保存在公开文档中。

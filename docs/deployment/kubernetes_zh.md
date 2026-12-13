---
title: 集群部署
type: docs
description:
author: HUATUO Team, hao022
date: 2026-01-11
weight: 2
---

通过 DaemonSet 在 Kubernetes 节点上部署采集器。可直接应用清单，也可使用 Helm；选择一种方式即可。管理机需安装 kubectl，并能访问目标集群。

## 1. Kubernetes 清单部署

### 1.1 获取配置文件

```bash
curl -L -o huatuo-bamai.conf https://github.com/ccfos/huatuo/raw/main/huatuo-bamai.conf
```

### 1.2 修改配置文件

根据实际部署环境修改配置文件，例如调整存储后端、Pod 信息获取方式等配置项，详见[配置指南](/docs/configuration/huatuo-bamai-configuration_zh.md)。

**可选的 ServiceAccount Token 认证**

Pod 没有 kubelet 客户端证书时可使用此模式。kubelet 需启用 Token Webhook 认证和 Webhook 授权。保持 ServiceAccount 凭证自动挂载开启，使 Pod 获得 Token 和集群 CA。 [kubelet 认证与授权](https://kubernetes.io/docs/reference/access-authn-authz/kubelet-authn-authz/)

1. 将 `huatuo-bamai.conf` 的 `[Pod.KubeletSync]` 替换为以下配置，删除原先设置的客户端证书和私钥路径。

   ```toml
   [Pod.KubeletSync]
       Mode = "ServiceAccount"
       # CredentialFile = "/etc/kubernetes/pki/kubelet-ca.crt"
   ```

   DaemonSet 默认从 `status.hostIP` 注入 `KUBELET_HOST`。共用配置的多节点 DaemonSet 应留空 `KubeletAddress`，让每个 Pod 使用所在节点的地址。如果 kubelet 证书使用 DNS SAN，且每个节点的名称都可解析并匹配其证书，可在 DaemonSet 清单中把 `KUBELET_HOST` 的 `fieldRef.fieldPath` 改为 `spec.nodeName`。使用 Helm 时可修改模板或用 post-renderer 应用此变更。

   kubelet 证书由独立 CA 签发时，将 CA 挂载到 Pod，并将 `CredentialFile` 设为容器内的路径。部署前用同一份 CA 校验证书。将 `KUBELET_ADDRESS` 设为 `host:port`，例如 `192.0.2.10:10250` 或 `[2001:db8::10]:10250`。`NODE_IP` 只填 IP，`CA_FILE` 填 CA 文件路径。

   ```bash
   openssl s_client -connect "${KUBELET_ADDRESS}" -CAfile "${CA_FILE}" \
     -verify_ip "${NODE_IP}" -verify_return_error </dev/null
   ```

   使用 DNS 时，将 `KUBELET_ADDRESS` 设为节点主机名加端口，并改用 `-verify_hostname "${NODE_HOSTNAME}"`。

2. 授予访问 kubelet `/pods` 与 `/configz` 的 RBAC 权限：
   - **推荐（Kubernetes 1.33+，启用 `KubeletFineGrainedAuthz`）**：授予最小只读权限 `nodes/pods` 与 `nodes/configz` 的 `get`。
     - **Helm 部署**：在 2.5 节追加 `--set serviceAccount.create=true --set rbac.create=true`。
     - **清单部署**：创建 `ServiceAccount`、授予 `nodes/pods` 与 `nodes/configz` `get` 权限的 `ClusterRole` 与 `ClusterRoleBinding`，并在 DaemonSet 的 `spec.template.spec.serviceAccountName` 中引用该 `ServiceAccount`。
   - **旧版集群（未启用 `KubeletFineGrainedAuthz`）**：旧版 Kubernetes 不支持细粒度子资源授权，需改用 `nodes/proxy` 的 `get` 权限（Helm 部署需额外显式传入 `--set rbac.allowLegacyNodesProxy=true`）。**安全提示**：`nodes/proxy` 的 `get` 并非纯只读权限，同时允许通过 kubelet 的 WebSocket `GET` API 对节点容器执行 `exec`/`attach`/`portForward`，仅应在旧集群中按需开启并尽早迁移到细粒度授权。

### 1.3 创建 ConfigMap

```bash
kubectl create configmap huatuo-bamai-config \
  --namespace default \
  --from-file=./huatuo-bamai.conf \
  --dry-run=client -o yaml |
kubectl apply -f -
```

### 1.4 部署采集器

下载 DaemonSet 清单：

```bash
curl -L -o huatuo-daemonset.yaml \
  https://raw.githubusercontent.com/ccfos/huatuo/main/build/huatuo-daemonset.minimal.yaml
```

部署到生产环境前，将 `huatuo` 容器的 `resources` 调整为以下初始基线：

```yaml
resources:
  limits:
    cpu: "2"
    memory: 2Gi
  requests:
    cpu: "2"
    memory: 2Gi
```

应用修改后的清单：

```bash
kubectl apply -f ./huatuo-daemonset.yaml
```

`requests` 提供调度保障，`limits` 由 kubelet 写入 Pod cgroup，负责限制
Huatuo 的 CPU 和内存。Huatuo 默认不创建自身 cgroup，因此不会把进程移出
`kubepods` 层级，containerd 重启和 Pod 删除时可以正常回收进程。

示例值为初始基线，requests 与 limits 相同，因此 Pod 为 Guaranteed QoS。
只有显式传入 `--enable-cgroup` 时 `[Runtime]` 才生效；Kubernetes 部署不要传入
该参数。

### 1.5 验证部署

```bash
kubectl rollout status daemonset/huatuo \
  --namespace default \
  --timeout=10m

kubectl get pods \
  --namespace default \
  --selector app=huatuo \
  --output wide

kubectl get daemonset huatuo \
  --namespace default \
  --output jsonpath='{.spec.template.spec.containers[?(@.name=="huatuo")].resources}'
```

启用 kubelet 同步后，选取与华佗 Pod 同节点的一个运行中容器。从其 Pod 的 `.status.containerStatuses[].containerID` 取出 ID，去掉 `containerd://` 等运行时前缀。在该节点的华佗 HTTP 接口调用 `GET /v1/containers/{container_id}`，确认返回 HTTP 200 且 `.data.id` 与该 ID 一致。

更新 `huatuo-bamai.conf` 后，重新执行 1.3 节更新 ConfigMap，并手工触发滚动更新：

```bash
kubectl rollout restart daemonset/huatuo --namespace default
```

## 2. Helm 部署

Helm Chart 位于 `build/charts/`。

### 2.1 检查部署环境

管理机需要安装 Helm 和 kubectl，并能够访问目标 Kubernetes 集群。

```bash
(command -v helm || curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | bash) && helm version

TARGET_CONTEXT="$(kubectl config get-contexts -o name | sed -n '1p')"
kubectl --context "${TARGET_CONTEXT}" get nodes
```

确认目标 Node 状态为 `Ready`。

### 2.2 准备配置文件

按照 1.1 和 1.2 节获取并修改 `huatuo-bamai.conf`。

### 2.3 配置部署参数

创建 `values-production.yaml`：

```yaml
image:
  repository: <所有Node均可访问的镜像仓库>/huatuo-bamai
  tag: "<固定发行版本>"
  pullPolicy: IfNotPresent

resources:
  limits:
    cpu: "2"
    memory: 2Gi
  requests:
    cpu: "2"
    memory: 2Gi

nodeSelector:
  kubernetes.io/os: linux

tolerations:
  - operator: Exists

hostPaths:
  proc: /proc
  sys: /sys
  run: /run
  var: /var
  etc: /etc
  data: /var/log/huatuo/huatuo-local
```

### 2.4 检查 Helm Chart

`config.content` 为必填项。通过
`--set-file config.content=./huatuo-bamai.conf` 提供非空配置文件；内容为空或仅有空白时，
模板渲染会报错。部署前还需检查配置项的有效性。

ConfigMap 名称默认由 release 的完整名称派生，允许不同 release 部署在同一命名空间。
升级使用旧默认名称的 release 时，可在 values 文件中设置
`config.name: huatuo-bamai-config`，以保留原名称。

```bash
helm lint ./build/charts \
  -f ./values-production.yaml \
  --set-file config.content=./huatuo-bamai.conf

helm template huatuo ./build/charts \
  --namespace huatuo \
  -f ./values-production.yaml \
  --set-file config.content=./huatuo-bamai.conf \
  >/dev/null
```

### 2.5 部署采集器

```bash
helm upgrade --install huatuo ./build/charts \
  --kube-context "${TARGET_CONTEXT}" \
  --namespace huatuo \
  --create-namespace \
  -f ./values-production.yaml \
  --set-file config.content=./huatuo-bamai.conf \
  --atomic \
  --timeout 10m
```

### 2.6 验证部署

```bash
helm status huatuo \
  --kube-context "${TARGET_CONTEXT}" \
  --namespace huatuo

kubectl --context "${TARGET_CONTEXT}" \
  --namespace huatuo \
  get daemonset,configmap,pod --output wide

kubectl --context "${TARGET_CONTEXT}" \
  --namespace huatuo \
  rollout status daemonset/huatuo \
  --timeout=10m
```

启用 kubelet 同步时，按 1.5 节查询同节点的容器元数据，确认同步已生效。

查看采集器日志：

```bash
kubectl --context "${TARGET_CONTEXT}" \
  --namespace huatuo \
  logs \
  --selector app.kubernetes.io/name=huatuo \
  --prefix \
  --tail=100
```

### 2.7 更新和回滚

修改镜像版本或 `huatuo-bamai.conf` 后，重新执行 2.5 节的命令。

查看发布历史并回滚到指定版本：

```bash
helm history huatuo \
  --kube-context "${TARGET_CONTEXT}" \
  --namespace huatuo

helm rollback huatuo <Revision> \
  --kube-context "${TARGET_CONTEXT}" \
  --namespace huatuo \
  --wait \
  --timeout 10m
```

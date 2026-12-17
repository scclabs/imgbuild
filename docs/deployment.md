# 安装与配置

## Helm 安装

```bash
helm install imgbuild oci://ghcr.io/scclabs/charts/imgbuild \
  --namespace imgbuild-system --create-namespace \
  --set config.registry=registry.example.com
```

Chart 会安装以下资源：

- `ImageBuild` CRD。
- 算子的 ClusterRole/Binding（由 `make manifests` 从 `config/rbac/role.yaml` 生成）。
- 用户角色：
  - `imgbuild-edit` 与 `imgbuild-view`：默认聚合到内置 `admin`/`edit`/`view`。
  - `imgbuild-build-view`：构建命名空间只读角色。
- ServiceAccount 与算子 Deployment。

若未设置 `config.registry`，且 `ImageBuild` 未单独指定 `spec.destination.registry`，构建会立即失败。

验证安装：

```bash
kubectl -n imgbuild-system get deploy imgbuild
kubectl get imb -A
```

## 卸载顺序

`ImageBuild` 的 finalizer `imgbuild.scclabs.dev/finalizer` 由算子清除。若先卸载 chart，算子随之删除，而仍存在的 `ImageBuild` 会卡在 Terminating，CRD 也会因此无法删除。卸载时 `<ns>-build` 中的构建 Job 也不会再被回收。

正确顺序：

1. 删除所有 `ImageBuild`，并等待其全部消失：

   ```bash
   kubectl delete imb --all -A
   kubectl wait --for=delete imb --all -A --timeout=10m
   ```

2. 卸载 chart：

   ```bash
   helm uninstall imgbuild -n imgbuild-system
   ```

3. 按需删除残留的构建命名空间（`<ns>-build`）。

若已直接卸载 chart 并出现残留，只能手动摘除 `ImageBuild` 上的 finalizer（先确认对象确实是孤儿，且其 Job 已不再需要），然后删除残留的 Job 与命名空间。

## 推送与拉取凭据

每个业务命名空间 `<ns>` 的构建都运行在隔离命名空间 `<ns>-build` 中。该命名空间强制 `restricted` PSS，在首个构建时由算子自动创建，也可预先创建。凭据只放在 `<ns>-build` 中：

```bash
kubectl create namespace team-a-build   # 可选，首个 ImageBuild 会自动创建
kubectl -n team-a-build create secret docker-registry imgbuild-registry \
  --docker-server=registry.example.com --docker-username=robot --docker-password='***'
```

- **推送模式**：
  - `config.pushAuthMode=build-namespace-secret`（默认）：读取 `<ns>-build` 中静态推送 Secret（默认 `imgbuild-registry` 或 `spec.destination.credentialsSecretRef`，类型为 `kubernetes.io/dockerconfigjson`）。算子对 Secret 保持纯只读。
  - `config.pushAuthMode=token-exchange`：算子从只读挂载的 `config.systemPushCredentialsSecret`（存放于 `imgbuild` 发布命名空间、永不挂载进构建 Pod）通过标准 OCI Distribution v2 Token Auth 为每个 Job 换取单仓库短效 Bearer JWT，写入带 `Job` `OwnerReference` 的 `<ns>-build/imgbuild-job-*` 临时 Secret，并在 Job 终态（含失败与 `retain-job=true`）立即删除。若 `ImageBuild` 显式指定 `spec.destination.credentialsSecretRef` 或 `spec.destination.registry`，则自动回退到静态 Secret 模式。
- **源凭据 Secret**：`<ns>-build` 中带 `imgbuild.scclabs.dev/source-secret=true` 标签的 Secret，用于私有 Git、HTTPS 归档拉取（向 `clone` 容器仅投影 `username`/`password`/`token` 白名单键）或外部私有 OCI 镜像导入 `source.image`（`kubernetes.io/dockerconfigjson` 类型，仅挂载给 `copy` 容器）。
- **构建密钥 Secret**：`<ns>-build` 中带 `imgbuild.scclabs.dev/build-secret=true` 标签的 Secret，通过 `spec.build.secrets` 与 `RUN --mount=type=secret` 只读挂载到 `build` 容器。
- **拉取 Secret**：`<ns>-build` 中带 `imgbuild.scclabs.dev/pull-secret=true` 标签的 `dockerconfigjson` Secret，会以只读方式挂载到 `build` 与 `push` 容器，用于拉取私有基础镜像；在 `token-exchange` 模式下，还会为同租户前缀及 `tokenExchangePublicPrefix` 下的私有 `FROM` 基础镜像自动换取只读短效 pull Token。
- 仅拥有 `<ns>` 中 `pods/exec` 等权限的普通成员无法接触 `<ns>-build` 中的凭据。如需让他们查看构建日志，可在 `<ns>-build` 中绑定 `imgbuild-build-view`。该角色不含 Secret 读权限。

删除业务命名空间 `<ns>` 时，算子会回收由它创建的 `<ns>-build`，其中的 Job、Pod 与 Secret 一并删除。不带 `app.kubernetes.io/managed-by=imgbuild` 标签的同名命名空间不会被删除。

## 网络访问控制

构建容器（clone、build、push）在建立每条连接前都会检查解析后的 IP，因此 DNS rebinding 与重定向到内网的请求同样会被拦截：

- **始终禁止**：loopback、link-local（含云元数据 `169.254.169.254`）、组播、未指定地址；`localhost`、`metadata.*`、`kubernetes.default` 等名称。
- **默认禁止私有网段**（RFC 1918、CGNAT、ULA 等）。例外有三类：
  - 目标主机是 `config.registry` 或镜像代理的主机。
  - 目标主机在 `config.allowedHosts` 中。
  - 目标地址落在 `config.allowedCIDRs` 中。
- `config.registryInsecure` 只对 `config.registry` 主机放开 HTTP 或不校验证书的 TLS，其他仓库始终校验 TLS。

> **⚠️ 默认关闭（`config.buildNetworkPolicy.enabled: false`）**：默认安装下 `<ns>-build` 中**没有** NetworkPolicy。上文那套 IP 层出站校验只作用于**执行器自身**发起的连接（拉取、推送、代理、重定向），**不覆盖不可信 `RUN` 子进程自己发起的连接** —— 也就是说，默认配置下 `RUN` 可以直连集群内其他服务与私网地址，并把数据外带出去。只有满足下面任一条件，这一层才有兜底：设 `config.buildNetworkPolicy.enabled: true`；或集群侧另有等价策略（默认拒绝出网的 CNI、全局 NetworkPolicy 等，**本基线未在集群中验证过其实际效果**）。生产环境建议开启。

开启 `config.buildNetworkPolicy.enabled` 后，算子会在每个 `<ns>-build` 中创建 NetworkPolicy `imgbuild-build`，作为网络层兜底：

- 拒绝所有入站。
- 出站放行 DNS。
- 默认拒绝集群内其他业务命名空间的 Pod 横向流量（避免不可信 `RUN` 绕过执行器 Go 层校验扫描集群内服务）；如需访问集群内仓库或服务，通过 `config.buildNetworkPolicy.allowedNamespaces`（`--build-allowed-namespace`）精确放行目标命名空间。
- 放行除 `deniedCIDRs` 以外的所有集群外地址，`deniedCIDRs` 默认排除 link-local（`169.254.0.0/16`、`fe80::/10`）、RFC1918（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`）、CGNAT（`100.64.0.0/10`）与 IPv6 ULA（`fc00::/7`）。
- **私网 registry 注意**：`deniedCIDRs` 同样作用于推送目标。若 registry 位于这些私网段内，开启 NetworkPolicy 后推送会被网络层拒绝（推测表现为超时，未在集群中复现）。`allowedNamespaces` 只放行目标命名空间中 Pod 的地址，不覆盖集群外或非 Pod 的私网地址（若 registry 是集群内 Service，是否生效取决于 CNI 的策略评估，未验证）。`deniedCIDRs` 是 Except 列表，不支持对单条做排除，因此需要用不含 registry 地址的 CIDR 集合替换默认的私网条目（替换后必须保留其余默认项）。示例（`<registry-ip>` 为占位值，`10.0.0.0/8` 排除单个 `/32` 后共 24 条，可用 `python3 -c "import ipaddress;print('\n'.join(map(str, ipaddress.ip_network('10.0.0.0/8').address_exclude(ipaddress.ip_network('<registry-ip>/32')))))"` 生成）：

  ```yaml
  config:
    buildNetworkPolicy:
      enabled: true
      deniedCIDRs:
        # 以下为 10.0.0.0/8 排除 <registry-ip>/32 后的前三条，其余 21 条同上命令输出
        - 10.0.0.0/9
        - 10.128.0.0/10
        - 10.192.0.0/11
        # ...
        - 172.16.0.0/12
        - 192.168.0.0/16
        - 169.254.0.0/16
        - 100.64.0.0/10
        - fc00::/7
        - fe80::/10
  ```

## 构建隔离与可选沙箱

- **零特权执行器**：`ghcr.io/scclabs/imgbuild-executor:<appVersion>` 在用户态完成 clone、build、push 三个阶段。`RUN` 通过 `proot` 在隔离的根文件系统中执行。执行器镜像自带从源码编译的 PRoot 5.4。发行版自带的 PRoot 5.1 不转换 `statx` 系统调用，`stat`、`ls`、`go build` 等会读到执行器自身的文件系统，因此不能使用。所有容器满足 `restricted` PSS，无需在节点安装自定义 seccomp 文件。
- **可选 `RuntimeClassName` 沙箱（`config.runtimeClassName`）**：可设为集群已配置的 `gvisor`、`kata` 等，为不可信构建提供内核级隔离。
- **调度**：用 `config.buildNodeSelector` 与 `config.buildTolerations` 把构建 Pod 调度到专用节点池。

## 镜像加速代理（Registry Mirrors）

`config.registryMirrors` 可把拉取基础镜像的请求转发到镜像代理。它只作用于拉取，不影响推送目标；镜像代理值格式为 `host[:port][/path]`（不允许 `http://` 明文前缀；如需不安全仓库访问仅通过 `config.registryInsecure` 配置）：

```yaml
config:
  registryMirrors:
    docker.io: mirror.example.com/docker.io
    ghcr.io: mirror.example.com/ghcr.io
```

## 基础镜像层缓存（可选）

设置 `config.buildCacheClaimName` 后，若 `<ns>-build` 中存在同名 PVC，算子会自动将其挂载到 `build` 容器的 `/workspace/cache`，按内容摘要缓存已拉取的基础镜像层及 `RUN --mount=type=cache` 目录，供后续构建复用；若某租户的 `<ns>-build` 尚未创建该 PVC，构建会安全跳过挂载而不阻塞在 `Pending`。PVC 按需创建：

```bash
kubectl -n team-a-build apply -f - <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: imgbuild-cache
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 20Gi
EOF
```

## Chart 参数（`charts/imgbuild/values.yaml`）

| 参数 | 默认值 | 说明 |
|---|---|---|
| `image.repository` / `image.tag` / `image.pullPolicy` | `ghcr.io/scclabs/imgbuild` / Chart `appVersion` / `IfNotPresent` | 算子镜像 |
| `executorImage.repository` / `executorImage.tag` | `ghcr.io/scclabs/imgbuild-executor` / Chart `appVersion` | 执行器镜像 |
| `replicas` | `1` | 算子副本数 |
| `leaderElection` | `false` | `--leader-elect`（开启时自动安装选主 `Role`/`RoleBinding`） |
| `maxConcurrentReconciles` | `32` | `--max-concurrent-reconciles` |
| `sharding.index` / `sharding.total` | `0` / `0` | `--shard-index` / `--shard-total`（`total > 1` 时按命名空间哈希水平分片） |
| `kubeAPI.qps` / `kubeAPI.burst` | `200` / `400` | `--kube-api-qps` / `--kube-api-burst` |
| `extraArgs` | `[]` | 追加的算子命令行参数 |
| `config.runtimeClassName` | `""` | 可选构建 Pod `RuntimeClassName` |
| `config.registry` | `""` | 默认推送仓库（域名加可选路径） |
| `config.allowCustomDestinationRegistry` | `false` | 是否允许单个 `ImageBuild` 通过 `spec.destination.registry` 覆盖默认仓库 |
| `config.defaultRepositoryPrefix` | `""` | 默认仓库路径 `<registry>/<prefix><namespace>/<repository>` 中的前缀 |
| `config.registryInsecure` | `false` | 仅对 `config.registry` 主机允许 HTTP 或不校验证书的 TLS |
| `config.registryMirrors` | `{}` | 基础镜像拉取代理映射 |
| `config.allowedHosts` | `[]` | 允许解析到私有地址的额外主机（如内网 Git） |
| `config.allowedCIDRs` | `[]` | 构建始终可访问的地址段，仅作用于 netguard 层（执行器与控制器的 Go 出站校验），**不作用于** `buildNetworkPolicy`；NetworkPolicy 的私网放行需通过 `config.buildNetworkPolicy.deniedCIDRs` |
| `config.buildNodeSelector` / `config.buildTolerations` | `{}` / `[]` | 构建 Pod 调度约束 |
| `config.buildResources.*` | `100m` / `256Mi` / `4` / `4Gi` | build 容器的 CPU、内存 requests 与 limits |
| `config.buildStorageLimit` | `10Gi` | 每个临时卷（源码、根文件系统、OCI 布局）的大小上限 |
| `config.buildScratchStorageClass` | `""` | 可选 StorageClass，使用 Kubernetes Generic Ephemeral Volume 承载 `work` 与 `oci`（适配 10–50 GiB 大镜像） |
| `config.buildTmpLimit` | `""` | 可选 `/tmp` emptyDir 上限（为空时默认跟随 `buildStorageLimit`） |
| `config.pushMemoryLimit` | `2Gi` | `push` / `copy` 容器内存 limit |
| `config.layerCompression` | `gzip` | 新构建层压缩格式（`gzip` 或 OCI 1.1 `zstd`） |
| `config.buildRunEnv` | `{}` | 仅注入 `RUN` 子进程的平台级构建期环境变量（如 `PIP_INDEX_URL`、`HF_ENDPOINT`，不写入镜像 `ENV`） |
| `config.customCAConfigMapName` | `""` | 每个 `<ns>-build` 中可选的自定义 CA ConfigMap 名（键 `ca-certificates.crt`） |
| `config.proxy.httpProxy` / `.httpsProxy` / `.noProxy` / `.strictDNS` | `""` / `false` | 构建容器与 Token Exchange 可选 HTTP/HTTPS 出网代理、排除列表及严格 DNS 失败关闭模式（受 `netguard` SSRF 前置校验） |
| `config.allowedBaseImagePrefixes` | `[]` | 可选基础镜像与 `source.image` 仓库白名单前缀 |
| `config.jobTTL` | `1h` | 失败 Job 的保留时长 |
| `config.succeededJobTTL` | `5m` | 成功 Job 保留时长（便于日志采集器落盘，`0s` 立即删除） |
| `config.completedBuildTTL` | `0s` | 终态 `ImageBuild` CR 默认自动清理时长（`0s` 不自动删除） |
| `config.concurrency.maxBuilds` / `.maxBuildsPerNamespace` | `0` / `0` | 全局与单命名空间最大并发活跃构建数（`0` 不限制） |
| `config.limits.maxBuildTimeout` / `.maxBuildCPULimit` / `.maxBuildMemoryLimit` / `.maxBuildStorageLimit` | `4h` / `""` | 单构建 `spec.timeout`/`spec.resources`/`spec.storageLimit` 的平台上界 |
| `config.limits.maxImageSize` / `.maxLayerBytes` / `.maxFileBytes` / `.maxLayerEntries` | `50Gi` / `""` / `""` / `0` | 推送/导入镜像总压缩大小硬限与执行器解压安全上限 |
| `config.buildCacheClaimName` / `.buildCacheMaxBytes` | `""` / `0` | 可选基础镜像层缓存 PVC 及其 LRU 容量上限（字节） |
| `metrics.enabled` / `.secure` / `.port` / `.tlsSecret` / `.serviceMonitor.*` | `false` / `false` / `8080` / `""` | 暴露 Prometheus `/metrics` Service、可选 HTTPS TLS Secret（开启 `secure` 时自动渲染 `metrics-auth-rbac.yaml`）与 `ServiceMonitor` |
| `podDisruptionBudget.*` / `topologySpreadConstraints` / `operatorNetworkPolicy.enabled` / `.egress` | `false` / `[]` / `false` / `[]` | 算子高可用 PDB、拓扑分布与自身 NetworkPolicy（`egress` 为空时默认仅放行 DNS 53 与 443/6443/8443） |
| `config.buildNetworkPolicy.enabled` / `.allowedNamespaces` / `.deniedCIDRs` | `false` / `[]` / link-local + RFC1918 + CGNAT + ULA | 构建命名空间 NetworkPolicy |
| `config.pushAuthMode` | `build-namespace-secret` | 推送鉴权模式（`build-namespace-secret` 或 `token-exchange`）；仅 `token-exchange` 渲染 `token-exchange-rbac.yaml` |
| `config.systemPushCredentialsSecret` / `.systemPushCredentialsKey` | `""` / `.dockerconfigjson` | 发布命名空间中保存 System Robot `dockerconfigjson` 的 Secret（`token-exchange` 模式必填，只读挂载进控制器 Pod） |
| `config.tokenExchangeCASecret` / `.tokenExchangeCAKey` | `""` / `ca.crt` | 可选发布命名空间中保存自定义 PEM CA 的 Secret（供 OCI Token Exchange 校验 TLS） |
| `config.tokenExchangePublicPrefix` | `public/` | `token-exchange` 模式下允许换取只读 pull Token 的公共仓库前缀（支持逗号分隔多前缀，如 `public/,proxy/`）。前缀与 registry 主机之后的完整仓库路径比较，**不是**相对 `config.registry` 路径：`registry` 为 `host/base/scclabs` 时，`public/` 匹配 `host/public/...`，要匹配 `host/base/scclabs/public/...` 需写 `base/scclabs/public/`。以代码为准（`pkg/ocitoken/exchange.go` `FilterAllowedRepos`） |
| `config.tokenExchangeMaxTTL` | `""` | 可选仓库 Bearer Token 有效期提示（如 `1h`），用于校验 `spec.timeout` |
| `rbac.aggregateToDefaultRoles` | `true` | 是否把 `imgbuild-edit`、`imgbuild-view` 聚合到内置角色 |
| `rbac.extraEditAggregationLabels` / `rbac.extraViewAggregationLabels` | `{}` / `{}` | 可选附加到 `imgbuild-edit` / `imgbuild-view` 的自定义聚合标签映射 |
| `resources` | requests `50m`/`128Mi`，limits `512Mi` | 算子资源 |
| `imagePullSecrets`、`nodeSelector`、`tolerations`、`affinity`、`podAnnotations`、`podLabels` | 空 | 算子 Pod 调度与元数据 |
| `nameOverride` / `fullnameOverride` | `""` | 资源命名 |

## 算子命令行参数

| 参数 | 默认值 | 说明 |
|---|---|---|
| `--executor-image` | `ghcr.io/scclabs/imgbuild-executor:latest` | 执行 clone、build、push、copy 的执行器镜像 |
| `--runtime-class-name` | `""` | 可选构建 Pod `RuntimeClassName` |
| `--registry` | `""` | 默认推送仓库 |
| `--allow-custom-destination-registry` | `false` | 是否允许 `spec.destination.registry` 覆盖 `--registry` |
| `--default-repository-prefix` | `""` | 默认仓库路径前缀 |
| `--registry-insecure` | `false` | 仅对 `--registry` 主机允许 HTTP 或不安全 TLS |
| `--registry-mirror` | — | 可重复，格式 `host=mirror` |
| `--allowed-host` | — | 可重复，允许解析到私有地址的主机 |
| `--allowed-cidr` | — | 可重复，构建始终可访问的地址段 |
| `--build-node-selector` | — | 可重复，格式 `key=value` |
| `--build-tolerations` | `""` | 构建 Pod tolerations（JSON 列表） |
| `--build-cpu-request` / `--build-memory-request` | `100m` / `256Mi` | build 容器 requests |
| `--build-cpu-limit` / `--build-memory-limit` | `4` / `4Gi` | build 容器 limits，空字符串表示不限制 |
| `--build-storage-limit` | `10Gi` | 每个临时卷的大小上限 |
| `--build-scratch-storage-class` | `""` | 可选 Generic Ephemeral Volume StorageClass（用于 `work` 和 `oci`） |
| `--build-tmp-limit` | `""` | 可选 `/tmp` emptyDir 上限（空则跟随 `--build-storage-limit`） |
| `--push-memory-limit` | `2Gi` | `push` / `copy` 容器内存上限 |
| `--layer-compression` | `gzip` | 新构建层压缩格式（`gzip` 或 `zstd`） |
| `--build-run-env` | — | 可重复，格式 `K=V`，仅注入 `RUN` 子进程的构建期环境变量 |
| `--custom-ca-configmap` | `""` | 每个 `<ns>-build` 中可选的自定义 CA 证书包 ConfigMap 名称 |
| `--http-proxy` / `--https-proxy` / `--no-proxy` / `--proxy-strict-dns` | `""` / `false` | 构建容器与 Token Exchange 可选 HTTP/HTTPS 代理、`NO_PROXY` 列表及严格 DNS 失败关闭模式 |
| `--allowed-base-image-prefix` | — | 可重复，允许 `FROM` / `source.image` 引用的基础镜像前缀白名单 |
| `--job-ttl` | `1h` | 失败 Job 保留时长 |
| `--succeeded-job-ttl` | `0s` | 成功 Job 保留时长（Chart 默认 `5m`，`0s` 立即删除） |
| `--completed-build-ttl` | `0s` | 终态 `ImageBuild` CR 默认自动清理时长（`0s` 不删除） |
| `--max-concurrent-builds` / `--max-concurrent-builds-per-namespace` | `0` / `0` | 全局与单命名空间最大并发构建数 |
| `--max-build-timeout` | `4h` | 单构建 `spec.timeout` 覆盖上限 |
| `--max-build-cpu-limit` / `--max-build-memory-limit` / `--max-build-storage-limit` | `""` | 单构建 `spec.resources` / `spec.storageLimit` 覆盖上限 |
| `--max-image-size` | `50Gi` | 推送或导入镜像总压缩大小上限（空字符串禁用） |
| `--max-layer-bytes` / `--max-file-bytes` / `--max-layer-entries` | `""` / `""` / `0` | 执行器单层/单文件解压上限覆盖 |
| `--build-cache-claim-name` / `--build-cache-max-bytes` | `""` / `0` | 基础镜像层缓存 PVC 名称与 LRU 容量上限（字节） |
| `--build-network-policy` | `false` | 在构建命名空间创建 NetworkPolicy |
| `--build-allowed-namespace` | — | 可重复，NetworkPolicy 允许出站访问的集群内命名空间（如集群内仓库命名空间） |
| `--build-denied-cidr` | link-local + RFC1918 + CGNAT + ULA | 可重复，NetworkPolicy 禁止的出站地址段 |
| `--max-concurrent-reconciles` | `32` | 并发调谐工作协程数 |
| `--shard-index` / `--shard-total` | `0` / `0` | 水平分片索引与总分片数（`<=1` 不分片） |
| `--kube-api-qps` / `--kube-api-burst` | `200` / `400` | 访问 Kubernetes API 的客户端限速 |
| `--leader-elect` | `false` | 选主开关 |
| `--health-probe-bind-address` | `:8081` | `/healthz`、`/readyz` |
| `--metrics-bind-address` | `0` | 指标服务地址 |
| `--metrics-secure` | `true` | 指标走 HTTPS（启用 TokenReview/SubjectAccessReview 鉴权） |
| `--metrics-cert-path` | `""` | 可选 HTTPS 指标服务端证书目录（包含 `tls.crt` / `tls.key`） |
| `--enable-http2` | `false` | 是否为指标服务启用 HTTP/2 |
| `--push-auth-mode` | `build-namespace-secret` | 推送鉴权模式：`build-namespace-secret`（默认）或 `token-exchange` |
| `--system-push-credentials-file` | `""` | 存放 System Robot `dockerconfigjson` 的只读挂载文件路径（`--push-auth-mode=token-exchange` 时必填） |
| `--token-exchange-ca-file` | `""` | 可选 OCI Token Exchange 自定义 PEM Root CA 证书文件路径 |
| `--token-exchange-public-prefix` | `public/` | `token-exchange` 模式下允许换取只读 pull Token 的公共仓库前缀（支持逗号分隔多前缀，如 `public/,proxy/`）。同 `config.tokenExchangePublicPrefix`：匹配 host 之后的完整仓库路径，不是相对 registry 路径 |
| `--token-exchange-max-ttl` | `0s` | 可选仓库 Bearer Token 有效期提示（如 `1h`），超过该值的 `spec.timeout` 将被拒绝（除非显式指定 `credentialsSecretRef`） |

`cmd/main_test.go` 中的 `TestHelmValuesAndCLIFlagsParity` 检查三处是否一致：每个构建参数都由 Chart 渲染、都在本文档中出现，Chart 也不渲染未知参数。

## Prometheus 指标

开启 `metrics.enabled=true` 后，算子在 `/metrics` 暴露以下业务指标（除 controller-runtime 内置指标外）：

| 指标名 | 类型 | 标签 | 说明 |
|---|---|---|---|
| `imgbuild_builds_total` | Counter | `phase`, `reason` | 进入终态（`Succeeded` / `Failed`）的构建总数及原因分布 |
| `imgbuild_build_duration_seconds` | Histogram | `phase` | 构建端到端耗时（秒） |
| `imgbuild_stage_duration_seconds` | Histogram | `stage` | 单阶段（`clone`、`build`、`push`、`copy`）耗时（秒） |
| `imgbuild_active_builds` | Gauge | `phase` | 当前活跃构建数（`Pending`、`Running`、`Queued`） |

### 抓取前置条件

- **`ServiceMonitor` 渲染条件**：仅当 `metrics.enabled=true` 且 `metrics.serviceMonitor.enabled=true` 同时成立时才会渲染。只开其中一项不会报错，也不会生成 `ServiceMonitor`，需要自行核对。
- **`metrics.secure=true` 时需手动授予抓取权限**：chart 只创建算子自身所需的 `TokenReview`/`SubjectAccessReview` 权限（`metrics-auth-rbac.yaml`），不会给 Prometheus 抓取账号授权。Prometheus 使用的 ServiceAccount 必须有 `/metrics` 的 `get` 非资源权限，否则返回 403。示例（占位值请替换）：

  ```yaml
  apiVersion: rbac.authorization.k8s.io/v1
  kind: ClusterRole
  metadata:
    name: imgbuild-metrics-reader
  rules:
    - nonResourceURLs: ["/metrics"]
      verbs: ["get"]
  ---
  apiVersion: rbac.authorization.k8s.io/v1
  kind: ClusterRoleBinding
  metadata:
    name: imgbuild-metrics-reader
  roleRef:
    apiGroup: rbac.authorization.k8s.io
    kind: ClusterRole
    name: imgbuild-metrics-reader
  subjects:
    - kind: ServiceAccount
      name: <prometheus-service-account>
      namespace: <prometheus-namespace>
  ```

- **TLS 默认不校验证书**：`metrics.secure=true` 且未设置 `metrics.serviceMonitor.tlsConfig` 时，`ServiceMonitor` 使用 `insecureSkipVerify: true` 并携带 bearer token。生产环境应通过 `tlsConfig` 指定 CA。

> 上述 401/403 行为来自 controller-runtime 指标过滤器：无 token 返回 401，token 无 `/metrics` 的 `get` 权限返回 403。

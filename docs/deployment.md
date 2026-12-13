# 安装与配置

## Helm 安装

```bash
helm install imgbuild oci://ghcr.io/scclabs/charts/imgbuild \
  --namespace imgbuild-system --create-namespace \
  --set config.registry=harbor.example.com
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

## 推送与拉取凭据

每个业务命名空间 `<ns>` 的构建都运行在隔离命名空间 `<ns>-build` 中。该命名空间强制 `restricted` PSS，在首个构建时由算子自动创建，也可预先创建。凭据只放在 `<ns>-build` 中：

```bash
kubectl create namespace team-a-build   # 可选，首个 ImageBuild 会自动创建
kubectl -n team-a-build create secret docker-registry imgbuild-registry \
  --docker-server=harbor.example.com --docker-username=robot --docker-password='***'
```

- **推送 Secret**：默认名为 `imgbuild-registry`，也可用 `spec.destination.credentialsSecretRef` 指定其他名称。类型须为 `kubernetes.io/dockerconfigjson`。它只挂载到 `push` / `index` 容器，执行不可信 `RUN` 的 `build` 容器读不到。缺少该 Secret 时，构建保持 `Pending` 并提示所缺的 Secret，采用指数退避重试（`10s` 起步，最高 `5m`）。
- **源凭据 Secret**：`<ns>-build` 中带 `imgbuild.scclabs.dev/source-secret=true` 标签的 Secret，用于私有 Git 或 HTTPS 归档拉取，仅向 `clone` 容器投影 `username`/`password`/`token` 白名单键。
- **构建密钥 Secret**：`<ns>-build` 中带 `imgbuild.scclabs.dev/build-secret=true` 标签的 Secret，通过 `spec.build.secrets` 与 `RUN --mount=type=secret` 只读挂载到 `build` 容器。
- **拉取 Secret**：`<ns>-build` 中带 `imgbuild.scclabs.dev/pull-secret=true` 标签的 `dockerconfigjson` Secret，会以只读方式挂载到 `build` 与 `push` 容器，用于拉取私有基础镜像。
- 算子只按名称引用这些 Secret，从不复制或合并凭据，因此不需要 Secret 写权限。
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

开启 `config.buildNetworkPolicy.enabled` 后，算子会在每个 `<ns>-build` 中创建 NetworkPolicy `imgbuild-build`，作为网络层兜底：

- 拒绝所有入站。
- 出站放行 DNS。
- 默认拒绝集群内其他业务命名空间的 Pod 横向流量（避免不可信 `RUN` 绕过执行器 Go 层校验扫描集群内服务）；如需访问集群内仓库或服务，通过 `config.buildNetworkPolicy.allowedNamespaces`（`--build-allowed-namespace`）精确放行目标命名空间。
- 放行除 `deniedCIDRs` 以外的所有集群外地址，`deniedCIDRs` 默认为 link-local。

## 构建隔离与可选沙箱

- **零特权执行器**：`ghcr.io/scclabs/imgbuild-executor:<appVersion>` 在用户态完成 clone、build、push 三个阶段。`RUN` 通过 `proot` 在隔离的根文件系统中执行。执行器镜像自带从源码编译的 PRoot 5.4。发行版自带的 PRoot 5.1 不转换 `statx` 系统调用，`stat`、`ls`、`go build` 等会读到执行器自身的文件系统，因此不能使用。所有容器满足 `restricted` PSS，无需在节点安装自定义 seccomp 文件。
- **可选 `RuntimeClassName` 沙箱（`config.runtimeClassName`）**：可设为集群已配置的 `gvisor`、`kata` 等，为不可信构建提供内核级隔离。
- **调度**：用 `config.buildNodeSelector` 与 `config.buildTolerations` 把构建 Pod 调度到专用节点池。

## 镜像加速代理（Registry Mirrors）

`config.registryMirrors` 可把拉取基础镜像的请求转发到镜像代理。它只作用于拉取，不影响推送目标：

```yaml
config:
  registryMirrors:
    docker.io: mirror.example.com/docker.io
    ghcr.io: mirror.example.com/ghcr.io
```

## 基础镜像层缓存（可选）

设置 `config.buildCacheClaimName` 后，`build` 容器会把每个 `<ns>-build` 中的同名 PVC 挂载到 `/workspace/cache`，按内容摘要缓存已拉取的基础镜像层，供后续构建复用。PVC 需要自行创建：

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
| `config.executorImage` | `""` | 显式覆盖执行器镜像（含 tag），对应 `--executor-image` |
| `config.runtimeClassName` | `""` | 可选构建 Pod `RuntimeClassName` |
| `config.registry` | `""` | 默认推送仓库（域名加可选路径） |
| `config.defaultRepositoryPrefix` | `""` | 默认仓库路径 `<registry>/<prefix><namespace>/<repository>` 中的前缀 |
| `config.registryInsecure` | `false` | 仅对 `config.registry` 主机允许 HTTP 或不校验证书的 TLS |
| `config.registryMirrors` | `{}` | 基础镜像拉取代理映射 |
| `config.allowedHosts` | `[]` | 允许解析到私有地址的额外主机（如内网 Git） |
| `config.allowedCIDRs` | `[]` | 构建始终可访问的地址段 |
| `config.buildNodeSelector` / `config.buildTolerations` | `{}` / `[]` | 构建 Pod 调度约束 |
| `config.buildResources.*` | `100m` / `256Mi` / `4` / `4Gi` | build 容器的 CPU、内存 requests 与 limits |
| `config.buildStorageLimit` | `10Gi` | 每个临时卷（源码、根文件系统、OCI 布局）的大小上限 |
| `config.customCAConfigMapName` | `""` | 每个 `<ns>-build` 中可选的自定义 CA ConfigMap 名（键 `ca-certificates.crt`） |
| `config.proxy.httpProxy` / `.httpsProxy` / `.noProxy` | `""` | 构建容器可选 HTTP/HTTPS 出网代理与排除列表（受 `netguard` SSRF 前置校验） |
| `config.allowedBaseImagePrefixes` | `[]` | 可选基础镜像仓库白名单前缀 |
| `config.jobTTL` | `1h` | 失败 Job 的保留时长；成功 Job 默认立即删除（或受 `succeededJobTTL` 控制） |
| `config.succeededJobTTL` | `0s` | 成功 Job 保留时长（`0s` 立即删除，正值可用于构建后查看日志） |
| `config.completedBuildTTL` | `0s` | 终态 `ImageBuild` CR 默认自动清理时长（`0s` 不自动删除） |
| `config.concurrency.maxBuilds` / `.maxBuildsPerNamespace` | `0` / `0` | 全局与单命名空间最大并发活跃构建数（`0` 不限制） |
| `config.limits.maxBuildTimeout` / `.maxBuildCPULimit` / `.maxBuildMemoryLimit` / `.maxBuildStorageLimit` | `4h` / `""` | 单构建 `spec.timeout`/`spec.resources`/`spec.storageLimit` 的平台上界 |
| `config.buildCacheClaimName` / `.buildCacheMaxBytes` | `""` / `0` | 可选基础镜像层缓存 PVC 及其 LRU 容量上限（字节） |
| `metrics.enabled` / `.secure` / `.port` / `.serviceMonitor.*` | `false` / `false` / `8080` | 暴露 Prometheus `/metrics` Service 与可选 `ServiceMonitor` |
| `podDisruptionBudget.*` / `topologySpreadConstraints` / `operatorNetworkPolicy.enabled` | `false` / `[]` / `false` | 算子高可用 PDB、拓扑分布与自身 NetworkPolicy |
| `config.buildNetworkPolicy.enabled` / `.allowedNamespaces` / `.deniedCIDRs` | `false` / `[]` / link-local + RFC1918 + CGNAT + ULA | 构建命名空间 NetworkPolicy |
| `registry.enabled` | `false` | 启用可选 Harbor `ImageRegistry` 控制器与按需 `registry-rbac.yaml` |
| `registry.harbor.*` | — | Harbor 地址、凭据 Secret（注入 `HARBOR_USERNAME`/`HARBOR_PASSWORD`）、配额与机器人轮转参数 |
| `registry.autoProvision.selector` | `""` | 自动创建 `ImageRegistry/default` 的命名空间标签选择器（如 `team.example.com/registry=enabled`） |
| `registry.autoProvision.pushSecret` | `BuildNamespace` | 自动创建 `ImageRegistry/default` 时使用的默认 `spec.pushSecret` 模式（`BuildNamespace`/`SameNamespace`/`None`）；设为 `SameNamespace` 时需同步开启 `registry.allowSameNamespacePush` |
| `registry.reservedNamespaces` / `registry.reservedProjects` | `[]` / `[]` | 禁止 `ImageRegistry` 编排的额外保留命名空间与 Harbor 项目名 |
| `registry.allowSameNamespacePush` | `false` | 允许 `spec.pushSecret=SameNamespace` 在保留 `<ns>-build` 推送 Secret 的同时，将同一推送机器人凭据镜像到业务命名空间 |
| `registry.admissionPolicy.*` | `enabled: false` | 可选 `ValidatingAdmissionPolicy`，限制普通租户修改特权字段 |
| `rbac.aggregateToDefaultRoles` | `true` | 是否把 `imgbuild-edit`、`imgbuild-view` 聚合到内置角色 |
| `rbac.extraEditAggregationLabels` / `rbac.extraViewAggregationLabels` | `{}` / `{}` | 可选附加到 `imgbuild-edit` / `imgbuild-view` 的自定义聚合标签映射 |
| `resources` | requests `50m`/`128Mi`，limits `512Mi` | 算子资源 |
| `imagePullSecrets`、`nodeSelector`、`tolerations`、`affinity`、`podAnnotations`、`podLabels` | 空 | 算子 Pod 调度与元数据 |
| `nameOverride` / `fullnameOverride` | `""` | 资源命名 |

## 算子命令行参数

| 参数 | 默认值 | 说明 |
|---|---|---|
| `--executor-image` | `ghcr.io/scclabs/imgbuild-executor:latest` | 执行 clone、build、push 的执行器镜像 |
| `--runtime-class-name` | `""` | 可选构建 Pod `RuntimeClassName` |
| `--registry` | `""` | 默认推送仓库 |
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
| `--custom-ca-configmap` | `""` | 每个 `<ns>-build` 中可选的自定义 CA 证书包 ConfigMap 名称 |
| `--http-proxy` / `--https-proxy` / `--no-proxy` | `""` | 构建容器可选 HTTP/HTTPS 代理及 `NO_PROXY` 列表 |
| `--allowed-base-image-prefix` | — | 可重复，允许 `FROM` 引用的基础镜像前缀白名单 |
| `--job-ttl` | `1h` | 失败 Job 保留时长 |
| `--succeeded-job-ttl` | `0s` | 成功 Job 保留时长（`0s` 立即删除） |
| `--completed-build-ttl` | `0s` | 终态 `ImageBuild` CR 默认自动清理时长（`0s` 不删除） |
| `--max-concurrent-builds` / `--max-concurrent-builds-per-namespace` | `0` / `0` | 全局与单命名空间最大并发构建数 |
| `--max-build-timeout` | `4h` | 单构建 `spec.timeout` 覆盖上限 |
| `--max-build-cpu-limit` / `--max-build-memory-limit` / `--max-build-storage-limit` | `""` | 单构建 `spec.resources` / `spec.storageLimit` 覆盖上限 |
| `--build-cache-claim-name` / `--build-cache-max-bytes` | `""` / `0` | 基础镜像层缓存 PVC 名称与 LRU 容量上限（字节） |
| `--build-network-policy` | `false` | 在构建命名空间创建 NetworkPolicy |
| `--build-allowed-namespace` | — | 可重复，NetworkPolicy 允许出站访问的集群内命名空间（如集群内仓库命名空间） |
| `--build-denied-cidr` | link-local | 可重复，NetworkPolicy 禁止的出站地址段 |
| `--max-concurrent-reconciles` | `32` | 并发调谐工作协程数 |
| `--shard-index` / `--shard-total` | `0` / `0` | 水平分片索引与总分片数（`<=1` 不分片） |
| `--kube-api-qps` / `--kube-api-burst` | `200` / `400` | 访问 Kubernetes API 的客户端限速 |
| `--leader-elect` | `false` | 选主开关 |
| `--health-probe-bind-address` | `:8081` | `/healthz`、`/readyz` |
| `--metrics-bind-address` | `0` | 指标服务地址 |
| `--metrics-secure` | `true` | 指标走 HTTPS |
| `--enable-http2` | `false` | 是否为指标服务启用 HTTP/2 |
| `--enable-registry-controller` | `false` | 启用可选的 `ImageRegistry` 控制器与自动创建控制器 |
| `--harbor-url` | `""` | Harbor 基础地址（启用仓库控制器时必填；凭据通过 `HARBOR_USERNAME`/`HARBOR_PASSWORD` 环境变量传入） |
| `--harbor-ca-file` | `""` | 可选 Harbor API 自定义 PEM Root CA 证书文件路径 |
| `--harbor-insecure` | `false` | 跳过 Harbor API TLS 证书校验 |
| `--harbor-allow-insecure-http` | `false` | 允许纯 `http://` Harbor 地址（仅本地测试） |
| `--harbor-cluster-name` | `""` | 写入 Harbor 项目归属标签与机器人名的集群标识 |
| `--harbor-project-prefix` | `""` | 推导默认 Harbor 项目名时的可选前缀 |
| `--harbor-public-project` | `public` | 授予拉取机器人只读权限的公共 Harbor 项目 |
| `--harbor-storage-quota-bytes` | `0` | 默认 Harbor 项目存储配额字节数（`0` 使用 Harbor 默认值，`-1` 不限） |
| `--harbor-robot-ttl` | `720h` | Harbor 机器人凭据有效期 |
| `--harbor-rotation-grace-period` | `10m` | 双槽位轮转后旧机器人回收宽限期 |
| `--harbor-rotation-threshold` | `0.2` | 触发主动轮转的剩余有效期比例 |
| `--registry-auto-provision-selector` | `""` | 自动创建 `ImageRegistry/default` 的命名空间标签选择器 |
| `--registry-auto-provision-push-secret` | `BuildNamespace` | 自动创建 `ImageRegistry/default` 时的默认 `spec.pushSecret` 模式（`BuildNamespace`/`SameNamespace`/`None`） |
| `--registry-reserved-namespace` | — | 可重复，禁止 `ImageRegistry` 编排的额外保留命名空间 |
| `--registry-reserved-project` | — | 可重复，禁止 `ImageRegistry` 使用的额外保留 Harbor 项目名 |
| `--registry-allow-same-namespace-push` | `false` | 允许 `spec.pushSecret=SameNamespace` 在保留 `<ns>-build` 推送 Secret 的同时，将同一推送机器人凭据镜像到业务命名空间 |

`cmd/main_test.go` 中的 `TestHelmValuesAndCLIFlagsParity` 检查三处是否一致：每个构建参数都由 Chart 渲染、都在本文档中出现，Chart 也不渲染未知参数。

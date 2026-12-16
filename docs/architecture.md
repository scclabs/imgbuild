# 架构与安全边界

`imgbuild` 专注于 `ImageBuild` CRD 编排与零特权构建/导入 Job 执行，零具体仓库厂商私有管理 API 依赖，支持静态 `<ns>-build` Secret 与标准 OCI Distribution v2 Bearer Token Exchange 两种推送鉴权模式。

## 构建流程

```text
<ns>/ImageBuild ──▶ operator ──▶ <ns>-build/Job (restricted PSS)
                                   ├─ init  clone  ── Git/Archive ──▶ /workspace/src
                                   ├─ init  build  ── Dockerfile  ──▶ /workspace/oci (稀疏 OCI 布局)
                                   └─ main  push   ── 校验布局/大小 ─▶ registry
                                 (当 source.image 时，跳过 clone/build，仅运行纯 Go copy 容器直传)
```

1. 首个 `ImageBuild` 到来时，算子创建 `<ns>-build`，并打上三个标签：
   - `app.kubernetes.io/managed-by=imgbuild`
   - `imgbuild.scclabs.dev/source-namespace=<ns>`
   - `pod-security.kubernetes.io/enforce=restricted`
2. 算子检查推送 Secret（或执行 Token Exchange）、源凭据与缓存 PVC 状态，然后创建 Job。内联或合成 Dockerfile 通过 Pod 注解和 downward API 投射到 `build` 容器，不再创建 ConfigMap；可选 `--build-scratch-storage-class` 将 `work` 与 `oci` 渲染为 Kubernetes Generic Ephemeral Volume 以支撑 10–50 GiB AI 大镜像构建。
3. `push` / `copy` 容器将包含 digest、压缩总大小、层数与非阻塞构建告警的结构化 JSON 写入终止消息。算子回填 `status.{digest,images,sizeBytes,layerCount,stageDurations,warnings}` 后按 `succeededJobTTL`（Helm 默认 `5m` 以保障日志采集器落盘，`0s` 立即删除）回收成功 Job。失败 Job 保留到 `jobTTL`，带 `imgbuild.scclabs.dev/retain-job=true` 注解的构建保留 Job。
4. 构建失败时，`status.message` 指出第一个非零退出的容器及其终止消息尾部。终止消息策略为 `FallbackToLogsOnError`，所以没有终止消息时取日志尾部。

## 三阶段特权拆分

| 容器 | 运行用户代码 | 挂载凭据 | 可写卷 |
|---|---|---|---|
| `clone` | 否（`git` 或 `fetch-archive`，仅 https，支持 tar/tar.gz/zip，解析地址固定） | 无（可选显式标记 `source-secret=true` 的源凭据白名单键） | `src`、`meta`、`tmp` |
| `build` | 是（`RUN` 在 `proot` 隔离根文件系统中执行） | 拉取 Secret（只读）、可选 `build-secret=true` 构建密钥（只读），**无推送凭据** | `work`、`oci`、`tmp`（`src` 只读） |
| `push` / `copy` | 否（纯 Go） | 拉取 Secret（`copy` 可选 `source-secret=true` 源仓库 `dockerconfigjson`）、推送 Secret（只读） | `tmp`（`oci` 只读） |

- `push` 用 `os.Root` 打开 OCI 布局，逐个校验 blob 的 sha256 与大小，并在推送前校验整镜像压缩总大小是否超过 `--max-image-size`，因此 `build` 阶段即使被攻破，也无法借符号链接或伪造的 blob 让 `push` 读取布局之外的文件。
- 基础镜像层不写入布局。`build` 在 `imgbuild-sources.json` 中记录这些层来自哪个仓库，`push` 推送时跨仓库挂载或直接复制，避免重复下载和上传。
- 所有容器以 UID `1000` 运行，并启用 `readOnlyRootFilesystem`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]` 与 `RuntimeDefault` seccomp。Pod 不挂载 ServiceAccount token，不注入 Service 环境变量。所有临时卷均有容量上限。
- 可选 `config.runtimeClassName`（`gvisor`、`kata`）提供内核级隔离。

## 网络防护（SSRF）

- 执行器在建立每条连接前校验解析出的 IP，因此 DNS rebinding 与重定向到内网的请求同样会被拦截。
- loopback、link-local（含 `169.254.169.254`）、组播、未指定地址以及 `localhost`、`metadata.*`、`kubernetes.default` 等名称始终被拒绝。
- 私有网段（RFC 1918、CGNAT、ULA）默认拒绝。只有 `--registry` 主机、镜像代理主机、`--allowed-host` 中的主机以及 `--allowed-cidr` 地址段例外。
- HTTP 重定向最多 5 次，禁止从 https 降级到 http。
- `--registry-insecure` 只对 `--registry` 主机生效，其他仓库始终校验 TLS。
- 控制面在创建 Job 前拒绝两类明显的目标：`spec.source.git.url` 与 `spec.destination.registry` 使用上述被拒绝的名称或 IP 字面量。
- `--build-network-policy` 在每个 `<ns>-build` 中创建 NetworkPolicy `imgbuild-build`，作为网络层兜底：
  - 拒绝所有入站。
  - 出站放行 DNS（UDP/TCP 53，兼容 CoreDNS 与 NodeLocal DNSCache）。
  - 默认拒绝集群内任意业务 Pod 横向流量，仅对 `--build-allowed-namespace` 中显式配置的命名空间放行（例如集群内私有仓库命名空间），防止不可信 `RUN` 命令绕过执行器 Go 层校验扫描集群内服务。
  - 放行除 `--build-denied-cidr` 以外的公网地址，默认排除 link-local（`169.254.0.0/16`、`fe80::/10`）、RFC1918（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`）、CGNAT（`100.64.0.0/10`）与 IPv6 ULA（`fc00::/7`）。
  - NetworkPolicy 不识别 `--allowed-host` 与 `--allowed-cidr`，这两项只作用于 netguard 层。私网 registry 需要通过 `--build-denied-cidr` 排除（详见 `docs/deployment.md`）。

## 凭据

- **静态 Secret 模式（`--push-auth-mode=build-namespace-secret`，默认）**：
  - 推送 Secret 位于 `<ns>-build`，默认名为 `imgbuild-registry`，可用 `spec.destination.credentialsSecretRef` 改名。构建开始前读取一次，只校验类型与键；算子不写任何 Secret，对 Secret 保持只读（`get`/`list`）。
- **OCI Token Exchange 模式（`--push-auth-mode=token-exchange`）**：
  - 控制器在自身发布命名空间只读挂载最小权限 System Robot（仅 `repository: pull, push`），该凭据永不离开系统命名空间、永不挂载进构建 Pod。
  - 每次构建启动前，控制器通过标准 OCI Distribution v2 `/v2/` 挑战与 Bearer Token 交换（强制 `pkg/netguard` IP 层校验且禁止重定向），仅对目标单仓库 `<prefix><ns>/<repo>` 换取短效推送 JWT，写入带 `Job` `OwnerReference` 的 `<ns>-build/imgbuild-job-<hash>-push`；若 Dockerfile 或 `source.image` 引用了同租户、公共前缀（支持逗号分隔多前缀，如 `public/,proxy/`；按 host 之后的完整仓库路径匹配，带路径的 registry 需在前缀中写出其路径段，见 `docs/deployment.md`）或经 `registryMirrors` 改写的私有基础镜像，额外换取严格只读的 `<ns>-build/imgbuild-job-<hash>-pull`（严格禁止跨租户前缀）。
  - Job 进入终态（含失败与 `retain-job=true`）或被取消/删除时，控制器立即删除对应临时 Token Secret。
- **拉取 Secret**：`<ns>-build` 中带 `imgbuild.scclabs.dev/pull-secret=true` 标签的 `dockerconfigjson` Secret（严格排除推送 Secret、默认推送 Secret `imgbuild-registry` 与临时 `imgbuild-job-*`）以 `Optional` projected volume 只读挂载。`token-exchange` 模式生成的临时只读拉取 Secret 单独挂载在更高优先级目录（`/var/run/imgbuild/job-pull`）。`build` 通过 `--auth-dir` 读取拉取凭据；`push` 通过 `--pull-auth-dir` 仅在拉取未打包基础层时使用拉取凭据，并通过 `--auth-dir` 仅在推送目标镜像时使用推送凭据，两者物理隔离、互不混用。

## 控制面

- **写操作守卫（`guardedClient`）**：
  - `ImageBuildReconciler` 与 `BuildNamespaceGCReconciler` 的所有写操作都经过 `guardedClient`，只允许写入名称以 `-build` 结尾的命名空间及其中的对象，以及非受保护命名空间中的 `ImageBuild`。`kube-system`、`default`、算子所在命名空间等受保护命名空间一律拒绝。
  - 默认模式下 `guardedClient` 拒绝一切 `*corev1.Secret` 写操作；仅当 `--push-auth-mode=token-exchange` 时，允许对 `*-build` 命名空间内以 `imgbuild-job-` 开头且带 `app.kubernetes.io/managed-by=imgbuild`、`imgbuild.scclabs.dev/job-auth=true` 标签的临时 Token Secret 执行 `Create`/`Patch`/`Delete`，绝不允许写业务命名空间或任何其他 Secret。
- **跨命名空间清理**：OwnerReference 不能跨命名空间，所以由 finalizer `imgbuild.scclabs.dev/finalizer` 在删除 `ImageBuild` 时清理 `<ns>-build` 中的 Job。
- **命名空间回收**：`imgbuild-namespace-gc` 控制器监听命名空间元数据。业务命名空间被删除时，它删除由算子创建且标签匹配的 `<ns>-build`；删除前会先确认业务命名空间确实已不存在。
- **规模与性能**：
  - 缓存只保存带构建标签的 Job、Pod 与 NetworkPolicy，命名空间只缓存元数据，终态 `ImageBuild` 的 Dockerfile 与脚本会从缓存中裁掉；开启水平分片（`--shard-total > 1`）时，Informer 变换器将非本分片对象裁剪为极简标识桩，使内存占用按 `O(N/K)` 线性下降。
  - finalizer 与 status 写入使用带乐观锁的 merge patch；静态校验失败的构建在挂载 finalizer 前直接进入终态，受保护命名空间直接跳过零写入。
  - 终态构建的稳态调谐零 API 读、零 API 写（含 `token-exchange` 模式，临时 Secret 在进入终态时按确定性名称即时清理，无需列举 Secret）。
  - 并发限流采用按命名空间与全局 `O(1)` 计数及事件驱动唤醒通道（槽位释放毫秒级唤醒排队构建，不再轮询风暴）；默认 32 个调谐协程，客户端限速 200 QPS / 400 burst。
  - 执行器侧采用 `O(subtree)` 目录索引 `MetaStore`、缓存路径解析、并行目录快照、按步前缀远端缓存（`v2`）、多阶段中间 rootfs 用完即毁、复用 `Puller`/`Pusher` 与多 tag 并发推送、以及带 SHA-256 校验与 flock 并发保护的真 LRU 本地缓存。

## RBAC 角色

- `<fullname>`：算子自身的默认权限，由 `config/rbac/role.yaml` 生成（默认模式对 Secret 保持纯只读）。
  - `namespaces`：get、list、watch、create、patch、delete。
  - `jobs`：get、list、watch、create、delete。
  - `pods`：只读。
  - `secrets`：get、list。
  - `persistentvolumeclaims`：get（仅检测可选缓存 PVC 是否已存在）。
  - `networkpolicies`：get、list、watch、create、patch。
  - `imagebuilds`：get、list、watch、patch、delete；`imagebuilds/status`：get、patch；`imagebuilds/finalizers`：update。
  - `events`：create、patch。
- `<fullname>-token-exchange`：仅当 Helm `config.pushAuthMode=token-exchange` 时由 `templates/token-exchange-rbac.yaml` 渲染，授予 `secrets` 的 `create`、`patch`、`delete`（配合 `guardedClient` 严格限定为 `*-build` 下的 `imgbuild-job-*` 临时 Secret）。
- `<fullname>-metrics-auth`：仅当 Helm `metrics.enabled=true` 且 `metrics.secure=true` 时由 `templates/metrics-auth-rbac.yaml` 渲染，授予 `authentication.k8s.io/tokenreviews` 与 `authorization.k8s.io/subjectaccessreviews` 的 `create` 权限以支持 HTTPS 指标鉴权。
- `imgbuild-edit` / `imgbuild-view`：`ImageBuild` 的读写和只读权限，默认聚合到内置 `admin`/`edit`/`view` 角色（`rbac.aggregateToDefaultRoles`），支持通过 `rbac.extraEditAggregationLabels` / `rbac.extraViewAggregationLabels` 扩展自定义聚合标签。
- `imgbuild-build-view`：在 `<ns>-build` 中绑定给需要查看构建日志的用户，只读 `jobs`、`pods` 与 `pods/log`，不含 Secret。

## 相关文档

- [CRD 参考](crd.md)
- [安装与配置](deployment.md)
- [开发与发布](development.md)

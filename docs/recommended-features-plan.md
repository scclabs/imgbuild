# ImgBuild 常见功能扩展建议与实施方案

> **当前基线**：纯零特权用户态执行器 `imgbuild-executor` + 三阶段容器隔离 + `netguard` IP 层 SSRF 防护  
> **适用范围**：`scclabs/imgbuild` 控制面（Operator）、数据面（Executor）、CRD（`imgbuild.scclabs.dev/v1alpha1`）及 Helm Chart  
> **文档目的**：梳理项目当前尚未覆盖但企业生产与多租户场景高频需要的常见功能，在严格遵守项目安全边界与极简解耦原则的前提下，给出可直接落地的架构设计、API 草案与分阶段实施路线。

---

## 1. 现状盘点、设计约束与功能全景

### 1.1 当前能力基线与高频缺口

当前代码库已具备极简且高安全的内核能力：`<ns>-build` 隔离命名空间（强制 `restricted` PSS）、`clone`/`build`/`push` 三阶段容器凭据隔离、PRoot 5.4 用户态 `RUN` 执行、`pkg/netguard` IP 层 SSRF 防护、跨仓库基础层挂载、多 tag 单次 manifest 推送、可选 `RuntimeClassName` 与基础镜像层 PVC 缓存。

对照典型企业级 Kubernetes 镜像构建平台（如 Shipwright、Kaniko、Tekton + Buildah 等）的常见生产诉求，当前存在以下几类主要空白：

1. **构建灵活性不足**：`imgbuild-executor` 已支持 `--build-arg`，但 `ImageBuild` CRD 未暴露；多阶段 Dockerfile 不支持 `--target`；缺少 OCI 标准溯源标签注入。
2. **私有源码与企业内网适配受限**：`clone` 仅支持公开 HTTPS Git 仓库，无法拉取私有 GitLab/GitHub 源码；缺少企业内部自签名 CA 证书注入与 HTTP/HTTPS 代理支持。
3. **多租户治理与可观测性薄弱**：无并发构建数限制与排队机制；超时时间（`1h`）与单构建资源无法按需覆盖；终态 `ImageBuild` 缺少自动 TTL 清理；缺少自定义 Prometheus 业务指标、分阶段状态与标准 Kubernetes `Conditions`。
4. **构建加速与多架构覆盖不足**：PVC 缓存受限于 `ReadWriteOnce` 调度冲突且仅缓存基础镜像层，未缓存 `RUN`/`COPY` 构建指令层；缺少多架构（`amd64`/`arm64`）目标选择与 OCI Index 聚合。

### 1.2 必须坚守的架构红线

所有新增功能**必须**满足 `AGENTS.md` 中的硬性安全与架构边界，不得妥协：

- **零特权与 `restricted` PSS**：构建 Pod 必须继续运行在 `<ns>-build` 中，满足非 root UID `1000`、`readOnlyRootFilesystem: true`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]`、`seccompProfile: RuntimeDefault`，不引入特权容器、setuid、userns 或节点级自定义 seccomp。
- **三阶段凭据物理隔离**：
  - `clone`：仅可挂载源码拉取凭据（如私有 Git 凭据），**绝不**挂载镜像拉取/推送凭据。
  - `build`：执行不可信 `RUN`，仅可只读挂载镜像拉取凭据与显式声明的构建期 Secret，**绝不**挂载推送凭据或 Git 凭据。
  - `push`：不执行任何用户代码，是唯一可挂载推送凭据的容器。
- **不复制凭据、最小写边界**：所有凭据 Secret 均位于 `<ns>-build`，算子仅持有 Secret `get`/`list` 权限且不缓存、不复制；算子所有写操作继续通过 `guardedClient` 约束在 `*-build` 命名空间与 `ImageBuild` 资源内。
- **全链路 SSRF 防护**：所有新增出站网络访问（私有 Git、HTTPS Tarball、远端缓存、代理等）必须经过 `pkg/netguard` 的 IP 层校验。
- **保持中立解耦**：不耦合 Harbor 等特定镜像仓库的管理 API，不内嵌漏洞扫描器或镜像签名器，通过标准 OCI 产物与状态字段与外部生态对接。

### 1.3 推荐功能全景矩阵

| 优先级 | 功能模块 | 核心痛点解决 | 涉及组件 | 安全边界影响 | 预估工作量 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **P0** | 私有 Git 仓库认证 | 支持拉取企业私有 GitLab/GitHub 源码 | CRD、Controller、Job、Executor(`clone`) | 低（仅挂载 `clone` 容器） | 中 |
| **P0** | `buildArgs`、`target` 与 OCI Labels | 补齐标准 `docker build` 高频参数与溯源元数据 | CRD、Job、Executor(`build`) | 低（纯参数校验） | 小 |
| **P0** | 自定义 CA 证书包与 HTTP/HTTPS 代理 | 适配企业内网自签名仓库/Git 及受限出网环境 | CLI、Helm、Job、Executor、`netguard` | 中（需防代理绕过 SSRF） | 中 |
| **P0** | Prometheus 业务指标、阶段状态与 `Conditions` | 补齐生产可观测性、告警与排障体验 | CRD(`status`)、Controller、Helm | 无 | 小~中 |
| **P1** | 并发限制、单构建资源/超时覆盖与 CR TTL | 防止单租户打满集群，支持重型编译任务与历史清理 | CRD、CLI、Helm、Controller、Job | 低（平台上限钳制） | 中 |
| **P1** | 远端 OCI Registry 层缓存 & PVC 缓存 LRU | 突破 RWO PVC 限制，缓存 `RUN`/`COPY` 中间层 | CRD、Job、Executor(`build`/`push`) | 中（读归 `build`，写归 `push`） | 大 |
| **P1** | 多架构镜像构建（Platform & OCI Index） | 无需 QEMU 特权，在混合架构节点池原生构建多架构镜像 | CRD、Controller、Job、Executor | 低（纯节点调度 + Go Index） | 大 |
| **P2** | 更多构建源（Archive）与 Git 增强/软取消 | 支持 CI 产物包构建、`git describe`、可审计取消 | CRD、Controller、Job、Executor(`clone`) | 低（复用 `netguard` + `Limits`） | 中 |
| **P2** | 基础镜像白名单与受控 Build Secrets | 满足企业供应链基线合规与私有包源认证 | CLI、CRD、Job、Executor(`build`) | 中（严格 tmpfs 隔离不入层） | 中 |
| **P2** | CEL 准入校验增强与 Chart 高可用加固 | 创建即拦截非法 spec；补齐 PDB 等生产部署项 | CRD、Helm | 无 | 小 |

---

## 2. P0 核心高频能力实施方案（生产环境必选）

### 2.1 私有 Git 仓库认证（HTTPS Token / Basic Auth）

#### 现状与痛点
当前 `clone` 容器不挂载任何凭据，且严格禁止 Git URL 中内嵌用户名/密码。在企业环境中，绝大多数业务代码托管于私有 GitLab/GitHub/Gitea，缺失源码认证会直接阻断核心使用场景。

#### 安全设计与架构
- **凭据位置**：延续推送凭据的安全模型，Git 凭据 Secret 必须预先创建在 `<ns>-build` 命名空间中，算子不从业务命名空间 `<ns>` 读取或复制。
- **容器隔离**：Git Secret **仅以只读方式挂载到 `clone` 容器**（如 `/var/run/imgbuild/git-auth`），`build` 与 `push` 容器均不可见，避免不可信 `RUN` 代码窃取源码仓库 Token。
- **协议与防 SSRF**：首期仅支持 HTTPS（`kubernetes.io/basic-auth` 或含 `token` 键的 `Opaque` Secret），继续复用 `pkg/executor/clone.go` 中基于 `netguard` 的 IP 解析与 `http.curloptResolve` 固定地址机制，不弱化 SSRF 防护。

#### 接口与实现要点

1. **CRD 变更（`api/v1alpha1/imagebuild_types.go`）**：
   在 `GitSource` 中新增可选字段：
   ```go
   // credentialsSecretRef optionally names a Secret in <namespace>-build
   // (type kubernetes.io/basic-auth with username/password) used only by the
   // clone container to authenticate HTTPS git fetches.
   // +optional
   // +kubebuilder:validation:MaxLength=253
   CredentialsSecretRef string `json:"credentialsSecretRef,omitempty"`
   ```
2. **控制面校验（`internal/controller/imagebuild_controller.go`）**：
   - 在 `startBuild` 阶段，通过 `r.APIReader.Get`（不缓存 Secret）检查 `<ns>-build/<credentialsSecretRef>` 是否存在，并校验其类型为 `kubernetes.io/basic-auth`（且包含 `password` 或 `username` 键）。
   - 若 Secret 缺失，构建保持 `Pending` 并在 `status.message` 中明确提示所缺的 Git Secret 名称，沿用 `waitInterval`（10s）重试。
3. **Job 渲染（`pkg/imagebuild/job.go`）**：
   - 当 `spec.source.git.credentialsSecretRef` 非空时，向 Pod 添加 Secret 卷 `git-auth`，**仅挂载到 `ContainerClone`** 的 `/var/run/imgbuild/git-auth`（`ReadOnly: true`）。
   - 向 `imgbuild-executor clone` 传递 `--auth-dir=/var/run/imgbuild/git-auth`。
4. **执行器实现（`pkg/executor/clone.go` & `cmd/executor/main.go`）**：
   - `CloneOptions` 新增 `AuthDir string`。
   - 从 `AuthDir` 读取 `username`（默认 `git` 或 `oauth2`）与 `password`，通过临时只读 `GIT_ASKPASS` 辅助脚本（或通过 `git -c credential.helper=...` 从内存/临时管道读取）传递给 `git fetch`，确保凭据**绝不**出现在命令行参数、`.git/config` 或错误日志中。
   - 对错误输出做脱敏处理，确保 Token 不会被写入终止消息或日志。

---

### 2.2 构建参数、多阶段目标与 OCI 元数据（`buildArgs` / `target` / `labels`）

#### 现状与痛点
- `pkg/executor/options.go` 与 `cmd/executor/main.go` 已经实现了 `--build-arg`，但 `ImageBuild` CRD 尚未暴露该字段。
- `pkg/executor/dockerfile.go` 会顺序执行所有 stage，不支持指定 `--target` 提前终止（多阶段 Dockerfile 中常见 `builder`/`test`/`runtime` 分离）。
- 构建产物无法通过声明式配置注入标准 OCI Labels/Annotations（如 Git Commit、构建流水线 ID、团队归属）。

#### 接口与实现要点

1. **CRD 变更（`api/v1alpha1/imagebuild_types.go`）**：
   在 `ImageBuildSpec` 中新增可选字段 `Build *ImageBuildOptions`：
   ```go
   type ImageBuildOptions struct {
       // args passes Dockerfile ARG overrides (--build-arg K=V).
       // Do not pass secrets here; values are visible in image history/spec.
       // +optional
       // +kubebuilder:validation:MaxProperties=64
       Args map[string]string `json:"args,omitempty"`

       // target stops the multi-stage build at the named stage (FROM ... AS <target>).
       // +optional
       // +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9._-]{0,127}$`
       Target string `json:"target,omitempty"`

       // labels adds extra OCI image config labels to the built image.
       // +optional
       // +kubebuilder:validation:MaxProperties=64
       Labels map[string]string `json:"labels,omitempty"`
   }
   ```
   - 通过 CEL 或校验逻辑限制单个 key/value 长度（如 key ≤ 128B，value ≤ 4KiB），防止超大 spec 膨胀 Pod 命令行参数。
2. **Job 渲染（`pkg/imagebuild/job.go`）**：
   - 将 `spec.build.args` 按 key 排序后渲染为 `--build-arg=K=V` 传给 `build` 容器（确定性排序保证单测与对象一致性）。
   - 传递 `--target=<target>` 与 `--label=K=V`。
3. **执行器实现（`pkg/executor/dockerfile.go` & `pkg/executor/executor.go`）**：
   - `PlanDockerfile` 增加 `target string` 参数：若指定 `target`，先定位目标 stage 索引（找不到则立即报错返回）；再从目标 stage 反向递归追踪其依赖的 `BaseStageIndex` 和 `COPY --from=<stage>`，仅保留可达 stage 列表，跳过无关 stage（如跳过 `test` stage 直接构建 `runtime`）。
   - `Options` 新增 `Target string` 与 `Labels map[string]string`；在生成最终镜像 config 时合并 `Labels`（覆盖 Dockerfile 中同名 `LABEL`）。
   - **自动溯源注解**：若 `clone` 成功，将解析出的完整 Git Commit SHA 写入 `/workspace/src/.imgbuild-commit`（或在 OCI 布局外独立元数据文件），`build` 阶段自动为镜像补充标准 OCI 标签（仅在用户未覆盖时）：
     - `org.opencontainers.image.created`（RFC 3339）
     - `org.opencontainers.image.source`（脱敏后的 Git URL）
     - `org.opencontainers.image.revision`（Git Commit SHA）

---

### 2.3 企业内网适配：自定义 CA 证书包与 HTTP/HTTPS 代理

#### 现状与痛点
- 企业内网私有仓库与 GitLab 普遍采用内部 Root CA 签发证书。当前仅有 `--registry-insecure`（完全跳过 TLS 校验，且仅对全局 `--registry` 生效），既不符合安全合规要求，也无法解决私有 Git 和自定义 `spec.destination.registry` 的证书校验失败问题。
- 隔离网段集群需要通过企业统一出口代理访问外部镜像源与包仓库。

#### 安全设计与架构
- **自定义 CA（遵循不复制原则）**：
  - 采用与 `config.buildCacheClaimName` 一致的约定：新增 `--custom-ca-configmap`（Helm `config.customCAConfigMapName`），指定每个 `<ns>-build` 中可选存在的 ConfigMap 名称（如 `imgbuild-ca-bundle`，键为 `ca-certificates.crt`）。
  - 以 `Optional: true` 只读挂载到 `clone`、`build`、`push` 三个容器的 `/etc/ssl/certs/imgbuild-ca.crt`。
  - 三个阶段均追加加载该 CA 到系统信任链：`clone` 通过 `git -c http.sslCAInfo=...`；`build`/`push` 的 Go `http.Transport.TLSClientConfig.RootCAs` 在 `x509.SystemCertPool()` 基础上 `AppendCertsFromPEM`，且在 `build` 的 PRoot 环境中按需映射/设置 `SSL_CERT_FILE`（不破坏根文件系统只读性）。
- **HTTP/HTTPS 代理（与 `netguard` 协同防 SSRF）**：
  - 新增平台级参数 `--http-proxy`、`--https-proxy`、`--no-proxy`（Helm `config.proxy.*`）。
  - **关键安全校验**：代理服务器本身的地址多位于内网私有网段。`pkg/netguard` 在构建 `Transport` 时：
    1. 仅放行显式配置的 Proxy Host 解析到私有地址；
    2. 在发起代理请求前，仍对**最终目标主机名**执行 `netguard` 域名黑名单校验（禁止 `localhost`、`metadata.*`、`kubernetes.default` 等），防止攻击者利用企业代理访问集群内部元数据或敏感内网服务。
  - 在 `build` 容器中同时将代理环境变量透传给 `RUN` 子进程（使 `apt`/`pip`/`npm`/`go mod` 正常走代理）。

#### 测试覆盖要点
- 更新 `cmd/main_test.go` 中的 `TestHelmValuesAndCLIFlagsParity` 与 `docs/deployment.md`，确保 CLI、Helm Chart、文档三处 100% 同步。
- 新增单元测试验证：自签名 CA 的本地 `httptest.NewTLSServer` 在无 CA 时失败、挂载 CA 后通过；代理模式下访问 `169.254.169.254` 或 `kubernetes.default` 仍被拦截。

---

### 2.4 可观测性：Prometheus 业务指标、阶段状态与标准 `Conditions`

#### 现状与痛点
- 算子仅暴露 controller-runtime 默认的队列与 HTTP 指标，运维团队无法监控“每小时构建成功率”“P95 构建耗时”“当前卡在 Pending 等待 Secret 的数量”。
- `ImageBuild.status` 仅有粗粒度 `phase`，用户在 `Running` 期间无法直观得知当前停留在 `clone`、`build` 还是 `push`，也缺少符合 Kubernetes API 惯例的 `conditions`（方便 ArgoCD / Flux / 外部编排器判断健康状态）。

#### 接口与实现要点

1. **CRD `status` 扩展（`api/v1alpha1/imagebuild_types.go`）**：
   ```go
   type ImageBuildStatus struct {
       // ... 保留现有字段 ...

       // stage reports the active or last executed container stage: Cloning, Building, or Pushing.
       // +optional
       Stage ImageBuildStage `json:"stage,omitempty"`

       // conditions follow standard Kubernetes conventions (CredentialsReady, JobCreated, Ready).
       // +optional
       // +listType=map
       // +listMapKey=type
       Conditions []metav1.Condition `json:"conditions,omitempty"`

       // commit is the resolved Git commit SHA when built from a git source.
       // +optional
       Commit string `json:"commit,omitempty"`
   }
   ```
   - 在 `ImageBuild` 上新增 `printcolumn` 展示 `Stage`（或 `wide` 模式下展示 `Digest`/`Commit`）。
   - `stage` 从 Pod 的 `initContainerStatuses` 与 `containerStatuses` 直接推导（零额外 API 调用，继续走现有 Pod Informer 缓存）。
2. **自定义 Prometheus 指标（新增 `internal/metrics/metrics.go`）**：
   注册到 `sigs.k8s.io/controller-runtime/pkg/metrics.Registry`：
   - `imgbuild_builds_total`（CounterVec，labels: `phase`, `reason`）：终态构建计数（不以 `namespace` 作为高基数标签，避免十万命名空间场景下时序爆炸）。
   - `imgbuild_build_duration_seconds`（HistogramVec，labels: `phase`，buckets: `[5, 15, 30, 60, 180, 300, 600, 1800, 3600]`）：端到端构建耗时。
   - `imgbuild_stage_duration_seconds`（HistogramVec，labels: `stage`）：基于容器 `StartedAt`/`FinishedAt` 计算的 `clone`/`build`/`push` 分阶段耗时。
   - `imgbuild_active_builds`（GaugeVec，labels: `phase`）：当前活跃的 `Pending`/`Running` 构建数。
3. **Helm Chart 增强（`charts/imgbuild/templates/servicemonitor.yaml`）**：
   - 新增可选 `metrics.serviceMonitor.enabled`（默认 `false`）、`interval`、`additionalLabels` 等参数，配合 `metrics.service.enabled` 一键对接 Prometheus Operator。

---

## 3. P1 生产治理与构建加速实施方案（规模化必选）

### 3.1 并发控制、单构建资源/超时覆盖与终态 CR 自动清理（TTL）

#### 现状与痛点
- 缺少租户级与全局级并发流控，突发批量提交可能耗尽构建节点资源。
- 编译型项目（Rust/C++/Java）需要更大 CPU/内存或更长超时，而静态镜像只需极少资源；目前只能全局一刀切。
- 成功或失败的 `ImageBuild` CR 会永久滞留在 etcd 中，虽已裁剪缓存中的 spec，但长期运行仍会增加 API Server 存储与 `kubectl get imb` 噪音。

#### 实施方案

1. **并发限流与 FIFO 排队**：
   - 新增平台参数 `--max-concurrent-builds-per-namespace`（默认 `0` 不限制）与 `--max-concurrent-builds`（全局上限，默认 `0` 不限制）。
   - 在 `ImageBuildReconciler.startBuild` 中，直接从本地 Informer 缓存统计当前 `Running`（或已创建未终态 Job）的数量（零 API Server 额外开销）。
   - 超限时将 `ImageBuild` 保持在 `Pending`，设置 `Condition(Ready=False, Reason=ConcurrencyLimitReached)`，并在有活跃构建进入终态时触发同命名空间（或全局）按 `creationTimestamp` 最早的 `Pending` 构建重新入队。
2. **单构建资源与超时覆盖（受平台上界钳制）**：
   - CRD `ImageBuildSpec` 新增可选字段：
     ```go
     // timeout overrides the default build timeout (1h), capped by operator --max-build-timeout.
     // +optional
     Timeout *metav1.Duration `json:"timeout,omitempty"`

     // resources optionally overrides the build container CPU/memory requests and limits,
     // capped by operator --max-build-cpu-limit and --max-build-memory-limit.
     // +optional
     Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
     ```
   - 算子侧提供管理员上界参数 `--max-build-timeout`（默认 `2h`）、`--max-build-cpu-limit`、`--max-build-memory-limit`；若用户申请超过上界，立即拒绝并置 `Failed`（或在准入层拦截），确保租户无法突破节点配额。
3. **终态 `ImageBuild` CR 自动清理（可选 TTL）**：
   - 新增平台默认参数 `--completed-build-ttl`（默认 `0` 不自动删除，保持向后兼容）及 CRD 字段 `spec.ttlSecondsAfterFinished *int32`。
   - 对终态且达到 TTL 的 `ImageBuild`，由控制器调用 `Delete`（`guardedClient` 放行对 `ImageBuild` 的删除，并按需在 `+kubebuilder:rbac` 中为 `imagebuilds` 增加 `delete` 权限）。

---

### 3.2 远端 OCI Registry 层缓存（`cacheFrom` / `cacheTo`）与本地 PVC 治理

#### 现状与痛点
- 当前 `config.buildCacheClaimName` 使用命名空间内单个 PVC 缓存远程基础镜像层，但存在两个局限：
  1. 云盘类 PVC 多为 `ReadWriteOnce`，多节点并发构建时会因卷挂载互斥而卡死在 `ContainerCreating`。
  2. 只缓存了拉取的 `FROM` 基础层，**未缓存 `RUN` / `COPY` / `ADD` 生成的中间层**，修改业务代码后仍需重复执行依赖安装（如 `apt-get`、`npm ci`、`go mod download`）。

#### 安全且兼容三阶段隔离的架构设计

为避免破坏「`build` 不挂载推送凭据」的硬性安全红线，远端层缓存采用**读写分离**设计：

```text
build 容器（仅拉取凭据）                 push 容器（推送凭据，无用户代码）
 ├─ 读取 cacheFrom 缓存清单               ├─ 校验 /workspace/oci 布局
 ├─ 逐指令计算 CacheKey 命中复用          ├─ 推送目标镜像（所有 tags）
 └─ 将可缓存的新层索引写入                └─ 校验并推送新缓存清单到 cacheTo
    /workspace/oci/imgbuild-cache.json
```

1. **缓存键（Cache Key）设计**：
   - 每条指令的缓存键为 `SHA256(parentCacheKey || platform || normalizedInstruction || inputDigest)`：
     - `FROM`：`baseImageDigest`
     - `COPY`/`ADD`：源文件内容与元数据（权限、相对路径）的确定性哈希
     - `RUN`：展开 `ARG`/`ENV` 后的命令文本与工作目录/用户状态哈希
     - `ENV`/`WORKDIR`/`LABEL` 等纯元数据指令：指令文本哈希
   - 任意一步未命中（Cache Miss），后续所有指令强制失效并顺序执行。
2. **CRD 接口草案**：
   ```go
   type ImageBuildCache struct {
       // from lists OCI image references (same registry or readable mirrors) to pull layer cache from.
       // +optional
       // +kubebuilder:validation:MaxItems=4
       From []string `json:"from,omitempty"`

       // to optionally pushes inline/registry cache manifest to a tag under the same destination repository
       // (e.g. ":buildcache") or an allowed repository path in the destination namespace.
       // +optional
       To string `json:"to,omitempty"`
   }
   ```
   - **安全约束**：`cache.to` 仅允许指向目标仓库（`<destination.repository>:<cacheTag>`），不允许用户随意指定跨命名空间的仓库路径，防止租户覆盖其他团队缓存。
3. **本地 PVC 缓存增强**：
   - 新增 `--cache-max-bytes`（默认 `0` 不限制；开启后在 `build` 写入缓存前按 `atime`/`mtime` 执行 LRU 清理），防止 PVC 写满导致整个命名空间所有后续构建失败。

---

### 3.3 多架构镜像构建（Target Platform 与原生多节点聚合）

#### 现状与痛点
当前构建架构隐式绑定为运行 Pod 的节点架构（`runtime.GOOS/GOARCH`）。在混合集群（x86_64 + ARM64 节点池）或需要同时交付 `linux/amd64` 与 `linux/arm64` 镜像的场景下，无法通过 `ImageBuild` 完成多平台交付。

#### 零特权实施方案（拒绝 QEMU 特权 binfmt_misc）

由于注册内核 `binfmt_misc` 需要节点级特权，违背本项目零特权原则，建议采用**原生调度 + 轻量聚合**分两阶段实现：

1. **阶段 A：单构建指定目标平台**
   - `ImageBuildSpec` 新增 `platforms []string`（如 `["linux/arm64"]`，默认为空即当前集群默认架构）。
   - 当指定单个平台时：
     - `pkg/imagebuild/job.go` 自动向 Pod `nodeSelector` 注入 `kubernetes.io/os` 与 `kubernetes.io/arch`（并与管理员 `config.buildNodeSelector` 合并）。
     - 向 `imgbuild-executor build` 传入 `--platform=linux/arm64`（打通已有的 `executor.Options.Platform` 字段）。
2. **阶段 B：多平台并发构建 + OCI Image Index 聚合**
   - 当 `spec.platforms` 包含多个平台（上限如 4 个，如 `["linux/amd64", "linux/arm64"]`）时：
     - 算子为每个平台创建独立的子 Job（`<name>-linux-amd64`、`<name>-linux-arm64`），分别调度到对应架构节点原生构建，各子 Job 推送按 digest 寻址的临时/平台镜像（或无 tag digest 推送）。
     - 所有平台子 Job 成功后，算子创建轻量聚合 Job（仅包含一个 `push-index` 容器，纯 Go 无用户代码，仅挂载推送凭据），将各平台 digest 组装为标准 **OCI Image Index** 并推送到 `spec.destination.tags`，回写聚合后的 Index Digest 至 `status.digest`。
   - 任意平台失败时，及时终止其余子 Job 并在 `status.message` 中指明失败平台。

---

## 4. P2 进阶体验与供应链安全实施方案（按需演进）

### 4.1 更多构建源与上下文增强

1. **HTTPS 归档包构建源（`spec.source.archive`）**：
   - **场景**：CI/CD 流水线（如 GitHub Actions / GitLab CI / 本地 CLI）打包构建上下文上传至 S3/MinIO 并生成预签名 URL，无需先推 Git 即可触发集群内构建。
   - **设计**：
     - `ArchiveSource` 包含 `url`（仅 `https://`，禁内嵌凭据）、`sha256`（必填，防止传输篡改与投毒）、`dockerfilePath`（默认 `Dockerfile`）。
     - 复用 `clone` 容器执行下载与解压，严格受 `pkg/netguard`（SSRF 防护）、`MaxDownloadBytes`（默认 512MiB）与 `Limits`（防 Tar/Gzip 炸弹与路径穿越）约束。
2. **Git 克隆深度与 Submodules 控制**：
   - `GitSource` 新增可选 `depth *int32`（默认 `1`，设为 `0` 表示完整历史克隆，满足 `git describe --tags` 等版本号注入场景）与 `submodules bool`（默认 `false`；开启时仅允许 HTTPS submodule，并逐一走 `netguard` 校验）。
3. **软取消机制（Graceful Cancellation）**：
   - 支持在运行中的 `ImageBuild` 上添加注解 `imgbuild.scclabs.dev/cancel: "true"`：算子主动删除对应 Job，将 `status.phase` 置为 `Failed`、`Reason=Cancelled`，保留 `ImageBuild` 记录便于审计，而不必删除 CR 本身。

### 4.2 供应链安全策略：基础镜像白名单与受控 Build Secrets

1. **基础镜像仓库白名单**：
   - 新增平台参数 `--allowed-base-image-prefix`（可重复，如 `harbor.corp.com/base/`, `mirror.corp.com/`；默认空表示不限制）。
   - 在 `build` 容器解析 Dockerfile 后（`PlanDockerfile` 阶段，展开全局 `ARG` 之后），校验所有非 `scratch`、非内部 stage 的 `FROM` 引用必须匹配至少一个白名单前缀，否则立即失败退出，从源头杜绝拉取不可信公共镜像。
2. **受控构建期 Secret（Build Secrets）**：
   - **场景**：`RUN` 阶段需要私有 npm / PyPI / Maven / Go Proxy 认证，但绝不能通过 `ARG` 泄露进镜像历史层。
   - **设计**：
     - 仅允许引用 `<ns>-build` 中带有显式标签 `imgbuild.scclabs.dev/build-secret=true` 的 Secret（防止用户通过此机制误挂载 `imgbuild-registry` 推送 Secret）。
     - 在 `spec.build.secrets` 中声明 `[{id: "npmrc", secretName: "team-npmrc"}]`，以只读方式挂载到 `build` 容器的 `/run/secrets/<id>`，并在 PRoot 中仅对 `RUN` 命令以只读绑定暴露，且**排除在 rootfs 快照与增量层打包之外**，确保永不进入最终 OCI 镜像层。

### 4.3 准入校验增强与 Helm Chart 生产高可用加固

1. **原生 CEL 校验规则增强（零 Webhook 运维成本）**：
   - 在 `api/v1alpha1/imagebuild_types.go` 中补充更完善的 `+kubebuilder:validation:XValidation` 规则：
     - 校验 `source.git.url` 与 `destination.registry` 不含明显非法格式（如内嵌 `@` 凭据、`localhost` 等）。
     - 校验 `source.baseImage` 与 `source.script` 成对出现且不与 `source.dockerfile` 冲突。
     - 校验 `source.git.contextPath` / `dockerfilePath` 不含 `..` 路径穿越段。
2. **Helm Chart 生产就绪模板**：
   - 新增可选 `podDisruptionBudget`（配合 `replicas > 1` + `leaderElection: true`）。
   - 新增可选 `topologySpreadConstraints` 与算子自身的 `networkPolicy` 模板。

---

## 5. 明确不建议纳入的功能（架构边界声明）

为防止项目膨胀、破坏零特权与中立性，以下常见“大而全”诉求**明确不建议**在 `imgbuild` 内实现，并给出推荐的外部解耦方案：

| 不建议纳入的功能 | 拒绝原因 | 推荐外部集成方式 |
| :--- | :--- | :--- |
| **Harbor / ECR / ACR 厂商管理 API 集成**（如自动建项目、自动创建机器人账号） | 违背 `AGENTS.md` 硬性规则，将通用 OCI 构建算子绑定到特定商业/开源仓库实现 | 由平台层或 GitOps（Crossplane / Terraform / 独立 Provisioner）管理仓库项目与 `<ns>-build/imgbuild-registry` Secret |
| **特权模式回退（Docker-in-Docker / BuildKit Daemon / QEMU binfmt）** | 破坏 `restricted` PSS 与零特权安全基线，引入容器逃逸风险 | 使用 `config.runtimeClassName`（gVisor/Kata）加固隔离，使用混合架构节点池实现原生多架构构建 |
| **内嵌镜像漏洞扫描（Trivy）或签名（Cosign）** | 耦合安全策略与密钥管理，增加执行器攻击面与维护成本 | 监听 `ImageBuild` 终态（`status.phase == Succeeded` + `status.digest`），由外部流水线、Kyverno 或独立 Controller 异步触发扫描与签名 |
| **跨命名空间自动复制 Secret** | 迫使算子持有集群级 Secret 写权限，扩大凭据泄露面 | 继续保持凭据只存在于 `<ns>-build`，由管理员或外部 Secret 同步工具（External Secrets Operator）投放 |
| **支持明文 HTTP Git 或 URL 内嵌 Token** | Token 会明文落盘至 etcd、日志与事件，极易泄露 | 统一使用本文 2.1 节的 HTTPS + `<ns>-build` Secret 方案 |

---

## 6. 分阶段实施路线图与验收门禁

### 6.1 推荐演进节奏

| 里程碑 | 交付内容 | 核心收益 |
| :--- | :--- | :--- |
| **Phase 1（生产可用完备版）** | 1. 私有 Git HTTPS 认证（2.1）<br>2. `buildArgs` / `target` / OCI Labels（2.2）<br>3. 自定义 CA 证书与代理支持（2.3）<br>4. Prometheus 业务指标、阶段状态与 `Conditions` + ServiceMonitor（2.4） | 扫清企业内网落地与监控告警的所有核心阻塞项 |
| **Phase 2（规模化与加速版）** | 1. 多租户并发限流、单构建资源/超时覆盖与 CR TTL（3.1）<br>2. 远端 OCI Registry 层缓存与 PVC LRU（3.2）<br>3. 单构建 `platform` 调度支持（3.3 阶段 A） | 显著降低增量构建耗时，具备多租户大规模稳定运行能力 |
| **Phase 3（多架构与供应链增强版）** | 1. 多平台并发构建与 OCI Index 聚合（3.3 阶段 B）<br>2. HTTPS Archive 构建源、Git depth/submodules、软取消（4.1）<br>3. 基础镜像白名单与受控 Build Secrets（4.2）<br>4. CEL 校验增强与 Chart PDB（4.3） | 覆盖完整多架构交付与高安全等级供应链合规场景 |

### 6.2 API 演进与兼容性原则

1. **严格向后兼容**：所有 `ImageBuildSpec` 与 `ImageBuildStatus` 新增字段必须为可选（`+optional` + `omitempty`），空值行为与当前基线完全一致，保持在 `v1alpha1`（后续视成熟度规划升级 `v1beta1`）平滑滚动升级。
2. **禁止手改生成物**：每次修改 `api/v1alpha1/*_types.go` 或 `+kubebuilder:rbac` 标记后，必须执行 `make manifests generate` 同步更新 CRD、RBAC 与 Helm Chart 模板。
3. **三处参数一致性**：新增任何算子 CLI 参数，必须同步更新 `charts/imgbuild/values.yaml`、`charts/imgbuild/templates/deployment.yaml`、`docs/deployment.md`，并通过 `TestHelmValuesAndCLIFlagsParity` 校验。

### 6.3 每阶段交付验收门禁

每个功能 PR 及版本发布前必须全部通过以下验证：

- **单元测试与集成测试**：`go test ./...`（覆盖 Controller envtest、Job 渲染、Executor 构建、netguard 安全测试与 fuzz 测试）。
- **安全边界专项测试**：在 `pkg/executor/security_test.go` 与 `pkg/imagebuild/job_test.go` 中断言：
  - `clone` 不挂载拉取/推送凭据；
  - `build` 不挂载 Git 凭据与推送凭据；
  - `push` 不执行用户代码且仅用 `pull-auth-dir` 拉取基础层；
  - 新增网络路径（代理、私有 Git、归档下载、远端缓存）均被 `netguard` 拦截内网/元数据地址。
- **生成物与 Chart 校验**：`make verify-manifests && make lint && make helm-lint && make helm-template`。
- **真实集群端到端验证**：在开发集群（`bz1-dev1`）中验证 `restricted` PSS 命名空间下各新增场景的真实构建与推送，以及日志规范（首字母大写、无句号、键值对成对）。

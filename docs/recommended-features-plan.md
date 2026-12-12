# ImgBuild 常见功能扩展建议与实施方案

> **基线版本**：当前 `main` 分支（`v0.5.0` + 可选 `ImageRegistry` Harbor 控制器与两层写守卫架构）  
> **适用范围**：`scclabs/imgbuild` 控制面（`ImageBuild` / 可选 `ImageRegistry`）、零特权执行器（`imgbuild-executor`）、CRD（`imgbuild.scclabs.dev/v1alpha1`）及 Helm Chart  
> **文档目标**：全面盘点项目当前已落地能力与生产高频空白，在严格遵守零特权构建隔离、三阶段凭据拆分、两层写守卫与 `pkg/netguard` 全链路 SSRF 防护的前提下，给出可直接指导编码落地的架构设计、API 草案、涉及文件清单与分阶段实施路线。

---

## 1. 现状基线、差距盘点与架构红线

### 1.1 当前已落地能力基线

经过近期架构演进，当前代码库已经具备高安全、轻量级的核心能力闭环：

1. **构建隔离与三阶段零特权执行（`ImageBuild`）**：
   - 构建 Job 统一运行在 `<ns>-build` 隔离命名空间，强制 `restricted` Pod Security Standard（UID `1000`、`readOnlyRootFilesystem: true`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]`、`RuntimeDefault` seccomp），支持可选 `RuntimeClassName`（如 `gvisor`、`kata`）与 `BuildNamespaceGCReconciler` 自动回收。
   - `clone`（无仓库凭据，仅 HTTPS + `curloptResolve` 固定解析 IP）、`build`（内置 PRoot 5.4 用户态执行 `RUN`，仅只读挂载拉取凭据，支持 `ModeFast`/`ModeUnpack`/`ModePRoot` 与 `.dockerignore`）、`push`（纯 Go 零用户代码，`os.Root` 校验 OCI 布局，唯一挂载推送凭据，支持跨仓库基础层挂载与多 tag 单次 manifest 推送）。
   - CRD 已内置关键 CEL 准入规则：`spec` 不可变、`baseImage` 与 `script` 成对校验、Git URL 禁内嵌 `@` 凭据、`contextPath`/`dockerfilePath` 禁绝对路径与 `..` 路径穿越。
2. **网络防护与大规模控制面**：
   - `pkg/netguard` 在每次拨号前执行 IP 层校验，阻断 loopback、link-local（`169.254.169.254`）、元数据域名及未授权私有网段；支持 `<ns>-build` 级 `NetworkPolicy`（默认拒绝集群内业务 Pod 横向访问，按 `--build-allowed-namespace` 精确放行）。
   - 控制面支持按源命名空间哈希水平分片（`--shard-index` / `--shard-total`）、终态 `ImageBuild` 缓存裁剪与缺失 Secret 指数退避（`10s` 至 `5m`）。
3. **可选 Harbor 仓库编排（`ImageRegistry`）**：
   - 默认关闭（保持默认 `clusterrole.yaml` 对 Secret 只读）；在 `--enable-registry-controller=true`（Helm `registry.enabled=true`）时按需启用 `ImageRegistryReconciler` 与 `RegistryAutoProvisionReconciler`。
   - 自动编排命名空间级 Harbor 项目、配额、OIDC 管理员组与双槽位无感轮转拉取/推送机器人凭据，支持 `BuildNamespace` / `SameNamespace` / `None` 三种推送凭据投放模式、可选 `ValidatingAdmissionPolicy`、后端无关 `registry.Provider` 接口抽象，并已导出机器人过期时间与轮转失败 Prometheus 指标（`pkg/metrics/registry.go`）。

### 1.2 对标企业生产环境的高频能力缺口

对照企业级 Kubernetes 镜像构建与仓库治理场景（对比 Shipwright、Kaniko、BuildKit、Harbor Operator 等常见实践），当前项目仍有 **5 大维度、12 项高频常见功能**亟待补齐：

1. **源码获取与企业内网网络适配**：
   - `clone` 仅支持公开 HTTPS 仓库，**无法拉取私有 GitLab / GitHub / Gitea 仓库**；固定 `--depth 1` 导致构建内 `git describe --tags` 失效，且未回填解析后的 Git Commit SHA。
   - 缺少**自定义 CA 证书包注入**（构建面仅支持对单一 `--registry` 跳过校验的 `--registry-insecure`，`ImageRegistry` 访问内网自签名 Harbor 也仅有 `--harbor-insecure`）与 **HTTP/HTTPS 出网代理**支持。
2. **Dockerfile 参数暴露与高频语法覆盖**：
   - `pkg/executor` 已实现 `--build-arg` 与 `Platform` 内置变量（`TARGETARCH` 等），但 **`ImageBuild` CRD 未暴露 `buildArgs`、`target`（多阶段目标）、`labels` / `annotations`**。
   - `pkg/executor/executor.go` 的 `applyCommand` 尚未支持高频标准指令 **`HEALTHCHECK`**、**`ONBUILD`**（及兼容旧镜像的 `MAINTAINER`），也未支持现代 Dockerfile 常用的 **`RUN --mount=type=cache`** 与 **`RUN --mount=type=secret`**。
3. **构建可观测性与日志留存体验**：
   - `pkg/metrics` 仅有 Harbor 机器人指标，**`ImageBuild` 构建链路尚无自定义 Prometheus 指标**（构建成功率、端到端耗时、分阶段耗时、排队数），Chart 缺少可选 `ServiceMonitor`。
   - `ImageBuild.status` 缺少分阶段状态（`Cloning` / `Building` / `Pushing`）与标准 Kubernetes `Conditions`；成功构建立即删除 Job/Pod，导致用户无法在构建成功后回看构建警告日志。
4. **多租户规模治理、构建加速与多架构交付**：
   - 缺少命名空间级/全局并发构建数限流与 FIFO 排队；单构建超时（硬编码 `1h`）与 CPU/内存/存储资源无法按需覆盖；历史终态 `ImageBuild` 缺少自动 TTL 清理与软取消（Graceful Cancel）。
   - 本地 PVC 缓存受限于 `ReadWriteOnce` 单节点挂载互斥且仅缓存基础镜像层，**缺少跨节点共享的远端 OCI Registry 指令级层缓存（`cacheFrom` / `cacheTo`）** 与 PVC 容量 LRU 淘汰。
   - 缺少零特权**多架构镜像构建（`linux/amd64` + `linux/arm64` 原生节点调度与 OCI Image Index 聚合）**。
5. **`ImageRegistry` 生命周期治理与周边生态编排**：
   - `ImageRegistry` 虽支持 Harbor 存储配额，但缺少配套的 **Harbor Tag 保留清理策略（Tag Retention）**、**不可变 Tag 规则（Immutable Tags）**、推送自动扫描开关及紧急手动凭据轮转触发器，长期运行易触发配额写满。
   - 因 `ImageBuild.spec` 不可变，缺少面向定时基础镜像安全重建或 CI/CD 复用的**构建模板/定时触发（`ImageBuildTemplate`）**、**HTTPS 归档包上下文源（`spec.source.archive`）** 及便捷 CLI 插件（`kubectl-imgbuild`）。

### 1.3 必须死守的架构与安全红线

所有新增功能**必须**严格遵守 `AGENTS.md` 中的硬性规则：

- **构建隔离与 `restricted` PSS 零妥协**：所有构建/聚合 Pod 必须运行在 `<ns>-build`，保持 UID `1000`、`readOnlyRootFilesystem: true`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]`、`seccompProfile: RuntimeDefault`，绝不引入特权容器、setuid、userns 或节点级 `binfmt_misc`/自定义 seccomp。
- **三阶段凭据物理隔离**：
  - `clone`：仅可只读挂载源码/归档拉取凭据，**绝不**挂载任何镜像仓库拉取或推送凭据。
  - `build`：运行不可信 `RUN`，仅可只读挂载基础镜像拉取凭据与显式打标的构建期 Secret（`build-secret`），**绝不**挂载推送凭据或 Git 凭据。
  - `push`（及多架构 `push-index`）：纯 Go 零用户代码，是唯一可挂载推送凭据的容器。
- **两层写守卫与最小按需 RBAC**：
  - `ImageBuildReconciler` 与 `BuildNamespaceGCReconciler` 的所有写操作必须经过 `guardedClient`（仅写 `*-build` 命名空间对象与 `ImageBuild`）；默认 `clusterrole.yaml` 对 Secret 保持只读（`get`/`list`），不缓存、不跨命名空间复制 Secret。
  - `ImageRegistryReconciler` 与 `RegistryAutoProvisionReconciler` 仅在 `--enable-registry-controller=true` 时注册，所有写操作必须经过 `registryGuardedClient`；**严禁**在 `ImageRegistryReconciler` 上添加 `secrets`/`serviceaccounts` 写权限的 `+kubebuilder:rbac` 标记（仅由 `charts/imgbuild/templates/registry-rbac.yaml` 在 `registry.enabled=true` 时按需渲染）。
- **全链路 `pkg/netguard` 校验**：执行器的每一条新增出站连接（私有 Git、代理、远端层缓存、HTTPS 归档源）及控制面 Harbor 客户端必须经过 IP 层 SSRF 防护。
- **生成物与日志规范**：严禁手改自动生成文件（修改 `*_types.go` 或标记后运行 `make manifests generate`）；所有新增控制器日志首字母大写、结尾不加句号、明确资源类型、键值对成对平衡。

### 1.4 推荐功能全景与优先级矩阵

| 优先级 | 编号 | 功能模块 | 核心解决痛点 | 主要涉及模块 | 复杂度 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **P0** | **P0-1** | 私有 Git HTTPS 认证、克隆深度与 Commit 溯源 | 拉取企业私有 GitLab/GitHub 代码、支持 `git describe` 与源码摘要回填 | CRD、`imagebuild`、`executor(clone/build)` | 中 |
| **P0** | **P0-2** | `buildArgs`/`target`/`labels` 与 `HEALTHCHECK`/`ONBUILD` 指令 | 打通标准 `docker build` 高频参数与社区主流 Dockerfile 兼容性 | CRD、`imagebuild`、`executor(dockerfile/executor)` | 小~中 |
| **P0** | **P0-3** | 自定义 CA 证书包注入与防 SSRF 绕过的 HTTP/HTTPS 代理 | 适配企业自签名 Harbor/GitLab TLS 与隔离网段统一出网代理 | CLI、Helm、`imagebuild`、`netguard`、`harbor` | 中 |
| **P0** | **P0-4** | 构建 Prometheus 指标、分阶段状态、`Conditions` 与日志留存 | 补齐生产监控大盘、`ServiceMonitor`、ArgoCD 协同与成功构建日志排障 | CRD、`metrics`、`controller`、Helm | 小~中 |
| **P1** | **P1-1** | 多租户并发限流、单构建资源/超时覆盖、CR TTL 与软取消 | 防单租户打满构建池、支持重型编译弹性配额、防 etcd 膨胀与可审计取消 | CRD、CLI、Helm、`controller`、`imagebuild` | 中 |
| **P1** | **P1-2** | 远端 OCI Registry 指令级层缓存、`RUN --mount=type=cache` 与 PVC LRU | 跨节点共享 `RUN`/`COPY` 增量缓存，加速语言包管理与编译缓存 | CRD、`imagebuild`、`executor(build/push/proot)` | 大 |
| **P1** | **P1-3** | 零特权多架构构建（`platforms` 原生节点调度 + OCI Index 聚合） | 无需特权 QEMU，在混合架构集群原生交付 `amd64` + `arm64` 多架构镜像 | CRD、`controller`、`imagebuild`、`executor` | 大 |
| **P1** | **P1-4** | `ImageRegistry` 进阶治理（Tag 保留、不可变 Tag、紧急轮转、多 Provider） | 防止租户 Harbor 配额爆满、保护生产 Tag、支持应急吊销凭据与后端扩展 | CRD(`ImageRegistry`)、`harbor`、`registry`、`controller` | 中 |
| **P2** | **P2-1** | 可复用构建模板与自动触发（`ImageBuildTemplate` / 定时与 Webhook） | 在保持 `ImageBuild` 不可变前提下支持周期性安全基线重建与事件触发 | 新 CRD、`controller`、Helm | 中~大 |
| **P2** | **P2-2** | HTTPS 归档包构建源（`source.archive`）与受控 Git Submodules | 支持本地/CI 打包产物直传 S3 预签名构建及带子模块仓库构建 | CRD、`imagebuild`、`executor(clone)` | 中 |
| **P2** | **P2-3** | 供应链安全（`RUN --mount=type=secret`、基础镜像白名单、SLSA Provenance） | 私有包源密钥零入层、强制可信基础镜像前缀、对接外部 Cosign/Kyverno | CRD、CLI、`imagebuild`、`executor` | 中 |
| **P2** | **P2-4** | Helm Chart 高可用加固（PDB / Self-NetworkPolicy）与 `kubectl-imgbuild` CLI | 提升多副本算子生产韧性与开发者提交构建/跨命名空间看日志体验 | Helm、`cmd/kubectl-imgbuild` | 小~中 |

---

## 2. P0 核心高频能力实施方案（企业落地必选）

### 2.1 [P0-1] 私有 Git 仓库 HTTPS 认证、克隆深度与 Commit 溯源

#### 现状与痛点
- `pkg/executor/clone.go` 目前不接受任何认证凭据，且 `GitSource` 禁止 URL 内嵌凭据，导致无法拉取企业私有 Git 代码仓库。
- `clone` 硬编码 `--depth 1`（`pkg/executor/clone.go:196`），使用 `git describe --tags` 生成版本号的项目在 `RUN` 中会报错；且 `FETCH_HEAD` 的真实 Commit SHA 未回写到 `ImageBuild.status` 或 OCI 镜像元数据中。

#### 安全设计与接口草案

1. **CRD 扩展（`api/v1alpha1/imagebuild_types.go`）**：
   ```go
   type GitSource struct {
       // ... 保留 URL, Revision, ContextPath, DockerfilePath ...

       // credentialsSecretRef optionally names a Secret in <namespace>-build
       // (type kubernetes.io/basic-auth or Opaque with password/token) mounted
       // read-only into the clone container only for HTTPS git authentication.
       // +optional
       // +kubebuilder:validation:MaxLength=253
       CredentialsSecretRef string `json:"credentialsSecretRef,omitempty"`

       // depth controls shallow clone history depth (--depth). Defaults to 1;
       // set 0 to fetch full commit/tag history (e.g. for git describe).
       // +optional
       // +kubebuilder:default=1
       // +kubebuilder:validation:Minimum=0
       // +kubebuilder:validation:Maximum=10000
       Depth *int32 `json:"depth,omitempty"`
   }
   ```
2. **控制面与 Job 渲染（`internal/controller/imagebuild_controller.go`、`pkg/imagebuild/job.go`）**：
   - **零 Secret 写权限/零缓存校验**：`startBuild` 通过 `r.APIReader.Get` 检查 `<ns>-build/<credentialsSecretRef>` 是否存在且包含 `password` 或 `token` 键；若未就绪则复用 `waitBuild` 指数退避等待并在 `status.message` 中明确提示。
   - **容器级物理隔离**：Secret 卷 `git-auth`（权限 `0440`）**仅只读挂载到 `ContainerClone`** 的 `/var/run/imgbuild/git-auth`，`ContainerBuild` 与 `ContainerPush` 绝不挂载。
   - **防止 `RUN` 阶段从 `.git` 窃取凭据**：`clone` 绝不把凭据写入 `/workspace/src/.git/config`！
3. **执行器实现（`pkg/executor/clone.go`、`cmd/executor/main.go`）**：
   - 新增 `--auth-dir`、`--depth` 与 `--metadata-out=/workspace/src/.git/imgbuild-revision`（或独立只读元数据文件）。
   - 读取 `username`（缺省为 `oauth2` 或 `x-access-token`）与 `password`/`token`，在 `/tmp`（不进入 `/workspace/src`）生成权限 `0700` 的极简 `GIT_ASKPASS` 辅助程序（或执行器自身子命令 `imgbuild-executor git-askpass` 直接读取 `/var/run/imgbuild/git-auth`），确保 Token **不出现在进程命令行参数、`.git/config` 或任何错误输出**中，并在 `clone` 错误包装时用 `[REDACTED]` 脱敏凭据内容。
   - `checkout FETCH_HEAD` 后通过 `git rev-parse HEAD` 读取 40 位 Commit SHA，供 `build` 自动注入标准 OCI 溯源标签（用户未显式覆盖时）：
     - `org.opencontainers.image.revision=<commit-sha>`
     - `org.opencontainers.image.source=<git-url>`
     - `org.opencontainers.image.created=<rfc3339>`

---

### 2.2 [P0-2] 构建参数、多阶段目标、OCI 元数据与高频 Dockerfile 指令补齐

#### 现状与痛点
- `pkg/executor/options.go` 已支持 `BuildArgs`，`cmd/executor/main.go` 已支持 `--build-arg`，但 `ImageBuildSpec` 未暴露。
- 多阶段 Dockerfile 无法指定 `--target`（例如同一 Dockerfile 含 `dev`/`test`/`prod` 阶段时只能构建最后一个阶段）。
- `pkg/executor/executor.go:322-372` 对 `HEALTHCHECK`、`ONBUILD`、`MAINTAINER` 直接返回 `unsupported Dockerfile instruction` 错误，导致大量标准业务与官方基础镜像衍生 Dockerfile 构建失败。

#### 接口与实现方案

1. **CRD 扩展（`api/v1alpha1/imagebuild_types.go`）**：
   在 `ImageBuildSpec` 新增可选 `Build *ImageBuildOptions`：
   ```go
   type ImageBuildOptions struct {
       // args passes Dockerfile ARG overrides (--build-arg KEY=VALUE).
       // Do not pass sensitive credentials here; values are recorded in image history.
       // +optional
       // +kubebuilder:validation:MaxProperties=64
       Args map[string]string `json:"args,omitempty"`

       // target stops a multi-stage Dockerfile build at the named stage (FROM ... AS <target>).
       // +optional
       // +kubebuilder:validation:MaxLength=128
       // +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`
       Target string `json:"target,omitempty"`

       // labels sets or overrides OCI image config labels on the final image.
       // +optional
       // +kubebuilder:validation:MaxProperties=64
       Labels map[string]string `json:"labels,omitempty"`

       // annotations sets OCI image manifest annotations on the pushed manifest.
       // +optional
       // +kubebuilder:validation:MaxProperties=64
       Annotations map[string]string `json:"annotations,omitempty"`
   }
   ```
   - 在 `pkg/imagebuild/job.go` 的 `Validate` 中校验 `args`/`labels`/`annotations` 的键名合法性与单值大小上限（如 key ≤ 128B、value ≤ 4KiB），按键字典序排序后渲染为 `--build-arg`、`--target`、`--label`、`--annotation` 参数，保证生成的 Job 对象完全确定性。
2. **多阶段 `--target` 依赖图剪枝（`pkg/executor/dockerfile.go`）**：
   - `PlanDockerfile` 增加 `target string` 参数：定位 `strings.EqualFold(stage.Name, target)` 的目标 stage（未找到立即报错）。
   - 从目标 stage 反向做可达性标记（递归追踪 `BaseStageIndex` 与 `COPY --from=<stage>` 引用的前置 stage），**直接剪除不可达 stage**，既省去无关阶段的镜像拉取，又省去无关 `RUN` 执行。
3. **补齐零特权高频 Dockerfile 指令（`pkg/executor/executor.go`）**：
   - `HEALTHCHECK`（`*instructions.HealthCheckCommand`）：将 `cmd.Health`（`Test`、`Interval`、`Timeout`、`StartPeriod`、`StartInterval`、`Retries`）映射写入 `go-containerregistry` 的 `v1.Config.Healthcheck`（`NONE` 时置 `Test: []string{"NONE"}`）并追加 `emptyHistory`。纯元数据操作，无需解包 rootfs，完美兼容 `ModeFast`！
   - `ONBUILD`（`*instructions.OnbuildCommand`）：
     1. 当前构建阶段遇到 `ONBUILD <EXPR>` 时，将其追加到 `st.cfg.Config.OnBuild`；
     2. 拉取远端或前置 stage 基础镜像作为新 stage 起点时，若父镜像 `Config.OnBuild` 非空，按 Docker 规范在 `FROM` 之后立即解析并执行其中的触发指令（禁止嵌套 `ONBUILD`/`FROM`），并清空子镜像继承的 `OnBuild` 列表。
   - `MAINTAINER`（`*instructions.MaintainerCommand`）：兼容遗留 Dockerfile，写入 `st.cfg.Author`（及 `org.opencontainers.image.authors` 标签），避免旧项目迁移报错。

---

### 2.3 [P0-3] 企业内网适配：自定义 CA 证书包与防 SSRF 绕过的 HTTP/HTTPS 代理

#### 现状与痛点
- 企业内网普遍使用私有 PKI 签发 Harbor 与 GitLab TLS 证书；目前只有跳过校验的 `--registry-insecure` / `--harbor-insecure`，既存在中间人攻击风险，也不支持私有 Git 和 `spec.destination.registry` 的自定义 CA 信任。
- 受控内网集群必须经由企业统一 HTTP/HTTPS 代理访问公网 `docker.io`/`ghcr.io`/`github.com` 及语言包源。

#### 安全设计与实现方案

1. **构建面与控制面自定义 CA 信任链**：
   - **构建面（不复制资源原则）**：新增 `--custom-ca-configmap`（Helm `config.customCAConfigMapName`，如 `imgbuild-ca-bundle`）。当配置非空时，`pkg/imagebuild/job.go` 以 `Optional: true` 只读挂载 `<ns>-build` 中的同名 ConfigMap（键 `ca-certificates.crt`）到 `clone`、`build`、`push` 三个容器的 `/var/run/imgbuild/ca/ca-certificates.crt`：
     - `clone`：传入 `git -c http.sslCAInfo=/var/run/imgbuild/ca/ca-certificates.crt`（当文件存在时）；
     - `build` & `push`：`pkg/netguard` / `RegistryOptions` 在 `x509.SystemCertPool()` 基础上追加 PEM 证书；`build` 在 PRoot 执行 `RUN` 时，通过环境变量 `SSL_CERT_FILE` / `GIT_SSL_CAINFO` / `NODE_EXTRA_CA_CERTS` 或只读绑定合并后的 CA bundle 透传给构建子进程，不破坏容器 `readOnlyRootFilesystem`。
   - **控制面（Harbor 客户端）**：新增 `--harbor-ca-file`（Helm `registry.harbor.caSecret` 挂载至算子 Pod），在 `pkg/httpclient/safe.go` 与 `pkg/harbor/client.go` 中加载自定义 RootCA，替代不安全的 `--harbor-insecure`。
2. **与 `pkg/netguard` 深度协同的 HTTP/HTTPS 代理**：
   - 新增算子参数 `--http-proxy`、`--https-proxy`、`--no-proxy`（Helm `config.proxy.httpProxy` / `httpsProxy` / `noProxy`）。
   - **防代理 SSRF 绕过设计（关键安全边界）**：
     ```text
     请求 URL(targetHost) ──▶ [1. netguard 校验 targetHost 非黑名单域名/非禁止字面量 IP]
                                    │
                                    ▼
                           [2. 命中代理规则时拨号 ProxyHost]
                                    │
                                    ▼
                        [3. netguard 允许显式配置的 ProxyHost 解析到内网 IP，仍拒绝 169.254.169.254/loopback]
     ```
     - 若直接配置标准 `http.ProxyFromEnvironment` 而不拦截目标地址，攻击者可在 Dockerfile `ADD http://169.254.169.254/...` 或 `spec.source.git.url: https://kubernetes.default.svc/...` 中借企业代理转发流量绕过本地拨号 IP 检查。
     - 因此在 `pkg/netguard` 的 `Transport` 包装层中：**先对请求的目标 `URL.Hostname()` 执行黑名单域名与禁止 IP 段（loopback、link-local、未放行私网字面量）预检**，通过后才允许通过已加入白名单的代理主机建立 `CONNECT` 隧道。
   - 在 `build` 容器中同步将 `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY`（及小写变体）注入 PRoot `RUN` 环境，使 `apt`/`apk`/`pip`/`npm`/`go` 透明走代理。

---

### 2.4 [P0-4] 可观测性闭环：构建 Prometheus 指标、分阶段状态、`Conditions` 与日志留存

#### 现状与痛点
- `pkg/metrics/registry.go` 已有 Harbor 凭据指标，但 `ImageBuild` 控制器没有任何构建业务指标；Helm Chart 也未提供 `ServiceMonitor` 模板。
- `ImageBuild.status` 只有 `phase`（`Pending`/`Running`/`Succeeded`/`Failed`），缺乏与 `ImageRegistry.status.conditions` 对齐的标准 `Conditions` 和当前所处容器阶段 `stage`（`Cloning`/`Building`/`Pushing`）。
- `collectJob` 在 `Succeeded` 时立即删除 Job（`internal/controller/imagebuild_controller.go:167`），用户来不及通过 `kubectl logs` 查看成功构建的编译输出。

#### 接口与实现方案

1. **扩展 `ImageBuildStatus`（`api/v1alpha1/imagebuild_types.go`）**：
   ```go
   // +kubebuilder:validation:Enum=Cloning;Building;Pushing;Completed
   type ImageBuildStage string

   type ImageBuildStatus struct {
       // ... 保留 Phase, Message, Images, Digest, StartTime, CompletionTime ...

       // observedGeneration is the spec generation observed by the controller.
       // +optional
       ObservedGeneration int64 `json:"observedGeneration,omitempty"`

       // stage indicates which build container is currently active or last ran.
       // +optional
       Stage ImageBuildStage `json:"stage,omitempty"`

       // commit records the resolved 40-char Git commit SHA when source.git is used.
       // +optional
       Commit string `json:"commit,omitempty"`

       // conditions represent standard Kubernetes readiness/progress observations
       // (CredentialsReady, Queued, Ready).
       // +optional
       // +listType=map
       // +listMapKey=type
       Conditions []metav1.Condition `json:"conditions,omitempty"`
   }
   ```
   - `Stage` 直接由控制器已缓存的 Pod `initContainerStatuses` 与 `containerStatuses` 推导，**零额外 API 请求**。
   - 更新 `+kubebuilder:printcolumn`，默认展示 `Phase`、`Stage`、`Repository`、`Age`，`-o wide` 展示 `Digest` 与 `Commit`。
2. **新增构建业务指标（`pkg/metrics/build.go`）**：
   注册到 `sigs.k8s.io/controller-runtime/pkg/metrics.Registry`（严格控制标签基数，**绝不**将 `imagebuild` 名称放入 label；大规模集群中 `phase`/`reason`/`stage` 均为固定枚举常量）：
   - `imgbuild_builds_total{phase="Succeeded|Failed", reason="Completed|ValidationFailed|CloneFailed|BuildFailed|PushFailed|Timeout|Cancelled"}`（CounterVec）
   - `imgbuild_build_duration_seconds{phase="Succeeded|Failed"}`（HistogramVec，端到端耗时）
   - `imgbuild_stage_duration_seconds{stage="clone|build|push"}`（HistogramVec，由容器 `Running.StartedAt` / `Terminated.FinishedAt` 计算）
   - `imgbuild_builds_active{phase="Pending|Running"}`（GaugeVec）
3. **成功构建日志可选留存期与 Chart `ServiceMonitor`**：
   - 新增 `--succeeded-job-ttl`（Helm `config.succeededJobTTL`，默认 `0s` 即保持当前立即删除行为；生产环境可设为 `15m` 或 `30m`，通过设置 Job `TTLSecondsAfterFinished` 或控制器延迟清理，既允许用户/CI 拉取成功构建日志，又避免长期占用 Pod 配额）。
   - Helm Chart 新增 `metrics.enabled`、`metrics.serviceMonitor.enabled` 及 `charts/imgbuild/templates/metrics-service.yaml`、`servicemonitor.yaml`。

---

## 3. P1 规模化治理、构建加速与多架构实施方案

### 3.1 [P1-1] 多租户并发流控、单构建弹性资源/超时覆盖、终态 CR TTL 与软取消

#### 实施方案

1. **命名空间级与全局并发限流 + FIFO 公平排队**：
   - 新增算子参数 `--max-concurrent-builds-per-namespace`（默认 `0` 不限）与 `--max-concurrent-builds`（全局上限，默认 `0` 不限），通过 Informer 本地索引统计活跃 Job 数（零 API Server 读放大）。
   - 超额时 `ImageBuild` 保持 `Pending`，写入 `Condition(Type="Queued", Status="True", Reason="ConcurrencyLimitReached")`；当任一构建进入终态时，自动按 `creationTimestamp` 唤醒最早排队的 `Pending` 构建。
2. **受平台上界钳制的单构建超时与资源覆盖**：
   - `ImageBuildSpec` 新增可选字段：
     - `timeout *metav1.Duration`（覆盖默认 `1h` `ActiveDeadlineSeconds`）
     - `resources *corev1.ResourceRequirements`（覆盖 `build` 容器 CPU/内存）
     - `storageLimit *resource.Quantity`（覆盖 `emptyDir` 临时卷大小上限）
     - `ttlSecondsAfterFinished *int32`（终态 `ImageBuild` CR 自动清理时长）
   - 算子新增管理员硬上界参数 `--max-build-timeout`（默认 `4h`）、`--max-build-cpu-limit`、`--max-build-memory-limit`、`--max-build-storage-limit` 与全局默认 `--completed-build-ttl`（默认 `0s` 不自动删 CR）。超出平台上界的请求直接校验失败置为 `Failed`（Reason: `QuotaExceeded`），防止单租户申请超大 Pod 打穿节点。
   - 启用 CR TTL 删除时，在 `ImageBuildReconciler` 增加 `imagebuilds` 的 `delete` RBAC 标记（`guardedClient` 放行对非受保护命名空间 `ImageBuild` 的 `Delete`）。
3. **可审计软取消（Graceful Cancellation）**：
   - 当用户为运行中或排队中的 `ImageBuild` 打上注解 `imgbuild.scclabs.dev/cancel: "true"` 时，控制器主动删除 `<ns>-build` 中的关联 Job，将 `status.phase` 置为 `Failed`、`Condition(Ready=False, Reason=Cancelled)` 并保留 `ImageBuild` CR 供审计追踪。

---

### 3.2 [P1-2] 远端 OCI Registry 指令级层缓存、`RUN --mount=type=cache` 与 PVC LRU

#### 现状与痛点
当前 `config.buildCacheClaimName` 仅把基础镜像原始层缓存在单命名空间 PVC 中：一是云盘 `ReadWriteOnce` 导致跨节点并发构建挂载冲突，二是 `RUN apt-get / npm ci / go build` 生成的中间层完全没有缓存。

#### 读写分离安全缓存架构（严守 `build` 零推送凭据红线）

```text
┌─────────────────────────────────────┐      ┌─────────────────────────────────────────┐
│ init: build 容器（仅只读拉取凭据）   │      │ main: push 容器（推送凭据，零用户代码）  │
│ 1. 拉取 cache.from 缓存索引清单     │      │ 1. os.Root 校验 OCI 布局与所有本地 blob │
│ 2. 逐指令计算确定性 CacheKey        │ ───▶ │ 2. 推送业务镜像至 destination.tags      │
│ 3. 命中则记录远端层源，跳过 PRoot   │      │ 3. 校验 cache-records.json 并推送新缓存 │
│ 4. 未命中则执行并写出 cache-records │      │    索引清单至同仓库 :<cacheTag>         │
└─────────────────────────────────────┘      └─────────────────────────────────────────┘
```

1. **远端 OCI Registry 层缓存（`spec.cache`）**：
   - `ImageBuildSpec` 新增 `Cache *ImageBuildCache`：
     ```go
     type ImageBuildCache struct {
         // enabled turns on OCI registry layer caching under the destination repository.
         // +optional
         Enabled bool `json:"enabled,omitempty"`

         // tag is the cache tag under the destination repository (defaults to "buildcache").
         // Restricted to a tag name so builds can never write outside their repository.
         // +optional
         // +kubebuilder:default=buildcache
         // +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`
         Tag string `json:"tag,omitempty"`

         // extraSources lists additional read-only image references (e.g. main branch cache)
         // to consult for cache hits using pull credentials.
         // +optional
         // +kubebuilder:validation:MaxItems=4
         ExtraSources []string `json:"extraSources,omitempty"`
     }
     ```
   - **安全隔离点**：`cache.tag` 仅允许指定 Tag 名，实际写入地址强制锁定在当前构建已授权的目标仓库 `<registry>/<repoPath>/<repository>:<cacheTag>`，杜绝跨仓库缓存投毒；且缓存推送完全由不运行用户代码的 `push` 容器执行。
   - **确定性 Cache Key**：`H_i = SHA256(H_{i-1} || platform || canonicalInstruction || contextFilesMerkleRoot)`；一旦某步未命中，后续步骤全部失效重跑。命中层直接复用现有 `imgbuild-sources.json` 跨仓库挂载机制，**零本地解包、零重复下载上传**！
2. **用户态支持 BuildKit `RUN --mount=type=cache`（`pkg/executor/proot.go` & `executor.go`）**：
   - 使用 `instructions.GetMounts(cmd)` 解析 `RUN` 上的 `--mount=type=cache,target=<dir>[,id=<id>,sharing=...]`。
   - 在 `/workspace/cache/mounts/<sha256(id)>`（当挂载了缓存 PVC 时跨构建持久化）或 `/workspace/work/mounts/<sha256(id)>`（同一 Dockerfile 多个 stage/RUN 间复用）创建宿主侧目录，通过 PRoot `-b <hostCacheDir>:<target>` 绑定进 `RUN` 环境。
   - 像 `PrepareBindTargets` 一样将 `<target>` 加入 `BuildDiffLayer` 的排除集，保证缓存目录（如 `/root/.cache/go-build`、`/var/cache/apt`）**既加速编译，又绝不被打包进最终镜像层**。
3. **本地 PVC 缓存容量治理**：
   - 新增 `--cache-max-bytes`（Helm `config.buildCacheMaxBytes`），在 `build` 容器退出前扫描 `/workspace/cache` 按最近访问/修改时间执行原子 LRU 清理，防止缓存盘写满。

---

### 3.3 [P1-3] 零特权原生多架构构建（`spec.platforms` + OCI Image Index 聚合）

#### 拒绝 QEMU `binfmt_misc` 的原因
QEMU 用户态仿真依赖宿主机内核注册特权 `binfmt_misc` 处理程序，不仅违背零特权原则，且在 PRoot ptrace 叠加 QEMU 仿真下编译大型项目性能劣化达 $10\sim 30\times$ 并易触发信号兼容问题。因此采用**混合架构节点池原生调度 + 纯 Go OCI Index 聚合**方案：

```text
ImageBuild (platforms: [linux/amd64, linux/arm64])
  ├──▶ 子 Job: <name>-linux-amd64 (nodeSelector: arch=amd64) ──▶ 推送按 digest 寻址单架构 manifest
  ├──▶ 子 Job: <name>-linux-arm64 (nodeSelector: arch=arm64) ──▶ 推送按 digest 寻址单架构 manifest
  └──▶ 全部成功后 ──▶ 聚合 Job: <name>-index (单容器 push-index，纯 Go 零用户代码)
                        └──▶ 校验各平台 manifest ──▶ 组装并推送 OCI Image Index 到所有 destination.tags
```

1. **阶段 A（单目标架构调度）**：
   - `ImageBuildSpec` 新增 `Platforms []string`（单项校验正则 `^linux/(amd64|arm64|arm/v7|ppc64le|s390x|riscv64)$`，`MaxItems=4`）。
   - `cmd/executor/main.go` 暴露 `--platform` 参数，接通 `pkg/executor/options.go` 已有的 `RegistryOptions.Platform` 字段。
   - 当 `len(platforms) == 1` 时，仍渲染单个三阶段 Job，自动在 Pod `nodeSelector` 注入 `kubernetes.io/os=linux` 与 `kubernetes.io/arch=<arch>`（及可选 `arm` variant 节点标签），零额外编排开销。
2. **阶段 B（多架构并行构建与 Index 聚合）**：
   - 当 `len(platforms) > 1` 时，控制器并发创建平台子 Job `<name>-<os>-<arch>`，各子 Job 推送临时平台标签（或仓库支持的按 digest 推送）并将各自 manifest digest 写入终止消息。
   - 所有子 Job 成功后，控制器渲染极简单容器 Job `<name>-index`（执行 `imgbuild-executor index --manifest=linux/amd64@sha256:... --manifest=linux/arm64@sha256:... --destination=...`，仅挂载推送 Secret，运行在 `restricted` PSS 下），生成标准 `application/vnd.oci.image.index.v1+json` 并一次性打上所有业务 `tags`，将 Index Digest 写入 `status.digest`。

---

### 3.4 [P1-4] `ImageRegistry` 进阶仓库治理（Tag 保留、不可变 Tag、紧急轮转与多后端扩展）

围绕已落地的可选 `ImageRegistry` 控制器（`--enable-registry-controller=true`），补齐多租户 Harbor 长期自治所需的生命周期能力，且**不增加任何超出 `registryGuardedClient` 的 Kubernetes 写权限**：

1. **声明式 Harbor Tag 保留策略与不可变 Tag 规则（`api/v1alpha1/imageregistry_types.go`）**：
   ```go
   type TagRetentionPolicy struct {
       // keepLastCount retains the most recently pushed N tags per repository.
       // +optional
       // +kubebuilder:validation:Minimum=1
       // +kubebuilder:validation:Maximum=1000
       KeepLastCount *int32 `json:"keepLastCount,omitempty"`

       // keepDays retains tags pushed within the last N days.
       // +optional
       // +kubebuilder:validation:Minimum=1
       // +kubebuilder:validation:Maximum=3650
       KeepDays *int32 `json:"keepDays,omitempty"`

       // excludeTagPattern protects matching tags (e.g. "v*" or "release-*") from retention GC.
       // +optional
       // +kubebuilder:validation:MaxLength=128
       ExcludeTagPattern string `json:"excludeTagPattern,omitempty"`

       // schedule is the Harbor retention cron expression (e.g. "0 0 2 * * *").
       // +optional
       Schedule string `json:"schedule,omitempty"`
   }
   ```
   - 在 `ImageRegistrySpec` 中新增可选 `tagRetention *TagRetentionPolicy`、`immutableTagPatterns []string`（如 `["v[0-9]*"]`）与 `autoScan *bool`（推送后自动触发 Harbor 侧扫描器）。
   - 在 `pkg/registry/provider.go` 与 `pkg/harbor/client.go` 中扩展项目策略同步方法（调用 Harbor v2 `/projects/{project}/metadatas`、`/retentions` 与 `/projects/{project}/immutabletagrules`），在 `charts/imgbuild/templates/imageregistry-policy.yaml` 的 `ValidatingAdmissionPolicy` 中可选限制普通租户关闭保留策略。
2. **应急凭据强制轮转（On-Demand Rotation）**：
   - 支持管理员或租户在 `ImageRegistry/default` 上写入注解 `imgbuild.scclabs.dev/rotate-at: "<RFC3339-or-nonce>"`：控制器检测到该值新于 `status.lastRotatedNonce` 时，立即触发双槽位无感切换并在宽限期（`rotationGracePeriod`）后吊销旧 Harbor 机器人账号，满足凭据疑似泄露时的分钟级应急响应。
3. **基于 `registry.Provider` 的多仓库后端扩展点**：
   - `pkg/registry/provider.go` 已将控制器与具体 Harbor REST API 解耦。后续可按需新增 `--registry-provider=harbor|acr|ecr|quay` 实现，保持 `ImageRegistryReconciler`、`registryGuardedClient` 与双槽位 Secret 轮转状态机完全复用。

---

## 4. P2 自动化编排、供应链安全与工具链实施方案

### 4.1 [P2-1] 可复用构建模板与自动触发（`ImageBuildTemplate`）

- **设计动机**：`ImageBuild.spec` 保持不可变（单次构建执行记录，类比 Kubernetes `Job`），而定时重建（如每周拉取最新安全补丁基础镜像重新构建）或 Webhook 触发应由上层模板资源负责（类比 `CronJob` -> `Job`）。
- **设计要点**：
  - 新增命名空间级 CRD `ImageBuildTemplate`（简称 `imbt`），包含 `spec.template`（复用 `ImageBuildSpec`）、可选 `spec.schedule`（标准 Cron 表达式）、`spec.successfulBuildsHistoryLimit`（默认 `5`）与 `spec.failedBuildsHistoryLimit`（默认 `3`）。
  - 控制器按计划或触发注解生成带时间戳后缀的不可变 `ImageBuild` 实例（设置同命名空间 `OwnerReference`），严格走 `guardedClient`（仅扩展允许在非受保护业务命名空间 `Create`/`Delete` 由模板托管的 `ImageBuild` CR，绝不触碰其他业务资源）。

### 4.2 [P2-2] HTTPS 归档包构建源（`spec.source.archive`）与受控 Git Submodules

1. **HTTPS Tarball 构建源（对接本地 CLI / CI 预打包产物）**：
   - `ImageBuildSource` 新增可选 `Archive *ArchiveSource`（与 `git` 互斥）：
     - `url`：仅允许 `https://`，禁内嵌凭据；
     - `sha256`：**必填**（`^([a-f0-9]{64})$`），下载流式计算摘要，不匹配立即报错并丢弃，彻底杜绝传输篡改；
     - `stripComponents`（可选，默认 `0`）、`contextPath`、`dockerfilePath`。
   - 复用 `clone` 容器（子命令 `imgbuild-executor fetch-archive`），全程受 `pkg/netguard`、`MaxDownloadBytes` 与 `executor.Limits`（防 Tar/Gzip 炸弹、防符号链接/路径穿越）保护，可选引用 `<ns>-build` 中的 Bearer/Basic 认证 Secret（仅挂载 `clone`）。
2. **受控 Git Submodules**：
   - `GitSource` 新增 `submodules bool`（默认 `false`）。开启时由执行器解析 `.gitmodules`，强制校验每一个子模块 URL 均为 `https://` 且不内嵌凭据，逐个调用 `netguard.Policy.Resolve` 获取固定 IP 并注入各自的 `http.curloptResolve` 后再拉取子模块，杜绝通过恶意 `.gitmodules` 发起内网 SSRF。

### 4.3 [P2-3] 供应链安全增强：受控 Build Secrets、基础镜像白名单与 SLSA Provenance

1. **受控构建期 Secret（`RUN --mount=type=secret`，零入层保证）**：
   - **解决痛点**：`RUN npm install` / `pip install` / `go mod download` 访问企业私有制品库需要 Token，若走 `buildArgs` 会永久明文留在镜像 `history` 中。
   - **三道安全防线**：
     1. **显式标签白名单**：仅允许引用 `<ns>-build` 中带有 `imgbuild.scclabs.dev/build-secret=true` 标签的 Secret，且控制器显式拒绝引用 `imgbuild-registry` 或任何推送 Secret（防止租户借 Build Secret 机制把推送凭据挂进 `build` 容器！）；
     2. **只读定向投影**：在 `spec.build.secrets` 声明 `[{id: "npmrc", secretName: "team-npm", key: ".npmrc"}]`，以只读卷挂载到 `build` 容器 `/var/run/imgbuild/secrets/<id>`；
     3. **PRoot 单步绑定与快照排除**：仅在声明了 `RUN --mount=type=secret,id=npmrc[,target=/run/secrets/npmrc]` 的那一条 `RUN` 执行期间通过 PRoot `-b` 只读暴露，执行完毕立即解绑，且挂载目标路径强制排除在 `BuildDiffLayer` 之外，**确保密钥绝不落入任何 OCI 层或镜像 Config**。
2. **基础镜像仓库白名单（`--allowed-base-image-prefix`）**：
   - 新增算子策略参数 `--allowed-base-image-prefix`（Helm `config.allowedBaseImagePrefixes`）。配置后，`PlanDockerfile` 在展开全局 `ARG` 后检查所有外部 `FROM` 镜像引用必须匹配任一允许前缀（如 `harbor.corp.internal/base/`、`harbor.corp.internal/public/`），从源头阻断未经审核的公网基础镜像。
3. **无密钥原生 SLSA Provenance 生成（对接外部签名器）**：
   - 构建算子**不保管任何签名私钥**；可选在纯 Go `push` 容器中根据构建输入（Git URL、Commit SHA、Builder Image Digest、构建起止时间、产物 Digest）生成标准 `SLSA Provenance v1.0` In-Toto Statement（作为 OCI Referrer Artifact 推送或摘要输出），供集群内 Kyverno / Tekton Chains / 外部 Cosign 流水线直接验证并完成签名。

### 4.4 [P2-4] Helm Chart 高可用加固与 `kubectl-imgbuild` 插件

1. **Helm Chart 生产就绪增强**：
   - 新增可选 `podDisruptionBudget`（多副本 + `leaderElection: true` 或水平分片部署时保障滚动升级高可用）、`topologySpreadConstraints` 及算子自身 `networkPolicy` 模板。
2. **`kubectl-imgbuild`（`cmd/kubectl-imgbuild`）轻量客户端插件**：
   - `kubectl imgbuild logs [-n <ns>] <name> [-f]`：自动定位 `<ns>-build` 下的构建 Pod，按顺序流式拼接 `clone` -> `build` -> `push` 三个容器日志（无需用户手动记忆 `-build` 命名空间与容器名）。
   - `kubectl imgbuild cancel <name>` / `kubectl imgbuild retry <name>`：一键软取消或基于已有 `ImageBuild` 克隆创建新构建实例。

---

## 5. 明确不建议纳入的功能（架构边界声明）

为保持项目代码精简、边界清晰与高安全基线，以下诉求**明确不纳入** `imgbuild`，并推荐标准外部协同方式：

| 明确拒绝纳入的功能 | 拒绝原因 | 推荐标准方案 |
| :--- | :--- | :--- |
| **特权构建后端回退**（Docker-in-Docker、特权 BuildKitd、宿主机 `binfmt_misc` QEMU、setuid `newuidmap`） | 直接击穿 `<ns>-build` 的 `restricted` PSS 与零特权安全基线，引入容器逃逸风险 | 保持 `imgbuild-executor` 用户态 PRoot 方案；强隔离用 `config.runtimeClassName`（`gvisor`/`kata`），多架构用本文 3.3 节混合架构节点池原生调度 |
| **将 `ImageBuild` 构建控制面耦合到特定仓库 API** | 构建核心必须对任何标准 OCI Registry（Harbor、GHCR、ECR、ACR、Zot）开箱即用 | 保持构建层（`ImageBuildReconciler` + `guardedClient`）与可选仓库编排层（`ImageRegistryReconciler` + `registryGuardedClient`）完全解耦 |
| **默认授予全局 Secret 写权限或跨命名空间任意复制用户 Secret** | 违反 `AGENTS.md` 硬性规则，放大算子被攻破时的集群凭据泄露爆炸半径 | 默认模式维持 Secret 只读（`get`/`list`）；Harbor 自动发证仅在显式开启 `--enable-registry-controller=true` 时受 `registryGuardedClient` 白名单严格约束 |
| **在执行器或算子内嵌漏洞数据库（Trivy DB）或签名私钥（Cosign Key）** | 镜像体积剧增、离线库更新频繁，且在构建命名空间暴露签名私钥违背最小权限原则 | 通过 `ImageRegistry` 开启 Harbor 侧自动扫描，或监听 `ImageBuild` 终态（`status.phase == Succeeded` + `status.digest`）由外部安全流水线签名与门禁拦截 |
| **支持明文 `http://` Git 或在 URL 中内嵌用户名/Token** | 凭据会明文落盘至 etcd、`kubectl get`、日志与 Kubernetes Events | 统一采用本文 2.1 节的 `https://` + `<ns>-build` Secret + `GIT_ASKPASS` 方案 |

---

## 6. 分阶段实施路线图与工程验收门禁

### 6.1 推荐分期迭代路线

```mermaid
flowchart LR
    P0["Phase 1 (P0 核心闭环)<br/>1. 私有 Git 认证 + Commit 溯源<br/>2. buildArgs / target / HEALTHCHECK<br/>3. 自定义 CA + 防 SSRF 代理<br/>4. 构建 Prometheus 指标 + Stage/Conditions"]
    P1["Phase 2 (P1 规模与加速)<br/>1. 多租户并发限流 + 资源/超时覆盖 + TTL/软取消<br/>2. 远端 OCI 层缓存 + RUN --mount=type=cache<br/>3. 单平台/多平台原生构建 + OCI Index<br/>4. ImageRegistry Tag 保留与不可变规则"]
    P2["Phase 3 (P2 编排与供应链)<br/>1. ImageBuildTemplate 定时/触发编排<br/>2. HTTPS Archive 构建源 + Submodules<br/>3. 受控 Build Secrets + 基础镜像白名单<br/>4. Chart PDB + kubectl-imgbuild CLI"]

    P0 --> P1 --> P2
```

### 6.2 研发与代码演进守则

1. **100% 向后兼容 API 演进**：`ImageBuild` 与 `ImageRegistry` 所有新增字段均须标记 `+optional` 与 `omitempty`，未配置时的默认行为与当前基线保持严格一致。
2. **严禁手改自动生成物**：任何 `api/v1alpha1/*_types.go` 或 `+kubebuilder:rbac` 变更后，必须执行 `make manifests generate` 更新 `config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`**/zz_generated.*.go` 及 `charts/imgbuild/templates/{crd,clusterrole}.yaml`。
3. **CLI / Helm Chart / 文档三处一致性**：每新增一个算子命令行参数，必须同步更新 `cmd/main.go`、`charts/imgbuild/values.yaml`、`charts/imgbuild/templates/deployment.yaml` 与 `docs/deployment.md`，确保 `TestHelmValuesAndCLIFlagsParity` 100% 通过。
4. **日志规范检查**：所有新增控制器与客户端日志遵循 Kubernetes 日志规范（首字母大写、结尾不加句号、明确资源类型、键值对成对平衡，且绝不打印凭据原文）。

### 6.3 每个特性的强制交付验收门禁

每个功能 PR 合入前必须全部通过以下自动化与集群验收检查：

1. **全量单测、envtest 与安全专项测试**：
   ```bash
   go test ./...
   ```
   - **凭据隔离断言（`pkg/imagebuild/job_test.go`）**：断言 `clone` 绝无 `pull-auth`/`push-auth`/`build-secret`；`build` 绝无 `git-auth`/`push-auth`，且 `build-secret` 校验拒绝挂载推送 Secret；`push` 绝不运行任何用户传入脚本或命令。
   - **写守卫断言（`internal/controller/unit_test.go` & `imageregistry_test.go`）**：断言 `guardedClient` 与 `registryGuardedClient` 对所有新增逻辑的越界写入一律拦截；断言 `config/rbac/role.yaml` 对 `secrets` 始终只有 `get;list`。
   - **SSRF 防护断言（`pkg/netguard/netguard_test.go` & `pkg/executor/security_test.go`）**：断言在开启 HTTP/HTTPS 代理、私有 Git、远端层缓存、Git Submodules 与 Archive 下载时，`127.0.0.1`、`169.254.169.254`、`[::1]`、`kubernetes.default` 等目标仍被 100% 阻断，且错误日志不含未脱敏 Token。
2. **生成物同步、静态检查与 Helm Chart 渲染门禁**：
   ```bash
   make verify-manifests
   make lint
   make helm-lint
   make helm-template
   ```
   （同时校验 `--set registry.enabled=false` 与 `--set registry.enabled=true --set registry.harbor.url=https://harbor.example.com` 两种模式下的模板渲染结果。）
3. **开发集群（`bz1-dev1`）端到端实测**：
   - 在 `bz1-dev1` 集群强制 `pod-security.kubernetes.io/enforce=restricted` 的 `<ns>-build` 命名空间下完成真实构建、缓存命中、多架构聚合推送与指标采集验证。

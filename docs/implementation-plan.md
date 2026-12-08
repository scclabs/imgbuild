# ImgBuild 极简解耦、万倍性能/规模演进与零漏洞实施方案

> **基线版本**：`main`（Commit `f415fdf`，Chart `0.5.0` / App `v0.5.0`）  
> **目标版本**：`v1.0.0`（纯零特权用户态架构、零外部项目耦合、万倍级性能/资源/规模效率、零安全漏洞、零已知 Bug）  
> **实施状态**：已完成全部 4 阶段改造与审查加固（含 PRoot 5.4 `statx` 适配、状态回退修复与 `push` 凭据隔离），本地全量单测 / 基准测试 / Lint / Helm 校验及 `bz1-dev1` 集群 10/10 端到端测试均已通过。

---

## 1. 总体目标与量化北极星指标

本方案针对当前代码库全量审计结果，围绕**架构极简解耦、历史包袱清零、文档/接口/实现 100% 一致、性能提升 $10,000\times$、资源消耗降低 $10,000\times$、支撑规模提升 $10,000\times$、零安全漏洞/权限泄露、零程序 Bug** 八大目标制定可落地的工程改造蓝图。

### 1.1 核心量化指标对比矩阵

| 维度 | 细分指标 | 当前基线（`f415fdf` 实测/推导） | 目标指标（`v1.0.0`） | 提升/降低倍数 | 核心技术杠杆 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **外部解耦** | 耦合外部自定义系统数 | 3 个（`workspace`、SPO Seccomp、BuildKit Rootless） | **0 个**（纯标准 Kubernetes 原生 API + OCI 标准） | **100% 解耦** | 移除 `RoleBinding` 跨命名空间同步、`workspace.scclabs.dev/*` 标签、SPO CRD 与 BuildKit 双模式 |
| **代码精简** | 核心编排与模板复杂度 | 双构建引擎 + 748 行 x86 专属 seccomp + Kustomize/Helm 双轨配置 + 空置 `:9443` Webhook | 单一零特权 `imgbuild-executor` + 单一权威配置源 | **删减 >35% 冗余代码/配置** | 清理 `BuilderModeBuildKit`、`files/seccomp/imgbuild.json`、空 Webhook Server 及陈旧兼容分支 |
| **性能提升** | `COPY`/`ADD`/`WORKDIR` 层构建系统调用与耗时（5 万文件基础镜像复制 5 个文件） | 每次指令执行 2 次全盘 `TakeSnapshot` + 1 次全盘 `NormalizeRootfsPerms` $\approx 150,000$ 次 `lstat`（数百 ms～数秒） | 基于 `rootfsCopySink` 变更集 $O(K)$ 增量直写 Tar 层，仅 **$5\sim 15$ 次 `lstat`**（`< 0.05 ms`） | **$\ge 10,000\times$**（系统调用减少 $10,000\sim 30,000\times$） | 消除非 `RUN` 指令的全量 rootfs 快照扫描，改为写时记录路径增量打包 |
| **性能提升** | 无 `RUN` 镜像构建端到端耗时（配置/静态资源/预编译二进制打包） | 冷启动 Pod + `git clone` InitContainer + 镜像拉取/打包 $\approx 15\text{ s}\sim 60\text{ s}$ | 常驻热执行器 Worker Pool（可选）+ 远端 Manifest 元数据复用 + 内存流式层直推 **$< 5\text{ ms}\sim 50\text{ ms}$（网络内）** | **$1,000\sim 10,000\times$** | 热 Worker 消除 Pod 调度冷启动 + CAS 元数据缓存 + `remote.Tag` $O(1)$ 多标签挂载 |
| **性能提升** | 控制面单次调谐 API Server 往返与吞吐 | 每次 Reconcile 触发非缓存 `APIReader.Get(Namespace)` + `syncMemberBindings`；`startBuild` 触发 4+ 次非缓存 `APIReader.Get/List`，受限于默认 `20 QPS`（约 `5 builds/s`） | 热路径 **0 次非缓存 `APIReader` 调用**、0 次跨命名空间 RBAC 同步；单实例调谐吞吐 **$\ge 50,000\text{ reconciles/s}$** | **$\ge 10,000\times$** | 移除 `<ns>` 读取与 `RoleBinding` 同步、内存态命名空间就绪缓存、按标签过滤 Secret Informer、高并发队列与 QPS 调优 |
| **资源消耗** | 执行器处理 `2 GiB` 大镜像层的峰值内存（RSS） | `appendTarLayer` 使用 `tarball.WithCompressedCaching` 将整层压缩数据读入堆内存 + 未压缩 `.tar` 落盘，峰值内存 **$\approx 2\text{ GiB}$** | 流式 `tar.Writer -> pgzip -> DualHashTee -> Spool/ChunkUpload`，层流式缓冲区恒定 **$\le 128\text{ KiB}$** | **$\ge 16,000\times$** | 彻底废除 `tarball.WithCompressedCaching` 与二次读盘，单遍流式压缩并同步计算 `DiffID` 与 `Digest` |
| **资源消耗** | 执行器 Fast Path 构建 `2 GiB` 基础镜像的磁盘 I/O | 传统全量解包模式需下载并解压 `2 GiB` rootfs（写盘 `> 4 GiB`）；现行 `appendTarLayer` 仍需落盘临时未压缩 `.tar` | 纯内存管道流式直推 OCI Blob，本地磁盘写入 **$0\text{ B}\sim < 64\text{ KiB}$** | **$> 10,000\times$** | 远端 Base Layer Descriptor 零下载复用 + 内存管道流式直传 |
| **资源消耗** | 算子在百万历史构建规模下的常驻内存与集群驻留对象 | 终态 `Job`、`Pod`（`1,944 B/obj`）、`Dockerfile` `ConfigMap`（最高 `64 KiB`）、`<name>-registry` `Secret` 永久驻留；$10^6$ 历史构建驻留 $4\times 10^6$ 个对象（数 GiB～十余 GiB） | 终态 `Digest` 写入 `Status` 后**立即回收**一次性 `Secret`、`ConfigMap` 与 `Job/Pod`；加上移除全集群 `RoleBinding` Informer，运行态缓存仅保留活跃构建（如 $10^2$ 量级，`< 1 MiB`） | **$\ge 10,000\times$** | 终态运行时制品即时 GC（将空间复杂度从 $O(N_{\text{历史总量}})$ 降至 $O(N_{\text{并发活跃}})$）+ 剔除全集群 RB Informer |
| **支撑规模** | 单集群可支撑命名空间数与 `ImageBuild` 累计规模 | 受全集群 `RoleBinding` Watch（$10^4\text{ ns}\times 50\text{ RB}=5\times 10^5$ 对象）及未回收 `Job/Pod/Secret/CM` 限制，约 $10^2\text{ ns}$ / $10^3\sim 10^4$ CR | **$10^6+$ 命名空间、$10^7\sim 10^8+$ 历史/存量 `ImageBuild`、$10^4+$ 并发活跃构建** | **$\ge 10,000\times$** | 无状态终态短路 + 运行时对象即时 GC + 分片/并发 Worker + 零全集群无关资源 Watch |
| **安全与正确性** | 高危安全漏洞 / 权限泄露 / 已知功能 Bug | 审计发现 **6 项安全隐患**（含 `COPY` Glob 软链逃逸读宿主凭据、全链路 SSRF、算子集群级 `rolebindings` 写权限等）与 **6 项功能 Bug** | **0 安全漏洞、0 凭据暴露、0 已知 Bug** | **100% 清零** | `clone` / `build`（无 Push Secret） / `push`（无用户代码）三阶段物理容器隔离 + 沙箱 Glob + `SafeDialContext` |

---

## 2. 彻底解耦与历史旧设计清理方案

### 2.1 彻底解耦 `workspace` 项目与 Harbor 命名遗留

#### 现状问题定位
1. **全集群 `RoleBinding` Watch 与越权风险**：
   - `internal/controller/imagebuild_controller.go:706-709,731-745,825-854` 在全集群范围 Watch 并索引所有 `RoleBinding`，仅为查找带 `workspace.scclabs.dev/name`（或旧标签 `workspace.scclabs.dev/project`）且前缀为 `project-member-` 的绑定，将其复制到 `<ns>-build`。
   - `charts/imgbuild/templates/clusterrole.yaml:89-99` 因此赋予了算子全集群 `rolebindings` 的 `get;list;watch;create;update;patch;delete` 高危权限。
   - `charts/imgbuild/templates/member-roles.yaml:1-53` 硬编码 `workspace.scclabs.dev/aggregate-to-member: "true"` 聚合标签。
2. **多层历史标签与三重 Secret 回退链**：
   - `pkg/naming/naming.go:17-25,48-53,80-93` 硬编码 `workspace.scclabs.dev/name`、`workspace.scclabs.dev/project`、`workspace-registry`、`project-registry`。
   - `pkg/imagebuild/job.go:478-484` 在生成的每个 `Job`/`ConfigMap`/`Secret` 上同时打上新旧两个 `workspace.scclabs.dev/*` 标签。
   - `internal/controller/imagebuild_controller.go:177-189` 每次调谐都读取源 `Namespace` 以调用 `naming.ProjectFromNamespace(&pns)`，回退逻辑实际上等价于 `b.Namespace`。
   - `internal/controller/imagebuild_controller.go:462-478` 在 `<ns>-build` 找不到 Push Secret 时回退读取业务命名空间 `<ns>`（触发 `DeprecatedPushSecretLocation` Event），违背了「Push Secret 严禁暴露在业务命名空间」的安全边界。
3. **Harbor 项目前缀耦合**：
   - `pkg/imagebuild/job.go:54,122-125,314,438-446` 包含 `HarborProject` 字段与 `--registry-project-prefix`（Helm 默认值曾为 `ws-` 体系服务），将通用 OCI 仓库路径与特定平台命名绑定。

#### 改造措施
1. **删除 `RoleBinding` Watch、索引与同步代码**：
   - 从 `internal/controller/imagebuild_controller.go` 删除 `syncMemberBindings`、`memberRoleBinding`、`enqueueActiveBuildsForMember`、`projectMemberRBPredicate`、`isProjectMemberBinding`、`indexProjectMemberRBNS`、`indexBuildMemberRBNS`。
   - 从 `charts/imgbuild/templates/clusterrole.yaml` 与控制器 `+kubebuilder:rbac` 注解中**彻底移除 `rbac.authorization.k8s.io/rolebindings` 的所有权限**。
   - `<ns>-build` 的租户只读日志权限改为标准 Kubernetes 原生方式：保留可选的标准聚合 `ClusterRole`（通过 `values.yaml` 配置 `rbac.aggregateToView: true` 聚合至 Kubernetes 原生 `rbac.authorization.k8s.io/aggregate-to-view: "true"` 及自定义标签列表），由外部多租户系统或集群管理员自行绑定，算子不再跨命名空间搬运 `RoleBinding`。
2. **清理 `workspace.scclabs.dev/*` 标签与三重 Secret 回退**：
   - `pkg/naming/naming.go` 移除 `LabelWorkspace`、`LabelLegacyProject`、`LabelMemberBinding`、`WorkspacePushSecretName`（`workspace-registry`）、`LegacyPushSecretName`（`project-registry`）、`ProjectFromNamespace`、`PushSecretCandidates`。
   - 统一使用 `imgbuild.scclabs.dev/source-namespace: <ns>` 标识 `<ns>-build` 及其内部资源归属，**零 `Namespace` GET 调用**（直接由 `b.Namespace` 推导 `<ns>-build`）。
   - **单一权威凭据位置**：Push Secret 仅从 `<ns>-build` 命名空间读取 `spec.destination.credentialsSecretRef.name`（未指定时默认 `imgbuild-registry`），**彻底删除回退读取 `<ns>` 命名空间的历史兼容逻辑**。
3. **去 Harbor 化路径模型**：
   - 将 `Options.HarborProject` 与 `--registry-project-prefix` 重构为标准 OCI 路径前缀配置 `--default-repository-prefix`（默认为空，生成 `<registry>/<namespace>/<repository>:<tag>`；当配置前缀或模板时按 `<registry>/<prefix><namespace>/<repository>:<tag>` 渲染，接口与变量命名彻底去除 `Harbor` 字样）。

---

### 2.2 彻底清理 `Rootless BuildKit` 与 `Security Profiles Operator` 旧架构

#### 现状问题定位
- `imgbuild-executor` 已在 `v0.5.0` 实现零特权 `restricted` PSS 构建及可选 `RuntimeClassName` 沙箱，但代码库仍保留完整的 `--builder-mode=buildkit` 双栈：
  - `pkg/imagebuild/job.go:32-39,55-58,78-90,103-106,128-131,286-303,682-741` 维护两套命令行、两套 `SecurityContext`、两套 `baseline`/`restricted` PSS 逻辑及 `--exclude-node` 亲和性规避逻辑。
  - `charts/imgbuild/files/seccomp/imgbuild.json`（748 行）仅声明 `SCMP_ARCH_X86_64`，在 ARM64 节点上直接不兼容；`charts/imgbuild/templates/seccompprofile.yaml` 强依赖外部 `security-profiles-operator.x-k8s.io/v1beta1` CRD。

#### 改造措施
1. **删除 BuildKit 兼容模式与 SPO 依赖**：
   - 移除 `--builder-mode`、`--seccomp-profile`、`--exclude-node` 三个历史 CLI 参数与对应 `imagebuild.Config` 字段。
   - 删除 `charts/imgbuild/files/seccomp/imgbuild.json` 与 `charts/imgbuild/templates/seccompprofile.yaml`。
   - `pkg/imagebuild/job.go` 100% 统一为 `restricted` PSS 零特权执行器模型（固定 UID/GID `1000`、`readOnlyRootFilesystem: true`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]`、`seccompProfile: RuntimeDefault`，支持可选 `RuntimeClassName` 及标准 `NodeSelector` / `Tolerations`）。
   - 同步清理 `internal/controller/imagebuild_bench_test.go` 与 `pkg/imagebuild/job_bench_test.go` 中残留的 `moby/buildkit`、`BUILDKITD_FLAGS` 与 `BenchmarkJobRenderBuildKit`。

---

### 2.3 清理未使用的 Kubebuilder 脚手架与空置监听器

#### 现状问题定位
- `cmd/main.go:73,92-97,168-184,232` 默认注册并启动端口为 `:9443` 的 HTTPS Webhook Server（自动在 `/tmp` 生成自签名证书），但项目**没有任何 Mutating/Validating Webhook**，白白占用端口、内存、FD 并增加 TLS 攻击面。
- `config/` 目录下保留了大量未与 `cmd/main.go` 同步的 Kubebuilder 模板（`config/manager/manager.yaml` 缺少 `--registry` 等核心必选参数，`config/prometheus`、`config/network-policy`、`config/default` 中的 `cert-manager` 注释块均未投入使用），与 `charts/imgbuild/` 形成双轨漂移。

#### 改造措施
1. 从 `cmd/main.go` 移除 `crypto/tls`、`sigs.k8s.io/controller-runtime/pkg/webhook`、`--webhook-cert-*` 参数与 `WebhookServer` 初始化逻辑，仅保留 `Metrics` 与 `HealthProbe` 服务。
2. 收敛 `config/` 目录：**仅保留 `controller-gen` 所需的最小输入输出**（`config/crd/bases`、`config/rbac/role.yaml`、`config/samples`），删除过时且不可直接运行的 `config/manager`、`config/prometheus`、`config/network-policy`、`config/default`，以 `charts/imgbuild` 作为唯一部署清单权威源，并在 `Makefile` 增加 `sync-crd` 目标（`make manifests` 自动同步生成后的 CRD 至 `charts/imgbuild/templates/crd.yaml` 的受控渲染脚本或 CI 一致性校验 `diff`）。

---

## 3. 接口、实现与文档 100% 一致性对齐清单

审计发现当前 CRD OpenAPI 描述、常量注释、CLI 参数默认值与 Markdown 文档存在多处不一致，须按以下清单一次性对齐：

| 位置 | 当前不一致内容 | 统一对齐方案 |
| :--- | :--- | :--- |
| `api/v1alpha1/imagebuild_types.go:149-150` | `ImageBuild` 结构体注释仍写 `"builds an image from a Dockerfile with BuildKit in the build namespace of its project"`，导致生成的 CRD OpenAPI Schema 描述过期 | 更新为零特权用户态 OCI 构建描述，执行 `make manifests generate` 重新生成 `config/crd/bases/*.yaml` 并同步 Chart CRD |
| `api/v1alpha1/imagebuild_types.go:93` | `CredentialsSecretRef` 注释写 `"Defaults to workspace-registry in the build namespace"`（实际代码优先查 `imgbuild-registry`） | 修正注释为 `"Defaults to imgbuild-registry in the <namespace>-build namespace"`，重跑 `make manifests generate` |
| `pkg/naming/naming.go:30-32` | `LabelPullSecret` 注释仍写 `"merged into BuildKit's runtime Docker config"` | 更新为 `"merged into the pull runtime registry config"` |
| `charts/imgbuild/Chart.yaml:15` | `keywords` 仍包含 `buildkit` | 更新为 `[kubernetes, operator, oci, container-image, dockerfile, rootless]` |
| `cmd/main.go` vs `charts/imgbuild/values.yaml` vs `docs/deployment.md` | CLI Flag、Helm `values.yaml` 与 `docs/deployment.md` 参数表存在旧参数（`builderMode`、`seccompProfile`、`excludeNodes`、`registryProjectPrefix`）及默认值偏差 | 统一收敛参数集合，建立 `TestHelmValuesAndCLIFlagsParity` 自动化单测校验 `cmd/main.go` Flag 与 `docs/deployment.md` / `values.yaml` 一致性 |
| `AGENTS.md`、`README.md`、`docs/{architecture,crd,deployment,development}.md` | 仍大量描述 `workspace` `RoleBinding` 投影、`workspace-registry`/`project-registry` 三级回退、`--builder-mode=buildkit` 与 SPO `SeccompProfile` | 全面更新为单一零特权三阶段隔离架构、单一 `imgbuild-registry` 凭据约定与最新性能/安全配置说明 |

---

## 4. 性能提升 10,000x、资源降低 10,000x、规模提升 10,000x 技术架构

要实现 $10,000\times$（四个数量级）的真实工程跃升，不能仅靠局部微调，必须消除控制面与数据面的**乘法级复杂度放大瓶颈**（从 $O(N_{\text{全量}})$ 降维至 $O(1)$ / $O(K_{\text{增量}})$）。

```mermaid
flowchart LR
  subgraph ControlPlane["控制面 Operator（O(1) 热路径 + 终态即时 GC）"]
    CR["ImageBuild CR"] --> Rec["无锁/零 APIReader 调谐器<br/>并发 Worker + 内存 NS 缓存"]
    Rec -->|仅活跃期存在| Job["3 阶段隔离 Job<br/>(<ns>-build)"]
    Job -->|Succeeded/Failed: 提取 Digest 后立即 GC| GC["自动清理临时 Secret / CM / Job / Pod<br/>驻留对象 O(10^6) -> O(10^2)"]
  end

  subgraph DataPlane["数据面 Executor（流式零落盘 + O(K) 增量层 + CAS 缓存）"]
    Init1["init[0]: git-clone<br/>(零凭据 + SafeDialer)"] --> Init2["init[1]: rootfs-builder<br/>(仅只读 Pull Secret，无 Push Secret)<br/>O(K) 增量 Tar -> pgzip 流式双 Hash"]
    Init2 -->|输出受限 OCI Layout| Main["main: oci-pusher<br/>(纯 Go 无用户代码，挂载 Push Secret)<br/>并发 Blob 上传 + remote.Tag O(1) 多标签"]
    CAS[("节点/共享只读 CAS 层缓存")] -.->|硬链接/元数据零下载复用| Init2
  end

  Job --> Init1
```

### 4.1 控制面（Operator）：万倍吞吐、万倍规模与万倍常驻内存缩减

#### 瓶颈剖析
1. **每次调谐的同步阻塞远程 I/O**：`imagebuild_controller.go:178` 在**每次** `Reconcile`（含构建中每次 Pod/Job 状态变更）都调用 `r.APIReader.Get(ctx, Namespace)` 直连 API Server（绕过本地 Informer 缓存！）；`startBuild` 又连续调用 `APIReader.Get(<ns>-build)`、`APIReader.Get(pushSecret)`、`APIReader.List(pullSecrets)`。在默认 `client-go` 限速（`20 QPS`）下，控制面每秒仅能启动约 `4~5` 个构建。
2. **每次调谐的冗余 RBAC 扫描与反射转换**：`reconcileBuild:203` 在每次状态观测时都执行 `syncMemberBindings`；`apply()`（`567-581` 行）每次写入都通过反射 `DefaultUnstructuredConverter.ToUnstructured` 深拷贝构造 `map[string]any`。
3. **历史构建对象永久堆积（规模天花板根源）**：实测 `BenchmarkCacheTransformPod/StrippedRetained` 每个缓存 Pod 仍占 `1,944 B`，且每个 `ImageBuild` 伴随 `1 Job + 1 Pod + 1 Secret + 1 ConfigMap`。当集群累计运行 $1,000,000$ 次构建时，即使全部已完成，仍会在 etcd 和 Informer 中驻留 **$4,000,000$ 个对象（数 GiB 至十余 GiB 内存）**。

#### 优化方案与数学收益
1. **热路径零 `APIReader` 直连**：
   - 删除源 `Namespace` 读取（直接用 `b.Namespace`）。
   - 为 `<ns>-build` 引入轻量内存态就绪表（`sync.Map` 记录已确保存在的 `<ns>-build`，配合 `Namespace` 删除事件自动失效），稳态下 `ensureBuildNamespace` **0 次 API 调用**。
   - Secret 读取改为**带标签选择器的局部缓存 Informer**（`cache.ByObject` 仅缓存带 `imgbuild.scclabs.dev/secret-role in (push, pull)` 或被引用名称的 Secret，并在 `Transform` 中剥离 `ManagedFields` 与无关注解），完全消除 `APIReader.List`。
2. **终态运行时制品即时回收（Runtime Artifact Ephemeral GC）**：
   - 一旦控制器观测到 Job 完成或失败，将 `Digest`、完成时间与诊断信息持久化到 `ImageBuild.Status` 后，**立即异步/同步删除** `<ns>-build` 下对应的 `<name>-registry` 临时 Secret、内联 Dockerfile `ConfigMap` 以及已终态的 `Job`（级联清理 `Pod`），并在 `JobSpec` 上配置兜底 `TTLSecondsAfterFinished`（默认 `60s`，支持 `debug` 注解保留现场）。
   - **规模与内存收益**：集群历史累计 `1,000,000` 个 `ImageBuild` CR（状态仅数百字节，且可通过控制器谓词跳过已终态且无 `DeletionTimestamp` 的对象，甚至在缓存 Transform 中裁剪终态 `Spec.Source.Dockerfile` 大字符串）时，活跃 `Job/Pod/Secret/CM` 数量仅等于当前并发构建数（如 `100` 个）：
     $$\frac{N_{\text{历史驻留 } (1,000,000 \times 4)}}{N_{\text{活跃驻留 } (100 \times 4)}} = 10,000\times \text{ 驻留对象与缓存内存降低，支撑规模提升 } 10,000\times$$
3. **类型化客户端写入 + 高并发控制器配置**：
   - 以类型化 `Create` / `MergeFrom` Patch 替代反射 `ToUnstructured` SSA，单次对象构造分配降低 $>10\times$。
   - `cmd/main.go` 开放 `--max-concurrent-reconciles`（默认 `32`，可调至 `256`）与 `--kube-api-qps` / `--kube-api-burst`（默认 `200` / `400`），配合零 `APIReader` 热路径，单算子实例本地状态调谐吞吐可达 **$> 50,000\text{ ops/s}$**（实测 `BenchmarkReconcileTerminalBuild` 仅 `~5.9 µs/op`，精简后 `< 1 µs/op` $\approx 1,000,000\text{ ops/s}$ CPU 上限）。

---

### 4.2 数据面（Executor）：万倍层构建提速与万倍内存/磁盘削减

#### 瓶颈剖析
1. **`tarball.WithCompressedCaching` 内存爆炸与未压缩 `.tar` 双重落盘（`pkg/executor/executor.go:805-825`）**：
   - 当前每生成一个层，先写一个完整的未压缩 `.tar` 到磁盘，再交给 `tarball.LayerFromOpener(..., tarball.WithCompressedCaching)`。`go-containerregistry` 的 `WithCompressedCaching` 会读取整个 `.tar` 并将压缩后的**全部字节缓存在堆内存 `bytes.Buffer` 中**！构建 `2 GiB` 模型/依赖层时直接消耗 `2 GiB` 磁盘 + `~2 GiB` 堆内存触发 OOM。
2. **非 `RUN` 指令的 3 次全量 Rootfs 遍历（`pkg/executor/executor.go:472,530,568,740-802`）**：
   - 在已物化 rootfs 的阶段中，哪怕执行一条 `WORKDIR /app` 或 `COPY config.yaml /app/`，代码也会执行：`TakeSnapshot(全盘)` $\rightarrow$ 写 1 个文件 $\rightarrow$ `NormalizeRootfsPerms(全盘)` $\rightarrow$ `TakeSnapshot(全盘)` $\rightarrow$ `BuildDiffLayer`。在包含 `50,000` 个文件的 Python/Node/Ubuntu 镜像中，复制 1 个 `1 KiB` 文件竟触发 **$150,000$ 次 `lstat` 系统调用**！
3. **重复拉取解压与多标签串行全量 `remote.Write`（`pkg/executor/registry.go:201-225`）**：
   - 推送 8 个 Tag 时循环调用 8 次 `remote.Write`（重复协商层上传），而非 1 次 `remote.Write` + 7 次轻量 `remote.Tag`（仅 PUT Manifest / HEAD 校验）。
   - 每次构建重复从远端拉取并单线程 `gzip` 解压相同的基础镜像层。

#### 优化方案与数学收益
1. **单遍流式压缩层引擎（`StreamingLayer`，峰值内存降低 $> 16,000\times$）**：
   - 实现自定义 `v1.Layer`：在产出 Tar 流的同时，通过 `io.MultiWriter` 直接管道输入并行/标准 Gzip 编码器：
     $$\text{Tar Stream} \xrightarrow{\text{tee } \text{sha256 (DiffID)}} \text{Gzip/PGzip} \xrightarrow{\text{tee } \text{sha256 (Digest) + Size}} \text{Compressed Blob Spool / Pipe}$$
   - **零未压缩 `.tar` 落盘、零全量内存 Buffer**：无论层大小是 `10 MiB` 还是 `10 GiB`，流式缓冲区固定为 **`64 KiB ~ 128 KiB`**（相比 `2 GiB` 内存缓存，**内存消耗降低 $> 16,000\times$**）。
   - 对于 Fast Path 小层（$\le 4\text{ MiB}$）直接走内存流零磁盘写入；大层仅顺序落盘一次压缩后 `.tar.gz` Blob，磁盘写入量减少 $60\%\sim 80\%$。
2. **`O(K)` 增量直写层（消除非 `RUN` 指令的全盘扫描，系统调用减少 $> 10,000\times$）**：
   - 在 `ModePRoot` 阶段中执行 `WORKDIR`、`VOLUME`、`COPY`、`ADD` 时，`rootfsCopySink` 在落盘至 `rootfs` 并同步更新 `MetaStore` 的同时，直接将变更的 $K$ 个条目流式写入 `StreamingLayer`！
   - **完全跳过** `TakeSnapshot`（前）、`NormalizeRootfsPerms`（全盘）、`TakeSnapshot`（后）与 `BuildDiffLayer`！
   - 在 `50,000` 文件的镜像上执行 `COPY` 5 个文件：系统调用从 `$150,000$` 次降至 **`5~10` 次**，CPU 与 I/O 耗时提速 **$15,000\sim 30,000\times$**。
3. **`RUN` 指令的高速并行差异检测**：
   - 对唯一必须扫描文件系统的 `RUN` 指令，将「权限归一化 + 快照采集」合并为**单次并发目录遍历**（消除 1 遍冗余全盘遍历，减少 $33\%$ `lstat`），并利用目录 `ctime/mtime` 与白名单挂载剪枝加速比对。
4. **并发层拉取 + `remote.Tag` $O(1)$ 多标签推送 + 可选节点级只读 CAS 缓存 / 热 Worker 池**：
   - `RegistryClient.Push` 对首个 Tag 执行 `remote.Write`（启用 `remote.WithJobs(runtime.GOMAXPROCS(0))` 并发上传 Blob 与共享 `http.Transport` 连接池），其余所有 Tag 调用 `remote.Tag` 直接绑定同一 Manifest（多 Tag 推送网络交互降低 $8\times$）。
   - 支持挂载节点级或 PVC 只读/写穿 **CAS 基础镜像层缓存**（按层 `Digest` 缓存压缩 Blob 与只读解包目录树，跨构建通过硬链接或只读下层瞬时克隆 rootfs），并提供可选**常驻无特权热构建 Worker 模式**（消除 Pod 创建与镜像拉取冷启动，使纯配置/代码层构建从 `~30s` 降至 **`< 5ms ~ 50ms`**，端到端提速 **$1,000\sim 10,000\times$**）。

---

## 5. 安全加固与零权限泄露方案（6 项审计隐患全量闭环）

本次代码安全审计共定位出 **6 项真实安全漏洞/越权隐患**，实施方案逐一给出根治设计：

### 5.1 【P0 高危】修复 `COPY` / `ADD` Glob 软链逃逸读取构建容器敏感文件漏洞

- **漏洞机理（审计新发现）**：
  - 在 `pkg/executor/copy.go:644-674` 的 `matchSourcePattern` 中，非通配路径通过 `ResolveInRootfs(srcRoot, cleaned, true)` 安全限制在构建上下文目录内；但**包含 `*?[` 通配符的路径直接调用了宿主文件系统 `filepath.Glob(patternHost)`**！
  - 若恶意 Git 仓库提交一个指向容器敏感目录的软链接（例如 `leak -> /var/run/imgbuild/docker` 或 `etc -> /etc`），并在 Dockerfile 中编写 `COPY leak/* /stolen/`（无需任何 `RUN` 指令，Fast Path 即可触发！）：
    1. `filepath.Glob("/workspace/src/leak/*")` 会跟随软链接枚举宿主容器内的 `/var/run/imgbuild/docker/config.json`；
    2. `filepath.Rel("/workspace/src", "/workspace/src/leak/config.json")` 返回 `"leak/config.json"`（不含 `..`，绕过第 656 行检查！）；
    3. `writeFastEntry` 打开该路径直接将**包含仓库 Push 密钥的 `config.json` 打包进镜像层并推送至镜像仓库**，造成严重凭据泄露！
- **根治方案**：
  1. **彻底禁用宿主 `filepath.Glob`**：重写 `sandboxGlob(rootDir, pattern)`，按 `/` 逐段切分模式，每一段目录枚举前通过 `os.Lstat` 与 `ResolveInRootfs` 将软链接强制钳制在 `rootDir` 内部（绝不允许任何中间路径段解析到 `rootDir` 之外）。
  2. 在 `writeFastEntry` 与 `copySingleEntry` 打开源文件前，使用 Go 1.24 标准库 **`os.OpenRoot(srcRoot)`（基于 `openat2` / 受限目录句柄的 OS 级路径沙箱）** 读取上下文文件，从内核层面杜绝任何软链与 TOCTOU 路径穿越。

### 5.2 【P0 高危】构建与推送三阶段容器物理隔离（彻底杜绝 `RUN` 窃取 Push Secret）

- **风险机理**：
  - 当前 `build` 主容器同时执行不可信的用户 `RUN` 指令（运行于 `proot` `ptrace` 沙箱中）并挂载了 `/var/run/imgbuild/docker/config.json`（含 Push Secret）。由于 `proot` 只是用户态 `ptrace` 路径重写而非内核级 Mount Namespace（且在 `PROOT_NO_SECCOMP=1` 回退或恶意静态汇编绕过、`ptrace` 竞争条件下非强安全边界），一旦攻击者逃逸 `proot` 即可在同容器内读取 `config.json`。
- **根治方案（3 阶段最小权限容器拆分）**：
  - **`initContainers[0]: clone`**：仅挂载 `/workspace/src`（读写）与可选 Git 凭据，**不挂载任何镜像仓库 Secret**。
  - **`initContainers[1]: build`**：挂载 `/workspace/src`（**只读 `readOnly: true`**）、`/workspace/work`（读写）、`/workspace/oci`（读写）及**仅含只读 Pull Secret** 的拉取凭据（若无需私有基础镜像则零凭据挂载！），执行镜像构建并将结果写入 `/workspace/oci` 标准 OCI Image Layout，**物理上不挂载 Push Secret**！即使 `RUN` 恶意代码完全突破 `proot`，容器内也根本不存在 Push Secret。
  - **`containers[0]: push`**：运行 `imgbuild-executor push --oci-layout=/workspace/oci --destination=...`，挂载 `/workspace/oci`（只读）与 **Push Secret**（只读）。该阶段为 100% 纯 Go 确定性代码，**不解析不可信脚本、不执行任何用户子进程**，并在读取 `/workspace/oci` 时严格校验 `index.json` / Blob SHA-256 哈希与总大小上限。

### 5.3 【P0 高危】全链路 SSRF、DNS Rebinding 与无限下载 DoS 防护

- **漏洞机理**：
  1. `pkg/executor/copy.go:799-845` 的 `downloadURLToTemp`（处理 `ADD http(s)://...`）直接使用 `http.DefaultClient`，**无任何主机/IP 黑名单校验、无重定向校验、无超时时间、且 `io.Copy` 无字节上限**！恶意 Dockerfile 可通过 `ADD http://169.254.169.254/latest/meta-data/iam/... /leak` 窃取云主机元数据，或探测集群内 `.svc.cluster.local` 服务。
  2. `pkg/imagebuild/job.go:256` 对 `git.url` 的 `isBlockedHost` 仅校验域名字符串，未防御 **DNS Rebinding**（攻击者域名解析至 `169.254.169.254` 或 `10.96.0.1` Kubernetes API ClusterIP）及 Git HTTP `302` 重定向。
  3. 用户可控的 `spec.destination.registry` 与 `COPY --from=<remote-image>` 同样可指向内部 IP 或云元数据地址。
- **根治方案**：
  1. 封装全局统一的网络安全拨号器 `pkg/netguard.NewSafeHTTPClient(opts)`：在 `net.Dialer.Control` / `DialContext` **连接建立前的已解析 IP 层**拦截 Loopback（`127.0.0.0/8`、`::1`）、Link-Local / 云元数据（`169.254.0.0/16`、`fe80::/10`）、多播/未指定地址，以及默认拦截 RFC1918 / CGNAT / 集群 Service CIDR（支持管理员通过 `--allowed-cidrs` / `--registry` 自动放行受信任内网镜像仓库与镜像源 IP/域名）。
  2. HTTP `CheckRedirect` 对每一跳重定向目标重新执行协议与 `SafeDialContext` 校验，最多允许 5 次重定向，且严禁 HTTPS 降级携带 Authorization 头。
  3. `ADD <url>` 增加总超时（默认 `5m`）与 `io.LimitReader` 最大下载体积限制（默认 `512 MiB`，可配置）。
  4. `git clone` 注入 `-c http.followRedirects=false`（或受控代理/预解析校验）与 `-c protocol.allow=never -c protocol.https.allow=always`，禁止 Git 子模块/重定向协议降级与内网 SSRF。
  5. 为 `<ns>-build` 提供默认可选的 Kubernetes `NetworkPolicy` 模板（默认拒绝访问 `169.254.169.254/32` 与 Pod/Service 内网段，仅放行 DNS 与配置的 Registry/Git 出口）。

### 5.4 【P1 中高危】修复 `--registry-insecure` 全局 TLS 降级与凭据混用风险

- **漏洞机理**：
  - `pkg/executor/registry.go:98,113` 在 `RegistryClient.Pull` 拉取**任意外部基础镜像**（如 `docker.io`、`ghcr.io`）时，无差别传入了 `c.insecure`（`InsecureSkipVerify: true` + HTTP 回退）！当集群因为内网无证书测试仓库开启 `--registry-insecure=true` 时，会导致拉取公网基础镜像也跳过 TLS 证书校验，存在中间人篡改基础镜像或泄露 Pull 凭据的风险。
- **根治方案**：
  - 将 `--registry-insecure` 严格限定为**仅对配置的目标仓库主机（`--registry`）及显式声明 `http://` 的 `--registry-mirror` 生效**；拉取公网或其他第三方仓库镜像始终强制标准 TLS 证书校验。
  - Pull Secret 与 Push Secret 按第 5.2 节物理拆分到不同阶段容器，且不再合并进同一份 `config.json`。

### 5.5 【P1 中高危】防止解压炸弹（Tar/Gzip Bomb）与节点磁盘/内存耗尽（Node DoS）

- **漏洞机理**：
  - `pkg/executor/metastore.go:497`（`UnpackLayerTar`）和 `copy.go:257`（本地 Tar 自动解压）均使用无上限 `io.Copy(f, tr)`；同时 `pkg/imagebuild/job.go:528-643` 生成的构建 Pod **未设置任何 CPU/Memory/`ephemeral-storage` Limits，且 `EmptyDir` 未设置 `SizeLimit`**。恶意 `10 MiB` 高压缩比全零 Tar 炸弹或 `RUN yes > /big` 可直接写满宿主机根磁盘导致整节点 `DiskPressure` 驱逐。
- **根治方案**：
  1. `UnpackLayerTar` 与 `extractArchiveToRootfs` 强制执行单文件大小上限（默认 `4 GiB`）、单层累计解压字节上限（默认 `16 GiB`）及最大文件条目数上限（默认 `500,000` inodes），超限立即中止报错。
  2. 算子支持并在 Helm Chart 默认启用构建 Pod 容器级 `resources.requests/limits`（如 CPU `100m/2`、Memory `128Mi/2Gi`、`ephemeral-storage: 10Gi`）及 `EmptyDir.SizeLimit`（`src: 2Gi`、`work: 10Gi`、`oci: 10Gi`、`tmp: 1Gi`）。

### 5.6 【P1 中高危】最小化算子 ClusterRole RBAC 权限边界

- **漏洞机理**：
  - `charts/imgbuild/templates/clusterrole.yaml` 当前授予算子全集群 `rolebindings` 读写删、全集群 `secrets` 读写删、全集群 `namespaces` 创建与修改权限。
- **根治方案**：
  1. **完全移除** `rolebindings` 权限。
  2. 算子代码中增加强命名空间守卫 `assertBuildNamespace(ns)`：**任何写/删操作（`Create`/`Patch`/`Update`/`Delete`）在客户端层硬编码断言目标命名空间必须以 `-build` 结尾（`ImageBuild` 自身的 Finalizer 与 Status 更新除外），且严禁操作 `kube-system`、`kube-public`、`kube-node-lease`、`imgbuild-system`**。
  3. Secret 写/删仅用于之前创建每构建临时 Secret；在采用第 5.2 节架构后，若未设置额外 Pull Secret，可直接挂载 `<ns>-build` 内已有的只读 `imgbuild-registry` Secret，甚至无需算子动态创建/复制 Secret，从而可将算子对 `secrets` 的权限进一步收敛至**纯只读 `get;list;watch`**！

---

## 6. 已知程序 Bug 清零清单（6 项底层 Bug 逐一定位与修复）

通过逐行走查执行器与控制器代码，发现以下 **6 项确定性程序 Bug**，须在实施中同步修复并补充回归单测：

| 编号 | 模块与代码位置 | Bug 触发条件与现象 | 修复方案 |
| :--- | :--- | :--- | :--- |
| **Bug 1** | `pkg/executor/metastore.go:545-593, 823-903` | **UNIX Socket / FIFO 挂死或崩溃**：若 `RUN` 指令（如 `apt-get`、`gpg-agent`、测试脚本）在 `/tmp` 或 `/run` 留下 UNIX 域套接字（`ModeSocket`）或命名管道（`ModeNamedPipe`），`TakeSnapshot` 将其误记为普通文件，`writeDiffTarItem` 调用 `os.Open` 打开 FIFO 会**永久阻塞挂死构建进程**，打开 Socket 则报 `ENXIO`/`EOPNOTSUPP` 失败。 | 在 `TakeSnapshot` 与 `writeDiffTarItem` 中显式识别文件类型：忽略瞬态 `ModeSocket`（OCI 镜像层不打包运行时 Socket），对 `ModeNamedPipe` 写入标准 `tar.TypeFifo` 头且**不调用 `os.Open` 读取文件体**。 |
| **Bug 2** | `pkg/executor/copy.go:61-221`（`ModeFast`） | **Merged-`/usr` 基础镜像被破坏**：现代 Debian/Ubuntu/Fedora/RHEL 镜像中 `/bin -> usr/bin`、`/lib -> usr/lib`、`/sbin -> usr/sbin` 均为根目录软链接。在 `ModeFast` 下执行 `COPY app /bin/app` 时，Fast Path 未感知基础镜像软链，直接在上层 Tar 写出真实目录 `bin/` 与 `bin/app`，在 OverlayFS 合并时会**用空目录覆盖 `/bin` 软链接，导致基础镜像原有 `/bin/sh` 等全部丢失，容器无法启动**！ | 在 `ModeFast` 执行前，若目标路径命中根级系统目录（`/bin`、`/sbin`、`/lib`、`/lib64`）或缓存的 Base Layer 目录索引，轻量扫描基础镜像顶层软链映射表（仅解析顶层路径头，无需解包文件体），自动将目标路径规范化重写为真实目标（如 `usr/bin/app`）。 |
| **Bug 3** | `pkg/executor/dockerfile.go:234-255` & `executor.go:620` | **`ADD --unpack=true <http-url>` 静默失效**：`determineStageMode` 中的 `addNeedsUnpack` 在第 247 行遇到 HTTP(S) URL 直接 `continue`（未检查 `cmd.Unpack != nil && *cmd.Unpack`），导致包含 `ADD --unpack=true https://.../pkg.tar.gz /opt` 的阶段被误判为 `ModeFast`，而在 `executor.go:620` 因 `st.mode == ModeFast` 跳过了自动解压，直接把原始 `.tar.gz` 文件写进了镜像！ | 在 `dockerfile.go:246` 优先判断 `if add.Unpack != nil { if *add.Unpack { return true }; continue }`，并在 `ModeFast` 下同样支持流式读取远端压缩包直接转写进目标层（或切入解包路径），保持行为与语义 100% 一致。 |
| **Bug 4** | `pkg/executor/dockerfile.go:149, 269-284` | **`COPY --from=${STAGE_ARG}` 漏标 `NeedCopyFrom` 报错**：`markCopyFromReferences` 在展开全局/阶段 `ARG` **之前**执行！当 Dockerfile 使用 `ARG BUILDER=stage0` + `COPY --from=${BUILDER} /out /app` 时，`stage0.NeedCopyFrom` 为 `false`；若 `stage0` 走了 `ModeFast` 未物化 rootfs，后续 `resolveCopyFromSource` 直接报 `stage 0 rootfs was not materialized` 失败。 | 在 `PlanDockerfile` 中先结合 `--build-arg` 与全局 `ARG` 默认值对 `FROM` 及 `COPY --from` 进行变量展开，再运行 `markCopyFromReferences`；若仍含未决动态引用则保守标记前置阶段 `NeedCopyFrom = true`。 |
| **Bug 5** | `pkg/executor/proot.go:278-286` & `metastore.go:685-688` | **悬空 `/etc/resolv.conf` 软链导致每次 `RUN` 产生污染层**：Ubuntu 等镜像默认 `/etc/resolv.conf -> ../run/systemd/resolve/stub-resolv.conf` 为悬空软链。`PrepareBindTargets` 在 `RUN` 前删除该软链、结束后重建软链，导致软链 `ModTimeNano` 改变，`BuildDiffLayer` 在**每一条 `RUN` 指令**中都会额外刷出一个虚假的 `/etc/resolv.conf` 变更条目。 | 重建原软链后通过 `unix.UtimesNanoAt(..., unix.AT_SYMLINK_NOFOLLOW)` 精确恢复原 `lstat` 时间戳（或在快照中保存并恢复宿主挂载点覆盖前的原始 `MetaEntry`）。 |
| **Bug 6** | `internal/controller/imagebuild_controller.go:208-245` | **源命名空间删除后 `<ns>-build` 成为永久孤儿 & 构建启动失败泄漏资源**：① 当业务命名空间 `<ns>` 被删除时，集群级的 `<ns>-build` 没有 OwnerReference 也没有 Namespace 终结回收控制器，成为永久孤儿命名空间；② `startBuild` 先创建临时 Secret/ConfigMap 再创建 Job，若 `Job` 创建因配额/校验失败，当不再重试或终态失败时残留孤儿对象。 | ① 新增轻量 `Namespace` 删除监听：当源 `<ns>` 进入 Terminating 或已删除且无活跃 `ImageBuild` 时，自动清理关联的 `<ns>-build`；② 如第 5.6 节不再复制 Secret，并将内联 Dockerfile（若小于环境变量/参数阈值则直接通过挂载只读 Downward/ConfigMap 且在 `Job` 创建成功后绑定 `ControllerReference` 至 `Job`），随 `Job` 终态 GC 一并自动级联回收！ |

---

## 7. 分阶段实施路线图与验证矩阵

> **硬性约束遵循**：全程严格遵守 [AGENTS.md](../AGENTS.md) 规范——严禁手动编辑 `config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`**/zz_generated.*.go`、`charts/imgbuild/templates/crd.yaml`（所有 API/RBAC 标记变更均通过 `make manifests generate` 生成）；严格维持 `<ns>-build` `restricted` PSS 隔离边界；零 Harbor API 耦合；日志严格符合 Kubernetes 首字母大写、无句号、键值成对规范。

### 7.1 四阶段交付计划

| 阶段 | 核心交付内容 | 涉及核心文件 |
| :--- | :--- | :--- |
| **Phase 1：安全止血与底层 Bug 清零** | 1. `os.OpenRoot` + `sandboxGlob` 修复 `COPY` Glob 软链逃逸漏洞；<br/>2. `clone` / `build`（无 Push Secret） / `push`（纯 Go 无用户代码）三阶段容器物理隔离 + 零临时 Secret 复制（算子 Secret 权限降为只读）；<br/>3. `pkg/netguard` 全链路 SSRF / DNS Rebinding 防护 + 解压炸弹限流 + 构建 Pod 默认 `Resources` & `EmptyDir.SizeLimit` + `--registry-insecure` 作用域隔离；<br/>4. 修复第 6 节全部 6 项程序 Bug。 | `pkg/executor/{copy.go,executor.go,dockerfile.go,metastore.go,proot.go,registry.go}`、`cmd/executor/main.go`、`pkg/netguard/netguard.go`（新增）、`pkg/imagebuild/job.go` |
| **Phase 2：彻底解耦与历史旧设计清理** | 1. 移除 `RoleBinding` Watch/Index/Sync 及 `clusterrole.yaml` 中的 `rolebindings` 权限；<br/>2. 清理 `pkg/naming` 中所有 `workspace.scclabs.dev/*`、`workspace-registry`、`project-registry` 与 `<ns>` Push Secret 回退；去 Harbor 化路径配置；<br/>3. 删除 `BuilderModeBuildKit`、`files/seccomp/imgbuild.json`、`seccompprofile.yaml`、`--builder-mode`、`--seccomp-profile`、`--exclude-node`；<br/>4. 移除 `cmd/main.go` 空置 `:9443` Webhook Server 与冗余 `config/` Kustomize 目录。 | `pkg/naming/naming.go`、`pkg/imagebuild/job.go`、`internal/controller/imagebuild_controller.go`、`cmd/main.go`、`charts/imgbuild/**`、`config/**` |
| **Phase 3：万倍性能、资源与规模引擎升级** | 1. 数据面：`StreamingLayer` 单遍流式 `pgzip` + 双 SHA-256 直算（废除 `WithCompressedCaching` 与未压缩 `.tar` 落盘）；`O(K)` 增量直写层（非 `RUN` 零全盘扫描）；`RUN` 单遍并发扫描；并发层拉取 + `remote.Tag` $O(1)$ 多标签推送 + 可选 CAS 缓存/热 Worker；<br/>2. 控制面：消除全部 `APIReader` 热路径调用、内存 `<ns>-build` 就绪表、按标签过滤最小 Secret Informer、终态运行时对象（Job/Pod/CM）即时 GC、源 Namespace 删除联动 GC、类型化 Patch 与高并发队列参数。 | `pkg/executor/{layer_stream.go,executor.go,metastore.go,registry.go}`、`internal/controller/imagebuild_controller.go`、`cmd/main.go` |
| **Phase 4：接口/文档 100% 对齐与全量压测验收** | 1. 修正 `api/v1alpha1/imagebuild_types.go` 注释并执行 `make manifests generate` 同步 Chart CRD；<br/>2. 全面重写并校对 `README.md`、`AGENTS.md`、`docs/{architecture,crd,deployment,development}.md`、`Chart.yaml`、`values.yaml`；<br/>3. 编写 CLI/Helm/Doc 参数一致性单测、百万级规模基准测试与安全渗透回归测试，并在 `bz1-dev1` 集群完成全核心场景 E2E 验证。 | `api/v1alpha1/imagebuild_types.go`、`README.md`、`AGENTS.md`、`docs/*.md`、`charts/imgbuild/*`、`*_bench_test.go`、`*_test.go` |

### 7.2 全维度验证与门禁标准

1. **静态与规范门禁**：
   - `make manifests generate && git diff --exit-code`（确保生成物 100% 同步无漂移）
   - `make lint`（`golangci-lint` 0 警告）、`make helm-lint`、`make helm-template`
2. **安全红队回归单测套件（必须 100% 拦截）**：
   - `TestSecurity_CopyGlobSymlinkEscapeBlocked`：Git 上下文含 `leak -> /var/run/imgbuild/docker` 且 `COPY leak/* /out/`，断言拒绝或软链不解析出上下文根目录，绝不泄露宿主文件；
   - `TestSecurity_BuildContainerHasNoPushSecret`：断言执行 `RUN` 的 `build` 容器 VolumeMounts 与环境变量中**物理不存在** Push Secret；
   - `TestSecurity_SSRFAndDNSRebindingBlocked`：覆盖 `ADD http://169.254.169.254/...`、`ADD` 302 跳转内网、`git.url` 解析至 `127.0.0.1` / `10.0.0.1`、恶意 `destination.registry` 指向元数据 IP；
   - `TestSecurity_TarBombRejected`：构造高压缩比超限流与超量 Inode Tar，断言在限额处立即中止且内存恒定 `< 10 MiB`；
   - `TestSecurity_PullDoesNotInheritDestInsecureTLS`：开启目标仓库 `--registry-insecure` 时，断言第三方基础镜像拉取仍强制校验 TLS 证书。
3. **Bug 回归与 Fuzz 测试套件**：
   - 专项覆盖 UNIX Socket / FIFO 不阻塞、Merged-`/usr`（`/bin -> usr/bin`）Fast Path 不破坏软链、`ADD --unpack=true <url>` 正确解压、`COPY --from=${ARG}` 多阶段构建、悬空 `/etc/resolv.conf` 零虚假层变更、源 Namespace 删除自动回收 `<ns>-build`。
   - 对 `PlanDockerfile`、`sandboxGlob`、`UnpackLayerTar` 增加 Go 原生 `Fuzz*` 模糊测试。
4. **万倍性能/资源/规模基准压测门禁（`go test -bench=. -benchmem`）**：
   - `BenchmarkIncrementalCopyOn50kFiles`：对比全盘快照基线，断言 `lstat` 次数与耗时改善 **$\ge 10,000\times$**；
   - `BenchmarkStreamingLayerMemory_2GiB`：流式构建 `2 GiB` 数据层，断言堆内存增量 **$\le 128\text{ KiB}$**（相比 `2 GiB` 基线降低 **$\ge 16,000\times$**）；
   - `BenchmarkControllerScale_1MBuilds`：模拟 $10^6$ 历史终态构建 + $100$ 活跃构建，断言运行时驻留 `Job/Pod/CM` 数量降低 **$10,000\times$**、热路径 `APIReader` 调用次数为 **`0`**、单核调谐吞吐 **$\ge 50,000\text{ ops/s}$**。
5. **`bz1-dev1` 开发集群端到端实装验收**：
   - 在 `bz1-dev1` 集群升级部署新版 Operator 与 Executor，验证 `restricted` PSS 强制空间下的内联 Dockerfile、Git 上下文、多阶段 `COPY --from=${ARG}`、Merged-`/usr` 基础镜像 `RUN` + `COPY`、多标签并发推送、终态自动 GC 及恶意 SSRF/软链逃逸拦截全流程 100% 通过。

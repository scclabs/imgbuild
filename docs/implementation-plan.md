# ImgBuild 架构极简化、彻底解耦、万倍性能/资源/规模演进与零漏洞零 Bug 实施方案

> **审计基线**：`main` 分支（Commit `b3be273`）全量源码深度审计（`api/`、`cmd/`、`internal/controller/`、`pkg/`、`charts/`、`docs/`）  
> **核心目标**：零外部项目耦合 · 架构与代码极简 · 清理历史旧设计 · 实现/接口/文档 100% 一致 · 性能提升 $10,000\times$ · 资源消耗降低 $10,000\times$ · 支撑规模提升 $10,000\times$ · 零安全漏洞与权限泄露 · 零程序 Bug  
> **安全与工程红线**：严格遵守 [AGENTS.md](../AGENTS.md)——严禁手改自动生成文件；严格维护 `<ns>-build`（强制 `restricted` PSS）隔离命名空间、零特权用户态执行器、`guardedClient` 写守卫、`pkg/netguard` IP 层出站校验及 Kubernetes 日志规范。

---

## 1. 全量审计结论与量化北极星指标

### 1.1 当前基线（`b3be273`）审计摘要

在经历 v0.5.0 与 #19/#20/#21 连续演进后，代码库引入了 `ImageRegistry`（Harbor 集成）、`ImageBuildTemplate`、多架构构建、远端层缓存、`RUN --mount`、归档构建源及 `kubectl-imgbuild`，但也随之累积了严重的安全缺口、隐蔽 Bug、外部耦合与数量级性能/规模瓶颈：

1. **外部项目耦合与历史包袱**：
   - Helm Chart 默认开启 `rbac.aggregateToWorkspaceRoles: true`，在非 workspace 集群注入 `workspace.scclabs.dev/*` 标签；CLI 帮助文档与配置仍引用 `workspace.scclabs.dev/name` 与 `scclabs.dev/owner`。
   - 核心算子进程内重度耦合 Harbor 专属编排（`imageregistry_controller.go` + `registry_guard.go` + `registry_autoprovision.go` + `pkg/harbor/` 超过 2,600 行、17 个 CLI 参数、第二套写守卫与宽泛 Secret CRUD 权限），且 `pkg/registry/provider.go` 存在单实现伪抽象与 4 个遗留类型别名。
   - `docs/` 中残留约 980 行已过时且彼此矛盾的历史规划文档（`architecture-optimization-plan.md`、`recommended-features-plan.md`）。
2. **实现、接口与文档严重漂移**：
   - `README.md`、`docs/crd.md`、`docs/architecture.md`、`docs/deployment.md`、`docs/development.md` 与 `AGENTS.md` 均未同步 `ImageBuildTemplate`、`ImageRegistry`、`source.archive`、多架构、`build.secrets`、`cache`、`kubectl-imgbuild` 等已合入能力，甚至包含与代码相反的安全声明（如声称 `clone` 不挂载凭据、算子对 Secret 始终只读）。
   - `cmd/main.go` 存在未纳入 Chart 与一致性单测的参数（`--metrics-cert-*`、`--enable-http2`），且 `--metrics-secure` 默认值与 `values.yaml` 冲突、`Deployment` 写死 `Recreate` 与 HA/PDB 冲突。
3. **高危安全漏洞与权限泄露（15 项）**：含 OCI `.wh...` 白名单路径穿越删除 `rootfs` 外目录、`RUN --mount=type=bind` 宿主机软链逃逸与只读失效、`FetchArchive` 链式软链 Zip-Slip、跨租户 Harbor Project 接管与凭据窃取、代理模式下 `netguard` SSRF/DNS Rebinding 绕过、嵌套 Git Submodule SSRF 与 `GIT_ASKPASS` 凭据泄露、`AllowedBaseImagePrefixes` 绕过、`NetworkPolicy` `0.0.0.0/0` 横向放行集群 Pod、`spec.resources` 任意扩展资源注入等。
4. **确定性程序 Bug（16 项）**：含控制面 32 Worker 并发上限 TOCTOU 竞态、Harbor Robot 泄漏/双轮换孤儿/永久 Conflict、`ImageBuildTemplate` 重复创建/分片失效/死 Cron、多架构子 Job 与临时 Tag 泄漏、亚秒级 `timeout` 截断为 0；数据面 `BuildDiffLayer` 静默丢弃类型替换与特殊权限位、多阶段远端层缓存假命中与硬失败、`SSL_CERT_FILE` 覆盖系统 CA、`--target` 裁剪破坏数字 `--from`、`RegistryClient.puller` 缓存已取消 `ctx` 等。
5. **万倍级性能、资源与规模瓶颈**：
   - 数据面：`collectDeletedPaths` 为 $O(N^2)$（5 万文件删除触发 $\sim 10^9$ 次前缀比对）；`mergedUsrResolver` 在 `ModeFast` 下因枚举不存在的 `lib32`/`libx32` 被迫下载并解压**全部**基础镜像层；`hashContextDir` 每阶段重复全盘 SHA-256；解压与拉取单线程串行；`Push` 二次读盘。
   - 控制面：每次构建启动与排队重试执行全集群 `JobList`（$O(N_{\text{jobs}})$）与多次非缓存 `APIReader.Get`；`CompletedBuildTTL` 默认 `0` 导致千万历史终态 `ImageBuild` 永久常驻 Informer 内存；`ImageBuildTemplate` 无 Predicate 监听子构建全部状态变更；`ImageRegistry` 每次调谐串行 5~7 次非缓存 GET 与无条件 Harbor PUT；`BuildNamespaceGCReconciler` 未接入分片导致多副本风暴。

### 1.2 核心量化演进矩阵

| 维度 | 细分指标 | 当前基线（`b3be273`） | 目标指标 | 提升 / 降低倍数 | 核心技术杠杆 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **外部解耦** | 耦合外部项目 / 厂商系统数 | 2 个（`workspace.scclabs.dev` 硬编码 + 进程内 Harbor 强耦合） | **0 个**（核心构建算子纯标准 K8s + OCI，厂商集成独立解耦） | **100% 解耦** | 移除 `workspace` 默认聚合标签；将 Harbor/Registry 编排从核心算子剥离为独立可选模块 |
| **代码精简** | 核心算子代码与配置复杂度 | 3 CRD 混部、双写守卫、单实现 `provider.go`、3 份过期计划文档、多处死代码与重复工具 | 核心构建算子精简至最小单一职责，消除全部重复封装与死代码 | **核心控制面减负 $>40\%$** | 统一通用 `guardedClient`、拆分大文件、删除伪抽象/遗留别名与过期文档 |
| **性能提升（算法）** | `collectDeletedPaths` 大目录删除比对（50,000 文件，如 `rm -rf /var/lib/apt/lists/*`） | 嵌套循环 $O(N^2)$ $\approx 1.25 \times 10^9$ 次前缀扫描（数秒～数十秒） | 利用已排序特性单指针 $O(N)$，仅 **$50,000$ 次**比对（`< 0.5 ms`） | **$\ge 25,000\times$** | 消除内层全表扫描，改为仅比对 `kept[len(kept)-1]` |
| **性能提升（数据面）** | `ModeFast` 含 `/bin` 路径构建（`1 GiB` 多层基础镜像，复制 5 个文件） | `mergedUsrResolver` 扫完所有基础层寻找 `lib32`/`libx32`（全量拉取+解压 `1 GiB`，耗时 `15s~60s`） | 仅解析实际命中前缀 + 基础镜像 Digest 级软链索引缓存，**`0 B` 基础层下载解压**（`< 5 ms`） | **$\ge 10,000\times$** | 按需探测目标前缀 + 顶层路径头短路 + CAS 元数据缓存 |
| **性能提升（控制面）** | 并发上限校验与排队调谐路径（10,000 活跃 Job 集群） | 每次启动/重试全集群 `JobList`（$O(N_{\text{jobs}})$）+ 3 次非缓存 `APIReader.Get(Secret)` | 内存原子计数器 $O(1)$ 预占 + 并发校验前置，热路径 **`0` 次全集群 List / `0` 次排队期 Secret GET** | **$\ge 10,000\times$** | 原子并发槽位预留（同时根治 TOCTOU 竞态）+ 校验重排 |
| **资源消耗（内存）** | 千万历史终态 `ImageBuild` 下算子常驻内存（RSS） | `CompletedBuildTTL=0` 全量终态常驻 Informer（$10^7 \times 2\text{ KiB} \approx 20\text{ GiB}$） | Active-Only Informer + 终态自动摘除 Finalizer 驱逐缓存，仅保留并发活跃对象（如 $10^2 \approx 200\text{ KiB}$） | **$\ge 100,000\times$** | 内存复杂度从 $O(N_{\text{历史总量}})$ 降维至 $O(N_{\text{并发活跃}})$ |
| **资源消耗（磁盘/网络 I/O）** | Fast Path / 缓存命中构建大镜像的本地写盘与网络下载 | `mergedUsrResolver` 误触发全量拉取解压 + `hashContextDir` 重复读盘 + `Push` 本地 Blob 二次读盘 | 零基础层下载、上下文路径按需增量哈希、单遍流式上传校验（磁盘写盘 $< 64\text{ KiB}$） | **$> 10,000\times$** | 短路扫描 + 增量哈希缓存 + 单遍流式验证上传 |
| **支撑规模** | 单集群可支撑命名空间、历史构建与并发构建规模 | 受终态内存堆积、全集群 `JobList`、未分片 GC 与 Template 风暴限制，约 $10^3\sim 10^4$ CR | **$10^6+$ 命名空间、$10^8+$ 历史构建、$10^4+$ 并发活跃构建** | **$\ge 10,000\times$** | Active-Only 缓存 + 全控制器分片（含 Template/GC）+ 有界内存结构 + 指标生命周期回收 |
| **安全与正确性** | 已知高危漏洞 / 权限泄露 / 程序 Bug / 文档不一致 | **15 项安全漏洞 + 16 项程序 Bug + 4 大类文档/接口不一致** | **0 安全漏洞 · 0 权限泄露 · 0 已知 Bug · 100% 一致** | **100% 清零** | 纵深防御 + 自动化安全红队套件 + Fuzz 测试 + 接口/文档一致性门禁 |

---

## 2. 彻底解耦、架构简化与历史旧设计清理

### 2.1 彻底清除 `workspace.scclabs.dev` 外部项目耦合

| 位置 | 现状耦合点 | 改造方案 |
| :--- | :--- | :--- |
| `charts/imgbuild/values.yaml:206-209` | `rbac.aggregateToWorkspaceRoles` 默认 `true`，另硬编码 `rbac.aggregateToExternalRunner` | 删除全部 `workspace` 专属布尔开关，统一替换为通用空映射 `rbac.extraEditAggregationLabels: {}` 与 `rbac.extraViewAggregationLabels: {}`（默认仅聚合至 K8s 原生 `edit`/`admin`/`view`） |
| `charts/imgbuild/templates/member-roles.yaml:3-4,15-21,74-76` | 硬编码 `workspace.scclabs.dev/aggregate-to-{admin,edit,external-runner,view}` | 动态遍历 `extraEditAggregationLabels` / `extraViewAggregationLabels` 渲染，零外部项目域名硬编码 |
| `cmd/main.go:218` & `charts/imgbuild/values.yaml:178` | 帮助文案与示例硬编码 `workspace.scclabs.dev/name` | 替换为通用示例（如 `team.example.com/registry=enabled`） |
| `pkg/harbor/client.go:43` | 硬编码 `OwnerLabelName = "scclabs.dev/owner"` | 改为 `imgbuild.scclabs.dev/owner` 并支持通过配置覆盖 |
| `docs/architecture.md:86`、`docs/deployment.md:136,142` | 文档描述 `workspace` 角色聚合与标签 | 同步更新为通用 Kubernetes RBAC 聚合说明 |

### 2.2 彻底解耦 Harbor / `ImageRegistry` 与核心构建算子

#### 现状问题
- 核心构建算子（`ImageBuild` + `ImageBuildTemplate`）完全是仓库无关的标准 OCI 构建器，仅需只读 Secret 权限；
- 当前将 Harbor 生命周期管理（`imageregistry_controller.go` 1,173 行、`registry_guard.go` 258 行、`registry_autoprovision.go` 162 行、`pkg/harbor/` 1,034 行、17 个 CLI 参数）直接编译进核心 `manager` 二进制，并无条件安装 `imageregistries.imgbuild.scclabs.dev` CRD（`charts/imgbuild/templates/crd.yaml:1106`），带来第二套写守卫、业务命名空间 Secret CRUD 与 ServiceAccount Patch 攻击面；
- `pkg/registry/provider.go`（223 行）声称厂商无关，实际全盘建模 Harbor 专属概念（`ProjectID int64`、`EnsureOIDCGroupMember`、双槽位 Robot、`ProjectPolicyProvider`），仅有一个实现且携带 4 个历史兼容别名（`L87,110,119,129`）；
- `PushSecretSameNamespace`（`--registry-allow-same-namespace-push`）允许将 Push Secret 镜像至业务命名空间，直接破坏「Push Secret 不暴露给业务命名空间普通成员」的核心安全不变量，且衍生大量双模分支与清理泄漏 Bug。

#### 极简化解耦方案
1. **进程与部署物理分离（双二进制 / 可选子组件）**：
   - 将 Harbor `ImageRegistry` 与 `RegistryAutoProvision` 拆分为独立入口（如 `cmd/registry-controller/main.go`）及独立可选 Helm 子模板/开关（`registry.enabled=false` 时**不安装** `imageregistries` CRD、不引入 Harbor 依赖、不暴露 17 个 `--harbor-*`/`--registry-*` 参数），核心 `imgbuild-controller` 回归零 Harbor 依赖、零 Secret 写权限的极简内核。
2. **废除 `PushSecretSameNamespace` 历史妥协模式**：
   - 移除 `PushSecretSameNamespace` 枚举、`--registry-allow-same-namespace-push`、`mirrorRobotAnnotations` 及 `registry_guard.go` 中向业务命名空间写 Push Secret 的特例分支，严格统一为「Push Secret 仅存放于 `<ns>-build`」单一安全模型。
3. **清理单实现伪抽象**：
   - 移除 `pkg/registry/provider.go` 中的 4 个历史类型别名（`ProjectInfo`、`Robot`、`Access`、`Permission`）；若不规划第二家厂商后端，直接精简为 `pkg/harbor` 显式接口，避免无意义的抽象间接层。

### 2.3 代码去重、死代码清理与大文件治理

| 类型 | 精确位置 | 清理与收敛方案 |
| :--- | :--- | :--- |
| **重复 Guard 包装器** | `internal/controller/guard.go` 与 `internal/controller/registry_guard.go` | 抽取公共 `policyClient`（基于 `checkFunc(verb, obj)` 统一包装 `Create`/`Update`/`Patch`/`Delete`/`DeleteAllOf`/`Status`/`SubResource`），删减 ~120 行重复样板 |
| **重复保留命名空间判定** | `imageregistry_controller.go:127-135`、`registry_autoprovision.go:60-68`、`registry_guard.go:92-94` | 收敛至 `pkg/naming.IsProtectedNamespace(ns)` 单一实现 |
| **死代码清理** | `pkg/executor/mounts.go:42,150,242`（未读的 `excludeDirs`）；`metastore.go:322-325`（`archive/tar` 内部已处理的 `TypeXHeader`/`TypeGNULongName`/`TypeGNULongLink`）；`dockerfile.go:478-480`（单行包装 `newGzipReader`） | 直接删除 |
| **重复工具函数** | `archive.go:178-190`（`loadOptionalRootCAs`）与 `options.go:188-198`/`clone.go:209-213`；`layer_cache.go:205-212`（`sortedMapKeys`）；`archive.go:300-331`（`cleanArchiveRelPath`/`isWithinRoot`）；`cmd/executor/main.go:136-141,202-207,241-246`（3 处重复拷贝 `networkFlags`） | 统一复用 `pkg/netguard` CA 加载器、`slices.Sorted(maps.Keys(...))`、`os.OpenRoot` 及 `networkFlags.ToPolicyOptions()` 方法 |
| **超大文件拆分** | `pkg/executor/executor.go`（1,293 行）、`metastore.go`（1,280 行）、`copy.go`（923 行） | 按职责拆分为：`executor_stage.go`/`executor_instructions.go`/`executor_push.go`、`metastore_unpack.go`/`metastore_diff.go`/`metastore_passwd.go`、`copy_fast.go`/`copy_rootfs.go`/`copy_download.go` |
| **冗余 Helm 配置** | `charts/imgbuild/values.yaml:1,77`（旧注释 `imagebuild`、重复的 `config.executorImage`）；`templates/deployment.yaml:15-16`（硬编码 `Recreate`） | 删除 `config.executorImage` 统一使用 `executorImage.{repository,tag}`；`leaderElection: true` 时自动采用 `RollingUpdate`（`maxUnavailable: 0, maxSurge: 1`），解决与 `PDB` 冲突 |
| **过时历史文档** | `docs/architecture-optimization-plan.md`（205 行）、`docs/recommended-features-plan.md`（487 行）、`README.md:59` 过期链接 | 在本方案落地后删除已过时历史文档，保持 `README.md` + `docs/{architecture,crd,deployment,development}.md` 为唯一权威文档集 |

---

## 3. 实现、接口（CRD / CLI / Helm）与文档 100% 一致性对齐

### 3.1 文档与接口漂移全量对齐表

| 编号 | 位置 | 当前不一致现状 | 统一对齐方案 |
| :--- | :--- | :--- | :--- |
| **D1** | `README.md:7,29-33`、`docs/crd.md:1-72` | 仅记录 `ImageBuild` 单一 CRD，遗漏 `ImageBuildTemplate`（`imbt`）与可选 `ImageRegistry`（`imr`） | 补齐所有 CRD 概览表与完整字段文档（若 `ImageRegistry` 解耦为可选组件，明确标注安装前提） |
| **D2** | `README.md:15-16,22`、`AGENTS.md:10`、`docs/architecture.md:26-27` | 声称「`clone` 不挂载任何凭据」「`build` 仅挂载拉取凭据」「算子对 Secret 只有读权限」 | 精确修正为：`clone` 仅在配置 `credentialsSecretRef` 时挂载受控源凭据；`build` 仅挂载只读 Pull Secret 与显式标记 `build-secret=true` 的构建密钥，**物理不挂载 Push Secret**；核心构建算子对 Secret 纯只读，可选独立 registry 组件拥有受限写权限 |
| **D3** | `docs/crd.md:3,32` | 声称超时固定 1 小时、仅支持 3 种构建源，缺失 `source.archive`、`git.{credentialsSecretRef,depth,submodules}`、`build.*`、`cache.*`、`platforms`、`timeout`/`resources`/`storageLimit`/`ttlSecondsAfterFinished`、`status.{observedGeneration,stage,commit,platformDigests,conditions}` 及 `cancel`/`trigger`/`rotate-at` 注解 | 按 `api/v1alpha1/*_types.go` 逐字段补齐，并建立文档字段覆盖校验 |
| **D4** | `api/v1alpha1/imageregistry_types.go:136-138,181` | 缺 `categories=imgbuild`；`Status.Phase` 为无 Enum 校验的 `string` | 补齐 `categories=imgbuild` 与 `+kubebuilder:validation:Enum=Ready;Conflict;Error;Disabled`，运行 `make manifests generate` |
| **D5** | `api/v1alpha1/imagebuild_types.go:149,192-197` vs `pkg/imagebuild/job.go:53` | `GitSource.Depth` 注释称默认 1 但无 `+kubebuilder:default=1`；CRD 限制 `source.dockerfile` 为 `64 KiB`，而 `job.go` `MaxInlineDockerfileBytes` 为 `200 KiB` | 补齐 `+kubebuilder:default=1`；将 `MaxInlineDockerfileBytes` 统一收敛为 `65536`（与 CRD 一致） |
| **D6** | `cmd/main.go:364-370` vs `values.yaml:65` vs `docs/deployment.md:11-18,39,182-184` | `--metrics-cert-*`、`--enable-http2` 未进 Chart；`--metrics-secure` CLI 默认 `true` 而 Chart 默认 `false`；`docs/deployment.md` 仍写缺失 Secret「每 10 秒重试」而非指数退避，且漏列多个 Chart 模板资源 | 统一默认值、补齐 Chart 渲染与参数文档；扩展 `cmd/main_test.go` 的 `TestHelmValuesAndCLIFlagsParity` 覆盖 `main()` 内全部 Flag 与 `docs/deployment.md` 参数表 |
| **D7** | `AGENTS.md:3,13`、`docs/architecture.md:61,77-86`、`docs/development.md:20-36`、`cmd/kubectl-imgbuild/main.go:47-52,149-160` | 漏记 `ImageBuildTemplateReconciler`、多架构 `index` / `fetch-archive` 阶段、`kubectl-imgbuild` 工具及最新目录树；`kubectl-imgbuild` 不支持多架构多 Pod 日志且 `cliUsage` 漏 `index` | 同步更新全部文档；修复 `kubectl-imgbuild` 多架构日志跟踪与发布流水线（或明确移除未维护 CLI） |

---

## 4. 零安全漏洞与零权限泄露加固方案（15 项全量闭环）

### 4.1 【P0 严重】数据面与控制面 9 项高危漏洞根治

| 编号 | 严重级别 | 漏洞位置 | 攻击机理 | 根治方案 |
| :--- | :--- | :--- | :--- | :--- |
| **S1** | **CRITICAL** | `pkg/executor/metastore.go:360-367,400-415` | **OCI Whiteout `.wh...` 路径穿越删除宿主目录**：`CleanTarPath(".wh...")` 通过校验后，`CutPrefix(".wh.")` 得 `targetName=".."`，`applyEntryWhiteout` 执行 `os.RemoveAll(filepath.Join(parentHost, ".."))` 删除 `rootfs` 上级目录（`.wh..` 则删除整个 `rootfs`）。 | 严格拒绝 `targetName == "" || targetName == "." || targetName == ".." || strings.ContainsAny(targetName, "/\\")`，并在删除前通过 `os.OpenRoot(rootfs)` 或严格前缀校验确保 `targetHost` 为 `rootfs` 严格子路径。 |
| **S2** | **CRITICAL** | `internal/controller/imageregistry_controller.go:285-367,549-572`、`pkg/harbor/client.go:274-294,541-549` | **跨租户 Harbor Project 接管、凭据窃取与 DoS**：任意租户设置 `spec.project: "<victim>"` + `spec.allowAdopt: true`，即可绕过归属检查窃取受害者项目读写 Robot、触发 409 删除受害者在线 Robot、并覆写受害者 OIDC Admin 与保留/不可变策略；此外 `holdsRobotFor` 信任租户自身命名空间的 Secret 标签，可伪造 `ClaimUnlabeled: true` 接管未标项目。 | ① 禁止租户 CR 控制 `allowAdopt`（移出 CRD `spec`，仅限集群管理员通过平台注解/静态白名单授权）且 `EnsureProject` 严禁跨 owner 接管；② `robotBase` 包含 `namespace + cluster + nsUID` 短哈希，绝不删除他人 Robot；③ `EnsureOIDCGroupMember` 与策略同步强制前置断言 `proj.Owner == req.Owner`；④ 彻底移除 `holdsRobotFor` 从租户命名空间 Secret 读取信任信号的逻辑。 |
| **S3** | **HIGH** | `pkg/executor/mounts.go:223-254` | **`RUN --mount=type=bind` 宿主机软链逃逸 + `ReadOnly` 完全失效**：`prepareBindMount` 仅做词法 `isWithinRoot` 后直接 `os.Stat` 并传给 PRoot `-b`，恶意上下文软链 `leak -> /var/run/imgbuild/...` 可将构建容器内敏感文件/拉取凭据挂载进 `RUN`；且 PRoot `-b` 忽略 `m.ReadOnly`，允许 `RUN` 篡改源码上下文或前置阶段 rootfs。 | ① 使用 `ResolveInRootfs(srcRoot, srcRel, true)` + `os.OpenRoot(srcRoot)` 禁止一切跳出 `srcRoot` 的软链；② 对 `ReadOnly=true` 的 bind mount（含默认只读），复制至独立临时只读副本或在 PRoot 内阻断写回源目录，绝不允许 `RUN` 反向污染 `ContextDir` 或前置 Stage。 |
| **S4** | **HIGH** | `pkg/executor/archive.go:244-295` | **`FetchArchive` 链式软链 Zip-Slip**：仅做词法 `isWithinRoot` 校验，恶意 tar 先建 `a/b/c -> ../..` 再建 `a/b/c/d -> ../..` 再写 `d/tmp/pwn`，可写穿 `dest` 目录。 | 全面改用 Go 1.24 `os.OpenRoot(dest)` 执行解包与文件创建，并禁止解包路径中任何中间组件穿越软链。 |
| **S5** | **HIGH** | `pkg/netguard/netguard.go:385-411`、`pkg/executor/clone.go:152-159` | **代理模式下 SSRF 与 DNS Rebinding 完全绕过**：配置 `HTTPProxy`/`HTTPSProxy` 时，`proxyFunc()` 与 `clone.go` 仅调用 `CheckHost`（静态主机名黑名单），跳过 DNS 解析与 `CheckIP`，公网域名解析至 `169.254.169.254` 或内网 IP 可直接经代理访问。 | 在路由至上游代理前强制执行 `policy.Resolve(ctx, targetHost)` 对所有解析 IP 执行 `CheckIP`（并支持管理员显式声明 `--trust-proxy-egress` 仅当代理自身实施等价 SSRF 过滤时跳过本地解析）。 |
| **S6** | **HIGH** | `pkg/executor/clone.go:260-272,463-514` | **嵌套 Git Submodule SSRF + `GIT_ASKPASS` 凭据泄露**：`checkoutSubmodules` 仅用朴素行解析扫描顶层 `.gitmodules` 后执行 `--recursive`，嵌套子模块完全绕过 `netguard` 与 `curloptResolve` 钉扎；同时 `RunGitAskPass` 不校验提示中的目标 Host，恶意 Submodule 可直接窃取主仓库 Git 凭据。 | ① 使用 `git config --file .gitmodules --get-regexp '^submodule\..*\.url$'` 解析，禁止 `--recursive`，改为逐层递归展开并在每层执行 `netguard.Resolve` 与 `curloptResolve` 钉扎；② `RunGitAskPass` 仅当 Git 提示的 URL Host 与主仓库 Host 精确匹配时才输出凭据，否则拒绝。 |
| **S7** | **HIGH** | `pkg/executor/dockerfile.go:204-214,280-292`、`executor.go:1171-1200`、`mounts.go:216-222` | **`AllowedBaseImagePrefixes` 被 `COPY --from` / `RUN --mount=from=` 与前缀混淆绕过**：策略仅校验 `FROM`，漏检 `COPY --from=evil.reg/img` 与 `RUN --mount=type=bind,from=evil.reg/img`；且 `strings.HasPrefix` 导致 `gcr.io/org` 误放行 `gcr.io/org-evil/img`。 | 在 `resolveCopyFromSource` 拉取任意外部镜像前统一强制执行 `AllowedBaseImagePrefixes` 校验；匹配规则改为严格路径边界校验（规范化镜像全名后满足 `img == p || strings.HasPrefix(img, strings.TrimSuffix(p, "/")+"/")`）。 |
| **S8** | **HIGH** | `internal/controller/networkpolicy.go:43,60-112` | **`NetworkPolicy` `0.0.0.0/0` 允许不可信 `RUN` 横向访问全集群 Pod/Service**：`DefaultDeniedCIDRs` 仅排除链路本地地址，`IPBlock 0.0.0.0/0` 实际放行所有 RFC1918/Pod/Service/Node IP；无效 CIDR 被静默跳过；DNS 53 端口未限制目标命名空间/Pod。 | ① `DefaultDeniedCIDRs` 默认纳入 RFC1918（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`）、CGNAT（`100.64.0.0/10`）、ULA（`fc00::/7`）与链路本地段，集群内受信任仓库仅通过 `AllowedNamespaces` 或显式 `--build-allowed-cidr` 精确放行；② 启动期校验 `--build-denied-cidr` 非法格式直接 fail-fast；③ DNS 出站限定至可配置的 `--dns-namespace`（默认 `kube-system`）与 `k8s-app=kube-dns` 标签选择器。 |
| **S9** | **HIGH** | `pkg/imagebuild/job.go:589-602,850-868` | **`spec.resources` 任意扩展资源注入 `<ns>-build`**：`validateResourceCaps` 仅校验 `cpu`/`memory`，`effectiveBuildResources` 盲目复制全部 Key，租户可申请 `nvidia.com/gpu`、`hugepages-*`、`ephemeral-storage` 绕过租户命名空间配额。 | 严格白名单限制 `spec.resources.{requests,limits}` 仅允许 `corev1.ResourceCPU` 与 `corev1.ResourceMemory`（拒绝其他任何 Key 及负值）；`ephemeral-storage` 仅由 `spec.storageLimit` 受控上限管理。 |

### 4.2 【P1/P2 中低危】6 项纵深安全边界收紧

| 编号 | 位置 | 隐患描述 | 加固措施 |
| :--- | :--- | :--- | :--- |
| **S10** | `pkg/imagebuild/job.go:462-482,1222-1266`、`imagebuild_controller.go:439-449` | `clone` 容器对 `source.{git,archive}.credentialsSecretRef` 无 opt-in 标签校验且全量挂载 Secret，可能误挂 `<ns>-build` 内其他敏感 Secret。 | 强制要求源凭据 Secret 携带 `imgbuild.scclabs.dev/source-secret=true` 标签（且禁止引用 Push Secret），并通过 `SecretVolumeSource.Items` 仅投影 `username`/`password`/`token`/`ssh-privatekey` 白名单键。 |
| **S11** | `internal/controller/imageregistry_controller.go:299-308,516,537,604` | 关闭 `--registry-allow-same-namespace-push` 后，旧版镜像到业务命名空间的 Push Secret 永不回收。 | 按 §2.2 彻底移除 `SameNamespace` 模式；迁移期提供一次性清理逻辑，确保 `cleanupSecrets` 始终清理遗留 `<ns>/imgbuild-registry`。 |
| **S12** | `pkg/executor/metastore.go:322-338`、`archive.go:248-260` | Tar/Gzip 炸弹计数绕过：`TypeXGlobalHeader` 不计入 `MaxLayerEntries`，非普通文件与尾部填充不计入 `MaxLayerBytes`。 | 在解压流最外层包裹 `io.LimitReader(decompressed, maxLayerBytes + maxTarOverhead)` 实施物理字节硬限，并将所有 Tar 头（含 `TypeXGlobalHeader`）计入 `MaxLayerEntries`。 |
| **S13** | `pkg/executor/layer_cache.go:100-105,239-246` | 远端缓存镜像 Label 中的 `rec.SourceRepo` 可被投毒重定向至任意第三方仓库。 | 强制忽略缓存 Label 中的不受信任 `SourceRepo`，始终覆写为当前已校验的 `--cache-from` 目标仓库名。 |
| **S14** | `internal/controller/guard.go:58-66`、`registry_guard.go:96-98` | `guard.go` 允许写任意命名空间的 `ImageBuild`/`ImageBuildTemplate` 且未校验集群级对象类型；`registry_guard.go` 允许对 `*-build` Namespace 执行 `Delete`。 | `guard.go` 明确限定集群级对象仅允许 `*corev1.Namespace`（且必须以 `-build` 结尾），拒绝向受保护命名空间写业务 CR；`registry_guard.go` 显式禁止对 `Namespace` 执行 `verbDelete`。 |
| **S15** | `clone.go:313-323`、`proot.go:231-238`、`mounts.go:151,200,254`、`registry.go:150-159` | ① `redactingWriter` 跨 chunk 拆分可能漏脱敏；② `PrepareBindTargets` 未检查 `/dev` `/etc` `/tmp` 是否为逃逸软链；③ PRoot `-b` 未拦截含 `:` 的目标路径；④ `registry.go` 未挂载 `CheckRedirect` 防止 HTTPS→HTTP 降级。 | ① 为 `redactingWriter` 增加长度等于 `maxSecretLen-1` 的滑动尾窗缓冲；② `PrepareBindTargets` 通过 `ResolveInRootfs` 创建挂载点；③ `cleanMountTarget` 拒绝包含 `:` 或控制字符的路径；④ 为 `go-containerregistry` Transport 注入 `netguard` `CheckRedirect`（禁止 HTTPS 降级携带鉴权头）。 |

---

## 5. 零程序 Bug 清零清单（16 项真实代码 Bug 逐一定位与修复）

### 5.1 控制面 Bug（8 项）

| 编号 | 精准定位 | 现象与根因 | 修复方案 |
| :--- | :--- | :--- | :--- |
| **B1** | `internal/controller/imagebuild_controller.go:66,368-377,483-520` | **并发上限 TOCTOU 竞态**：32 个并发 Worker 同时读 Informer 缓存并创建 Job，突发流量下可击穿 `MaxConcurrentBuilds` 与 `MaxConcurrentBuildsPerNamespace`。 | 引入进程内并发预占器 `concurrencyLimiter`（受互斥锁保护的活跃构建集合 + 每命名空间计数），创建 Job 前原子预占槽位，创建失败立即回滚，终态回收释放。 |
| **B2** | `internal/controller/imageregistry_controller.go:923-957,1024-1035` | **Harbor Robot 泄漏、双轮换孤儿与陈旧注解残留**：① `CreateRobot` 成功但写 Secret 失败时未回滚删除 Robot；② 宽限期内二次强制轮换覆盖 `AnnotationRobotPrevID` 导致更早的 `prevID` 永久孤儿；③ `maps.Copy` 不删除已移除的轮换注解键。 | ① Secret 写入失败时立即补偿调用 `DeleteRobot`；② 轮换前若已有未退休的 `prevID`，先同步退休或将其并入待清理列表；③ 托管注解改为全量替换受控前缀键，清除已移除注解。 |
| **B3** | `pkg/harbor/client.go:244-257,274-294` | **建库后打标失败导致永久 `Conflict`**：`createProject` 成功但 `setProjectOwnerLabel` 瞬态失败时，`Status.ProjectID` 未持久化，下次重试因无 owner 标签被永久判为 `ErrProjectConflict`。 | 建库返回 `201` 后立即在返回错误前携带已创建的 `ProjectID`（或在 `EnsureProject` 内部对打标执行短指数退避重试，失败则先将 `ProjectID` 写入 Status）。 |
| **B4** | `internal/controller/imagebuildtemplate_controller.go:107-166,236-247,267-276`、`cron.go:121-127` | **`ImageBuildTemplate` 重复创建、分片失效与死 Cron**：① 创建 `ImageBuild` 成功但 Status Patch 冲突，跨秒重试用 `now.Unix()+1` 创建重复构建；② `Owns(&ImageBuild{})` 缺 `shardPredicate`，分片模式下跨片重复调谐；③ `cron.go` 接受 `0 0 31 2 *` 静默永不调度，且 `dom`/`dow` 误用 `AND` 而非标准 Vixie `OR`。 | ① 构建名改用确定性调度槽位时间戳（`scheduledTime.Unix()`，保证幂等 `AlreadyExists` 去重）；② 为 `Owns(&ImageBuild{})` 挂载 `shardPredicate` + 终态转换 Predicate；③ 校验不可达日期并设置 `Ready=False(InvalidSchedule)`，修复 `dom`/`dow` 为标准 Vixie 语义。 |
| **B5** | `internal/controller/imagebuild_multiarch.go:113-118,187-190,228-232,245-250`、`pkg/imagebuild/index_job.go:60-68` | **多架构子 Job 5 处边界 Bug**：① 运行中子 Job 被删时静默重建而非报 `JobRemoved`；② Index Job 回退读取 `CredentialsSecretRef` 未 `TrimSpace` 且硬编码 `"imgbuild-registry"`；③ `MissingPlatformDigest` 未设 `CompletionTime` 且未清理其他运行中子 Job；④ `PlatformBuildFailed` 立即删 Job 导致无法看失败日志且吞错误；⑤ `PlatformTempRef` 临时 Tag 永不清理。 | ① 统一记录已创建子 Job 阶段，被外部删除时按单架构一致报 `JobRemoved`；② 复用 `naming.DefaultPushSecretName` 与 `strings.TrimSpace`；③ 失败路径补齐 `CompletionTime` 并统一取消其他运行中子 Job；④ 遵循 `retain-job` 与失败保留语义；⑤ `PushIndex` 成功后支持按 digest 引用（跳过临时 Tag 污染）或清理临时 Tag。 |
| **B6** | `pkg/imagebuild/job.go:581-584,1071-1073,1088` | **亚秒级 `spec.timeout` / `JobTTL` 截断为 `0`**：`500ms` 通过 `> 0` 校验后 `int64(d / time.Second)` 得 `0`，导致 K8s 拒绝或立即超时。 | `validateResourceCaps` 强制 `spec.timeout >= time.Second`，并在 `ActiveDeadlineSeconds` / `TTLSecondsAfterFinished` 计算时向上取整并确保下界 `>= 1`。 |
| **B7** | `pkg/harbor/policies.go:102,115-190,256-280`、`client.go:344,582-613` | **Harbor Policy 分页缺失与不可变规则只增不删**：`immutabletagrules` 与 `labels` 查询未分页（默认仅返回 10 条）；清空或删减 `spec.immutableTagPatterns` 不会删除 Harbor 中已有规则；`deleteRobotByName` 超过 100 页静默返回 `nil`。 | 全部分页接口统一显式传 `page_size=100` 并循环翻页至空页；实现不可变规则差集删除（含空列表清空）；`deleteRobotByName` 达页上限未找到时返回显式错误。 |
| **B8** | `pkg/metrics/build.go:40-46,81-89` | **僵尸指标 `imgbuild_active_builds`**：已注册但全代码库零调用，监控面板恒为空。 | 接入 B1 的 `concurrencyLimiter`，实时上报全局及按命名空间聚合的活跃构建 Gauge。 |

### 5.2 数据面 Bug（8 项）

| 编号 | 精准定位 | 现象与根因 | 修复方案 |
| :--- | :--- | :--- | :--- |
| **B9** | `pkg/executor/metastore.go:796-798,858-865` | **`BuildDiffLayer` 静默丢弃文件→目录替换与特殊权限位**：L796 未检查 `prev.IsDir` 且 `.Perm()` 掩码丢弃 `ModeSticky`/`ModeSetgid`/`ModeSetuid`；L859 `mergeSnapshotMeta` 在文件类型变更时错误继承旧 UID/GID/特殊位。 | L796 改为 `cur.IsDir && existed && prev.IsDir && fullModeFromFS(cur.Mode) == fullModeFromFS(prev.Mode)`；`mergeSnapshotMeta` 仅当 `cur` 与 `prev` 同文件类型时继承元数据。 |
| **B10** | `pkg/executor/layer_cache.go:114-145,224-300`、`executor.go:327,369-395` | **多阶段远端层缓存假命中与硬失败**：① `computeStageCacheKey` 未哈希上游 `COPY --from=<stage>` 摘要、`Labels`/`Annotations`/`SecretFiles`，上游变更仍误命中旧缓存；② `pushCacheManifest` 仅推最终镜像层却记录了所有中间阶段，下次构建解包中间阶段直接硬失败而非降级 Cache Miss；③ `reconstructCachedImage` 未校验 `len(rec.Layers) == len(cf.RootFS.DiffIDs)`。 | ① 缓存键纳入所有依赖上游阶段摘要、Labels/Annotations 与 Secret 元数据哈希；② 仅为实际已推送至 `cacheTo` 的阶段写入缓存索引（或按需推送中间阶段缓存镜像），且 `tryStageCacheHit` 解包/拉取异常时一律记录告警并安全降级为 Cache Miss；③ 重建镜像前强校验层数与 DiffID 匹配。 |
| **B11** | `pkg/executor/mounts.go:72-91` | **自定义 CA 覆盖系统 CA 破坏 `RUN` 公网 HTTPS**：将仅含内部 CA 的文件直接设为 `SSL_CERT_FILE`/`GIT_SSL_CAINFO`/`REQUESTS_CA_BUNDLE`，替换而非追加系统根证书库。 | 启动阶段将基础镜像/系统 CA Bundle 与自定义 `opts.CAFile` 合并生成组合 Bundle 文件后再挂载注入，兼顾内部仓库与公网包管理器。 |
| **B12** | `pkg/executor/dockerfile.go:254-277,425-457` | **`--target` 裁剪破坏数字 `COPY --from=<idx>` 且漏标 `RUN --mount=type=bind,from=`**：重排 `cp.Index` 后未重写数字 `--from` 引用；`markCopyFromReferences` 忽略 `RUN --mount=type=bind,from=<stage>` 导致前置阶段被误裁或未物化。 | 裁剪重编号时同步建立 `oldIdx -> newIdx` 映射表重写所有 `COPY --from` 与 `RUN --mount=from=` 数字引用；在 `markCopyFromReferences` 中同时扫描 `RUN` 的 `bind` mount `From` 字段。 |
| **B13** | `pkg/executor/mounts.go:270-341` | **`firstMissingDir` 与 `ResolveInRootfs` 软链路径不匹配**：前者词法遍历、后者解析软链（如 `/run -> /var/run`），导致挂载占位目录清理失败或误删。 | 基于 `ResolveInRootfs` 返回的规范路径创建并记录实际新建目录栈，卸载时按逆序精确清理。 |
| **B14** | `pkg/executor/registry.go:321-333` | **`RegistryClient.puller` 缓存首个调用的 `context.Context`**：首个 `ctx` 取消后，后续全部 `RemoteLayer` 调用永久失败。 | 初始化 `*remote.Puller` 时不绑定单次请求 `ctx`（仅传 Transport/Auth/UserAgent），由每次 `puller.Get(ref)` / `puller.Layer(digest)` 通过 `context` 控制生命周期（或按调用传入 `ctx`）。 |
| **B15** | `pkg/executor/registry.go:143`、`netguard.go:435`、`dockerfile.go:312-315`、`executor.go:945-951` | **4 处协议与构建语义缺陷**：① `isInsecure` 用 `strings.Cut(r, ":")` 破坏 IPv6 `[fd00::1]:5000`；② `noProxyMatches` 对 `example.com:8443` 误匹配无端口 `https://example.com`；③ `BUILDPLATFORM`/`BUILDARCH` 错填为目标平台而非宿主机 `runtime.GOOS/GOARCH`；④ `applyAddLocal` 单元素循环丢失多源判定。 | ① 统一使用 `net.SplitHostPort`；② 按 URL Scheme 推导默认端口（80/443）后严格比对端口；③ `BUILDOS`/`BUILDARCH`/`BUILDPLATFORM` 固定取 `runtime.GOOS`/`runtime.GOARCH`；④ 将 `multiSrc := len(allMatches) > 1` 显式传入 `copySourcesToSink`。 |
| **B16** | `pkg/executor/layer_cache.go:330-338`、`pkg/executor/layer_stream.go:171-178` | **PVC 缓存 FIFO 驱逐与 zstd 层不兼容**：① 按 `ModTime` 驱逐且读取不刷新时间戳，高频基础层反而最先被驱逐，且共享 RWX PVC 无锁并发写冲突；② `blobLayer.Uncompressed()` 写死 `pgzip.NewReader`，遇到 zstd 压缩层直接失败。 | ① 命中读缓存时异步节流 `Chtimes` 实现真 LRU，写文件采用临时文件 + `os.Rename` 原子替换避免 RWX 损坏；② 根据层 MediaType / 魔数（`0x1f 0x8b` vs `0x28 0xb5 0x2f 0xfd`）分派 `pgzip` 或 `zstd` 解压器。 |

---

## 6. 万倍性能、万倍资源优化与万倍规模演进架构

```mermaid
flowchart LR
  subgraph ControlPlane["控制面（O(1) 并发预占 + Active-Only 缓存 + 全分片）"]
    CR["ImageBuild CR"] --> Cache["Active-Only Informer<br/>终态出缓存 O(N_历史)->O(N_活跃)"]
    Cache --> Lim["内存原子并发预占器<br/>O(1) 替代全集群 JobList"]
    Lim --> Job["隔离 Job (<ns>-build)"]
    Job -->|终态回写 Status + 摘 Finalizer + GC Job| Done["零常驻内存 / 零冗余 APIReader"]
  end

  subgraph DataPlane["数据面（O(N) Diff + 零全量解压 Fast Path + 并行流式 I/O）"]
    Init1["clone / fetch-archive<br/>逐层校验 + os.OpenRoot"] --> Init2["build<br/>按需 Merged-usr 缓存 + 增量上下文哈希<br/>并发 pgzip 解压 + O(N) 增量 Diff"]
    Init2 -->|单遍流式 OCI Layout| Main["push<br/>单遍流式校验直传 + 并发 Blob/Index"]
  end

  Job --> Init1
```

### 6.1 数据面（Executor）：消除 $O(N^2)$ 与全量解压瓶颈

1. **消除 `collectDeletedPaths` $O(N^2)$ 复杂度（提升 $> 25,000\times$）**：
   - `pkg/executor/metastore.go:829-842` 中 `raw` 已按字典序排好，任一路径的祖先目录必定紧邻其前作为 `kept[len(kept)-1]`。将内层循环替换为单次 `strings.HasPrefix(p, last+"/")` 检查，50,000 文件删除从 $1.25 \times 10^9$ 次比对降至 $50,000$ 次。
2. **修复 `mergedUsrResolver` 全量基础层解压缺陷（Fast Path I/O 与耗时优化 $> 10,000\times$）**：
   - `pkg/executor/mergedusr.go:88-119` 不再一次性求全集（`lib32`/`libx32` 等 8 个候选），而是**仅查询当前 `COPY`/`ADD` 目标实际命中的顶层目录**（如仅查 `bin`），找到即刻提前终止；同时将 `(baseImageDigest -> topLevelSymlinks)` 持久化至节点/PVC 元数据缓存，命中时 `0 B` 下载、`< 1 ms` 完成解析。
3. **增量上下文哈希与目录脏追踪**：
   - `layer_cache.go:132-203` 仅为实际从构建上下文读取的 `COPY`/`ADD` 指令（排除 `COPY --from=<stage>`）按匹配源路径计算哈希，并按 Stage 生命周期复用文件 `(mtime, size) -> sha256` 缓存，消除多阶段重复全盘读盘。
   - `BuildDiffLayer` 仅对发生增删改的脏路径集合排序输出（替代每次 `RUN` 对全部 50k+ `post` 键排序）；`MetaStore.DeleteTree`/`ClearDir` 改用前缀有序索引或按父目录分桶，消除全表扫描。
4. **并发层拉取 + `pgzip` 并行解压 + `Push` 单遍流式上传**：
   - `UnpackImageToDir` 改为有界并发预取（如 4 并发下载 Blob 至管道/本地缓存）+ 按层序使用 `pgzip`/`zstd` 并行解压，降低大基础镜像冷启动耗时 $3\sim 6\times$。
   - `loadLayout`（`layout.go:392-394`）延迟校验：在 `remote.Write` 流式读取 Blob 上传时同步计算 SHA-256 并在 EOF 断言匹配，消除上传前的整层二次读盘；`PushIndex` 与 `loadRemoteCaches` 改用并发 goroutine 池拉取远端 Manifest。

### 6.2 控制面（Operator）：从 $O(N_{\text{历史总量}})$ 到 $O(N_{\text{并发活跃}})$

1. **终态 `ImageBuild` 零常驻内存（内存降低 $\ge 10,000\times$，支撑 $10^8+$ 历史构建）**：
   - 终态构建在完成 `Status` 回写与 `Job` 回收（且未设置 `retain-job`）后**立即摘除 Finalizer**，并移除 `imgbuild.scclabs.dev/active=true` 标签（或配置默认合理的 `--completed-build-ttl` 如 `24h`）；
   - Informer 仅缓存活跃构建（带 `active=true` 或未终态），千万级历史 `ImageBuild` CR 对算子内存占用恒为 **`0 B`**，算子重启全量 List 从数十分钟降至 `< 100 ms`。
2. **原子并发槽位预占 + 校验重排（热路径吞吐提升 $> 10,000\times$）**：
   - 使用 §5.1 B1 的内存原子 `concurrencyLimiter` 替代 `concurrencyLimitReached` 中的全集群 `JobList`（$O(N_{\text{jobs}}) \to O(1)$）；
   - 在 `reconcileBuild` 中将 `concurrencyLimiter.TryAcquire` 提前至 `pushSecretReady`/`sourceSecretReady`/`checkBuildSecrets` **之前**，排队中的构建 `0` 次非缓存 `APIReader.Get(Secret)`，彻底消除队列期的 API Server 风暴。
3. **全控制器分片与事件精准过滤（支撑 $10^6+$ 命名空间、$10^4+$ 并发构建）**：
   - `ImageBuildTemplateReconciler` 的 `Owns(&ImageBuild{})` 挂载 `shardPredicate` + 终态转换 Predicate，削减 $>90\%$ 无效调谐与 `pruneHistory` List；
   - `BuildNamespaceGCReconciler` 接入 `shardPredicate`，消除多副本重复 live `APIReader.Get` 与 `Delete`；
   - `ImageRegistry`（独立可选组件内）复用已缓存的 `namespaceMeta()` 替代全量 `corev1.Namespace` GET，合并重复 Secret 读取，并对 Harbor `auto_scan`/`retention`/`immutable` 改为先比对再写（无变更 `0` 次 PUT）。
4. **有界内存与 Prometheus 指标生命周期治理**：
   - 为 `r.oidcGroup` 增设 LRU 容量上限与 TTL（消除内存泄漏并支持配置漂移自愈）；
   - 在命名空间/资源删除事件中同步清理 `imgbuild_registry_*` 与 `imgbuild_active_builds` 对应标签序列，防止高基数时间序列在数万短生命周期命名空间下撑爆内存。

---

## 7. 分阶段实施路线图与全维度验证门禁

### 7.1 四阶段交付计划

| 阶段 | 核心目标 | 覆盖项与关键文件 |
| :--- | :--- | :--- |
| **Phase 1：安全止血与 P0 Bug 清零** | 修复全部 15 项安全漏洞（S1~S15）与 P0 正确性 Bug（B1~B3、B5、B6、B9~B14） | `pkg/executor/{metastore.go,mounts.go,archive.go,clone.go,dockerfile.go,executor.go,layer_cache.go,registry.go}`、`pkg/netguard/netguard.go`、`internal/controller/{imagebuild_controller.go,imagebuild_multiarch.go,networkpolicy.go,guard.go,registry_guard.go,imageregistry_controller.go}`、`pkg/imagebuild/job.go`、`pkg/harbor/{client.go,policies.go}` |
| **Phase 2：彻底解耦与架构极简化** | ① 清除 `workspace.scclabs.dev` 硬编码；② 进程/Chart 级解耦 Harbor `ImageRegistry`、移除 `PushSecretSameNamespace` 与 `provider.go` 遗留别名；③ 统一 `policyClient` 守卫、清理死代码与重复工具、拆分超大文件、修复 `Deployment` 滚动策略 | `charts/imgbuild/**`、`cmd/main.go`、`cmd/registry-controller/`（新增）、`pkg/naming/`、`pkg/registry/`、`internal/controller/{guard.go,registry_guard.go,imageregistry_controller.go,registry_autoprovision.go}`、`pkg/executor/*.go` |
| **Phase 3：万倍性能、资源与规模引擎升级** | ① 数据面：$O(N)$ `collectDeletedPaths`、按需 `mergedUsrResolver` + 元数据缓存、增量上下文哈希、并发拉取 + `pgzip`/`zstd` 并行解压、单遍流式上传校验、真 LRU PVC 缓存；② 控制面：Active-Only 终态出缓存、$O(1)$ 并发预占与校验重排、全控制器分片（Template/GC）、Harbor 幂等 diff 写、有界缓存与指标回收；③ 修复剩余 Bug（B4、B7、B8、B15、B16） | `pkg/executor/{metastore.go,mergedusr.go,layer_cache.go,layer_stream.go,layout.go,index.go}`、`internal/controller/{cache.go,imagebuild_controller.go,imagebuildtemplate_controller.go,namespace_gc.go,cron.go}`、`pkg/metrics/*.go` |
| **Phase 4：接口/文档 100% 对齐与全量压测验收** | ① 修复 CRD Schema（D4/D5）并运行 `make manifests generate`；② 全面更新 `README.md`、`AGENTS.md`、`docs/{architecture,crd,deployment,development}.md`，删除过时历史规划文档；③ 扩展 CLI/Helm/文档一致性单测，补全安全红队/Fuzz/百万规模基准测试，并在 `bz1-dev1` 集群完成全链路 E2E 验收 | `api/v1alpha1/*.go`、`README.md`、`AGENTS.md`、`docs/*.md`、`cmd/main_test.go`、`cmd/kubectl-imgbuild/main.go`、`*_test.go`、`*_bench_test.go` |

### 7.2 全维度强制验收门禁

每一阶段合入 `main` 前必须 100% 通过以下校验：

1. **生成物、规范与 Helm 门禁**：
   ```bash
   make manifests generate && make verify-manifests
   make lint
   make helm-lint && make helm-template
   go test -race ./...
   ```
2. **安全红队自动化回归套件（必须 100% 拦截）**：
   - `TestSecurity_WhiteoutParentTraversalBlocked`：构造 `.wh...` / `.wh..` Tar 层，断言拒绝且 `rootfs` 及其上级目录完好无损。
   - `TestSecurity_BindMountSymlinkEscapeAndROEnforced`：构造上下文软链指向拉取凭据目录 + `RUN --mount=type=bind,ro` 写操作，断言软链逃逸被拦截且源上下文零修改。
   - `TestSecurity_ArchiveChainedSymlinkZipSlipBlocked`：构造两级软链 Tar 归档，断言无法写入 `dest` 外任意路径。
   - `TestSecurity_HarborCrossTenantAdoptAndSecretForgeryBlocked`：租户尝试 `spec.project=<victim>` + `allowAdopt` 或伪造本命名空间 Secret 标签，断言 100% 拒绝且受害者 Robot/策略零变更。
   - `TestSecurity_ProxySSRFAndNestedSubmoduleAskpassBlocked`：代理模式下解析至 `169.254.169.254` / `10.0.0.1` 被拦截；嵌套恶意 Submodule 被阻断且 `GIT_ASKPASS` 不向非主仓库域名输出凭据。
   - `TestSecurity_AllowedBaseImagePrefixesCopyFromAndBoundary`：`COPY --from=evil.reg/x`、`RUN --mount=from=evil.reg/x` 与前缀混淆 `gcr.io/org-evil/x` 全部被拦截。
   - `TestSecurity_NetworkPolicyBlocksClusterPodCIDRsAndResourceWhitelist`：断言默认 `NetworkPolicy` 阻断 RFC1918/Pod 网段；断言 `spec.resources` 拒绝 `nvidia.com/gpu` 等非白名单扩展资源。
3. **Bug 回归与 Fuzz 门禁**：
   - 专项单测覆盖：32 并发 Worker 不突破 `MaxConcurrentBuilds`、文件→目录替换与 `chmod +t/g+s` 进 diff 层、多阶段远端缓存上游变更失效与中间层缺失安全降级、`--target` 裁剪重写数字 `--from`、亚秒级 `timeout` 校验、标准 Vixie Cron `OR` 语义与非法日期报错、自定义 CA 合并后公网+内网 HTTPS 双通。
   - 持续运行 `FuzzPlanDockerfile`、`FuzzSandboxGlob`、`FuzzUnpackLayerTar`、`FuzzExtractArchive`、`FuzzParseCron`。
4. **万倍性能 / 资源 / 规模基准门禁（`go test -bench=. -benchmem`）**：
   - `BenchmarkCollectDeletedPaths_50k`：耗时 `< 1 ms`，比对次数 $O(N)$（相比 $O(N^2)$ 基线提速 **$\ge 10,000\times$**）。
   - `BenchmarkFastPathMergedUsr_1GiBBase`：基础层解压字节 **`0 B`**，耗时 `< 5 ms`（提速 **$\ge 10,000\times$**）。
   - `BenchmarkConcurrencyLimiter_10kActive`：单次预占/释放 `< 200 ns`，**`0` 次 `JobList`**。
   - `BenchmarkActiveOnlyCache_1MTerminal`：百万历史终态 CR 场景下活跃缓存常驻对象数仅等于并发活跃数（内存降低 **$\ge 10,000\times$**）。
5. **`bz1-dev1` 开发集群实装 E2E 验收**：
   - 在 `bz1-dev1` 部署验证：核心无 Harbor 模式最小权限运行、`restricted` PSS 强隔离、默认 NetworkPolicy 实测阻断横向访问其他命名空间 Pod、多架构构建、归档构建、远端层缓存命中/降级、终态自动 GC 与 `kubectl-imgbuild` 全流程 100% 通过。

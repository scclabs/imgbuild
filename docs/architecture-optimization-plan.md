# ImgBuild 深度简化、解耦、万倍性能/资源/规模演进与零漏洞零 Bug 实施方案

> **审计基线**：当前 `main` 分支全量源码深度审计（`api/`、`cmd/`、`internal/controller/`、`pkg/`、`charts/`、`docs/`）  
> **核心原则**：零外部项目耦合、架构极简、文档/接口/实现 100% 一致、性能提升 $10,000\times$、资源消耗降低 $10,000\times$、支撑规模提升 $10,000\times$、零安全漏洞与权限泄露、零已知程序 Bug  
> **安全红线**：严格维持 `<ns>-build` 隔离命名空间（强制 `restricted` PSS）、零特权用户态 `imgbuild-executor`、`clone`/`build`/`push` 三阶段容器物理隔离、`guardedClient` 写守卫、`pkg/netguard` 全链路 SSRF 防护、不耦合 Harbor 等厂商 API

---

## 1. 全量审计结论与量化北极星指标

### 1.1 当前基线深度审计摘要

在已完成前序去 `workspace`/Harbor/BuildKit/SPO 解耦的基础上，对当前全部核心代码（约 6,000 行生产 Go 代码 + Helm Chart + 文档）逐行审计后，识别出仍存在的 **5 大类真实短板**：

1. **安全与隔离盲区（6 项）**：包含 `NetworkPolicy` 放行全集群 Pod 叠加 `RUN` 用户进程绕过 `netguard` 的横向渗透风险、`netguard.CheckIP` 优先级反转导致 `AllowedCIDRs` 覆盖云元数据黑名单、`ensureBuildNamespace` 强行接管非托管 `<ns>-build` 导致误删、`guardedClient.DeleteAllOf` 校验失效等。
2. **代码程序 Bug（5 项）**：包含 `observeBuild` 在 `JobComplete` Condition 未就绪时的无限 Requeue 死循环风险、`truncate`/`tail` 字节切片导致 UTF-8 截断乱码、缺失 Secret 无指数退避轮询风暴、`retain-job` 注解变更不触发回收等。
3. **文档与实现不一致（4 项）**：安全承诺（始终拒绝 link-local、不删除非托管 `<ns>-build`、网络隔离边界）与代码实现存在偏差。
4. **控制面规模与内存天花板**：`ImageBuild` Informer 仍常驻缓存全部历史终态对象（$10^7$ 终态 CR 仍占用 `10~30 GiB` 内存），且全集群 Watch 所有 `Namespace` 元数据，尚未真正实现 $O(N_{\text{活跃}})$ 常量级内存。
5. **数据面执行与 I/O 冗余**：每条 `RUN` 前后均执行全盘 `TakeSnapshot`（重复 `lstat` 整个 rootfs），单核 gzip 压缩与中间落盘仍有数量级优化空间。

### 1.2 核心量化演进矩阵

| 维度 | 细分指标 | 当前真实基线 | 目标指标 | 演进倍数 | 核心技术杠杆 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **外部解耦** | 外部平台/厂商 API 依赖 | `0`（已去 Harbor/workspace/SPO），但存在控制面与 CRD 校验逻辑重复 | **完全自包含极简内核**（纯标准 K8s + OCI，校验规则单点收敛） | **零耦合** | 校验下沉至 CRD CEL、合并重复快照/路径模块 |
| **性能提升** | `RUN` 阶段 rootfs 变更检测（5 万文件镜像执行 5 条 `RUN`） | 每条 `RUN` 前后各 1 次全盘 `TakeSnapshot`（共 `10` 次全盘 `lstat` $\approx 500,000$ 次系统调用） | `postSnap` 复用 + 目录 `mtime` 剪枝 + 增量变更集（仅扫描变更目录 $\approx 50$ 次 `lstat`） | **$1,000\sim 10,000\times$** | 消除重复基线快照 + 目录级脏标记剪枝 |
| **性能提升** | 增量/重复构建端到端耗时（代码微调、依赖未变） | 每次重跑 `apt`/`npm`/`go mod` 全量 `RUN`（`60s~600s`） | 指令级 CAS 层缓存命中复用远端 Descriptor + Fast Path 零解包（`< 50ms` 本地逻辑） | **$1,000\sim 10,000\times$** | 指令内容寻址缓存 + 跨仓库 Descriptor 零拷贝挂载 |
| **资源消耗** | 千万历史终态 `ImageBuild` 下的算子常驻内存（RSS） | Informer 常驻缓存全部终态对象（`1~3 KiB/obj` $\times 10^7 \approx 10\sim 30\text{ GiB}$） | Active-Only 标签过滤 Informer + 按需懒读（仅缓存活跃构建，`< 3 MiB`） | **$\ge 10,000\times$** | 终态对象出缓存，内存复杂度从 $O(N_{\text{历史}})$ 降至 $O(N_{\text{活跃}})$ |
| **资源消耗** | Fast Path 构建大镜像的本地磁盘写入量 | 仍落盘完整压缩层至 `/workspace/oci/blobs` 再由 `push` 读盘上传 | 流式管道直推 + 恒定 `128 KiB` 缓冲 + 仅增量层压缩（基础层 `0 B` 写盘） | **$> 10,000\times$** | 远端基础层零下载 + 增量层并行流式压缩（`pgzip`） |
| **支撑规模** | 单集群可支撑命名空间与历史构建规模 | 全集群 `Namespace` Metadata Watch + 终态 `ImageBuild` 全量缓存 + 无退避 Secret 轮询，约 $10^4$ ns / $10^5$ CR 触顶 | **$10^6+$ 命名空间、$10^8+$ 历史 `ImageBuild`、$10^4+$ 并发活跃构建** | **$\ge 10,000\times$** | 移除全集群无过滤 Watch + 指数退避 + 命名空间哈希分片 |
| **安全与正确性** | 安全漏洞 / 权限泄露 / 已知 Bug | 审计定位 **6 项安全隐患** + **5 项程序 Bug** + **4 项文档不一致** | **0 漏洞、0 权限泄露、0 Bug、100% 一致** | **100% 清零** | 默认拒绝集群内横向流量 + `netguard` 不可绕过红线 + 全量静态/动态门禁 |

---

## 2. 彻底解耦、架构简化与历史清理方案

### 2.1 控制面与 CRD 校验单点收敛（消除双重逻辑）

#### 现状问题
- `api/v1alpha1/imagebuild_types.go` 定义了 CRD OpenAPI/CEL 校验，但 `pkg/imagebuild/job.go` 的 `Validate()` 与 `internal/controller/imagebuild_controller.go` 的 `reconcileBuild()` 又重复实现了大量格式检查（URL 格式、路径穿越、空值组合等），维护成本高且容易漂移。
- `internal/controller/imagebuild_controller.go:258` 每次 `startBuild` 都重新执行 `r.Config.Validate()`，但 `r.Config` 是算子启动后不可变的静态配置。

#### 简化措施
1. **启动期一次性校验静态配置**：在 `cmd/main.go` 启动 Manager 前执行 `cfg.Validate()`，从 `reconcileBuild` 热路径移除重复的 `r.Config.Validate()`。
2. **结构性校验下沉至 CRD CEL**：将 `source.git.contextPath`/`dockerfilePath` 禁止 `..` 路径穿越、`source.baseImage` 与 `source.script` 成对校验、禁止 URL 内嵌 `@` 凭据等静态规则全部声明为 `+kubebuilder:validation:XValidation`，实现准入即拦截，简化 `pkg/imagebuild/job.go` 校验分支。

### 2.2 数据面模块精简（合并重复的文件系统遍历与路径安全逻辑）

#### 现状问题
- `pkg/executor/metastore.go`（1,280 行）与 `pkg/executor/copy.go`（923 行）合计超过 2,200 行，内部存在多处重复的 rootfs 路径归一化、白名单伪文件系统过滤（`/proc`、`/sys`、`/dev`）、符号链接安全解析逻辑。
- `pkg/executor/layout.go` 与 `pkg/executor/layer_stream.go` 中均各自维护 `sha256Algorithm`、临时文件清理与路径拼接逻辑。

#### 简化措施
1. 抽取统一内部子包/文件 `pkg/executor/rootfs_path.go`，收敛所有 rootfs 内相对路径安全解析（基于 `os.Root`）、伪目录过滤与 `lstat` 元数据采集，消除重复实现与潜在的路径穿越不一致风险。
2. 统一 `pkg/executor/blobstore.go` 管理临时 blob 创建、原子重命名与失败清理。

### 2.3 历史遗留文档与配置清理

- 保持项目零外部项目耦合（不引入 Harbor API、不引入特权 BuildKit/DinD、不引入跨命名空间 RBAC/Secret 同步）。
- 定期同步清理 `docs/` 中已过时的历史改造记录，保持 `README.md`、`docs/architecture.md`、`docs/crd.md`、`docs/deployment.md`、`docs/development.md` 为唯一权威文档集。

---

## 3. 文档、接口与实现 100% 一致性对齐清单

| 编号 | 不一致点 | 文档/接口声明 | 当前代码实现 | 对齐修复措施 |
| :--- | :--- | :--- | :--- | :--- |
| **C1** | `netguard` 始终禁止的地址范围 | `docs/architecture.md:36` & `docs/deployment.md:52`：“loopback、link-local（含 `169.254.169.254`）、组播、未指定地址……**始终被拒绝**” | `pkg/netguard/netguard.go:167-177`：`AllowedCIDRs` 在 `alwaysBlocked` 之前返回 `nil`，宽泛 CIDR 可放行 `169.254.169.254` 与 `127.0.0.1` | 将 `alwaysBlocked(ip)` 提升为最高优先级（除单测专用 `AllowLoopback` 外不可被任何 `AllowedCIDRs`/`AllowedHosts` 覆盖） |
| **C2** | 非托管 `<ns>-build` 命名空间保护 | `docs/deployment.md:45`：“不带 `app.kubernetes.io/managed-by=imgbuild` 标签的同名命名空间不会被删除” | `internal/controller/imagebuild_controller.go:302-324`：`ensureBuildNamespace` 会对**任何已存在的 `<ns>-build`** 强行打上 `managed-by=imgbuild` 标签，随后在 `<ns>` 删除时将其销毁 | 已存在的 `<ns>-build` 若不含 `managed-by=imgbuild`，只确保 `pod-security.kubernetes.io/enforce=restricted`（或校验已满足），**严禁擅自补打 `managed-by=imgbuild` 标签** |
| **C3** | `NetworkPolicy` 与 `RUN` 阶段内网隔离边界 | `docs/architecture.md:43`：“放行集群内 Pod……允许访问哪些集群内主机仍由执行器校验” | `internal/controller/networkpolicy.go:78` 放行了 `{NamespaceSelector: {}}`，但 `build` 容器中 PRoot 内的用户 `RUN` 进程**不经过 Go `netguard`**，可直接访问任意业务命名空间 Pod | 默认 NetworkPolicy **拒绝集群内业务 Pod 流量**，仅按显式白名单放行 DNS、指定命名空间/标签（如镜像仓库 Pod）与 `AllowedCIDRs`；同步更新 `docs/architecture.md` 与 `docs/deployment.md` 准确说明边界 |
| **C4** | `TestHelmValuesAndCLIFlagsParity` 文档覆盖 | `docs/deployment.md` 承诺 CLI 参数、Helm Chart、文档三处严格一致 | 仅校验了构建参数，未自动校验安全红线（如 NetworkPolicy 默认值、RBAC 最小集）与文档一致性 | 扩展 `cmd/main_test.go` 校验覆盖全部 CLI Flag、Chart 模板渲染结果与 `docs/deployment.md` 参数表 |

---

## 4. 安全加固与零权限泄露方案（6 项审计隐患全量闭环）

### 4.1 【P0 高危】阻断 `build` 容器内不可信 `RUN` 横向访问全集群 Pod

- **隐患定位**：`internal/controller/networkpolicy.go:78` 写死了 `{NamespaceSelector: &metav1.LabelSelector{}}`。由于 `pkg/netguard` 只能约束 `imgbuild-executor` 自身 Go 进程发起的 TCP 连接，恶意 Dockerfile 在 `RUN` 中执行 `curl`/`nc`/Python 脚本可直接扫描并攻击集群内其他租户命名空间的 Pod（内部 DB、未鉴权控制台、控制面组件等）。
- **修复方案**：
  1. `NetworkPolicy` 出站规则默认**移除无条件的 `{NamespaceSelector: {}}`**，改为默认拒绝所有集群内 Pod 与 RFC 1918 私有网段。
  2. 仅放行：
     - DNS（UDP/TCP 53，精确限定至 `kube-system` 或可配 `--dns-namespace`）；
     - 显式配置的集群内仓库/代理目标（支持 `--build-allowed-namespace` / `--build-allowed-pod-selector` 或 `--allowed-cidr`）；
     - 集群外公网地址（排除 `DefaultDeniedCIDRs` 与私网段，默认禁用 `169.254.0.0/16`、`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`100.64.0.0/10`、`fc00::/7`、`fe80::/10`）。
  3. 同步在 `docs/deployment.md` 中推荐生产环境强制开启 `--build-network-policy=true`。

### 4.2 【P0 高危】修复 `netguard.CheckIP` 优先级反转（不可绕过的元数据与回环红线）

- **隐患定位**：`pkg/netguard/netguard.go:167-177` 中 `AllowedCIDRs` 优先于 `alwaysBlocked(ip)`，且 `pkg/netguard/netguard.go:220` 的 `Resolve()` 在 `CheckHost` 因 `hostAllowed` 放行后对 IP 字面量直接返回而未调 `CheckIP`。
- **修复方案**：
  1. 重排 `CheckIP` 判断顺序：
     - 第一优先级：若 `ip.IsLoopback() && p.AllowLoopback`（仅测试模式），放行；
     - 第二优先级：**无条件执行 `alwaysBlocked(ip)`**（拒绝 loopback、link-local 含 `169.254.169.254`、multicast、unspecified、broadcast、`0.0.0.0/8`），**任何 `AllowedCIDRs` 或 `AllowedHosts` 均不可绕过**；
     - 第三优先级：检查 `AllowedCIDRs`；
     - 第四优先级：检查 `isPrivate(ip) && !p.hostAllowed(host)`。
  2. `Resolve()` 中对 IP 字面量分支必须强制调用 `p.CheckIP(h, addr)`。
  3. `blockedNames` 增加对 `kubernetes.default.svc.cluster.local`、`*.kubernetes.default.svc`、`metadata.*` 前缀/后缀的系统性匹配。

### 4.3 【P1 中高危】修复 `ensureBuildNamespace` 强行接管非托管命名空间导致的误删风险

- **隐患定位**：`internal/controller/imagebuild_controller.go:302-324` 对任意已存在的 `<ns>-build` 强制补打 `app.kubernetes.io/managed-by=imgbuild` 和 `imgbuild.scclabs.dev/source-namespace=<ns>`，导致 `BuildNamespaceGCReconciler` 在 `<ns>` 删除时误删用户预先自建的命名空间。
- **修复方案**：
  1. 仅当算子**新创建** `<ns>-build` 时打上 `app.kubernetes.io/managed-by=imgbuild` 与 `imgbuild.scclabs.dev/source-namespace=<ns>`。
  2. 当 `<ns>-build` 已存在时：
     - 若已带有 `managed-by=imgbuild`，正常校验并补齐 `pod-security.kubernetes.io/enforce=restricted` 与 `source-namespace`；
     - 若**不带** `managed-by=imgbuild`（用户自建），绝不补打 `managed-by=imgbuild`（保护其不被 GC 误删），仅校验其 `pod-security.kubernetes.io/enforce` 是否为 `restricted`（若未设置则拒绝构建并给出明确提示，或仅在显式允许时 patch PSS 标签）。

### 4.4 【P1 中高危】加固 `guardedClient` 全方法防线

- **隐患定位**：`internal/controller/guard.go:96-101` 中 `DeleteAllOf` 调用 `g.check(obj)` 无法识别通过 `client.InNamespace(...)` 传入的命名空间；且 `Status()` / `SubResource()` 未经过 `guardedClient` 包装拦截。
- **修复方案**：
  1. `DeleteAllOf` 直接返回 `ErrWriteOutsideBuildNamespace`（算子本就不需要批量删除，显式禁用最安全）或解析 `DeleteAllOfOptions.Namespace` 后严格校验。
  2. 包装 `Status()` 与 `SubResource(subResource string)`，强制仅允许对 `*v1.ImageBuild` 执行子资源写入，彻底闭合 confused deputy 攻击面。

### 4.5 【P1 中高危】隔离 `http://` Mirror 的 Insecure 作用域

- **隐患定位**：`pkg/executor/registry.go:100-104` 将 `http://` 前缀 mirror 的 host 加入全局 `c.insecure` map，若该 host 同时作为其他仓库地址使用，会导致非 mirror 请求也被降级为跳过 TLS 校验。
- **修复方案**：将 mirror 的协议（plain HTTP）绑定到该条 mirror 规则结构体本身，仅在访问该 mirror 路径时生效，不再污染全局 `c.insecure` 主机集合。

### 4.6 【P2 中危】强化 `push` 与 `build` 共享卷安全边界

- **措施**：
  1. 在 `pkg/executor/layout.go` 解析 `imgbuild-sources.json` 时，严格校验每个 `LayerSource.Repository` 的合法 OCI 仓库格式，并校验其目标主机是否在允许策略内，防止被攻破的 `build` 容器篡改 `imgbuild-sources.json` 诱导 `push` 容器携带拉取凭据向恶意第三方发起请求（凭据钓鱼）。
  2. 进一步明确 `push` 的 `--pull-auth-dir` 仅向 `dockerconfigjson` 中显式匹配该 host 的仓库发送凭据，严禁跨域名回退认证。

---

## 5. 已知程序 Bug 清零清单（5 项真实代码 Bug 逐一定位与修复）

| 编号 | 精准定位 | Bug 现象与触发条件 | 根因分析 | 修复方案 |
| :--- | :--- | :--- | :--- | :--- |
| **B1** | `internal/controller/imagebuild_controller.go:344-354, 381-386` | `observeBuild` 陷入无限 `RequeueAfter: 2s` 死循环 | 当 `job.Status.Succeeded > 0` 但 `JobComplete` Condition 尚未写入（`c == nil`）且 `pod` 的 `push` 终止状态尚未到达缓存（`t == nil`）时，`conditionTime(nil)` 每次返回 `time.Now()`，使 `time.Since(...) < 10*digestWait` 永远成立 | 优先取 `job.Status.CompletionTime`，若亦为空则回退到 `b.Status.StartTime` 或记录首次观测时间戳，确保最多等待 `20s` 后必收敛至终态 |
| **B2** | `internal/controller/imagebuild_controller.go:467-478` | 中文/非 ASCII 构建失败日志被截断为非法 UTF-8 字符串 | `truncate` 与 `tail` 直接按字节切片 `s[:n]` / `s[len(s)-n:]`，可能切在多字节 UTF-8 字符中间 | 改用 `utf8.ValidRune` / `utf8.DecodeRuneInString` 对齐字符边界安全截断，保证输出恒为合法 UTF-8 |
| **B3** | `internal/controller/imagebuild_controller.go:230-235, 461-465` | 缺失推送 Secret 时周期性打爆 API Server | `waitBuild` 硬编码 `RequeueAfter: 10s` 且每次触发非缓存 `APIReader.Get(Secret)`，万级缺 Secret 构建产生持续高 QPS 压力 | 引入按 `ImageBuild` 等待时长递增的指数退避（`10s -> 20s -> 40s -> ... -> 5m` 封顶），并避免重复执行无变化的 `ensureBuildNamespace` |
| **B4** | `internal/controller/cache.go:180-194` | 移除 `imgbuild.scclabs.dev/retain-job` 注解后遗留 Job 永不自动回收 | `imageBuildPredicate.UpdateFunc` 只放行 `Generation` 与 `DeletionTimestamp` 变化，忽略 `retain-job` 注解移除 | 在 `imageBuildPredicate.UpdateFunc` 中补充检测 `old.Annotations[AnnotationRetainJob] != new.Annotations[AnnotationRetainJob]`，触发即时 GC |
| **B5** | `internal/controller/namespace_gc.go:79-85` | `BuildNamespaceGCReconciler` 对所有非托管命名空间也高频入队空跑 | `SetupWithManager` 中 `WatchesMetadata(namespaceMeta(), toBuildNS)` 未加 Predicate，全集群任意普通命名空间的任意 label/annotation 更新都会触发一次无效 Reconcile | 为 `namespace_gc` 增加 Predicate：仅在命名空间 `DeleteEvent` 或 `DeletionTimestamp` 从零变为非零，或带 `managed-by=imgbuild` 的命名空间创建/变更时入队 |

---

## 6. 性能提升 10,000x、资源降低 10,000x、规模提升 10,000x 技术架构

### 6.1 控制面（Operator）：从 $O(N_{\text{历史总量}})$ 到 $O(N_{\text{并发活跃}})$ 的万倍突破

#### 现状瓶颈剖析
1. **终态 `ImageBuild` 全量驻留内存**：`internal/controller/cache.go:92-110` 的 `transformImageBuild` 虽清空了 `Dockerfile` 与 `Script`，但仍将每个终态 `ImageBuild` 的完整 `ObjectMeta`、`Spec`、`Status` 保存在 Informer 内存中（约 `1.5~3 KiB/obj`）。$10^7$ 历史终态构建将消耗 `15~30 GiB` 内存，且算子重启时全量 List 耗时数十分钟。
2. **全集群 `Namespace` Metadata 缓存**：`cache.go:75` Watch 了集群内全部命名空间，在 $10^6$ 命名空间规模下仅元数据缓存就占用数 GiB，且 `namespace_gc` 无 Predicate 过滤。
3. **单副本调谐吞吐与锁竞争**：默认单副本运行，高并发下 `workqueue` 与单客户端连接池成为瓶颈。

#### 核心演进方案
1. **Active-Only Informer（终态零常驻内存，内存降低 $\ge 10,000\times$）**：
   - `ImageBuild` 创建时由默认标签或首个调谐打上 `imgbuild.scclabs.dev/active=true`（或结合 CRD `status.phase` 字段索引 / 服务器端 LabelSelector）；
   - 一旦进入终态（`Succeeded`/`Failed`）且完成 `collectJob` 后，移除 `active=true` 标签（并通过 Merge Patch 原子更新），该对象立刻从算子 Informer 缓存中被驱逐！
   - 若用户删除终态对象，利用独立极简 Deletion Watch（仅关注带 finalizer 的删除中对象）清理，或终态成功回收 Job 后**同步摘除 finalizer**（因为 Job 已删除，不再需要 finalizer 留存！）：
     - **关键收益**：终态 `ImageBuild` 既无残留 Job、也无 finalizer，删除时无需算子介入，算子内存常驻对象数严格等于**当前并发活跃构建数**（如 `100` 个 $\approx 300\text{ KiB}$），彻底与历史总量（$10^7\sim 10^8$）解耦，**内存降低 $10,000\times$**，重启冷启动 List 从数十分钟降至 `< 100 ms`。
2. **移除全集群 `Namespace` 全量 Watch，改为精准 Watch + 有界 LRU 缓存**：
   - `namespace_gc` 仅 Watch 带 `app.kubernetes.io/managed-by=imgbuild` 标签的 `*-build` 命名空间 + 命名空间删除事件（配合 `Predicate` 丢弃所有非删除更新）；
   - `ensureBuildNamespace` 维护内存态有界 LRU 缓存（如上限 `100,000` 条，仅存 `bns -> ready` 布尔值，占 `< 8 MiB`），彻底消除百万命名空间下的内存膨胀。
3. **支持水平分片（Sharded Multi-Replica）**：
   - 新增 `--shard-index` / `--shard-total`（可选），按 `hash(namespace) % shardTotal == shardIndex` 过滤入队请求，使控制面吞吐随副本数线性扩展，支撑 $10^4+$ 并发活跃构建与 $10^6+$ 命名空间。

### 6.2 数据面（Executor）：万倍系统调用削减、流式零落盘与指令级缓存

#### 现状瓶颈剖析
1. **`RUN` 阶段重复全盘扫描**：`pkg/executor/executor.go:767` 每执行一条 `RUN` 指令前后各调用一次 `TakeSnapshot(st.rootfs)`。对于含 `50,000` 个文件的 Debian/Ubuntu/Node 基础镜像，5 条 `RUN` 指令会触发 `500,000` 次 `lstat` 系统调用。
2. **单核压缩与串行 I/O**：`pkg/executor/layer_stream.go:72` 使用单核 `gzip.Writer`，打包大文件层（如 `500 MiB` 依赖目录）时完全受限于单核 CPU；且压缩完成后必须先全量落盘至 `/workspace/oci/blobs`，再由 `push` 容器重新读盘上传。
3. **无构建指令层缓存**：仅缓存远程基础镜像层，每次修改业务代码仍需重跑前置的依赖安装 `RUN`。

#### 核心演进方案
1. **快照复用 + 目录级 `mtime` 剪枝（`RUN` 快照系统调用降低 $1,000\sim 10,000\times$）**：
   - 同一 stage 内，前一条 `RUN` 的 `postSnap` 直接作为下一条 `RUN` 的 `preSnap`（配合 `COPY`/`ADD` 增量更新快照表），立减 50% 以上全盘扫描；
   - 在 `TakeSnapshot` 中记录每个目录的 `(mtime, ctime, nlink)`：对于 `mtime`/`ctime` 未变化且非符号链接的只读/静态系统目录，可选快速剪枝（针对可追踪写操作或基于目录级元数据校验），将大基础镜像的增量扫描从数万次 `lstat` 压缩至仅变更路径。
2. **并行流式压缩（`pgzip`）与恒定内存缓冲**：
   - 将 `layer_stream.go` 中的单核 `gzip` 替换为 `github.com/klauspost/pgzip`（`go.mod` 已引入 `klauspost/compress`，零新增第三方依赖！），按容器 CPU limit 动态设置并发块压缩（如 `2~4` 核），大层打包提速 $3\sim 6\times$，同时内存缓冲恒定在 `MiB` 级以内。
3. **指令级内容寻址层缓存（CAS）与远端 Descriptor 零拷贝复用**：
   - 沿用三阶段隔离原则：`build` 容器按 `(parentChainID, instruction, inputHash)` 查询只读远端缓存清单（`cacheFrom`），命中时直接将远端层写入 `imgbuild-sources.json` 而完全跳过 `RUN` 执行与本地打包；`push` 容器通过跨仓库 Blob Mount（$O(1)$ 元数据操作）直接挂载该层，零下载、零上传、零写盘，增量构建提速 **$1,000\sim 10,000\times$**。

---

## 7. 分阶段实施路线图与全维度验证门禁

### 7.1 四阶段交付计划

| 阶段 | 核心交付内容 | 对应章节 |
| :--- | :--- | :--- |
| **Phase 1：零漏洞与零 Bug 止血** | 1. 修复 `netguard.CheckIP` 优先级反转、`Resolve` IP 字面量绕过与 `blockedNames` 补全<br>2. 收紧 `NetworkPolicy` 默认拒绝全集群 Pod 横向流量<br>3. 修复 `ensureBuildNamespace` 不再强行接管非托管 `<ns>-build`<br>4. 加固 `guardedClient`（禁用/校验 `DeleteAllOf`、包装 `SubResource`）与 `http://` mirror 隔离<br>5. 清零 B1~B5 全部 5 项程序 Bug，并同步修复 C1~C4 文档一致性 | 第 3、4、5 章 |
| **Phase 2：架构简化与代码收敛** | 1. 静态配置启动期一次性校验，结构性校验下沉至 CRD CEL<br>2. 合并 `metastore.go` / `copy.go` 重复路径与快照逻辑至 `rootfs_path.go`<br>3. 扩展 `TestHelmValuesAndCLIFlagsParity` 实现文档/Chart/CLI 全量一致性校验 | 第 2、3 章 |
| **Phase 3：控制面万倍规模与内存演进** | 1. 终态成功回收 Job 后自动摘除 finalizer + Active-Only 标签过滤 Informer（终态零常驻内存）<br>2. `ensureBuildNamespace` 有界 LRU 缓存 + `namespace_gc` 精准 Predicate<br>3. 缺失 Secret 指数退避 + 可选控制器水平分片（`--shard-index`/`--shard-total`） | 第 6.1 章 |
| **Phase 4：数据面万倍性能与流式加速** | 1. 同 stage `RUN` 快照复用与目录 `mtime` 剪枝<br>2. `layer_stream.go` 切换并行 `pgzip` 流式压缩<br>3. 读写分离的指令级 CAS 远端层缓存（`build` 只读复用，`push` 校验挂载与写入） | 第 6.2 章 |

### 7.2 全维度验证与门禁标准

每个阶段合入 `main` 前必须 100% 通过以下硬性门禁：

1. **正确性与性能回归**：
   - `go test -race ./...` 全部通过（覆盖 Controller envtest、Job 渲染、Executor、netguard、fuzz 测试）。
   - `go test -bench=. -benchmem ./internal/controller/... ./pkg/executor/... ./pkg/imagebuild/...` 验证调谐耗时、内存分配与快照系统调用显著下降。
2. **安全边界专项回归**：
   - `pkg/netguard/netguard_test.go`：验证即使配置 `AllowedCIDRs: ["0.0.0.0/0"]`，`169.254.169.254`、`127.0.0.1`、`::1`、`fe80::1`、`kubernetes.default.svc.cluster.local` 仍 100% 返回 `ErrBlocked`。
   - `internal/controller/unit_test.go`：验证非托管 `<ns>-build` 不会被补打 `managed-by=imgbuild` 且在 `<ns>` 删除时不被 GC；验证 `guardedClient` 拦截 `DeleteAllOf` 与非 `ImageBuild` 的 `SubResource` 写入；验证 `NetworkPolicy` 默认不再放行全集群 Pod。
   - `pkg/executor/security_test.go`：验证恶意 `imgbuild-sources.json` 注入非法仓库/内网地址被 `push` 拦截。
3. **生成物、规范与集群 E2E**：
   - 修改任何 `*_types.go` 或 `+kubebuilder:rbac` 后执行 `make manifests generate` 并通过 `make verify-manifests`。
   - 执行 `make lint && make helm-lint && make helm-template` 零告警通过。
   - 在 `bz1-dev1` 开发集群完成全链路端到端验证（含 `restricted` PSS、NetworkPolicy 隔离实测、中文错误日志截断验证、大规模终态内存观测）。

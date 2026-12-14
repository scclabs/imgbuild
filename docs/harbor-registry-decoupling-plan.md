# 多租户 Harbor 镜像仓库解耦与四方独立身份可执行落地方案（定稿）

> **基线日期**：2026-12-14  
> **涉及仓库与基线**：
> - `scclabs/workspace`（`main` @ `151fa9d`）
> - `scclabs/imgbuild`（`main` @ `7872445`）
> - `scclabs/devbox`（`main`）
> - `scclabs/kubeport`（`main` @ `5d94adf` → 已在分支 `feat/harbor-images-and-push-robots` 落地）
>
> **核心定案**：
> 1. **`workspace`** 作为 Harbor Project 生命周期与业务 `<ns>` 默认只读拉取凭据的**唯一事实源**，完全不感知 `imgbuild`、`<ns>-build` 或 `devbox`。
> 2. **`imgbuild` 彻底移除 `registry.enabled` / `ImageRegistry` / Harbor 编排**，并采用 **方案 C（独立 System Robot + 标准 OCI Distribution v2 Bearer Token Exchange）**，与 **`devbox`** 采用同构机制——System Robot 密码永不离开各自系统命名空间，每次构建/提交仅换取**单仓库、短效** Bearer Token，彻底实现零耦合与最小爆炸半径。
> 3. **`kubeport`** 持有独立非 Admin 平台 System Robot，无状态提供镜像浏览/删制品/配额查询，并按需签发/吊销 `kp-*` 单项目外部 `docker push/pull` Project Robot 令牌（零外部 OIDC 依赖、零 Harbor 本地用户同步、零 K8s `secrets` ClusterRole 权限）。

---

## 1. 背景、痛点与目标架构

### 1.1 现状痛点

| 问题域 | 现状基线 | 架构隐患 |
|---|---|---|
| **Project 归属倒挂** | `workspace` 在 `#60`（`b861508`）移除了 `NamespaceRegistry` 与 `Workspace.spec.registry`，转由 `imgbuild` 可选的 `ImageRegistry` 控制器编排 Harbor Project 与机器人凭据 | 租户不使用 `ImageBuild` 时仍需开启 `imgbuild` 的 Harbor 控制器，且默认 `pushSecret: BuildNamespace` 会预先创建大量空 `<ns>-build` 命名空间 |
| **业务 ns 推送凭据暴露** | `devbox` 的 `DevBoxCommitReconciler`（`devbox/internal/controller/devboxcommit_controller.go:461-483`）在业务 `<ns>` 运行 commit Job 并读取同 `<ns>` 的 `--registry-secret`；为此 `imgbuild` 引入了 `SameNamespace` 镜像推送凭据模式 | 把推送机器人 Secret 放入业务 `<ns>` 打破了凭据隔离边界，且 `devbox` 与 `imgbuild` 共用同一推送机器人，审计与吊销耦合 |
| **集群外 `docker push` 体验** | 依赖 Harbor OIDC 组绑定（`spec.oidcAdminGroup`），要求集群接入外部 OIDC 并让用户登录 Harbor UI | 不适合无外部 OIDC 的独立环境；若改用 Harbor 本地 DB 用户又会遭遇 Harbor `db_auth` 与 `oidc_auth` 全局互斥及账号同步难题 |
| **平台镜像管理缺口** | `kubeport` 在 `f7a8f6f` 移除 Harbor 代理后，用户无法在统一 API/控制台浏览私有镜像、删除制品、查看配额或自助签发外部推送令牌 | 无法在 `kubeport` 内形成“构建 / DevBox Commit → 镜像浏览与清理 → 集群外推送令牌签发”的闭环 |

### 1.2 目标架构拓扑（四方完全解耦）

```text
                        ┌──────────────────────────────────────────────────────┐
                        │           kubeport (kp-apiserver + Console)          │
                        │  • 改 Project 配额/策略 ──▶ 透传 Workspace CRD        │
                        │  • 查/删镜像 & 看配额   ──▶ 平台专用 System Robot     │
                        │  • 集群外 docker push   ──▶ 按需签发/吊销 kp-* Robot  │
                        │  • 零外部 DB、零 K8s secrets RBAC、无状态代理         │
                        └───────────────┬──────────────────────────┬───────────┘
                                        │ K8s CRD 透传              │ Harbor v2 API (非 Admin)
                                        ▼                          ▼
┌────────────────────────────┐  ┌──────────────────────┐  ┌──────────────────────────────┐
│     workspace Operator     │─▶│        Harbor        │◀─│       devbox Operator        │
│ (独立 Harbor 管理账号)      │  │                      │  │ (独立 System Robot:push/pull)│
│ • Project 生命周期 & 配额   │  │ • Project = <ns>     │  │ • 强校验租户目标仓库归属     │
│ • 保留策略 / 不可变 / 扫描  │  │ • 外部令牌 = Project │  │ • OCI Token Exchange 换取    │
│ • 双槽位轮转租户 pull robot │  │   Robot (kp- 前缀)   │  │   单仓库短效 Bearer Token    │
│ • ❌ 完全不感知 *-build    │  │ • 标准 /service/token│  │ • 零耦合 workspace/imgbuild  │
└─────────────┬──────────────┘  └──────────▲───────────┘  └──────────────────────────────┘
              │                            │
              ▼                            │ 标准 OCI Distribution v2 Bearer Token Exchange
┌────────────────────────────┐             │ (单仓库、短效 JWT，Job 结束即删)
│     业务命名空间 <ns>       │             │
│ • imgbuild-registry-pull   │  ┌──────────┴──────────────────────────────────────┐
│ • SA/default (自动挂载)    │  │             imgbuild Operator (纯 OCI)          │
│ • ❌ 无常驻 push Secret    │  │  • 彻底移除 registry.enabled / ImageRegistry    │
└────────────────────────────┘  │  • 独立 System Robot 永不离开 imgbuild-system   │
                                │  • 仅在提交 ImageBuild 时按需创建 <ns>-build    │
                                │  • 按次换取单仓库短效 Token 写入 Job 临时 Secret│
                                └─────────────────────────┬───────────────────────┘
                                                          ▼
                                ┌─────────────────────────────────────────────────┐
                                │           隔离构建命名空间 <ns>-build            │
                                │ • restricted PSS + NetworkPolicy                │
                                │ • push: 临时单仓库 push Token（Job 结束即删）   │
                                │ • build: 仅本租户只读 pull Token（无 push 凭据）│
                                └─────────────────────────────────────────────────┘
```

---

## 2. Harbor 四方独立身份与最小权限规范

严禁跨组件共用 Harbor 账号或使用 Harbor 全局 `admin` 账号。四方凭据各自独立存放、独立轮转、在 Harbor 审计日志中可清晰区分操作主体，且 **`imgbuild` 与 `devbox` 的 System Robot 密码永不离开各自系统命名空间**：

| 身份主体 | Harbor 账号类型 | 存放位置（系统 ns） | 最小权限清单 | 严禁授予的权限 |
|---|---|---|---|---|
| **`workspace-harbor-manager`** | 独立管理账号（或带 Project 管理权限的专用服务账号） | `workspace-system` Secret | `project`: create / read / update / delete<br>`quota`: read / update<br>`label`: create / read<br>`retention` / `immutable`: create / read / update<br>`robot`（仅 pull 账号）: create / list / delete | 不参与镜像业务推送、不作为外部用户凭据分发 |
| **`imgbuild-push-robot`** | System-level Robot（覆盖所有项目） | `imgbuild-system` Secret（**永不离开 `imgbuild-system`**） | 仅 `repository`: `pull`、`push` | **严禁** `project: create/delete`、`repository: delete`、`artifact: delete`、`robot: *` |
| **`devbox-commit-robot`** | System-level Robot（覆盖所有项目） | `devbox-system` Secret（**永不离开 `devbox-system`**） | 仅 `repository`: `pull`、`push` | **严禁** `project: create/delete`、`repository: delete`、`artifact: delete`、`robot: *` |
| **`kubeport-platform-robot`** | System-level Robot（覆盖所有项目） | `kubeport-system` Secret（经 `secretKeyRef` 环境变量注入） | `project`: `read`<br>`quota`: `read`<br>`repository`: `list`、`read`、`delete`<br>`artifact`: `list`、`read`、`delete`<br>`tag`: `list`、`delete`<br>`scan`: `read`<br>`robot`: `list`、`create`、`read`、`delete` | **严禁** System Admin、`project: create/delete`、`quota: update`、`configuration: *` |

> **租户外部推送令牌（由 `kubeport` 签发）**：统一使用 **Project-level Robot Account**，短名固定以 `kp-` 前缀开头（Harbor 全名形如 `robot$<project>+kp-<name>`），权限严格限定在**单个项目**的 `repository: pull`（只读）或 `repository: pull, push`（读写），强制有限有效期（默认 `30` 天，上限 `365` 天）。

---

## 3. Phase 1：`workspace` 承接 Harbor Project 生命周期与默认 Pull Secret

### 3.1 CRD 契约改造（`scclabs/workspace`）

在 `workspace/api/v1alpha1/workspace_types.go` 的 `WorkspaceSpec` 与 `WorkspaceStatus` 中新增可选的声明式 `Registry` 字段（保持 4 CRD 极简模型，不重新引入 `NamespaceRegistry` 独立 CRD）：

```go
// WorkspaceRegistrySpec configures optional Harbor project and pull-credential provisioning.
type WorkspaceRegistrySpec struct {
	// enabled toggles Harbor project and pull Secret provisioning for this workspace.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// project optionally overrides the Harbor project name (defaults to projectPrefix + namespace).
	// Immutable once provisioned.
	// +optional
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9._]*[a-z0-9])?$"
	Project string `json:"project,omitempty"`
	// storageQuota caps Harbor project storage (e.g. "200Gi"); empty uses operator default.
	// +optional
	StorageQuota *resource.Quantity `json:"storageQuota,omitempty"`
	// allowAdopt permits binding to an existing unlabeled Harbor project.
	// +optional
	AllowAdopt bool `json:"allowAdopt,omitempty"`
	// attachToDefaultSA attaches the managed pull Secret to ServiceAccount/default (defaults to true).
	// +optional
	AttachToDefaultSA *bool `json:"attachToDefaultSA,omitempty"`
	// deletionPolicy controls Harbor project behavior on Workspace deletion: Retain (default) | Delete.
	// +optional
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:default=Retain
	DeletionPolicy string `json:"deletionPolicy,omitempty"`
	// tagRetention / immutableTagPatterns / autoScan 沿用既有 Harbor 项目策略结构定义。
}

// WorkspaceRegistryStatus reports observed Harbor project connection info (no secrets).
type WorkspaceRegistryStatus struct {
	Phase             string `json:"phase,omitempty"`             // Ready | Conflict | Error | Disabled
	Project           string `json:"project,omitempty"`
	ProjectID         int64  `json:"projectID,omitempty"`
	OCIPrefix         string `json:"ociPrefix,omitempty"`         // e.g. harbor.example.com/team-a
	PublicOCIPrefix   string `json:"publicOciPrefix,omitempty"`   // e.g. harbor.example.com/public
	ConsoleURL        string `json:"consoleURL,omitempty"`
	PullSecret        string `json:"pullSecret,omitempty"`        // default: imgbuild-registry-pull
	StorageQuotaBytes *int64 `json:"storageQuotaBytes,omitempty"`
	StorageUsedBytes  *int64 `json:"storageUsedBytes,omitempty"`
	Message           string `json:"message,omitempty"`
}
```

> **严格边界**：`workspace` **只管理 Harbor Project 与业务 `<ns>` 的只读 pull Secret**，**完全不感知也不创建 `<ns>-build`**，**不在业务 `<ns>` 创建任何 push Secret**。

### 3.2 控制器与客户端迁移清单

| 目标路径（`scclabs/workspace`） | 改动说明 |
|---|---|
| `pkg/harbor/` | 迁入最小 Harbor v2 客户端（含 `EnsureProject`、`SyncProjectPolicies`、`CreateRobot`、`DeleteRobot`、`DeleteProject`、防重定向、自定义 CA 加载与 `scclabs.dev/owner` 标签归属校验） |
| `internal/controller/workspace_registry.go` | 在 `WorkspaceReconciler` 中增加 `reconcileRegistry` 阶段（仅 `--enable-registry=true` 且 `ws.Spec.Registry.Enabled` 时执行）：<br>1. `EnsureProject`（使用 `<clusterName>/<nsUID>` 归属标识，保障存量项目零冲突无缝接管）；<br>2. 双槽位轮转拉取机器人（仅 `project:<proj>:repository:pull` + `project:<public>:repository:pull`），写入 `<ns>/imgbuild-registry-pull`；<br>3. Patch `<ns>/ServiceAccount/default` 挂载 `imagePullSecrets`；<br>4. 回填 `ws.Status.Registry`；<br>5. Workspace 删除（Finalizer）时吊销拉取机器人与 Secret，按 `deletionPolicy` 决定保留或删除空项目 |
| `charts/workspace/values.yaml` & `templates/` | 新增 `registry.enabled: false`、`registry.harbor.*`（`url`、`existingSecret`、`caConfigMap`、`projectPrefix`、`publicProject`、`storageQuotaBytes`、`robotTTL`、`rotationGracePeriod`、`rotationThreshold`）；仅 `registry.enabled=true` 时渲染受限 RBAC 与环境变量注入 |
| `charts/workspace/templates/admission/` | VAP `reservedSecretNames` 保护 `imgbuild-registry-pull` 以及 `devbox-commit-*` 前缀，禁止普通租户 Pod 通过 Volume/Env 挂载读取（允许 `imagePullSecrets` 引用） |
| `api/v1alpha1/workspacetemplate_types.go` | 在 `WorkspaceTemplateSpec.Defaults` 中支持默认开启 `registry`，租户创建即自动具备 Harbor Project 与拉取能力 |

### 3.3 `workspace` 验收命令

```bash
cd /Users/wutz/dev/workspace
make manifests generate && go test ./... && make lint
helm template workspace charts/workspace --set registry.enabled=false >/dev/null
helm template workspace charts/workspace --set registry.enabled=true --set registry.harbor.url=https://harbor.example.com --set registry.harbor.existingSecret=ws-harbor >/dev/null
```

---

## 4. Phase 2：`imgbuild` 彻底移除 `registry.enabled` 并落地「方案 C：OCI Bearer Token Exchange」

### 4.1 彻底移除 Harbor Project 编排与 `registry.enabled`（`scclabs/imgbuild`）

`imgbuild` 彻底剥离所有 Harbor 专属编排与 `ImageRegistry` 逻辑，回归仓库无关的纯粹零特权 OCI 构建算子：

| 操作 | 涉及文件 / 资源 | 说明 |
|---|---|---|
| **删除 CRD 与控制器** | `api/v1alpha1/imageregistry_types.go`<br>`internal/controller/imageregistry_controller.go`<br>`internal/controller/imageregistry_test.go`<br>`internal/controller/registry_autoprovision.go`<br>`internal/controller/registry_guard.go` | 移除 `ImageRegistry`（`imr`）、自动创建控制器与第二套写守卫 `registryGuardedClient`，彻底废除 `PushSecretSameNamespace` |
| **删除 Harbor 专属包与指标** | `pkg/harbor/`、`pkg/registry/`、`pkg/metrics/registry*.go` | 零 Harbor 私有 REST API 依赖 |
| **清理 CLI 与 Chart** | `cmd/main.go`、`cmd/main_test.go`<br>`charts/imgbuild/values.yaml`<br>`charts/imgbuild/templates/registry-rbac.yaml`<br>`charts/imgbuild/templates/registry-admission-policy.yaml`<br>`charts/imgbuild/templates/deployment.yaml` | 移除 `--enable-registry-controller` 与全部 17 个 `--harbor-*`/`--registry-*` 参数及 `registry.*` Helm values；重新运行 `make manifests generate` 同步 `config/crd/bases/`、`charts/imgbuild/templates/crd.yaml`、`config/rbac/role.yaml` 与 `charts/imgbuild/templates/clusterrole.yaml` |
| **同步文档** | `README.md`、`AGENTS.md`、`docs/{architecture,crd,deployment,development}.md` | 清理 `ImageRegistry` 与双层写守卫描述，文档与代码 100% 一致 |

### 4.2 落地「方案 C」：独立 System Robot + 标准 OCI Distribution v2 Bearer Token Exchange

```text
imgbuild-controller (imgbuild-system)
  │ 持有独立 imgbuild-push-robot（仅 repository:pull,push，永不离开 imgbuild-system）
  │
  │ 1. 租户 <ns> 提交 ImageBuild ──▶ 锁定目标仓库 <registry>/<prefix><ns>/<repo>
  │ 2. 按需创建 <ns>-build（restricted PSS + NetworkPolicy）
  │ 3. 走标准 OCI Distribution v2 Token Auth 协议（零 Harbor 私有 API）：
  │    • 换取推送 Token：scope="repository:<prefix><ns>/<repo>:pull,push"
  │    • 若 Dockerfile FROM 引用同源租户私有镜像 <registry>/<prefix><ns>/<base>（或 public）：
  │      仅对本租户前缀 <prefix><ns>/* 与公共前缀换取只读 pull Token：
  │      scope="repository:<prefix><ns>/<base>:pull"
  │ 4. 在 <ns>-build 创建带 Job OwnerReference 的一次性临时 Secret：
  │    • imgbuild-job-<uid>-push（仅挂给不跑用户代码的 push/index 容器）
  │    • imgbuild-job-<uid>-pull（仅挂给 build 容器用于拉取本租户私有基础镜像）
  ▼
<ns>-build/Job (clone → build → push/index)
  └──▶ Job 进入终态（Succeeded/Failed）时，临时 Secret 随 Job 立即删除（零常驻残留）
```

### 4.3 `imgbuild` 方案 C 精确改造清单

| 目标路径（`scclabs/imgbuild`） | 改动说明 |
|---|---|
| `pkg/ocitoken/exchange.go`（新增，可与 `devbox` 同构共享） | 实现标准 OCI Distribution v2 Bearer Token 交换客户端：<br>• 对目标 registry 发起 `GET /v2/` 解析 `WWW-Authenticate: Bearer realm="...",service="..."`；<br>• 强制经过 `pkg/netguard` IP 层校验（拦截 SSRF、DNS Rebinding、HTTP 降级与非白名单重定向），支持自定义 Root CA；<br>• 仅使用 `imgbuild-system` 挂载的 System Robot 凭据向 `realm` 换取单仓库 `scope` 的短效 Bearer JWT；<br>• 遇目标项目不存在（404/DENIED）返回明确错误，**绝不尝试创建项目** |
| `cmd/main.go` & `charts/imgbuild/values.yaml` | 新增推送鉴权模式配置：<br>• `--push-auth-mode=build-namespace-secret\|token-exchange`（默认 `build-namespace-secret` 向后兼容独立部署；平台生态开启 `token-exchange`）；<br>• `--system-push-credentials-file`（由 Pod 只读挂载 `imgbuild-system` 的 `imgbuild-push-robot` `dockerconfigjson` Secret，**Controller 无需集群级 Secret 读权限**）；<br>• `--token-exchange-public-prefix`（可选，允许 `build` 阶段拉取公共项目只读镜像，默认 `public/`）；<br>• `--token-exchange-max-ttl`（可选，声明 Harbor `token_expiration` 时长，如 `120m`，用于控制面校验 `spec.timeout` 给出清晰提示） |
| `internal/controller/guard.go` & `charts/imgbuild/templates/clusterrole.yaml` | • 默认模式（`build-namespace-secret`）下 `ClusterRole` 对 `secrets` **仍保持纯只读（`get`/`list`）**；<br>• 仅在 Helm `config.pushAuthMode=token-exchange` 时按需渲染受限 Secret 写权限，且在 `guardedClient` 中**硬编码双重约束**：仅允许对 `*-build` 命名空间内名称以 `imgbuild-job-` 开头且带 `app.kubernetes.io/managed-by=imgbuild` 标签的临时 Secret 执行 `Create`/`Delete`，**绝对禁止写业务 `<ns>` 或任何其他 Secret** |
| `internal/controller/imagebuild_controller.go` & `imagebuild_multiarch.go` | • `token-exchange` 模式下：在创建单架构/多架构 Job 前调用 `ocitoken.Exchange`，生成 `imgbuild-job-<uid>-push`（及按需的同源只读 `imgbuild-job-<uid>-pull`），并在 Job 创建后补齐 `OwnerReference` 指向该 Job；<br>• 多架构构建：`index` Job 独立启动前再单独换取一次新推送 Token，避免前序平台构建耗时占用 `index` 阶段 Token 有效期；<br>• 若 `spec.destination.credentialsSecretRef` 显式指定了 `<ns>-build` 中的自定义 Secret（例如超长构建或推送至外部私有仓库），优先回退走静态 Secret 模式；<br>• Job 终态回收时（即使带 `retain-job=true`）立即删除临时 Token Secret，确保短效凭据零残留 |
| `pkg/executor/auth.go` | 确保 `imgbuild-executor` 的 `push`/`index`/`build` 支持直接消费通过 `dockerconfigjson`（`identitytoken` 或专用 `--bearer-token-file`）传入的预换取 OCI Bearer Token（无需在执行器容器内再次做 Basic Auth 登录） |

### 4.4 长构建与 `token_expiration` 运维配置约束（重要）

- Harbor 默认 Registry Bearer Token 有效期 `token_expiration` 为 **`30` 分钟**。若单次 `ImageBuild` 的 `build` 阶段超过该时长，进入 `push` 容器时预换取的 Token 会过期。
- **落地规范**：
  1. **常规构建（绝大多数场景）**：在 Harbor 系统设置将 `token_expiration` 调整为匹配平台常规最大构建耗时（推荐 `60`~`120` 分钟）；
  2. **多架构构建**：`index` Job 在所有平台子 Job 完成后才创建并重新换取一次全新 Token，不与 `build` 阶段共享有效期；
  3. **超长构建（> `token_expiration`）**：可在 `<ns>-build` 中放置显式 `spec.destination.credentialsSecretRef`（或使用 `build-namespace-secret` 模式）作为兜底。

### 4.5 `imgbuild` 单组件独立部署模式（无 `workspace` 时）

- 保持默认 `--push-auth-mode=build-namespace-secret`（零 Secret 写权限、零 Harbor API 依赖）；
- 管理员预先在 Harbor 创建 **1 个固定共享 Project**（如 `imgbuild`）并配置 `config.registry: harbor.example.com/imgbuild`，镜像自动推送到 `harbor.example.com/imgbuild/<namespace>/<repository>:<tag>`，完全不需要自动创建 Harbor Project，且兼容任意标准 OCI 仓库。

---

## 5. Phase 3：`devbox` 独立 System Robot 与 Commit 凭据解耦（与 `imgbuild` 方案 C 同构）

### 5.1 现状问题与 K8s 约束（`scclabs/devbox`）

`devbox/internal/controller/devboxcommit_controller.go:461-588` 中，`devbox-commit` Job 必须挂载业务 `<ns>` 的根盘 PVC（离线 PVC 或从 VolumeSnapshot 恢复的临时 PVC），受 Kubernetes PVC 不可跨命名空间挂载约束，**Commit Job 必须在业务 `<ns>` 中运行**。

### 5.2 同构改造方案：OCI Distribution v2 Bearer Token Exchange（零 System Robot 密码落入业务 `<ns>`）

```text
devbox-controller (devbox-system)
  │ 持有独立 devbox-commit-robot（仅 repository:pull,push，永不离开 devbox-system）
  │
  │ 1. 强校验 commit.Spec.Destination.Repository 匹配 AllowedRepositories（必含 {namespace}）
  │ 2. 用 devbox-system/devbox-commit-robot 走标准 OCI /v2/ 挑战与 /service/token 换取：
  │    scope="repository:<project>/<repo>:pull,push" 的单仓库短效 Bearer JWT
  │ 3. 在业务 <ns> 创建绑定 DevBoxCommit OwnerReference 的临时 Secret: devbox-commit-<uid>-auth
  │    （仅含单仓库短效 Token，不含 System Robot 账号密码；Job 结束即删除）
  ▼
devbox-commit Job (运行于业务 <ns>，只读挂载临时 Secret；workspace VAP 拦截普通 Pod 挂载 devbox-commit-*)
  └──▶ 使用短效单仓库 Bearer Token 推送镜像至 Harbor
```

### 5.3 精确代码改动清单（`scclabs/devbox`）

| 目标路径（`scclabs/devbox`） | 改动说明 |
|---|---|
| `cmd/main.go` & `charts/devbox/values.yaml` | 新增配置：<br>• `--commit-push-auth-mode=namespace-secret\|token-exchange`（默认 `namespace-secret` 向后兼容，平台生态开启 `token-exchange`）；<br>• `--commit-system-credentials-file`（由 Pod 只读挂载 `devbox-system` 内的 `devbox-commit-robot` Secret，无需给 controller 集群级 Secret 读权限）；<br>• `token-exchange` 模式下**强制校验** `--commit-allowed-repositories` 必须非空且包含 `{namespace}` 占位符（fail-closed，防止租户伪造 `destination.repository` 跨项目换取其他租户的 push token） |
| `internal/commitauth/token_exchange.go`（新增，与 `imgbuild/pkg/ocitoken` 同构） | 标准 OCI Distribution v2 Bearer Token 交换客户端（自定义 CA、同源 realm 与 SSRF 校验、拒绝重定向与 HTTP 降级）；仅请求单一 `repository:<project>/<repo>:pull,push` scope；目标项目不存在（404）返回 `ErrRegistryProjectNotFound`，**绝不自动创建项目** |
| `internal/controller/devboxcommit_controller.go` | • `token-exchange` 模式下调用 `commitauth.MintRepoPushToken`，写入临时 Secret `devbox-commit-<uid>-auth`（带 `OwnerReference` 指向 `DevBoxCommit`、`app.kubernetes.io/managed-by=devbox` 标签）；<br>• Job 进入终态时立即显式删除该临时 Secret；<br>• 只读挂载业务 `<ns>` 拉取凭据（`--commit-pull-secret=imgbuild-registry-pull`）拉取基础镜像，拉取与推送凭据分离 |
| `cmd/devbox-commit/` | 支持直接读取预换取的 OCI Bearer Token 完成推送 |
| `charts/devbox/templates/rbac.yaml` | `token-exchange` 模式下仅授予临时 Secret 写权限，且在 controller 中增加写守卫：仅允许读写名称以 `devbox-commit-` 开头且带 `app.kubernetes.io/managed-by=devbox` 标签的 Secret |

### 5.4 Project 不存在时的行为与单组件独立部署

- **平台模式**：`workspace` 在租户开通时即自动建好 Harbor Project 和 `<ns>` pull Secret（常态已存在）；若采用懒创建，由上层平台在提交 `DevBoxCommit` 前幂等确保 `Workspace.spec.registry.enabled=true` 且 `status.registry.phase == Ready`。`devbox-controller` 遇 Harbor `404` 仅按有界退避重试并在 `status.message` 明确提示，**绝不自建项目**。
- **独立部署模式（无 `workspace`）**：预建单一固定 Harbor Project（如 `devbox`），配置 `--commit-allowed-repositories=harbor.example.com/devbox/{namespace}/`，并保留 `--registry-secret` 兼容任意静态 OCI 仓库。

---

## 6. Phase 4：`kubeport`（`internal-platform`）Harbor 镜像管理与外部推送令牌签发（已落地）

已在 `scclabs/kubeport` 的 `feat/harbor-images-and-push-robots` 分支完成编码、测试、Lint、前端 Console 与 Helm 模板校验，严格遵守 `kubeport/AGENTS.md` 红线（无状态、零外部 DB、零 K8s `secrets` ClusterRole 权限、Fail-Closed 鉴权）。

### 6.1 REST API 契约

配置 `--harbor-url`（Helm `api.harbor.url`）后自动激活，`/v1/capabilities` 上报 `modules.harbor=true`、`features.images=true`、`features.imageRobots=true` 并自动推导 `defaults.registry`。未配置时返回 `503 CAPABILITY_DISABLED`。

| 方法与路径 | 鉴权与角色要求 | 功能说明 |
|---|---|---|
| `GET /v1/images/public` | 任意已认证用户 | 聚合 Harbor 公共项目镜像目录（30s 内存缓存，支持 `?category=`、`?framework=`、`?cuda=`、`?q=`） |
| `GET /v1/namespaces/{ns}/image-quota` | `AllowsNamespace(ns)` | 查询租户 Harbor 项目的存储与制品配额及当前用量 |
| `GET /v1/namespaces/{ns}/image-repositories` | `AllowsNamespace(ns)` | 分页列出租户 Harbor 项目下私有仓库（`?page=`、`?pageSize=`、`?q=`） |
| `GET /v1/namespaces/{ns}/image-repositories/{repo...}/artifacts` | `AllowsNamespace(ns)` | 列出指定私有仓库（支持多级路径如 `train/sft`）的 OCI 制品、Tag、注解与扫描摘要 |
| `GET /v1/namespaces/{ns}/image-repositories/{repo...}/artifacts/{ref}` | `AllowsNamespace(ns)` | 按 OCI Tag 或 `sha256:<64-hex>` Digest 获取单个制品详情 |
| `DELETE /v1/namespaces/{ns}/image-repositories/{repo...}/artifacts/{ref}` | `AllowsNamespace(ns)` **且** `CanWriteNamespace(ns)` | 删除指定制品/Tag（拒绝 `workspace-viewer`；记录网关结构化审计日志） |
| `GET /v1/namespaces/{ns}/image-robots` | `AllowsNamespace(ns)` | 列出当前租户项目下由 `kubeport` 签发（`kp-` 托管前缀）的外部访问令牌元数据（**永不返回 secret 明文**） |
| `POST /v1/namespaces/{ns}/image-robots` | `AllowsNamespace(ns)` **且** `CanWriteNamespace(ns)` | 为当前租户 Harbor 项目签发单个 Project-level Robot（`access`: `read` \| `write`，`durationDays` 受上限约束，名称加 `kp-` 前缀并记录 `creator`）；**一次性返回** `name`、`secret`、`registry`、`ociPrefix`、`expiresAt` 与可直接复制的 `dockerLoginCommand` |
| `DELETE /v1/namespaces/{ns}/image-robots/{robotId}` | `AllowsNamespace(ns)` **且** `CanWriteNamespace(ns)` | 吊销外部访问令牌（**强防 IDOR**：先 `GET /api/v2.0/robots/{id}` 校验 `level == "project"`、权限仅含当前租户单一项目且具 `kp-` 托管前缀，确认无误后再删除，绝不越权或误删 `workspace` 的集群内 `*-pull` 机器人） |

### 6.2 Project 名称解析与安全边界

- **Project 名称解析**：优先从 `kubeport` 只读 Informer 缓存读取对应命名空间所属 `Workspace` 的 `status.registry.project`，不存在或为空时回退为 `harbor.projectPrefix + namespace`（默认前缀为空 `""`）。
- **凭据与 TLS**：通过 Pod `env.valueFrom.secretKeyRef` 注入 `KP_HARBOR_USERNAME` / `KP_HARBOR_PASSWORD`（Helm `api.harbor.existingSecret`），支持 `api.harbor.caConfigMap` 自定义 Root CA 且禁止 HTTP 重定向，`kp-apiserver` 的 `ClusterRole` 保持零 `secrets` 权限。

---

## 7. 分阶段上线顺序、零停机迁移与回滚预案

### 7.1 推荐上线顺序

| 阶段 | 执行动作 | 前置依赖 | 验证标准 |
|---|---|---|---|
| **Step 1（已就绪）** | 在 Harbor 创建 4 套独立账号/Robot（见第 2 节）并按需配置 `token_expiration`（建议 `60`~`120` 分钟）；合入并上线 **Phase 4 (`kubeport`)**，配置 `api.harbor.*` | Harbor v2 就绪 | `GET /v1/capabilities` 返回 `modules.harbor=true`、`features.imageRobots=true`；完成列仓库、签发/使用 `kp-*` 令牌本地 `docker push`、删制品与吊销令牌 |
| **Step 2** | 上线 **Phase 1 (`workspace`)**，开启 `registry.enabled=true`（使用 `workspace-harbor-manager`），在灰度租户启用 `Workspace.spec.registry.enabled=true` | Step 1 | 新租户自动创建 Harbor Project + `<ns>/imgbuild-registry-pull` + `SA/default`，**不创建 `<ns>-build`**；存量同 `scclabs.dev/owner` 项目可零冲突接管 |
| **Step 3** | 上线 **Phase 2 (`imgbuild`)**：移除 `registry.enabled` / `ImageRegistry`（存量 CR 按 `deletionPolicy: Retain` 先行清理），部署 `imgbuild-push-robot` 并开启 `--push-auth-mode=token-exchange` | Step 2 | 提交单架构/多架构 `ImageBuild`（含私有 `FROM` 基础镜像）构建并推送成功；临时 Token Secret 随 Job 结束即删；未构建租户不产生 `<ns>-build` |
| **Step 4** | 上线 **Phase 3 (`devbox`)**：部署 `devbox-commit-robot` 并开启 `--commit-push-auth-mode=token-exchange`，清理业务 `<ns>` 中历史遗留的 `imgbuild-registry` push Secret | Step 2、Step 3 | `DevBoxCommit` 在业务 `<ns>` 无常驻 push Secret 情况下推送成功，临时 Secret 随 Job 销毁；业务 Pod 无法挂载 `devbox-commit-*` 与 `imgbuild-registry-pull` |
| **Step 5** | 发布各子项目新 Chart 版本，并在 `kubeport` 运行 `make sync-crds && make verify-crds` 锁定最新 CRD 契约 | Step 1–4 稳定 | 四仓库全量单测、Lint、边界门禁与 Helm 模板校验 100% 通过 |

### 7.2 回滚预案

- **Step 1（`kubeport`）**：清空 `api.harbor.url` 即可无状态关闭全部 Harbor 端点，不影响 K8s CRD 透传。
- **Step 2（`workspace`）**：`deletionPolicy` 默认 `Retain`，关闭 `registry.enabled` 不删除任何 Harbor Project 或镜像数据。
- **Step 3 / Step 4（`imgbuild` / `devbox`）**：两组件均保留默认静态 Secret 模式（`build-namespace-secret` / `namespace-secret`），异常时可一键切回静态 Secret 推送，零停机回退。

### 7.3 最终安全验收核对清单

- [ ] `imgbuild` 代码与 Chart 中已彻底移除 `registry.enabled`、`ImageRegistry`、`PushSecretSameNamespace` 及全部 Harbor 私有 API 依赖。
- [ ] `workspace` 完全不感知 `imgbuild`、`<ns>-build` 或 `devbox`；未使用 `ImageBuild` 的租户不创建 `<ns>-build`。
- [ ] `imgbuild-push-robot` 与 `devbox-commit-robot` 凭据永不离开各自系统命名空间，均无 `project: create/delete` 与 `repository: delete` 权限。
- [ ] 业务 `<ns>` 内**无任何常驻 push Secret**（仅保留受 VAP 保护的只读 `imgbuild-registry-pull`）；`devbox-commit-*` 临时 Secret 随 Job 结束立即删除且受 VAP 保护。
- [ ] `<ns>-build` 中的临时 push/pull Token Secret 仅限本次构建单一仓库（与本租户私有基础镜像只读范围），Job 终态立即删除；普通租户对 `<ns>-build` 无 Secret 读权限。
- [ ] Harbor `token_expiration` 与 `imgbuild` 常规最大构建时长已对齐配置。
- [ ] `kubeport` `ClusterRole` 零 `secrets` 权限；`workspace-viewer` 无法删制品或签发/吊销令牌；跨项目 IDOR 删除与非 `kp-` 系统机器人删除均返回 `404`。

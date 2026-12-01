# 训推平台镜像管理设计（Harbor 集成）

- 状态：草案（Draft）
- 适用版本：`imgbuild` v0.3.x 之后
- 范围：公共镜像、自定义构建、开发机构建、私有镜像拉取凭据、Harbor 集成与用户 API、项目重命名

## 1. 背景与目标

训推平台需要完整的镜像管理能力：

1. 用户可以浏览并使用平台维护的公共镜像；
2. 用户可以自定义构建镜像，或将开发机（DevBox）环境保存为镜像；
3. 私有镜像的拉取凭据由平台自动管理，用户无需手工维护 Secret；
4. 以 Harbor 作为镜像仓库，向用户提供统一、受 Kubernetes RBAC 约束的 API。

当前 `imgbuild` 只负责第 2 点中的"构建"部分：`ImageBuild` 在 `<ns>-build` 隔离命名空间中以无根 BuildKit 执行构建并推送。本文在现有能力基础上补全镜像管理的其余部分。

### 非目标

- 不替代 Harbor 自身的存储、复制、扫描能力；
- 不实现通用 CI/CD 流水线（触发器、多阶段编排等）；
- 不修改 BuildKit Job 现有的安全边界（`baseline` Pod Security、`Localhost` seccomp、Rootless）；
- 镜像签名（cosign）与准入校验（Kyverno / policy-controller）暂不纳入 `v1alpha1`，作为后续规划。

## 2. 总体架构

原则：**Harbor 是镜像与目录的事实来源（Source of Truth），算子负责编排与凭据，平台 API 复用 Kubernetes 身份与 RBAC。**

```
                 平台前端 / CLI / kubectl
                           │  (OIDC 身份 + Kubernetes RBAC)
      ┌────────────────────┼──────────────────────────────┐
      │ CRD（Kubernetes API）│ 私有镜像目录查询（HTTP REST） │
      │  ImageBuild         │  catalog-api                │
      │  PublicImage (新)    │  (TokenReview + SAR 鉴权)    │
      │  RegistryProject(新) │                             │
      └─────────┬──────────┴──────────────┬────────────────┘
                │                         │
       controller-manager            catalog-api
       (Harbor 管理员凭据)            (Harbor 只读/受限删除凭据)
                │                         │
                └────────► Harbor ◄───────┘
                  项目 / robot 账号 / 配额 / Trivy 扫描 / 保留策略
                ▲
                │ push（<ns>-build 中的 push robot）
        BuildKit Job（<ns>-build）     snapshot-agent（DaemonSet，特权，imagehub-system）
```

### 组件与权限划分

同一仓库、同一 Helm Chart，多个二进制与 Deployment，按最小权限隔离：

| 组件 | 职责 | 持有凭据 / 权限 |
|---|---|---|
| `controller-manager` | `ImageBuild` / `RegistryProject` / `PublicImage` 协调，robot 签发与双槽位轮换，定时同步 Harbor 状态 | Harbor 管理员（或系统级 robot）凭据 |
| `catalog-api` | 轻量无状态 REST API，提供私有仓库/Artifact 查询、扫描摘要读取与受控删除 | Harbor 只读凭据（删除动作使用受限 robot） |
| `snapshot-agent` | 节点级容器快照导出与推送（仅 P5 启用） | 节点 containerd socket；**不**持有 Harbor 管理员凭据，仅使用任务下发的 push robot |
| BuildKit Job | 镜像构建 | 仅本命名空间合成的 `dockerconfigjson`（push robot + 外部 pull Secret），保持现有安全约束 |

## 3. 公共镜像

### 3.1 Harbor 布局

| Harbor 项目 | 可见性 | 用途 |
|---|---|---|
| `public` | 公开 | 平台维护的标准镜像（PyTorch、CUDA、vLLM、DeepSpeed、Jupyter 等），开启不可变 tag、Trivy 扫描 |
| `dockerhub-proxy`、`nvcr-proxy`、`ghcr-proxy` 等 | 公开或内部 | Harbor Proxy Cache 项目，作为 `config.registryMirrors` 的后端，构建拉取与训推 Pod 拉取共用缓存 |
| `ws-<workspace>` | 私有 | 各 workspace 的私有镜像（见第 5 节） |

公共镜像通过 Harbor 复制规则从 NGC、Docker Hub 等上游同步，或由平台使用 `ImageBuild` 构建后推送至 `public`。拉取公开项目不需要 Secret。

### 3.2 目录元数据：`PublicImage`

公共镜像总量小（几十到数百个），适合直接以集群级 CRD 存储于 etcd，并通过标准 Kubernetes Labels 检索，无需额外虚拟资源层：

```yaml
apiVersion: image.scclabs.dev/v1alpha1
kind: PublicImage
metadata:
  name: pytorch-2.5-cuda12.4
  labels:
    image.scclabs.dev/category: training
    image.scclabs.dev/framework: pytorch
    image.scclabs.dev/cuda: "12.4"
    image.scclabs.dev/python: "3.11"
spec:
  image: harbor.example.com/public/pytorch:2.5.1-cuda12.4-py3.11
  displayName: PyTorch 2.5.1 / CUDA 12.4
  description: 官方 PyTorch 训练镜像，预装 NCCL、apex
  category: training            # training | inference | notebook | base
  attributes:
    framework: pytorch
    frameworkVersion: "2.5.1"
    cuda: "12.4"
    python: "3.11"
    minDriverVersion: "550"
  deprecated: false
status:
  digest: sha256:...
  size: 9876543210
  vulnerabilities:               # 控制器定时从 Harbor Trivy 扫描结果同步
    critical: 0
    high: 2
  lastSyncTime: "2026-12-01T00:00:00Z"
```

- `spec` 由平台管理员维护（GitOps），控制器定时（默认每 5 分钟）从 Harbor 回填 `status`，并将 `category` 及 `attributes` 中的关键筛选键同步到 `metadata.labels`；
- 用户与前端直接通过标准 Kubernetes API 查询公共镜像：
  ```sh
  kubectl get publicimages -l image.scclabs.dev/framework=pytorch,image.scclabs.dev/cuda=12.4
  kubectl get publicimages -l image.scclabs.dev/category=inference -o wide
  ```
- 建议公共镜像构建时写入 OCI annotation（`org.opencontainers.image.*` 及 `image.scclabs.dev/cuda` 等），便于自动化生成 `PublicImage`；
- `ImageBuild.spec.source` 提供结构化字段 `publicImageRef`（与 `baseImage` 互斥），引用 `PublicImage` 名称，由控制器解析为带 digest 的完整镜像地址（如 `harbor.example.com/public/pytorch@sha256:...`），避免发明自定义 URI 协议，同时保证构建可复现。

## 4. 自定义构建与开发机构建

所有镜像产出方式统一使用 `ImageBuild` CRD，共享 `destination`、状态机、推送凭据与构建历史。

### 4.1 自定义构建（现有 `ImageBuild` 增强）

保留 `git`、内联 `dockerfile`、`baseImage` + `script` 三种来源，补充：

- `spec.source.publicImageRef`：结构化引用集群级 `PublicImage`（与 `baseImage` 互斥），控制器解析为带 digest 的地址；
- 默认推送目标由 `RegistryProject` 决定（`<harbor>/ws-<workspace>/<repository>:<tag>`），不再依赖全局 `config.registry` 与人工 Secret；
- 构建期支持拉取外部私有基础镜像（见 5.2 节凭据合并规则）；
- 漏洞扫描结果**不**回填至不可变的 `ImageBuild.status`（CVE 随漏洞库每日变化，属于 Artifact 的实时属性，查询镜像详情时直接从 Harbor 读取）。

### 4.2 开发机构建

两条路线互补，默认推荐路线 A，路线 B 满足"所见即所得"的保存需求。

| 路线 | 做法 | 优点 | 风险 / 限制 |
|---|---|---|---|
| A. 配方回放 | 开发机内 CLI / agent 采集 `pip freeze`、`conda env export`、`apt-mark showmanual` 等，生成 `baseImage` / `publicImageRef` + `script` 的 `ImageBuild` | 可复现、可审计；完全复用无根构建安全边界 | 不包含用户手工修改的任意文件 |
| B. 容器快照 | `ImageBuild.spec.source.container` 指向开发机 Pod 容器，由节点 `snapshot-agent` 导出容器可写层 diff，叠加在原镜像之上推送 | 与开发机状态完全一致；统一构建历史与状态机 | 需要特权组件；镜像可能臃肿、不可复现 |

#### 路线 A：配方回放

平台提供 `imgctl devbox export`（或前端按钮）在开发机内执行采集脚本，输出标准 `ImageBuild`：

```yaml
apiVersion: image.scclabs.dev/v1alpha1
kind: ImageBuild
metadata:
  generateName: devbox-alice-
  namespace: my-project
  labels:
    image.scclabs.dev/source: devbox-recipe
spec:
  source:
    publicImageRef: pytorch-2.5-cuda12.4
    script: |
      apt-get update && apt-get install -y --no-install-recommends htop tmux
      pip install --no-cache-dir -r /dev/stdin <<'EOF'
      transformers==4.46.0
      peft==0.13.2
      EOF
  destination:
    repository: alice/devbox
    tags: ["20261201"]
```

#### 路线 B：容器快照（`ImageBuild.spec.source.container`）

直接作为 `ImageBuild.spec.source` 的第四种来源（与 `git`、`dockerfile`、`baseImage`/`publicImageRef`+`script` 互斥）：

```yaml
apiVersion: image.scclabs.dev/v1alpha1
kind: ImageBuild
metadata:
  name: alice-devbox-20261201
  namespace: my-project
spec:
  source:
    container:
      podName: devbox-alice-0
      containerName: main
      excludePaths:            # 额外排除路径；Volume 挂载点始终排除
        - /root/.cache
      maxLayerSize: 20Gi
      pause: false             # 快照期间是否冻结容器，默认 false
  destination:
    repository: alice/devbox
    tags: ["snapshot-20261201"]
```

流程：

1. 控制器校验 `podName` 属于 `ImageBuild` 所在命名空间且处于 Running；
2. 控制器在 `<ns>-build` 中准备 push robot 凭据，向目标节点的 `snapshot-agent` 下发内部任务（任务对象位于 `imagehub-system`，用户不可见、不可创建）；
3. `snapshot-agent` 通过 containerd 获取容器 snapshot 的可写层 diff，过滤 Volume 挂载点与 `excludePaths`，校验大小，生成新 layer，叠加原镜像 manifest/config（更新 `history`、`created`）后推送；
4. 控制器回填 `ImageBuild.status`（`phase`、`images`、`digest`、`startTime`、`completionTime`）。

安全约束：

- `snapshot-agent` 运行于 `imagehub-system`（`privileged` Pod Security），只接受控制器下发的任务，不暴露任何 Service；
- 用户只能创建 `ImageBuild`，无法直接指定节点或访问 agent；
- agent 不持有 Harbor 管理员凭据，仅使用单次任务下发的命名空间 push robot；
- PVC 上的数据集、checkpoint、`/home` 等挂载内容**不会**进入镜像，需在产品文档中明确说明；
- 若后续需要对"容器快照"与"普通构建"实施差异化 RBAC，可通过 `ValidatingAdmissionPolicy`（CEL）按角色限制 `spec.source.container` 的使用。

## 5. 私有镜像拉取与凭据管理

### 5.1 Harbor 项目与 robot 账号：`RegistryProject`

每个 workspace 对应一个私有 Harbor 项目 `ws-<workspace>`，由新 CRD 管理：

```yaml
apiVersion: image.scclabs.dev/v1alpha1
kind: RegistryProject
metadata:
  name: my-project           # 与 workspace 同名，集群级
spec:
  workspace: my-project
  namespaceSelector:         # 可选；默认匹配 workspace.scclabs.dev/name=<workspace>
    matchLabels:
      workspace.scclabs.dev/name: my-project
  storageQuota: 500Gi
  retention:
    keepLastTags: 20
    untaggedDays: 7
  robotTTL: 720h
status:
  harborProjectID: 42
  projectName: ws-my-project
  namespaces: [my-project]   # 控制器发现的关联命名空间（观测状态，不写入 spec）
  storageUsed: 120Gi         # 控制器定时从 Harbor 同步
  pullRobot:
    name: robot$ws-my-project+pull-a
    slot: a                  # a | b，双槽位轮换
    expiresAt: "2027-01-01T00:00:00Z"
  pushRobot:
    name: robot$ws-my-project+push-a
    slot: a
    expiresAt: "2027-01-01T00:00:00Z"
  conditions: [...]
```

- 控制器监听带 `workspace.scclabs.dev/name` 标签的命名空间，自动创建 `RegistryProject`（也可由 `workspace` 算子显式创建）；
- 自动发现的命名空间列表记录在 `status.namespaces` 中，避免控制器回写 `spec` 导致 GitOps / Server-Side Apply 冲突；
- Harbor 接入 OIDC 并按组映射成员角色，用户直接访问 Harbor UI 时权限与平台一致；
- 删除 workspace 时按策略保留或删除 Harbor 项目（默认保留，需管理员确认）。

### 5.2 凭据分发与双槽位轮换

| 凭据 | 权限 | 存放位置 | 使用方 |
|---|---|---|---|
| pull robot | 本项目只读 + `public` 只读 | 业务命名空间 Secret `imagehub-pull`，并自动加入 `default` ServiceAccount 的 `imagePullSecrets` | 训练 / 推理 / 开发机 Pod |
| push robot | 本项目读写 | **仅** `<ns>-build` 中的 Secret `imagehub-push` | BuildKit Job、`snapshot-agent` 任务 |
| 外部仓库凭据 | 用户提供 | 业务命名空间中带 `image.scclabs.dev/pull-secret=true` 标签的 `kubernetes.io/dockerconfigjson` Secret | 控制器自动加入业务 SA 的 `imagePullSecrets`；同时合并进 `<ns>-build` 的 BuildKit `dockerconfigjson` 以支持拉取私有 `baseImage` |

**双槽位无中断轮换**：

Harbor 刷新单个 robot 的 secret 时会**立即使旧 secret 失效**，而 kubelet 同步 Secret 存在延迟窗口，原地刷新会导致正在拉镜像的 Pod 或推送中的 BuildKit 出现 401。因此采用双槽位（`a` / `b`）轮换：

1. 当当前槽位（如 `pull-a`）剩余有效期低于 20% 时，控制器先创建另一槽位 robot（`pull-b`）；
2. 将 `pull-b` 凭据原子写入目标 Secret，并记录切换时间；
3. 等待宽限期（默认 10 分钟，覆盖 kubelet 缓存与在途构建）后，删除旧槽位 robot（`pull-a`）。

其他规则：

- 自动 patch 的 ServiceAccount 列表可通过命名空间注解 `image.scclabs.dev/inject-pull-secret` 控制（默认仅 `default`）；
- 构建期在 `<ns>-build` 生成的 BuildKit 凭据合并「`imagehub-push`（本命名空间 Harbor 读写）」与「外部私有仓库 pull Secret」，当域名冲突时以 push robot 优先；
- 长期方向：跟进 kubelet ServiceAccount token 镜像凭据提供器（KEP-4412），以短期 token 替代静态 Secret。

### 5.3 现状问题：push 凭据经由业务命名空间

当前 `copyRegistrySecret`（`internal/controller/imagebuild_controller.go`）从**业务命名空间**按 `imgbuild-registry` → `workspace-registry` → `project-registry`（或 `spec.destination.credentialsSecretRef`）读取 push 凭据，再复制到 `<ns>-build`。这意味着 push 凭据必须先存在于业务命名空间，而能在该命名空间创建 Pod 的成员可以把 Secret 挂载进 Pod 读出（`pods/exec` 级别的用户可以绕过 Secret 的 RBAC 读权限），与安全边界冲突。另外，`credentialsSecretRef` 字段注释写的是"in the build namespace"，与实际从业务命名空间读取的行为不一致。

修复方案：

1. 接入 `RegistryProject` 后，控制器直接在 `<ns>-build` 中写入 push robot Secret，不再经过业务命名空间；
2. 废弃从业务命名空间复制默认 push Secret 的逻辑（保留一个版本的兼容期并打印 Warning 事件）；
3. `credentialsSecretRef` 仅用于推送到外部仓库，并明确其所在命名空间与安全含义（修正字段注释）。

## 6. 用户 API

### 6.1 写操作与公共镜像查询：CRD

- **写操作**：`ImageBuild` 以 CRD 暴露，天然具备审计日志、Kubernetes RBAC、GitOps 与状态机语义；`RegistryProject`、`PublicImage` 为集群级资源，仅平台管理员可写。
- **公共镜像查询**：直接通过 Kubernetes API 查询 `PublicImage` CRD（见 3.2 节），支持按标签筛选与 `kubectl` 原生查看。

### 6.2 私有镜像目录查询与删除：`catalog-api`

私有镜像仓库与 Artifact 基数高、变化频繁，不适合存入 etcd。同时，Harbor 的 `repository/tag` 命名（含 `/`、大写字符等）与 Kubernetes `metadata.name` 规则天然不匹配，自研聚合 APIServer 的运维成本与故障影响面也远高于收益。

因此，私有目录采用**轻量无状态 HTTP REST 服务（`catalog-api`）**，挂载在平台网关后，完全复用 Kubernetes 身份与 RBAC（不自建权限模型）：

| 接口 | 方法 | 所需 K8s RBAC 权限（经 SAR 校验） | 说明 |
|---|---|---|---|
| `/v1/namespaces/{ns}/repositories` | `GET` | `list` `imagebuilds`（或 `imagehub-member-view`） | 当前命名空间所属 workspace 的 Harbor 仓库列表 |
| `/v1/namespaces/{ns}/repositories/{repo...}/artifacts` | `GET` | `list` `imagebuilds` | 指定仓库下的 Artifact（tag、digest、大小、推送时间、Trivy 扫描摘要） |
| `/v1/namespaces/{ns}/repositories/{repo...}/artifacts/{ref}` | `GET` | `get` `imagebuilds` | 单个 Artifact 详情（`ref` 支持 tag 或 `sha256:...` digest） |
| `/v1/namespaces/{ns}/repositories/{repo...}/artifacts/{ref}` | `DELETE` | `delete` `imagebuilds`（或 `imagehub-member-edit`） | 删除指定 Artifact |

查询参数与行为：

- **分页**：`page`、`pageSize`（直接透传 Harbor API，默认 `pageSize=20`，最大 `100`）；
- **过滤与排序**：`q`（名称/tag 模糊搜索）、`sort`（如 `-push_time`）、`withScanOverview=true`（附带 Trivy 扫描摘要）；
- **鉴权流程**：请求携带用户 Kubernetes Bearer Token → `catalog-api` 调用 `TokenReview` 解析身份 → 调用 `SubjectAccessReview` 校验该用户对 `{ns}` 的对应权限 → 将 `{ns}` 映射为 `RegistryProject` 对应的 `ws-<workspace>` → 以内部凭据请求 Harbor，Harbor 凭据永不暴露给用户；
- **缓存策略**：仅对只读列表做极短 TTL 内存缓存（5–15s）或直接透传 Harbor，删除操作直接绕过缓存，不引入 Harbor Webhook 与跨组件缓存失效；
- **演进空间**：若后续确有强需求通过 `kubectl get repositories/artifacts` 管理私有镜像，可在 `catalog-api` 同套后端逻辑上补充聚合 APIServer 适配层。

### 6.3 训推界面典型调用流程

在创建训练任务、推理服务或开发机时，镜像选择器分为两个 Tab：

- **公共镜像**：直接请求 K8s API `GET /apis/image.scclabs.dev/v1alpha1/publicimages?labelSelector=image.scclabs.dev/framework=pytorch,image.scclabs.dev/cuda=12.4`；
- **我的镜像**：先调用 `GET /v1/namespaces/{ns}/repositories`，选中仓库后调用 `GET /v1/namespaces/{ns}/repositories/{repo}/artifacts?withScanOverview=true`。

选中后填入**带 digest 的镜像地址**，避免 tag 被覆盖后实验无法复现。

## 7. 项目重命名

### 7.1 结论：建议改名，且优先于新功能完成

- 职责从"构建"扩展到"目录 + 凭据 + 快照 + Harbor 生命周期"，`imgbuild` 名不副实；
- 当前仅有 `ImageBuild` 一个 `v1alpha1` CRD，在引入 `RegistryProject`、`PublicImage` 和新 Secret 名称**之前**完成改名，迁移成本最低，避免新资源上线后立即经历二次迁移。

### 7.2 命名方案

| 项 | 现状 | 建议 |
|---|---|---|
| 仓库 / Go module | `scclabs/imgbuild` | `scclabs/imagehub` |
| Helm Chart / 镜像 | `imgbuild` | `imagehub` |
| CRD API Group | `imgbuild.scclabs.dev` | `image.scclabs.dev` |
| 系统命名空间 | `imgbuild-system` | `imagehub-system` |
| 标签 / Secret 前缀 | `imgbuild-*` | `imagehub-*` / `image.scclabs.dev/*` |

### 7.3 迁移步骤

1. 新 API Group（`image.scclabs.dev/v1alpha1`）下发布 `ImageBuild`（结构不变）；
2. 控制器在一个过渡版本中同时 watch 新旧 Group：旧 `imgbuild.scclabs.dev` 资源只读观察、不再新建 Job，并输出迁移提示事件；
3. 提供 `hack/migrate-api-group.sh` 将存量 `ImageBuild` 复制到新 Group（`ImageBuild` 的 spec 不可变，迁移只需复制 spec 与终态 status）；
4. 下一个版本移除旧 Group；
5. Secret 名称（`imgbuild-registry` 等）保留一个版本的兼容查找。

### 7.4 备选：保持 `imgbuild` 单一职责

保留 `imgbuild` 为纯构建引擎，另起 `registry-operator` 负责 Harbor、凭据与目录。缺点是两者共享 workspace 命名空间契约、Secret 命名与 build 命名空间，拆仓后版本协调成本高。除非团队组织上需要独立维护，否则不推荐。

## 8. 落地计划

| 阶段 | 内容 | 关键产出 |
|---|---|---|
| P1 | 重命名 + 安全边界修复 | `image.scclabs.dev` API Group、Chart / 镜像 / 模块改名、存量 `ImageBuild` 迁移脚本；修正 `credentialsSecretRef` 语义与废弃提示 |
| P2 | Harbor 基础集成与凭据管理 | `RegistryProject`（状态定时同步）、pull/push robot 分离与双槽位轮换、push 凭据直写 `<ns>-build`、合并外部 pull Secret |
| P3 | 公共镜像与私有目录查询 | `PublicImage` CRD（labels 同步 + Harbor 状态轮询）、`ImageBuild.spec.source.publicImageRef`、`catalog-api`（TokenReview + SAR） |
| P4 | 开发机配方回放 | `imgctl devbox export` 采集 CLI、生成 `ImageBuild` |
| P5 | 容器快照 | `ImageBuild.spec.source.container`、`snapshot-agent`、安全审计 |

## 9. 待决问题

1. Harbor 管理员凭据形式：使用系统级 robot（推荐，权限可收敛）还是 admin 账号？
2. workspace 删除时 Harbor 项目的保留期与归档策略？
3. `PublicImage` 是否允许 workspace 管理员发布"团队共享镜像"（介于公共与私有之间）？
4. 快照路线 B 对 containerd 版本与 snapshotter（overlayfs / stargz）的支持范围？
5. 后续规划：是否需要引入镜像签名（cosign）与准入校验（Kyverno / policy-controller）？

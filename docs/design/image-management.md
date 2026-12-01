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
- 不修改 BuildKit Job 现有的安全边界（`baseline` Pod Security、`Localhost` seccomp、Rootless）。

## 2. 总体架构

原则：**Harbor 是镜像与目录的事实来源（Source of Truth），算子负责编排与凭据，平台 API 是用户唯一入口。**

```
                 平台前端 / CLI / kubectl
                          │  (OIDC 身份 + Kubernetes RBAC)
     ┌────────────────────┼──────────────────────────────┐
     │ 写操作：CRD          │ 读操作：聚合 API（虚拟资源）     │
     │  ImageBuild         │  Repository / Artifact        │
     │  ImageSnapshot (新)  │  PublicImage 目录视图          │
     │  RegistryProject(新) │                               │
     └─────────┬──────────┴──────────────┬────────────────┘
               │                         │
      controller-manager           catalog-apiserver
      (Harbor 管理员凭据)            (Harbor 只读凭据)
               │                         │
               └────────► Harbor ◄───────┘
                 项目 / robot 账号 / 配额 / Trivy 扫描 / 保留策略 / webhook
               ▲
               │ push（build 命名空间内的 push robot）
       BuildKit Job（<ns>-build）     snapshot-agent（DaemonSet，特权，imgbuild-system）
```

### 组件与权限划分

同一仓库、同一 Helm Chart，多个二进制与 Deployment，按最小权限隔离：

| 组件 | 职责 | 持有凭据 / 权限 |
|---|---|---|
| `controller-manager` | `ImageBuild` / `ImageSnapshot` / `RegistryProject` / `PublicImage` 协调，robot 签发与轮换，处理 Harbor webhook | Harbor 管理员（或系统级 robot）凭据 |
| `catalog-apiserver` | 聚合 APIServer，提供只读镜像目录与受控删除 | Harbor 只读凭据（删除动作使用受限 robot） |
| `snapshot-agent` | 节点级容器快照导出与推送 | 节点 containerd socket；**不**持有 Harbor 管理员凭据，仅使用任务下发的 push robot |
| BuildKit Job | 镜像构建 | 仅本命名空间 push robot，保持现有安全约束 |

## 3. 公共镜像

### 3.1 Harbor 布局

| Harbor 项目 | 可见性 | 用途 |
|---|---|---|
| `public` | 公开 | 平台维护的标准镜像（PyTorch、CUDA、vLLM、DeepSpeed、Jupyter 等），开启不可变 tag、Trivy 扫描 |
| `dockerhub-proxy`、`nvcr-proxy`、`ghcr-proxy` 等 | 公开或内部 | Harbor Proxy Cache 项目，作为 `config.registryMirrors` 的后端，构建拉取与训推 Pod 拉取共用缓存 |
| `ws-<workspace>` | 私有 | 各 workspace 的私有镜像（见第 5 节） |

公共镜像通过 Harbor 复制规则从 NGC、Docker Hub 等上游同步，或由平台使用 `ImageBuild` 构建后推送至 `public`。拉取公开项目不需要 Secret。

### 3.2 目录元数据：`PublicImage`

训推用户选择镜像时关注框架、CUDA、Python、驱动要求等，仅凭仓库名不足以检索。新增集群级 CRD：

```yaml
apiVersion: image.scclabs.dev/v1alpha1
kind: PublicImage
metadata:
  name: pytorch-2.5-cuda12.4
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
  vulnerabilities:               # 来自 Harbor Trivy 扫描摘要
    critical: 0
    high: 2
  lastSyncTime: "2026-12-01T00:00:00Z"
```

- `spec` 由平台管理员维护（GitOps），`status` 由控制器从 Harbor 回填；
- 同时建议镜像构建时写入 OCI annotation（`org.opencontainers.image.*` 及 `image.scclabs.dev/cuda` 等），便于自动生成 `PublicImage`；
- `ImageBuild.spec.source.baseImage` 支持引用 `PublicImage` 名称（如 `publicimage://pytorch-2.5-cuda12.4`），由控制器解析为带 digest 的地址，保证构建可复现。

## 4. 自定义构建与开发机构建

### 4.1 自定义构建（现有 `ImageBuild` 增强）

保留 `git`、内联 `dockerfile`、`baseImage` + `script` 三种来源，补充：

- `status.scan`：通过 Harbor webhook 回填 Trivy 扫描结果摘要；
- `spec.signing`（可选）：推送后使用 cosign 签名，`status.signature` 记录签名引用；
- `baseImage` 支持 `PublicImage` 引用（见 3.2）；
- 默认推送目标由 `RegistryProject` 决定（`<harbor>/ws-<workspace>/<repository>:<tag>`），不再依赖全局 `config.registry` 与人工 Secret。

### 4.2 开发机构建

两条路线互补，默认推荐路线 A，路线 B 满足"所见即所得"的保存需求。

| 路线 | 做法 | 优点 | 风险 / 限制 |
|---|---|---|---|
| A. 配方回放 | 开发机内 CLI / agent 采集 `pip freeze`、`conda env export`、`apt-mark showmanual` 等，生成 `baseImage` + `script` 的 `ImageBuild` | 可复现、可审计；完全复用无根构建安全边界 | 不包含用户手工修改的任意文件 |
| B. 容器快照 | 新 CRD `ImageSnapshot` 指向开发机 Pod 容器，由节点 `snapshot-agent` 导出容器可写层 diff，叠加在原镜像之上推送 | 与开发机状态完全一致 | 需要特权组件；镜像可能臃肿、不可复现 |

#### 路线 A：配方回放

平台提供 `imgctl devbox export`（或前端按钮）在开发机内执行采集脚本，输出：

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
    baseImage: harbor.example.com/public/pytorch@sha256:...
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

#### 路线 B：`ImageSnapshot`

```yaml
apiVersion: image.scclabs.dev/v1alpha1
kind: ImageSnapshot
metadata:
  name: alice-devbox-20261201
  namespace: my-project
spec:
  podName: devbox-alice-0
  containerName: main
  excludePaths:            # 额外排除路径；Volume 挂载点始终排除
    - /root/.cache
  maxLayerSize: 20Gi
  destination:
    repository: alice/devbox
    tags: ["snapshot-20261201"]
status:
  phase: Succeeded         # Pending | Running | Succeeded | Failed
  nodeName: gpu-node-12
  baseImage: harbor.example.com/public/pytorch@sha256:...
  layerSize: 3.2Gi
  images: [...]
  digest: sha256:...
```

流程：

1. 控制器校验 `podName` 属于 `ImageSnapshot` 所在命名空间且处于 Running；
2. 控制器在 `<ns>-build` 中准备 push robot 凭据，向目标节点的 `snapshot-agent` 下发任务（任务对象位于 `imgbuild-system`，用户不可见、不可创建）；
3. `snapshot-agent` 通过 containerd 获取容器 snapshot 的可写层 diff，过滤 Volume 挂载点与 `excludePaths`，校验大小，生成新 layer，叠加原镜像 manifest/config（更新 `history`、`created`）后推送；
4. 控制器回填 `status`，必要时触发 Harbor 扫描。

安全约束：

- `snapshot-agent` 运行于 `imgbuild-system`（`privileged` Pod Security），只接受控制器下发的任务，不暴露任何 Service；
- 用户只能创建 `ImageSnapshot`，无法直接指定节点或访问 agent；
- agent 不持有 Harbor 管理员凭据，仅使用单次任务下发的命名空间 push robot；
- PVC 上的数据集、checkpoint、`/home` 等挂载内容**不会**进入镜像，需在产品文档中明确说明；
- 快照期间可选冻结容器（`pause`）以保证一致性，默认不冻结。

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
  namespaces: [my-project]   # 由 workspace 命名空间标签自动发现
  storageQuota: 500Gi
  retention:
    keepLastTags: 20
    untaggedDays: 7
  robotTTL: 720h
status:
  harborProjectID: 42
  projectName: ws-my-project
  storageUsed: 120Gi
  pullRobot:
    name: robot$ws-my-project+pull
    expiresAt: "2027-01-01T00:00:00Z"
  pushRobot:
    name: robot$ws-my-project+push
    expiresAt: "2027-01-01T00:00:00Z"
  conditions: [...]
```

- 控制器监听带 `workspace.scclabs.dev/name` 标签的命名空间，自动创建 `RegistryProject`（也可由 `workspace` 算子显式创建）；
- Harbor 接入 OIDC 并按组映射成员角色，用户直接访问 Harbor UI 时权限与平台一致；
- 删除 workspace 时按策略保留或删除 Harbor 项目（默认保留，需管理员确认）。

### 5.2 凭据分发规则

| 凭据 | 权限 | 存放位置 | 使用方 |
|---|---|---|---|
| pull robot | 本项目只读 + `public` 只读 | 业务命名空间 Secret `imgbuild-pull`，并自动加入 `default` ServiceAccount 的 `imagePullSecrets` | 训练 / 推理 / 开发机 Pod |
| push robot | 本项目读写 | **仅** `<ns>-build` 中的 Secret `imgbuild-push` | BuildKit Job、`snapshot-agent` 任务 |
| 外部仓库凭据 | 用户提供 | 业务命名空间中带 `image.scclabs.dev/pull-secret=true` 标签的 `kubernetes.io/dockerconfigjson` Secret | 控制器自动加入 ServiceAccount 的 `imagePullSecrets` |

- robot 账号设置有效期，控制器在到期前（默认剩余 20%）自动轮换并原子更新 Secret，`RegistryProject.status` 上报到期时间；
- 自动 patch 的 ServiceAccount 列表可通过注解 `image.scclabs.dev/inject-pull-secret` 控制（默认仅 `default`）；
- 长期方向：跟进 kubelet ServiceAccount token 镜像凭据提供器（KEP-4412），以短期 token 替代静态 Secret。

### 5.3 现状问题：push 凭据经由业务命名空间

当前 `copyRegistrySecret`（`internal/controller/imagebuild_controller.go`）从**业务命名空间**按 `imgbuild-registry` → `workspace-registry` → `project-registry`（或 `spec.destination.credentialsSecretRef`）读取 push 凭据，再复制到 `<ns>-build`。这意味着 push 凭据必须先存在于业务命名空间，而能在该命名空间创建 Pod 的成员可以把 Secret 挂载进 Pod 读出（`pods/exec` 级别的用户可以绕过 Secret 的 RBAC 读权限），与 AGENTS.md 中"Push 凭证不得暴露给仅拥有业务命名空间 `pods/exec` 权限的普通成员"的安全边界冲突。另外，`credentialsSecretRef` 字段注释写的是"in the build namespace"，与实际从业务命名空间读取的行为不一致。

修复方案：

1. 接入 `RegistryProject` 后，控制器直接在 `<ns>-build` 中写入 push robot Secret，不再经过业务命名空间；
2. 废弃从业务命名空间复制默认 push Secret 的逻辑（保留一个版本的兼容期并打印 Warning 事件）；
3. `credentialsSecretRef` 仅用于推送到外部仓库，并明确其所在命名空间与安全含义（修正字段注释）。

## 6. 用户 API

### 6.1 写操作：CRD

`ImageBuild`、`ImageSnapshot` 以 CRD 暴露，天然具备审计日志、Kubernetes RBAC、GitOps 与状态机语义。`RegistryProject`、`PublicImage` 为集群级资源，仅平台管理员可写。

### 6.2 读操作：聚合 APIServer

镜像目录基数高、变化频繁，不适合存入 etcd。`catalog-apiserver` 以 APIService 方式注册 `catalog.image.scclabs.dev/v1alpha1`，提供虚拟资源：

| 资源 | 作用域 | 动词 | 说明 |
|---|---|---|---|
| `repositories` | Namespaced | `get` `list` | 当前命名空间所属 workspace 的 Harbor 仓库 |
| `artifacts` | Namespaced | `get` `list` `delete` | tag、digest、大小、推送时间、扫描摘要、签名状态 |
| `publicimagecatalog` | Cluster | `get` `list` | `PublicImage` 与 Harbor 实时数据合并视图，支持按 `attributes` 过滤（label selector） |

```sh
kubectl get repositories -n my-project
kubectl get artifacts -n my-project -l repository=alice/devbox
kubectl delete artifact -n my-project alice-devbox.snapshot-20261201
```

- 鉴权复用 Kubernetes：apiserver 将命名空间映射到 Harbor 项目，使用 SubjectAccessReview 判定，Harbor 凭据不对用户暴露；
- 后端查询 Harbor API 并带短期缓存，Harbor webhook 触发缓存失效；
- 前端与 CLI 使用同一套 Kubernetes API，无需单独登录 Harbor；
- Chart 同步提供聚合角色：`imgbuild-member-view` 包含目录读权限，`imgbuild-member-edit` 额外包含 `artifacts` 删除权限。

### 6.3 Harbor webhook

`controller-manager` 暴露 webhook 端点（仅集群内或经 mTLS），接收 `PUSH_ARTIFACT`、`SCANNING_COMPLETED`、`DELETE_ARTIFACT`、`QUOTA_EXCEED` 事件，用于：

- 回填 `ImageBuild` / `ImageSnapshot` / `PublicImage` 的扫描与 digest 状态；
- 失效 `catalog-apiserver` 缓存；
- 更新 `RegistryProject.status.storageUsed` 并发出配额告警事件。

### 6.4 过渡方案

若需更快上线，可先以 REST BFF 服务挂在平台网关之后提供目录读取，自行实现基于 OIDC 的鉴权；后续迁移到聚合 APIServer。该方案需要额外维护一套权限模型，不建议长期使用。

## 7. 项目重命名

### 7.1 结论：建议改名，并在 v1 之前完成

- 职责从"构建"扩展到"目录 + 凭据 + 快照 + Harbor 生命周期"，`imgbuild` 名不副实；
- API 仍为 `v1alpha1`，且 #6 刚完成组织迁移，现在改名成本最低；v1 之后改名需要 CRD 转换与长期兼容。

### 7.2 命名方案

| 项 | 现状 | 建议 |
|---|---|---|
| 仓库 / Go module | `scclabs/imgbuild` | `scclabs/imagehub` |
| Helm Chart / 镜像 | `imgbuild` | `imagehub` |
| CRD API Group | `imgbuild.scclabs.dev` | `image.scclabs.dev` |
| 聚合 API Group | — | `catalog.image.scclabs.dev` |
| 系统命名空间 | `imgbuild-system` | `imagehub-system` |
| 标签 / Secret 前缀 | `imgbuild-*` | `imagehub-*` / `image.scclabs.dev/*` |

### 7.3 迁移步骤

1. 新 API Group 下发布 `ImageBuild` `v1alpha1`（结构不变）；
2. 控制器在一个过渡版本中同时 watch 新旧 Group：旧 `imgbuild.scclabs.dev` 资源只读观察、不再新建 Job，并输出迁移提示事件；
3. 提供 `hack/migrate-api-group.sh` 将存量 `ImageBuild` 复制到新 Group（`ImageBuild` 的 spec 不可变，迁移只需复制 spec 与终态 status）；
4. 下一个版本移除旧 Group；
5. Secret 名称（`imgbuild-registry` 等）保留一个版本的兼容查找。

### 7.4 备选：保持 `imgbuild` 单一职责

保留 `imgbuild` 为纯构建引擎，另起 `registry-operator` 负责 Harbor、凭据与目录。缺点是两者共享 workspace 命名空间契约、Secret 命名与 build 命名空间，拆仓后版本协调成本高。除非团队组织上需要独立维护，否则不推荐。

## 8. 落地计划

| 阶段 | 内容 | 关键产出 |
|---|---|---|
| P1 | 安全修复 + Harbor 基础集成 | `RegistryProject`、pull/push robot 分离与轮换、push 凭据直写 `<ns>-build`、废弃业务命名空间复制逻辑 |
| P2 | 重命名 | `image.scclabs.dev` API Group、Chart / 镜像 / 模块改名、迁移脚本 |
| P3 | 目录与公共镜像 | `PublicImage`、`catalog-apiserver`、Harbor webhook、`baseImage` 引用 `PublicImage` |
| P4 | 开发机配方回放 | 采集 CLI、生成 `ImageBuild` |
| P5 | 容器快照 | `ImageSnapshot`、`snapshot-agent`、安全审计 |

## 9. 待决问题

1. Harbor 管理员凭据形式：使用系统级 robot（推荐，权限可收敛）还是 admin 账号？
2. workspace 删除时 Harbor 项目的保留期与归档策略？
3. `PublicImage` 是否允许 workspace 管理员发布"团队共享镜像"（介于公共与私有之间）？
4. 快照路线 B 对 containerd 版本与 snapshotter（overlayfs / stargz）的支持范围？
5. 是否需要镜像签名的准入校验（如 Kyverno / sigstore policy-controller）强制只运行已签名镜像？

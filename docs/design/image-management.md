# 训推平台镜像管理设计（`kubeport` + `workspace` + `imgbuild` + Harbor）

- 状态：草案（Draft）
- 适用范围：公共镜像、自定义构建、开发机构建、私有镜像拉取凭据、`kubeport` 集成 Harbor、`workspace` 算子凭据编排与 `imgbuild` 边界定义

## 1. 背景与目标

训推平台需要完整的镜像管理能力：

1. 用户可以浏览并使用平台维护的公共镜像；
2. 用户可以自定义构建镜像，或将开发机（DevBox）环境保存为镜像；
3. 私有镜像的拉取/推送凭据由平台自动管理，用户无需手工维护 Secret；
4. 以 Harbor 作为镜像仓库，由 `kubeport` 向前端与用户提供统一的镜像管理 API。

### 核心设计原则

- **只有集群内异步镜像构建任务使用 CRD（`ImageBuild`）**：其余目录查询、公共镜像展示、Artifact 删除均由 `kubeport` 直接聚合 Harbor 原生 API，不新增多余 CRD 或聚合 APIServer；
- **Harbor 项目与凭据同步归属 `workspace` 算子（方案 A）**：利用 K8s 控制器调谐能力保障 Harbor 项目、双槽位 robot 轮换与 Secret 防漂移；
- **`imgbuild` 保持单一职责且不重命名**：继续作为无根镜像构建执行引擎（`imgbuild.scclabs.dev/v1alpha1`），对 Harbor 零直接耦合。

### 非目标

- 不在 `imgbuild` 内实现 Harbor 目录代理、Webhook 或公共镜像 CRD；
- 不替代 Harbor 自身的存储、复制、Trivy 扫描与保留策略能力；
- 不修改 BuildKit Job 现有的安全边界（`baseline` Pod Security、`Localhost` seccomp、Rootless）；
- 镜像签名（cosign）与准入校验（Kyverno / policy-controller）暂不纳入当前阶段。

## 2. 总体架构与组件分工

```
                      平台前端 / CLI
                            │ (平台 OIDC 身份 + workspace 权限)
                            ▼
                        kubeport
               ┌────────────┼────────────┐
               │            │            │
     Harbor REST API   K8s API      K8s API
   (公共镜像/私有目录/  (创建/查询    (管理外部私有仓库
    扫描摘要/删除)      ImageBuild)   Pull Secret)
               │            │            │
               ▼            ▼            │
            Harbor      imgbuild         │
               ▲       (构建算子)         │
               │            │            │
               │            ▼            ▼
      workspace 算子    <ns>-build     <ns> (业务命名空间)
    (项目/配额/双槽位   - BuildKit Job - pull robot Secret
     robot 签发与轮换)  - push Secret  - 外部 pull Secret
```

### 各组件职责与凭据隔离

| 组件 | 职责 | 持有凭据 / 权限 | 是否需要改动 |
|---|---|---|---|
| **`kubeport`** | 聚合 Harbor API 提供镜像管理接口（公共镜像、私有仓库/Artifact 查询与删除、扫描结果）；提交 `ImageBuild`；管理用户外部仓库 Pull Secret；发起开发机配方回放 | Harbor 只读 + 受限删除系统级 robot 凭据；K8s API 权限 | **新增 Harbor 集成模块** |
| **`workspace` 算子** | 随 workspace 生命周期创建/管理 Harbor 项目 `ws-<workspace>`；签发并双槽位轮换 pull/push robot；将 pull Secret 写入 `<ns>` 并注入 SA，将 push Secret **直接写入 `<ns>-build`** | Harbor 管理员（或项目创建级系统 robot）凭据 | **新增 Harbor 项目与凭据调谐** |
| **`imgbuild`** | 仅负责 `ImageBuild` CRD 编排：在 `<ns>-build` 内执行无根 BuildKit 构建并推送，同步构建日志查看权限（未来可选扩展容器快照） | **无 Harbor 凭据**；仅读取 `<ns>-build` 中的 push Secret 与 `<ns>` 中用户外部 pull Secret | **不改名**；仅修复 push 凭据读取路径与合并外部 pull Secret |
| **Harbor** | 镜像存储、OCI 分发、Proxy Cache、上游复制、Trivy 扫描、保留策略、配额 | — | 配置 `public`、Proxy Cache 项目及系统级 robot |

### 关于 `imgbuild` 本项目是否还需要

**仍然需要，且职责更清晰，无需重命名。**

- Harbor 仅负责镜像存储与分发，不具备集群内构建能力；
- `kubeport` 是平台门户/API 聚合层，不应直接承担集群内 Rootless BuildKit Job 编排、`<ns>-build` 隔离命名空间维护、Seccomp Profile 配置、构建状态机与成员日志 RBAC 同步；
- 只有当平台**完全不提供**集群内自定义构建（或将构建全部交给外部 CI 如 GitLab CI / Tekton）时，`imgbuild` 才不再需要；
- 在本方案下，`imgbuild` 保持 `scclabs/imgbuild` 与 `imgbuild.scclabs.dev/v1alpha1` 不变，避免改名与 CRD 迁移成本。

## 3. Harbor 布局与公共镜像

### 3.1 Harbor 项目规划

| Harbor 项目 | 可见性 | 用途 |
|---|---|---|
| `public` | 公开 | 平台维护的标准训推镜像（PyTorch、CUDA、vLLM、DeepSpeed、Jupyter 等），开启不可变 tag、自动 Trivy 扫描 |
| `dockerhub-proxy`、`nvcr-proxy`、`ghcr-proxy` | 公开或内部 | Harbor Proxy Cache 项目，作为 BuildKit `registryMirrors` 与节点 containerd mirror 的后端 |
| `ws-<workspace>` | 私有 | 各 workspace 的私有镜像（由 `workspace` 算子自动创建与维护） |

### 3.2 公共镜像目录（由 `kubeport` 聚合）

不再引入 `PublicImage` CRD，公共镜像直接以 Harbor `public` 项目为事实来源：

- **元数据来源**：
  - 镜像构建或同步入 `public` 时，在镜像 OCI annotation 或 Harbor Artifact Label 中写入结构化属性（如 `category=training`、`framework=pytorch`、`cuda=12.4`、`python=3.11`、`minDriverVersion=550`）；
  - 如需展示中文说明、推荐排序或"已废弃"标记，可在 `kubeport` 侧维护轻量配置/元数据表按 `repository:tag` 补充，避免引入额外 CRD 同步链路。
- **使用方式**：用户在 `kubeport` 前端选择公共镜像创建训练/推理任务或 `ImageBuild` 时，`kubeport` 自动填入**带 digest 的完整镜像地址**（`harbor.example.com/public/pytorch@sha256:...`），保证可复现。

## 4. `kubeport` 集成 Harbor 方案

### 4.1 接入方式与鉴权

- **Harbor 侧凭据**：为 `kubeport` 配置受限系统级 robot（具备 `public` 只读、所有 `ws-*` 项目的 repository/artifact 读取与删除权限；**不**赋予项目创建、全局配置修改权限）；
- **用户鉴权**：所有请求进入 `kubeport` 后，先校验平台用户的 workspace 成员角色（`view` 可查、`edit` 可删与构建），再由 `kubeport` 将 `workspace` 映射为 Harbor 项目 `ws-<workspace>` 发起代理请求；
- **安全约束**：
  - 严禁前端直接透传任意 Harbor 项目名，必须由后端根据用户所属 workspace 强制拼装 `ws-<workspace>` 或限定为 `public`；
  - Harbor robot 凭据仅存于 `kubeport` 后端，绝不下发给前端或用户。

### 4.2 `kubeport` 对外 API 设计

| 能力 | 建议接口 | 权限要求 | 后端实现 |
|---|---|---|---|
| 公共镜像列表 | `GET /api/v1/images/public` | 登录用户 | 查询 Harbor `public` 项目 Artifacts（可带 30–60s 内存缓存），按 `category`/`framework`/`cuda`/`q` 过滤，合并元数据与 Trivy 扫描摘要 |
| 私有仓库列表 | `GET /api/v1/workspaces/{ws}/image-repositories` | workspace `view` | 代理 `GET /api/v2.0/projects/ws-{ws}/repositories`，支持 `page`、`pageSize`、`q` |
| 私有 Artifact 列表 | `GET /api/v1/workspaces/{ws}/image-repositories/{repo}/artifacts` | workspace `view` | 代理 Harbor Artifacts 接口（带 `with_tag=true&with_scan_overview=true`），支持分页、按 tag/push_time 排序 |
| Artifact 详情 | `GET /api/v1/workspaces/{ws}/image-repositories/{repo}/artifacts/{ref}` | workspace `view` | 返回完整镜像地址（含 digest）、大小、推送时间、OCI labels、Trivy 漏洞详情 |
| 删除 Artifact | `DELETE /api/v1/workspaces/{ws}/image-repositories/{repo}/artifacts/{ref}` | workspace `edit` | 调用 Harbor 删除接口（支持按 digest 或指定 tag 删除） |
| 配额与用量查询 | `GET /api/v1/workspaces/{ws}/image-quota` | workspace `view` | 查询 Harbor `ws-{ws}` 项目配额与已用存储 |
| 触发镜像构建 | `POST /api/v1/workspaces/{ws}/image-builds` | workspace `edit` | 创建 `imgbuild.scclabs.dev/v1alpha1` `ImageBuild`（自动填入 `destination.registry: <harbor>/ws-<ws>`） |
| 查询构建任务与日志 | `GET /api/v1/workspaces/{ws}/image-builds[/{name}/logs]` | workspace `view` | 查询 `<ns>` 下 `ImageBuild` 及 `<ns>-build` 下对应 BuildKit Pod 日志 |
| 管理外部拉取凭据 | `CRUD /api/v1/workspaces/{ws}/image-pull-secrets` | workspace `edit` | 在 `<ns>` 中读写带 `imgbuild.scclabs.dev/pull-secret=true` 标签的 `dockerconfigjson` Secret，并同步到 SA `imagePullSecrets` |

> 说明：由于 `repo` 可能包含斜杠（如 `alice/devbox`），`kubeport` 调用 Harbor API 时需按 Harbor 规范对 `repo` 进行**二次 URL 编码**（`/` → `%252F`）。

### 4.3 缓存与一致性

- 公共镜像列表可做 30–60s 内存缓存；
- 私有仓库/Artifact 列表直连 Harbor 或仅做 5–15s 极短 TTL 缓存，删除操作直接跳过/清除对应 key；
- **无需引入 Harbor Webhook**，减少回调地址暴露与跨组件缓存失效复杂度。

### 4.4 训推界面镜像选择器流程

1. **公共镜像 Tab**：调用 `GET /api/v1/images/public?category=training&framework=pytorch&cuda=12.4`；
2. **我的镜像 Tab**：先查 `image-repositories`，再查 `artifacts`；
3. 选中后回填**带 digest 的镜像引用**给训练/推理/开发机表单。

## 5. Harbor 项目与凭据编排（方案 A：`workspace` 算子）

由现有 `workspace` 算子承担 Harbor 项目与凭据生命周期管理，确保与 workspace 命名空间强一致且具备防漂移能力。

### 5.1 Harbor 项目管理

- 创建 workspace 时，自动在 Harbor 创建私有项目 `ws-<workspace>`，并配置默认存储配额与保留策略（如每个仓库保留最近 20 个 tag、清理 7 天前的 untagged artifact）；
- 配置 Harbor OIDC 组映射（可选），保证需要直接使用 Harbor UI 的成员权限与平台一致；
- 删除 workspace 时按策略保留或归档 Harbor 项目（默认保留，防止误删生产镜像）。

### 5.2 凭据分发规则

| 凭据 | Harbor 权限 | 写入位置 | 使用方 |
|---|---|---|---|
| pull robot | `ws-<workspace>` 只读 + `public` 只读 | 业务命名空间 `<ns>` Secret `workspace-registry-pull`，并自动注入 `default` SA 的 `imagePullSecrets` | 训练 / 推理 / 开发机 Pod |
| push robot | `ws-<workspace>` 读写 | **仅**写入 `<ns>-build` Secret `workspace-registry` | `imgbuild` BuildKit Job |
| 外部仓库凭据 | 用户提供 | `<ns>` 中带 `imgbuild.scclabs.dev/pull-secret=true` 标签的 `dockerconfigjson` Secret（由 `kubeport` 创建） | 业务 Pod（SA `imagePullSecrets`）+ `imgbuild` 构建期拉取私有 `baseImage` |

### 5.3 双槽位无中断轮换

Harbor 刷新单个 robot 的 secret 会**立即使旧密钥失效**，而 kubelet 同步 Secret 存在延迟窗口，原地刷新会导致正在拉镜像的 Pod 或在途构建出现 401。`workspace` 算子采用双槽位（`a` / `b`）轮换：

1. 当前槽位（如 `robot$ws-<ws>+pull-a`）剩余有效期低于 20% 时，创建另一槽位 robot（`pull-b`）；
2. 将 `pull-b` 凭据原子写入目标 Secret，记录切换时间；
3. 等待宽限期（默认 10 分钟，覆盖 kubelet 缓存与在途构建）后，删除旧槽位 robot（`pull-a`）。

`push` robot 同理使用 `push-a` / `push-b` 双槽位轮换，直接更新 `<ns>-build` 中的 `workspace-registry`。

## 6. `imgbuild` 边界收敛与必要改动

本方案下 `imgbuild` **不接入 Harbor API、不改名、不新增 CRD**，仅做以下收敛与修复：

### 6.1 修复 push 凭据安全边界（现状缺陷）

当前 `copyRegistrySecret`（`internal/controller/imagebuild_controller.go`）从**业务命名空间 `<ns>`** 读取 `imgbuild-registry` → `workspace-registry` → `project-registry` 再复制到 `<ns>-build`。这使得拥有 `<ns>` 内 Pod 创建/`pods/exec` 权限的普通成员可以通过挂载 Secret 读出 push 凭据，破坏了安全边界；同时 `credentialsSecretRef` 字段注释写的是 "in the build namespace"，与代码实现不一致。

改动方案：

1. **优先直接读取 `<ns>-build` 中的 `workspace-registry`**（由 `workspace` 算子直接写入），不再要求 push 凭据出现在业务命名空间 `<ns>`；
2. 废弃从业务命名空间复制默认 push Secret 的逻辑（保留一个版本兼容期并输出 Warning 事件）；
3. `spec.destination.credentialsSecretRef` 明确仅用于推送外部仓库，并统一注释与实际行为。

### 6.2 支持构建期拉取外部私有基础镜像

当用户在 `<ns>` 中配置了外部私有仓库的 pull Secret（带标签 `imgbuild.scclabs.dev/pull-secret=true`）时，`imgbuild` 控制器在 `<ns>-build` 为 BuildKit 生成运行时 `dockerconfigjson` 时，将其与 `<ns>-build` 内的 push Secret 合并（域名冲突时以 push Secret 优先）。由于外部 pull Secret 本就归业务命名空间用户所有，读取它不会扩大权限面。

### 6.3 开发机构建

- **路线 A（推荐，配方回放）**：`kubeport` 或开发机内 CLI 采集 `pip freeze`、`conda env export`、`apt-mark showmanual` 等，调用 `kubeport` API 生成标准 `ImageBuild`（`baseImage` + `script`），**`imgbuild` 现有能力可直接支持，无需改动**；
- **路线 B（后续按需，容器快照）**：若后续确有"所见即所得"保存开发机需求，在 `ImageBuild.spec.source` 中增加 `container` 来源字段，配合节点 `snapshot-agent` 导出可写层并复用 `<ns>-build` 的 push Secret 推送，不新增独立 CRD。

## 7. 落地计划

| 阶段 | 负责项目 | 关键产出 |
|---|---|---|
| P1 | `imgbuild` + `workspace` 算子 | `workspace` 算子接入 Harbor（创建 `ws-<ws>`、双槽位 pull/push robot、pull 写 `<ns>`、push 直写 `<ns>-build`）；`imgbuild` 修复 `copyRegistrySecret` 安全边界并支持合并外部 pull Secret |
| P2 | `kubeport` | 集成 Harbor REST API：公共镜像目录、私有仓库/Artifact 列表与扫描摘要、Artifact 删除、配额查询、外部 Pull Secret 管理、对接 `ImageBuild` 构建与日志 |
| P3 | `kubeport` + CLI | 开发机配方回放（采集环境生成 `ImageBuild`） |
| P4（按需） | `imgbuild` | 容器快照（`ImageBuild.spec.source.container` + `snapshot-agent`） |

## 8. 待决问题

1. `workspace` 算子访问 Harbor 的凭据形式：使用具备项目创建权限的系统级 robot 还是 admin 账号？
2. `kubeport` 对公共镜像补充元数据（中文描述、推荐排序、废弃标记）是直接基于 Harbor Artifact Label / OCI Annotation，还是在 `kubeport` 数据库维护一张轻量配置表？
3. workspace 删除时，Harbor 项目 `ws-<workspace>` 的保留期与清理策略？
4. 若同一 Harbor 同时服务多套 K8s 集群，项目命名是否需要增加集群前缀（如 `<cluster>-ws-<workspace>`）以避免冲突？

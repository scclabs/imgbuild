# ImgBuild (`imgbuild`)

`ImgBuild`（仓库 `scclabs/imgbuild`）是在 Kubernetes 集群内执行容器镜像构建并推送至 OCI 仓库的算子。默认采用零特权用户态构建执行器（`imgbuild-executor`，无需节点级自定义 seccomp、setuid 或 user namespace），兼容标准 `restricted` Pod Security Standard，同时支持可选 `RuntimeClassName` 沙箱（如 `gvisor`/`kata`）与 Rootless BuildKit 向后兼容模式。每个 `ImageBuild`（`imgbuild.scclabs.dev/v1alpha1`，简称 `imb`）支持从 Git 仓库、内联 `Dockerfile` 或 `baseImage` + `script` 构建镜像。

## 核心能力

- **隔离构建命名空间 `<ns>-build`**：构建 Job 运行在独立的 `<ns>-build` 命名空间中。默认 `userspace` 模式强制执行 `restricted` Pod 安全标准（UID `1000`、`readOnlyRootFilesystem: true`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]`、`RuntimeDefault` seccomp），防止业务命名空间 `pods/exec` 权限接触 Push Secret，且 `RUN` 命令通过 `proot` 隔离无法访问挂载的仓库凭据。
- **多种构建模式与可选沙箱**：支持默认零特权 `userspace` 模式（无 `RUN` 指令走零解包 Fast Path，含 `RUN` 指令通过 `proot` 执行），支持通过 `config.runtimeClassName` 为构建 Pod 指定 `gvisor` / `kata` 等沙箱运行时，也可通过 `config.builderMode=buildkit` 回退至 Rootless BuildKit（`baseline` PSS）。
- **多种构建源与凭据合并**：支持 Git、内联 `dockerfile`、`baseImage` + `script`；优先从 `<ns>-build` 查找 Push Secret，并自动合并带 `imgbuild.scclabs.dev/pull-secret=true` 标签的拉取凭据。
- **镜像加速与 Workspace 集成**：支持 `config.registryMirrors` 拉取缓存代理（拉取失败自动回退源仓库），并自动将业务命名空间 `project-member-*` RoleBinding 投影为 `<ns>-build` 只读权限。

## CRD 概览

| 资源 | Group / Version | 简称 | 作用域 | 说明 |
|---|---|---|---|---|
| `ImageBuild` | `imgbuild.scclabs.dev/v1alpha1` | `imb` | Namespaced | 不可变构建声明（`source` + `destination`），上报 `phase`、`images`、`digest` 与构建耗时 |

## 快速开始

安装 Chart 并配置默认推送仓库域名（未配置时需在每个 `ImageBuild` 中显式指定 `spec.destination.registry`）：

```bash
helm install imgbuild oci://ghcr.io/scclabs/charts/imgbuild \
  --version 0.5.0 \
  --namespace imgbuild-system --create-namespace \
  --set config.registry=harbor.example.com
```

验证安装：

```bash
kubectl -n imgbuild-system get deploy imgbuild
kubectl get imb -A
```

## 文档索引

| 文档 | 内容 |
|---|---|
| [docs/architecture.md](docs/architecture.md) | 安全隔离边界、Push/Pull 凭据分离、Workspace 集成与 RBAC 角色 |
| [docs/crd.md](docs/crd.md) | `ImageBuild` spec/status 字段、构建源类型与镜像推送地址规则 |
| [docs/deployment.md](docs/deployment.md) | Helm 安装、Seccomp 分发、Registry Mirrors 与 Chart / CLI 参数 |
| [docs/development.md](docs/development.md) | 本地开发校验命令、目录结构与发布流程 |

## 许可证

Apache License 2.0，详见 [LICENSE](LICENSE)。

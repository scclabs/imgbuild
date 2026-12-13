# ImgBuild (`imgbuild`)

`ImgBuild`（仓库 `scclabs/imgbuild`）是在 Kubernetes 集群内构建容器镜像并推送到 OCI 仓库的算子。

- 构建由零特权用户态执行器 `imgbuild-executor` 完成，分 clone、build、push 三个阶段执行。它不需要 setuid、user namespace 或节点级自定义 seccomp，满足 `restricted` Pod Security Standard。
- 可选 `RuntimeClassName` 沙箱（如 `gvisor`、`kata`）。
- 资源为 `ImageBuild`（`imgbuild.scclabs.dev/v1alpha1`，简称 `imb`），可从 Git 仓库、内联 `Dockerfile` 或 `baseImage` + `script` 构建镜像。

## 核心能力

- **隔离构建命名空间 `<ns>-build`**：
  - 构建 Job 运行在由算子创建的 `<ns>-build` 中，该命名空间强制 `restricted` PSS（UID `1000`、`readOnlyRootFilesystem`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]`、`RuntimeDefault` seccomp）。
  - 删除业务命名空间时，算子自动回收对应的 `<ns>-build`。
- **多阶段特权拆分**：
  - `clone` 仅拉取 Git 源码或 SHA-256 校验的 HTTPS 归档；默认不挂载凭据，仅在显式配置 `credentialsSecretRef`（且带 `imgbuild.scclabs.dev/source-secret=true` 标签）时挂载白名单源凭据键。
  - `build` 在 `proot` 隔离根文件系统中执行不可信的 `RUN`，只读挂载拉取凭据与显式标记 `imgbuild.scclabs.dev/build-secret=true` 的构建密钥，物理不挂载推送凭据，并输出 OCI 布局。
  - `push`（以及多架构 `index`）不运行用户代码，只校验 OCI 布局并推送，是唯一挂载推送凭据的容器。
- **SSRF 与网络防护**：在 IP 层逐连接校验，覆盖 DNS rebinding、代理路由与重定向。始终拒绝 loopback、link-local 与云元数据地址；私有网段仅对配置的仓库、镜像代理和白名单主机放行。可选为每个构建命名空间创建 NetworkPolicy（默认拒绝 RFC1918/CGNAT/ULA/link-local）。
- **凭据**：
  - 推送 Secret `imgbuild-registry`（或 `credentialsSecretRef`）放在 `<ns>-build` 中。
  - 拉取凭据为带 `imgbuild.scclabs.dev/pull-secret=true` 标签的 Secret。
  - 默认模式（`registry.enabled=false`）下算子对 Secret 保持纯只读；启用可选 Harbor 集成（`registry.enabled=true`）时按需渲染最小范围的仓库凭据管理 RBAC。
- **高效推送**：
  - 基础镜像层跨仓库挂载、不重复上传。
  - 多 tag 只推送一次 manifest。
  - 成功构建立即回收 Job 与 Pod。
  - 终态 `ImageBuild` 的调谐只读缓存、不写 API。

## CRD 概览

| 资源 | Group / Version | 简称 | 作用域 | 说明 |
|---|---|---|---|---|
| `ImageBuild` | `imgbuild.scclabs.dev/v1alpha1` | `imb` | Namespaced | 不可变构建声明（Git / Archive / 内联 `Dockerfile` / `baseImage` + `script`），支持多架构、远端层缓存与 `RUN --mount` |
| `ImageBuildTemplate` | `imgbuild.scclabs.dev/v1alpha1` | `imbt` | Namespaced | 可复用构建模板，支持标准 Vixie Cron 定时触发、注解手动触发与历史构建清理 |
| `ImageRegistry` | `imgbuild.scclabs.dev/v1alpha1` | `imr` | Namespaced | 可选 Harbor 仓库编排（`registry.enabled=true` 时启用），自动管理项目、配额策略与双槽位轮转机器人凭据 |

## 快速开始

```bash
helm install imgbuild oci://ghcr.io/scclabs/charts/imgbuild \
  --namespace imgbuild-system --create-namespace \
  --set config.registry=harbor.example.com

# 为命名空间 team-a 准备推送凭据（首个构建也会自动创建 team-a-build）
kubectl create namespace team-a-build
kubectl -n team-a-build create secret docker-registry imgbuild-registry \
  --docker-server=harbor.example.com --docker-username=robot --docker-password='***'

kubectl -n team-a apply -f config/samples/imgbuild_v1alpha1_imagebuild.yaml
kubectl -n team-a get imb -w
```

## 文档索引

| 文档 | 内容 |
|---|---|
| [docs/architecture.md](docs/architecture.md) | 三阶段构建、安全边界、凭据、网络防护与 RBAC |
| [docs/crd.md](docs/crd.md) | `ImageBuild` spec/status 字段、构建源类型与镜像推送地址规则 |
| [docs/deployment.md](docs/deployment.md) | Helm 安装、凭据、网络控制、缓存与 Chart / CLI 参数 |
| [docs/development.md](docs/development.md) | 本地开发校验命令、目录结构与发布流程 |
| [docs/implementation-plan.md](docs/implementation-plan.md) | 架构极简化、解耦、安全加固与性能优化实施方案 |

## 许可证

Apache License 2.0，详见 [LICENSE](LICENSE)。

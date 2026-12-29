# ImgBuild (`imgbuild`)

`ImgBuild`（仓库 `scclabs/imgbuild`）是在 Kubernetes 集群内构建容器镜像并推送到 OCI 仓库的算子。

- 构建由零特权用户态执行器 `imgbuild-executor` 完成，分 clone/fetch-archive、build、push（或直接外部镜像导入 `copy`）阶段执行。它不需要 setuid、user namespace 或节点级自定义 seccomp，满足 `restricted` Pod Security Standard。
- 可选 `RuntimeClassName` 沙箱（如 `gvisor`、`kata`）。
- 资源为 `ImageBuild`（`imgbuild.scclabs.dev/v1alpha1`，简称 `imb`），可从 Git 仓库、HTTPS 归档（tar/tar.gz/zip）、外部 OCI 镜像直接导入、内联 `Dockerfile` 或 `baseImage` + `script`/`packages` 构建镜像。

## 核心能力

- **隔离构建命名空间 `<ns>-build`**：
  - 构建 Job 运行在由算子创建的 `<ns>-build` 中，该命名空间强制 `restricted` PSS（UID `1000`、`readOnlyRootFilesystem`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]`、`RuntimeDefault` seccomp）。
  - 删除业务命名空间时，算子自动回收对应的 `<ns>-build`。
- **多阶段特权拆分**：
  - `clone` 仅拉取 Git 源码或 SHA-256 校验的 HTTPS 归档（tar/tar.gz/zip）；默认不挂载凭据，仅在显式配置 `credentialsSecretRef`（且带 `imgbuild.scclabs.dev/source-secret=true` 标签）时挂载白名单源凭据键。
  - `build` 在 `proot` 隔离根文件系统中执行不可信的 `RUN`，只读挂载拉取凭据与显式标记 `imgbuild.scclabs.dev/build-secret=true` 的构建密钥，物理不挂载推送凭据，并输出稀疏 OCI 布局（支持 `gzip` 与 OCI 1.1 `zstd` 压缩）。
  - `push`（以及外部镜像直接导入 `copy`）不运行用户代码，只校验 OCI 布局或远端镜像大小并推送，是唯一挂载推送凭据的容器。
- **AI/GPU 大镜像适配**：
  - 支持 Kubernetes Generic Ephemeral Volume 作为大镜像构建临时盘（`--build-scratch-storage-class`）、可配置 `/tmp` 上限、总镜像体积硬限（默认 `50Gi`）、平台构建期加速源环境注入（`--build-run-env`，不污染最终镜像 `ENV`）、`baseImage` 保留原 `USER` + 结构化 `apt`/`pip`/`conda` 依赖安装及非阻塞 GPU 驱动库冲突静态提示。
- **SSRF 与网络防护**：在 IP 层逐连接校验，覆盖 DNS rebinding、代理路由与重定向。始终拒绝 loopback、link-local 与云元数据地址；私有网段仅对配置的仓库、镜像代理和白名单主机放行。可选为每个构建命名空间创建 NetworkPolicy（默认拒绝 RFC1918/CGNAT/ULA/link-local）。
  - **⚠️ 默认关闭**：`config.buildNetworkPolicy.enabled` 默认为 `false`，此时 `<ns>-build` 中没有任何 NetworkPolicy。上述 IP 层校验只作用于**执行器自身**发起的连接，**不覆盖 `RUN` 子进程自己发起的连接**：默认配置下不可信的 `RUN` 可以直连集群内其他服务与私网地址并外带数据。生产环境建议设为 `true`，并用 `config.buildNetworkPolicy.allowedNamespaces` 放行集群内 registry；如 registry 位于私网段，还需按 [docs/deployment.md](./docs/deployment.md) 调整 `deniedCIDRs`。详见「[网络访问控制](./docs/deployment.md#网络访问控制)」。
- **凭据**：
  - 默认模式（`--push-auth-mode=build-namespace-secret`）：推送 Secret `imgbuild-registry`（或 `credentialsSecretRef`）放在 `<ns>-build` 中，算子对 Secret 保持纯只读。
  - 平台免常驻推送凭据模式（`--push-auth-mode=token-exchange`）：算子仅在自身系统命名空间持有只读挂载的最小权限 System Robot，按需通过标准 OCI Distribution v2 Bearer Token Exchange 为每次构建换取单仓库短效 JWT 写入 `<ns>-build` 临时 Secret（`imgbuild-job-*`），Job 终态立即删除，零具体仓库厂商私有 API 依赖。
  - 拉取凭据为 `<ns>-build` 中带 `imgbuild.scclabs.dev/pull-secret=true` 标签的 Secret（`token-exchange` 模式下还会自动为同租户私有基础镜像、公共前缀及经 `registryMirrors` 改写的代理仓库换取只读短效 pull Token，并挂载到独立高优先级凭据目录）。
- **高性能与大规模扩展**：
  - **执行器侧**：基础镜像层跨仓库挂载、多 tag 并发推送、OCI 1.1 `zstd` 压缩、按步前缀远端层缓存（`v2` 元数据，向后兼容 `v1`）、`O(subtree)` 目录索引 `MetaStore`、中间阶段 rootfs 用完即毁、原子 flock 安全真 LRU 本地缓存。
  - **控制面侧**：终态 `ImageBuild` 调谐零 API 读写、水平分片 Informer 内存隔离（`O(N/K)`）、`O(1)` 并发限流与事件驱动排队即时唤醒。
- **精简算子 RBAC**：Helm Chart 仅安装算子自身运行所需 RBAC，不内置租户成员 `ClusterRole` 或 `aggregate-to-*` 聚合规则；租户对 `ImageBuild` 与 `<ns>-build` 构建日志的访问权限由外部配置（例如通过 `workspace` Chart 的 `rbac.extraAggregatedRoles`）。

## CRD 概览

| 资源 | Group / Version | 简称 | 作用域 | 说明 |
|---|---|---|---|---|
| `ImageBuild` | `imgbuild.scclabs.dev/v1alpha1` | `imb` | Namespaced | 不可变构建声明（Git / Archive / 外部镜像导入 / 内联 `Dockerfile` / `baseImage` + `script`/`packages`），支持目标平台选择、远端层缓存与 `RUN --mount` |

## 快速开始

```bash
helm install imgbuild oci://ghcr.io/scclabs/charts/imgbuild \
  --namespace imgbuild-system --create-namespace \
  --set config.registry=registry.example.com

# 为命名空间 team-a 准备推送凭据（首个构建也会自动创建 team-a-build）
kubectl create namespace team-a-build
kubectl -n team-a-build create secret docker-registry imgbuild-registry \
  --docker-server=registry.example.com --docker-username=robot --docker-password='***'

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

## 许可证

Apache License 2.0，详见 [LICENSE](LICENSE)。

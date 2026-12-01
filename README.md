# ImgBuild (`imgbuild`)

`ImgBuild`（仓库 `scclabs/imgbuild`）是一款基于无根 BuildKit（Rootless BuildKit）在 Kubernetes 集群内构建容器镜像的算子。每个 `ImageBuild` 资源（`imgbuild.scclabs.dev/v1alpha1`）支持从 Git 仓库、内联 `Dockerfile` 或 `baseImage` + `script` 脚本配方构建镜像并推送至目标 OCI 仓库。

每次构建均作为独立 Job 运行在所属项目的隔离构建命名空间 `<project>-build` 中，强制执行 `baseline` Pod 安全标准。BuildKit 以无特权（Rootless）模式配合 `Localhost` seccomp 配置文件运行，详见 [Seccomp 配置文件](#seccomp-配置文件)。项目成员仅获得构建命名空间内 Job、Pod 与日志的只读权限，无法读取镜像仓库 Push Secret。

## 使用示例

在业务命名空间中创建一个 `ImageBuild` 资源：

```yaml
apiVersion: imgbuild.scclabs.dev/v1alpha1
kind: ImageBuild
metadata:
  name: fileserver
  namespace: my-project
spec:
  source:
    git:
      url: https://github.com/scclabs/fileserver.git
      revision: main
      contextPath: .
      dockerfilePath: Dockerfile
  destination:
    repository: team/fileserver
    tags:
      - v1
```

构建源支持三种模式：`git`、内联 `dockerfile`，或 `baseImage` + `script`（自动生成在 `baseImage` 上执行脚本的 `Dockerfile`）。当同时提供内联 `dockerfile` 时优先于仓库内 Dockerfile；所有路径限制在上下文目录内。

`destination` 还可通过 `registry` 与 `credentialsSecretRef` 为单次构建指定自定义目标仓库与 `dockerconfigjson` 凭据 Secret，覆盖全局默认配置。

`status` 会持续上报构建阶段（`Pending`、`Running`、`Succeeded` 或 `Failed`）、推送成功的 `images` 列表、镜像 `digest` 及构建起止时间；默认推送目标地址格式为 `<registry>/<namespace>/<repository>:<tag>`。

## 安装部署

算子通过 Helm Chart 与多架构容器镜像发布：

```sh
helm install imgbuild oci://ghcr.io/scclabs/charts/imgbuild --version 0.3.0 \
  --namespace imgbuild-system --create-namespace \
  --set config.registry=harbor.example.com
```

Chart 用于配置全局默认推送仓库 `config.registry`、BuildKit 构建器镜像及 Git 克隆镜像。若未设置 `config.registry` 且 `ImageBuild` 未单独指定仓库，构建将立即失败并提示原因。

### Seccomp 配置文件

构建 Pod 使用受限的 `Localhost` seccomp 配置 `operator/imgbuild.json`（由 `config.seccompProfile` 指定）。容器运行时默认配置会拦截 rootlesskit 所需的 user namespace 调用，而 `baseline` Pod 安全级别又禁止 `Unconfined`；因此我们基于运行时默认策略补齐 rootlesskit 所需调用并移除高危系统调用，源文件位于 [`charts/imgbuild/files/seccomp/imgbuild.json`](charts/imgbuild/files/seccomp/imgbuild.json)。

该文件需由 kubelet 从节点的 seccomp 目录加载；如果目标节点缺失该文件，构建 Pod 将无法启动。开启以下参数即可通过集群内已安装的 [Security Profiles Operator](https://github.com/kubernetes-sigs/security-profiles-operator) 自动分发至各节点（`/var/lib/kubelet/seccomp/operator/imgbuild.json`）：

```sh
--set seccompProfile.install=true
```

使用 `config.excludeNodes` 可将构建 Pod 排除在不支持或未安装该配置的节点之外。

### 镜像加速代理（Registry Mirrors）

通过 `config.registryMirrors` 可将构建拉取基础镜像的请求透明转发至集群内缓存镜像代理（仅作用于拉取阶段，不影响推送目标）：

```yaml
config:
  registryMirrors:
    docker.io: mirror.example.com/docker.io
    ghcr.io: mirror.example.com/ghcr.io
```

若镜像代理请求失败，BuildKit 会自动回退至源仓库拉取。

Chart 同时创建供 `workspace` 算子自动聚合的成员角色：`imgbuild-member-edit`、`imgbuild-member-view` 以及在隔离构建命名空间授予只读日志权限的 `imgbuild-build-view`。

## 命名空间与 Workspace 契约

`imgbuild` 可运行在任意 Kubernetes 命名空间中，同时无缝集成 `workspace` 算子：

- Workspace 标识解析优先读取 `workspace.scclabs.dev/name`，兼容历史 `workspace.scclabs.dev/project`，缺省回退至命名空间名本身；
- Push 凭证按 `imgbuild-registry` → `workspace-registry` → `project-registry` 顺序自动查找（亦可由 `spec.destination.credentialsSecretRef` 显式指定）；
- 带 workspace/project 标签且前缀为 `project-member-` 的成员角色绑定会自动只读投影至 `<namespace>-build` 隔离构建命名空间。

## 设计文档

- [训推平台镜像管理设计（Harbor 集成）](docs/design/image-management.md)

## 开发与校验

```sh
make test          # 运行 envtest 集成测试与单元测试
make lint          # 运行 golangci-lint
make helm-lint     # 校验 Helm Chart
make helm-template # 使用默认值渲染 Helm Chart
```

`charts/imgbuild/templates/crd.yaml` 与 `config/crd/bases/imgbuild.scclabs.dev_imagebuilds.yaml` 保持同步（由 `make manifests` 更新）。

## 发布

推送 `v<major>.<minor>.<patch>` 标签将自动发布多架构镜像 `ghcr.io/scclabs/imgbuild:<version>` 与 Helm Chart `oci://ghcr.io/scclabs/charts/imgbuild:<version>`。

## 许可证

Apache License 2.0。

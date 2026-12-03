# ImgBuild (`imgbuild`)

`ImgBuild`（仓库 `scclabs/imgbuild`）是基于无根 BuildKit（Rootless BuildKit）在 Kubernetes 集群内执行镜像构建并推送至 OCI 仓库的算子。每个 `ImageBuild`（`imgbuild.scclabs.dev/v1alpha1`，简称 `imb`）支持从 Git 仓库、内联 `Dockerfile` 或 `baseImage` + `script` 构建镜像。

## 目录

- [架构与安全边界](#架构与安全边界)
- [安装部署](#安装部署)
- [算子与 Chart 配置](#算子与-chart-配置)
- [ImageBuild 资源](#imagebuild-资源)
- [Workspace 与凭据集成](#workspace-与凭据集成)
- [开发与校验](#开发与校验)
- [发布](#发布)

## 架构与安全边界

`imgbuild` 只负责 `ImageBuild` CRD 编排与 BuildKit Job 执行，不直接调用 Harbor 等仓库 API：

- **隔离构建命名空间 `<ns>-build`**：每次构建作为独立 Kubernetes `Job` 运行在 `<ns>-build` 命名空间中，强制执行 `baseline` Pod 安全标准与 Rootless BuildKit（UID `1000`，`Localhost` seccomp `operator/imgbuild.json`）。项目成员仅在 `<ns>-build` 中获得 Job、Pod 与日志的只读权限（`imgbuild-build-view`），无法读取镜像仓库 Push Secret。
- **Push / Pull 凭据分离**：Push Secret 优先直接从 `<ns>-build` 读取（避免业务命名空间中拥有 `pods/exec` 的成员读出写权限凭据）；业务命名空间 `<ns>` 中带 `imgbuild.scclabs.dev/pull-secret=true` 标签的外部 `dockerconfigjson` Secret 会合并进 BuildKit 运行时配置，用于拉取私有基础镜像（域名冲突时以 Push Secret 为准）。
- **跨命名空间清理**：由于 Kubernetes OwnerReference 不能跨命名空间，控制器通过 finalizer `imgbuild.scclabs.dev/finalizer` 在删除 `ImageBuild` 时清理 `<ns>-build` 中的 Job、Dockerfile ConfigMap 与运行时 Secret。

## 安装部署

```bash
helm install imgbuild oci://ghcr.io/scclabs/charts/imgbuild \
  --version 0.4.1 \
  --namespace imgbuild-system --create-namespace \
  --set config.registry=harbor.example.com
```

Chart 会安装 `ImageBuild` CRD、ClusterRole/Binding（含供 `workspace` 聚合的 `imgbuild-member-edit`、`imgbuild-member-view` 与隔离构建命名空间只读角色 `imgbuild-build-view`）、ServiceAccount 与算子 Deployment。若未设置 `config.registry` 且 `ImageBuild` 未单独指定 `spec.destination.registry`，构建将立即失败。

### Seccomp 配置文件

BuildKit Job 使用受限的 `Localhost` seccomp 配置 `operator/imgbuild.json`（由 `config.seccompProfile` 指定）。容器运行时默认配置会拦截 rootlesskit 所需的 user namespace 系统调用，而 `baseline` Pod 安全级别禁止 `Unconfined`；因此 Chart 在 [`charts/imgbuild/files/seccomp/imgbuild.json`](charts/imgbuild/files/seccomp/imgbuild.json) 中提供了基于运行时默认策略补齐 rootlesskit 所需调用并移除高危调用的配置文件。

该文件需存在于调度目标节点的 kubelet seccomp 目录（`/var/lib/kubelet/seccomp/operator/imgbuild.json`）。若集群已安装 [Security Profiles Operator](https://github.com/kubernetes-sigs/security-profiles-operator)，可开启自动分发：

```bash
--set seccompProfile.install=true
```

对于未安装该配置的节点，可通过 `config.excludeNodes` 将构建 Pod 排除。

### 镜像加速代理（Registry Mirrors）

通过 `config.registryMirrors` 可将拉取基础镜像的请求转发至集群内缓存镜像代理（仅作用于拉取阶段，不影响推送目标；代理失败时 BuildKit 自动回退至源仓库）：

```yaml
config:
  registryMirrors:
    docker.io: mirror.example.com/docker.io
    ghcr.io: mirror.example.com/ghcr.io
```

## 算子与 Chart 配置

### Chart 参数（`charts/imgbuild/values.yaml`）

| 参数 | 默认值 | 说明 |
|---|---|---|
| `image.repository` / `image.tag` / `image.pullPolicy` | `ghcr.io/scclabs/imgbuild` / Chart `appVersion` / `IfNotPresent` | 算子镜像 |
| `replicas` | `1` | 算子副本数 |
| `leaderElection` | `false` | `--leader-elect` |
| `extraArgs` | `[]` | 追加的算子命令行参数 |
| `config.registry` | `""` | 默认推送仓库域名（如 `harbor.example.com`） |
| `config.registryProjectPrefix` | `""` | 默认仓库项目前缀；空字符串表示与命名空间同名（1:1 对应 `workspace` 算子创建的项目），兼容旧集群可设为 `ws-` |
| `config.registryInsecure` | `false` | 是否允许纯 HTTP 推送 |
| `config.builderImage` | `moby/buildkit:v0.34.1-rootless` | Rootless BuildKit 镜像 |
| `config.gitImage` | `alpine/git:v2.54.0` | Git 克隆 initContainer 镜像 |
| `config.seccompProfile` | `operator/imgbuild.json` | 构建 Pod 的 `Localhost` seccomp 路径 |
| `config.registryMirrors` | `{}` | 基础镜像拉取加速代理映射 |
| `config.excludeNodes` | `[]` | 禁止调度构建 Pod 的节点列表 |
| `seccompProfile.install` / `seccompProfile.name` | `false` / `imgbuild` | 是否通过 Security Profiles Operator 分发 `SeccompProfile` |
| `resources` | requests `50m`/`128Mi`，limits `512Mi` | 算子资源 |

### 算子命令行参数

`--registry`、`--registry-project-prefix`（默认 `""`）、`--registry-insecure`、`--builder-image`、`--git-image`、`--seccomp-profile`、`--registry-mirror`（可重复，格式 `host=mirror`）、`--exclude-node`（可重复）、`--leader-elect`、`--health-probe-bind-address`（`:8081`）、`--metrics-bind-address`（`0`）、`--metrics-secure`（`true`）、`--enable-http2`（`false`）。

## ImageBuild 资源

`spec` 不可变（修改构建需要新建 `ImageBuild`）：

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
      revision: main          # 默认 HEAD
      contextPath: .          # 默认 .
      dockerfilePath: Dockerfile
    # 或内联 dockerfile: "..."（与 git 并存时优先于仓库内 Dockerfile）
    # 或 baseImage + script（自动生成在 baseImage 上以 root 执行 POSIX 脚本的 Dockerfile）
  destination:
    # registry: custom.registry.example.com  # 可选，覆盖全局 --registry（且不拼接项目前缀）
    # credentialsSecretRef: my-push-secret   # 可选，显式指定推送凭据 Secret
    repository: team/fileserver
    tags:
      - v1
```

默认推送地址格式为 `<registry>/<registryProjectPrefix><namespace>/<repository>:<tag>`（`registryProjectPrefix` 默认为空，即 `<registry>/<namespace>/<repository>:<tag>`）。当 `spec.destination.registry` 显式覆盖时，目标地址直接为 `<destination.registry>/<repository>:<tag>`。

`status` 上报 `phase`（`Pending` / `Running` / `Succeeded` / `Failed`）、`message`、`images`、`digest`、`startTime` 与 `completionTime`。构建超时时间为 1 小时（含克隆与推送）。

## Workspace 与凭据集成

- **Workspace 标识**：构建命名空间标签优先读取 `workspace.scclabs.dev/name`，兼容历史 `workspace.scclabs.dev/project`，缺省回退至业务命名空间名称；
- **Push 凭据查找顺序**：按 `imgbuild-registry` → `workspace-registry` → `project-registry`（或 `spec.destination.credentialsSecretRef`）查找 `kubernetes.io/dockerconfigjson` Secret。**优先在 `<ns>-build` 中查找**；若仅存在于业务命名空间 `<ns>`，控制器兼容回退并在事件中发出 `DeprecatedPushSecretLocation` 告警；
- **外部 Pull 凭据合并**：业务命名空间 `<ns>` 中带 `imgbuild.scclabs.dev/pull-secret=true` 标签的 `dockerconfigjson` Secret 会自动合并到 BuildKit 运行时配置中；
- **成员日志权限同步**：业务命名空间 `<ns>` 中带 workspace/project 标签且名称以 `project-member-` 开头的 `RoleBinding` 会自动以 `imgbuild-build-view` 投影至 `<ns>-build`。

## 开发与校验

```bash
make manifests generate  # 生成 CRD、RBAC、Webhook 与 DeepCopy 并同步至 charts/imgbuild/templates/crd.yaml
make fmt vet             # 格式化与静态检查
make test                # 运行单元测试与 envtest 集成测试
make lint                # 运行 golangci-lint
make helm-lint           # 校验 Helm Chart
make helm-template       # 使用默认值渲染 Helm Chart
```

`charts/imgbuild/templates/crd.yaml`、`config/crd/bases/*`、`config/rbac/role.yaml` 与 `**/zz_generated.*.go` 均为生成物，禁止手工修改。

## 发布

推送 `v<major>.<minor>.<patch>` 标签触发 [`.github/workflows/release.yml`](.github/workflows/release.yml)，构建多架构镜像 `ghcr.io/scclabs/imgbuild:<version>` 与 OCI Helm Chart `oci://ghcr.io/scclabs/charts/imgbuild:<version>`（`version` 与 `appVersion` 均为标签版本）。发布前同步更新 `charts/imgbuild/Chart.yaml` 中的版本。

## 许可证

Apache License 2.0，详见 [LICENSE](LICENSE)。

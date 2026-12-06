# 安装与配置

## Helm 安装

```bash
helm install imgbuild oci://ghcr.io/scclabs/charts/imgbuild \
  --version 0.4.3 \
  --namespace imgbuild-system --create-namespace \
  --set config.registry=harbor.example.com
```

Chart 会安装 `ImageBuild` CRD、ClusterRole/Binding（含供 `workspace` 聚合的 `imgbuild-member-edit`、`imgbuild-member-view` 与隔离构建命名空间只读角色 `imgbuild-build-view`）、ServiceAccount 与算子 Deployment。若未设置 `config.registry` 且 `ImageBuild` 未单独指定 `spec.destination.registry`，构建将立即失败。

验证安装：

```bash
kubectl -n imgbuild-system get deploy imgbuild
kubectl get imb -A
```

## Seccomp 配置文件

BuildKit Job 使用受限的 `Localhost` seccomp 配置 `operator/imgbuild.json`（由 `config.seccompProfile` 指定）。容器运行时默认配置会拦截 rootlesskit 所需的 user namespace 系统调用，而 `baseline` Pod 安全级别禁止 `Unconfined`；因此 Chart 在 [`charts/imgbuild/files/seccomp/imgbuild.json`](../charts/imgbuild/files/seccomp/imgbuild.json) 中提供了基于运行时默认策略补齐 rootlesskit 所需调用并移除高危调用的配置文件。

该文件需存在于调度目标节点的 kubelet seccomp 目录（`/var/lib/kubelet/seccomp/operator/imgbuild.json`）。若集群已安装 [Security Profiles Operator](https://github.com/kubernetes-sigs/security-profiles-operator)，可开启自动分发：

```bash
--set seccompProfile.install=true
```

对于未安装该配置的节点，可通过 `config.excludeNodes` 将构建 Pod 排除。

## 镜像加速代理（Registry Mirrors）

通过 `config.registryMirrors` 可将拉取基础镜像的请求转发至集群内缓存镜像代理（仅作用于拉取阶段，不影响推送目标；代理失败时 BuildKit 自动回退至源仓库）：

```yaml
config:
  registryMirrors:
    docker.io: mirror.example.com/docker.io
    ghcr.io: mirror.example.com/ghcr.io
```

## Chart 参数（`charts/imgbuild/values.yaml`）

| 参数 | 默认值 | 说明 |
|---|---|---|
| `image.repository` / `image.tag` / `image.pullPolicy` | `ghcr.io/scclabs/imgbuild` / Chart `appVersion` / `IfNotPresent` | 算子镜像 |
| `replicas` | `1` | 算子副本数 |
| `leaderElection` | `false` | `--leader-elect`（开启时自动安装选主 `Role`/`RoleBinding`） |
| `maxConcurrentReconciles` | `16` | `--max-concurrent-reconciles`，并发调谐工作协程数 |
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
| `imagePullSecrets`、`nodeSelector`、`tolerations`、`affinity`、`podAnnotations`、`podLabels` | 空 | 常规调度与元数据 |
| `nameOverride` / `fullnameOverride` | `""` | 资源命名 |

## 算子命令行参数

| 参数 | 默认值 | 说明 |
|---|---|---|
| `--registry` | `""` | 默认推送仓库域名 |
| `--registry-project-prefix` | `""` | 默认仓库项目前缀 |
| `--registry-insecure` | `false` | 允许纯 HTTP 推送 |
| `--builder-image` | `moby/buildkit:v0.34.1-rootless` | Rootless BuildKit 镜像 |
| `--git-image` | `alpine/git:v2.54.0` | Git 克隆 initContainer 镜像 |
| `--seccomp-profile` | `operator/imgbuild.json` | 构建 Pod 的 `Localhost` seccomp 路径 |
| `--registry-mirror` | — | 可重复，格式 `host=mirror` |
| `--exclude-node` | — | 可重复，禁止调度构建 Pod 的节点名 |
| `--leader-elect` | `false` | 选主开关 |
| `--max-concurrent-reconciles` | `16` | 并发调谐工作协程数 |
| `--health-probe-bind-address` | `:8081` | `/healthz`、`/readyz` |
| `--metrics-bind-address` | `0` | 指标服务地址 |
| `--metrics-secure` | `true` | 指标走 HTTPS |
| `--enable-http2` | `false` | 是否启用 HTTP/2 |

# 架构与安全边界

`imgbuild` 只负责 `ImageBuild` CRD 编排与构建 Job 执行（默认零特权 `userspace` 执行器 `imgbuild-executor`，可选 `buildkit` 兼容模式），不直接调用 Harbor 等仓库 API。

## 安全隔离边界

- **隔离构建命名空间 `<ns>-build`**：每次构建作为独立 Kubernetes `Job` 运行在 `<ns>-build` 命名空间中。
  - **默认 `userspace` 模式**：命名空间强制执行 `restricted` Pod 安全标准。构建 Pod 及克隆 initContainer 均以非 root UID `1000` 运行，启用 `readOnlyRootFilesystem: true`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]` 与 `RuntimeDefault` seccomp；仅通过 `EmptyDir` 挂载 `/workspace/src`、`/workspace/work` 与 `/tmp`。构建阶段中的 `RUN` 指令在 `proot` 隔离的目标镜像根文件系统中运行，且子进程环境变量仅保留镜像 `ENV`/`ARG`，不会泄露宿主容器挂载的 `DOCKER_CONFIG`（`/var/run/imgbuild/docker/config.json`）。
  - **兼容 `buildkit` 模式**：命名空间强制执行 `baseline` Pod 安全标准，使用 Rootless BuildKit（UID `1000`、`SETUID`/`SETGID`、`Localhost` seccomp `operator/imgbuild.json`；若配置了 `runtimeClassName` 且未显式指定 `seccompProfile`，自动改用 `RuntimeDefault`）。
  - **可选沙箱隔离**：通过 `config.runtimeClassName`（如 `gvisor` 或 `kata`）为构建 Pod 指定内核隔离运行时。
  - **成员只读隔离**：项目成员仅在 `<ns>-build` 中获得 Job、Pod 与日志的只读权限（`imgbuild-build-view`），无法读取镜像仓库 Push Secret。
- **Push / Pull 凭据分离**：Push Secret 优先直接从 `<ns>-build` 读取（避免业务命名空间中拥有 `pods/exec` 的成员读出写权限凭据）；业务命名空间 `<ns>` 中带 `imgbuild.scclabs.dev/pull-secret=true` 标签的外部 `dockerconfigjson` Secret 会合并进运行时 Docker 配置，用于拉取私有基础镜像（域名冲突时以 Push Secret 为准）。
- **跨命名空间清理**：由于 Kubernetes `OwnerReference` 不能跨命名空间，控制器通过 finalizer `imgbuild.scclabs.dev/finalizer` 在删除 `ImageBuild` 时清理 `<ns>-build` 中的 Job、Dockerfile ConfigMap 与运行时 Secret。

## Workspace 与凭据集成

- **Workspace 标识**：算子从业务命名空间读取 `workspace.scclabs.dev/name`（兼容历史 `workspace.scclabs.dev/project`，缺省回退至业务命名空间名称）后，在 `<ns>-build` Namespace 上写入 `imgbuild.scclabs.dev/workspace` 标签标识归属工作区，避免写入受 `workspace-namespace-label-guard` `ValidatingAdmissionPolicy` 限制的 `workspace.scclabs.dev/*` Namespace 标签；Job、Pod、ConfigMap、Secret 与 RoleBinding 仍保留 `workspace.scclabs.dev/name` 与 `workspace.scclabs.dev/project` 标签。
- **Push 凭据查找顺序**：按 `imgbuild-registry` → `workspace-registry` → `project-registry`（或 `spec.destination.credentialsSecretRef`）查找 `kubernetes.io/dockerconfigjson` Secret。**优先在 `<ns>-build` 中查找**；若仅存在于业务命名空间 `<ns>`，控制器兼容回退并在事件中发出 `DeprecatedPushSecretLocation` 告警。
- **外部 Pull 凭据合并**：业务命名空间 `<ns>` 中带 `imgbuild.scclabs.dev/pull-secret=true` 标签的 `dockerconfigjson` Secret 会自动合并到构建容器的运行时 Docker 配置中。
- **成员日志权限同步**：业务命名空间 `<ns>` 中带 workspace/project 标签且名称以 `project-member-` 开头的 `RoleBinding` 会自动以 `imgbuild-build-view` 投影至 `<ns>-build`。

## RBAC 角色说明

Chart 安装以下集群角色：

- `<fullname>`：算子控制器自身权限（读写 `<ns>-build` 中的 Job/ConfigMap/Secret/Namespace/RoleBinding，只读 Pod 状态、只读业务命名空间 RoleBinding/Secret 及 CRD 状态更新）。
- `imgbuild-member-edit` / `imgbuild-member-view`：分别带 `workspace.scclabs.dev/aggregate-to-member: edit` / `view` 标签，供 `workspace` 算子聚合到项目成员角色。
- `imgbuild-build-view`：绑定给 `<ns>-build` 中的项目成员，仅允许只读查看 `jobs`、`pods` 与 `pods/log`，隔离仓库凭据。

## 相关文档

- [CRD 参考](crd.md)
- [安装与配置](deployment.md)
- [开发与发布](development.md)

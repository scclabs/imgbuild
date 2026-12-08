# ImgBuild（`imgbuild`）— 开发与 Agent 指南

`imgbuild` 是在 Kubernetes 集群内构建镜像并推送到 OCI 仓库的算子（`imgbuild.scclabs.dev/v1alpha1`：`ImageBuild`）。构建由零特权用户态执行器 `imgbuild-executor` 分 clone、build、push 三阶段完成，不需要 setuid、userns 或自定义 seccomp；可选 `RuntimeClassName` 沙箱（如 `gvisor` / `kata`）。完整架构、配置与运维说明见 [README.md](./README.md) 及 [docs/](./docs/)。

## 硬性规则

- **严禁直接修改自动生成文件**：`config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`**/zz_generated.*.go`、`charts/imgbuild/templates/crd.yaml`、`charts/imgbuild/templates/clusterrole.yaml`。修改 `*_types.go` 或标记后运行 `make manifests generate`。
- **构建隔离安全边界**：
  - 构建 Job 必须运行在 `<ns>-build` 隔离命名空间内，该命名空间强制 Pod Security `restricted`：非 root UID `1000`、`readOnlyRootFilesystem: true`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]`、`seccompProfile: RuntimeDefault`。
  - 推送 Secret 只能挂载到不运行用户代码的 `push` 容器；`clone` 不挂载任何凭据；`build`（执行 `RUN`）只读挂载拉取凭据。
  - 推送 Secret 放在 `<ns>-build`，不得暴露给仅拥有业务命名空间 `pods/exec` 权限的普通成员。
  - 算子不复制凭据，对 Secret 只有 get/list 权限。
  - 算子的所有写操作必须经过 `guardedClient`，只能写 `*-build` 命名空间和 `ImageBuild`。
  - 执行器的所有出站连接必须经过 `pkg/netguard` 的 IP 层校验。
- **不耦合 Harbor API**：`imgbuild` 只负责 `ImageBuild` CRD 编排与构建 Job 执行，不新增 Harbor REST 客户端或公共镜像 CRD。
- **Kubernetes 日志规范**：日志首字母大写、结尾不加句号、明确资源类型、键值对成对平衡。

## 校验命令

```bash
go test ./...      # 单元测试与 envtest 集成测试（含 e2e 排除时用 make test）
make verify-manifests # 生成物与 Chart 同步检查
make lint          # golangci-lint
make helm-lint     # 校验 Helm Chart
make helm-template # 渲染 Helm Chart 默认模板
```

# ImgBuild（`imgbuild`）— 开发与 Agent 指南

`imgbuild` 是基于无根 BuildKit（Rootless BuildKit）在 Kubernetes 集群内执行镜像构建并推送至 OCI 仓库的算子（`imgbuild.scclabs.dev/v1alpha1`：`ImageBuild`）。完整架构、配置与运维说明见 [README.md](./README.md) 及 [docs/](./docs/)。

## 硬性规则

- **严禁直接修改自动生成文件**：`config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`**/zz_generated.*.go`、`charts/imgbuild/templates/crd.yaml`。修改 `*_types.go` 或标记后运行 `make manifests generate`。
- **构建隔离安全边界**：BuildKit Job 必须运行在 `<ns>-build` 隔离命名空间内（Pod Security `baseline`、`Localhost` seccomp profile `operator/imgbuild.json`）；Push Secret 应直接放在 `<ns>-build`，不得暴露给仅拥有业务命名空间 `pods/exec` 权限的普通成员。
- **不耦合 Harbor API**：`imgbuild` 只负责 `ImageBuild` CRD 编排与 Rootless BuildKit Job 执行，不新增 Harbor REST 客户端或公共镜像 CRD。
- **Kubernetes 日志规范**：日志首字母大写、结尾不加句号、明确资源类型、键值对成对平衡。

## 校验命令

```bash
go test ./...      # 单元测试与 envtest 集成测试（含 e2e 排除时用 make test）
make lint          # golangci-lint
make helm-lint     # 校验 Helm Chart
make helm-template # 渲染 Helm Chart 默认模板
```

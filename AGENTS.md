# ImgBuild（`imgbuild`）— 开发与 Agent 指南

`imgbuild` 是基于无根 BuildKit（Rootless BuildKit）在 Kubernetes 集群内执行镜像构建并推送至 OCI 仓库的算子（API Group：`imgbuild.scclabs.dev/v1alpha1`，资源 Kind：`ImageBuild`）。

## 项目结构

```
cmd/                           Manager 入口（参数与默认镜像/仓库/seccomp 配置解析）
api/v1alpha1/                  ImageBuild CRD Schema（+kubebuilder 标记与状态定义）
api/v1alpha1/zz_generated.*    自动生成文件（严禁手动编辑）
internal/controller/           ImageBuildReconciler（隔离构建命名空间 <ns>-build、凭证同步与 Job 编排）
config/crd/bases/*             生成的 CRD 清单（严禁手动编辑）
config/rbac/role.yaml          生成的 RBAC 清单（严禁手动编辑）
charts/imgbuild/               Helm Chart（含 seccompProfile CRD 资源模板与成员聚合角色）
```

## 核心开发规则

- **严禁直接修改自动生成文件**：`config/crd/bases/*.yaml`、`config/rbac/role.yaml`、`**/zz_generated.*.go`。修改 `*_types.go` 或标记后运行 `make manifests generate` 并同步更新 `charts/imgbuild/templates/`。
- **构建隔离安全边界**：BuildKit Job 必须运行在 `<project>-build` 隔离命名空间内（Pod Security `baseline`、`Localhost` seccomp profile `operator/imgbuild.json`），镜像仓库 Push 凭证不得暴露给仅拥有业务命名空间 `pods/exec` 权限的普通成员。
- **遵循 Kubernetes 日志规范**：日志首字母大写、结尾不加句号、明确指明资源类型、键值对成对平衡。

## 常用校验命令

```bash
make test          # 运行 envtest 集成测试与单元测试
make lint          # 运行 golangci-lint
make helm-lint     # 校验 Helm Chart
make helm-template # 渲染 Helm Chart 默认模板
```

## 发布工作流

推送 `v<major>.<minor>.<patch>` 标签将触发 `.github/workflows/release.yml` 构建多架构镜像 `ghcr.io/scclabs/imgbuild:<version>` 与 OCI Helm Chart `oci://ghcr.io/scclabs/charts/imgbuild:<version>`。

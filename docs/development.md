# 开发与发布

## 常用校验命令

```bash
make manifests generate  # 生成 CRD、RBAC、Webhook 与 DeepCopy 并同步至 charts/imgbuild/templates/crd.yaml
make fmt vet             # 格式化与静态检查
make test                # 运行单元测试与 envtest 集成测试（排除 e2e）
make lint                # 运行 golangci-lint
make helm-lint           # 校验 Helm Chart
make helm-template       # 使用默认值渲染 Helm Chart
```

[`charts/imgbuild/templates/crd.yaml`](../charts/imgbuild/templates/crd.yaml)、[`config/crd/bases/`](../config/crd/bases/)、[`config/rbac/role.yaml`](../config/rbac/role.yaml) 与 `**/zz_generated.*.go` 均为生成物，禁止手工修改。

## 目录结构

```text
api/v1alpha1/          ImageBuild CRD 类型定义与生成的 DeepCopy
cmd/main.go            Manager 入口与命令行参数
cmd/executor/          imgbuild-executor 用户态执行器 CLI 入口
internal/controller/   ImageBuildReconciler 调谐逻辑与 envtest 测试
pkg/executor/          用户态 OCI 构建器（Fast Path、PRoot、MetaStore、Registry）
pkg/imagebuild/        构建 Job 渲染（userspace / buildkit）、DockerConfig 合并与构建源生成
pkg/naming/            资源与命名空间命名工具
config/                Kustomize 清单、CRD、RBAC 与 samples
charts/imgbuild/       Helm Chart 与 seccomp 配置文件
test/e2e/              Kind 端到端测试
```

## 发布

推送 `v<major>.<minor>.<patch>` 标签触发 [`.github/workflows/release.yml`](../.github/workflows/release.yml)：使用 ko 构建多架构算子镜像 `ghcr.io/scclabs/imgbuild:<version>`（`linux/amd64,linux/arm64`），使用 Docker Buildx 构建多架构执行器镜像 `ghcr.io/scclabs/imgbuild-executor:<version>`（`linux/amd64,linux/arm64`），并发布 OCI Helm Chart `oci://ghcr.io/scclabs/charts/imgbuild:<version>`（`version` 与 `appVersion` 均为标签版本）。发布前需同步更新 [`charts/imgbuild/Chart.yaml`](../charts/imgbuild/Chart.yaml) 中的版本。

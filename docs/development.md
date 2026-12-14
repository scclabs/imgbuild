# 开发与发布

## 常用校验命令

```bash
make manifests generate  # 生成 CRD、RBAC 与 DeepCopy，并同步到 Chart 的 crd.yaml 与 clusterrole.yaml
make verify-manifests    # 生成物与 Chart 副本不一致时失败
make fmt vet             # 格式化与静态检查
make test                # 运行单元测试与 envtest 集成测试（排除 e2e）
go test -bench . -run ^$ ./internal/controller ./pkg/...  # 性能基准
make lint                # 运行 golangci-lint
make helm-lint           # 校验 Helm Chart
make helm-template       # 使用默认值渲染 Helm Chart
```

[`charts/imgbuild/templates/crd.yaml`](../charts/imgbuild/templates/crd.yaml)、[`charts/imgbuild/templates/clusterrole.yaml`](../charts/imgbuild/templates/clusterrole.yaml)、[`config/crd/bases/`](../config/crd/bases/)、[`config/rbac/role.yaml`](../config/rbac/role.yaml) 与 `**/zz_generated.*.go` 均为生成物，禁止手工修改。

## 目录结构

```text
api/v1alpha1/          ImageBuild CRD 类型定义与生成的 DeepCopy
cmd/main.go            Manager 入口与命令行参数（与 Chart、文档的一致性由 main_test.go 校验）
cmd/executor/          imgbuild-executor CLI：clone / fetch-archive / build / push / copy / git-askpass
internal/controller/   ImageBuild / BuildNamespaceGC 调谐器、并发限流、观测、Token Exchange 编排、分片缓存与写守卫
pkg/executor/          用户态 OCI 构建器（Dockerfile 解析、PRoot、流式层/zstd、zip/tar 归档、步级前缀与原子 LRU 缓存、OCI 布局、远端镜像导入）
pkg/netguard/          SSRF 防护与安全 HTTP 工具：IP 层拨号校验、代理目标/严格 DNS 校验、重定向与读取上限、URL 脱敏
pkg/imagebuild/        多阶段构建 Job / 外部镜像导入 Copy Job 渲染、Dockerfile 合成与构建源/资源校验
pkg/ocitoken/          标准 OCI Distribution v2 Bearer Token Exchange 客户端与基于 BuildKit AST 的同租户/代理基础镜像解析
pkg/metrics/           Prometheus 构建指标
pkg/naming/            标签、注解、命名空间命名与跨包终止消息契约
config/                生成的 CRD、RBAC 与 samples（部署统一使用 Helm Chart）
charts/imgbuild/       Helm Chart
test/e2e/              端到端测试（通过 Helm 部署）
```

## 发布

推送 `v<major>.<minor>.<patch>` 标签触发 [`.github/workflows/release.yml`](../.github/workflows/release.yml)：使用 ko 构建多架构算子镜像 `ghcr.io/scclabs/imgbuild:<version>`（`linux/amd64,linux/arm64`），使用 Docker Buildx 构建多架构执行器镜像 `ghcr.io/scclabs/imgbuild-executor:<version>`（`linux/amd64,linux/arm64`），并发布 OCI Helm Chart `oci://ghcr.io/scclabs/charts/imgbuild:<version>`（`version` 与 `appVersion` 均为标签版本）。发布前需同步更新 [`charts/imgbuild/Chart.yaml`](../charts/imgbuild/Chart.yaml) 中的版本。

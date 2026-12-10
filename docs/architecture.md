# 架构与安全边界

`imgbuild` 只负责 `ImageBuild` CRD 编排与构建 Job 执行，不调用 Harbor 等仓库的管理 API。

## 构建流程

```text
<ns>/ImageBuild ──▶ operator ──▶ <ns>-build/Job (restricted PSS)
                                   ├─ init  clone  ── Git 源码 ──▶ /workspace/src (emptyDir)
                                   ├─ init  build  ── Dockerfile ──▶ /workspace/oci (OCI 布局)
                                   └─ main  push   ── 校验布局 ──▶ registry
```

1. 首个 `ImageBuild` 到来时，算子创建 `<ns>-build`，并打上三个标签：
   - `app.kubernetes.io/managed-by=imgbuild`
   - `imgbuild.scclabs.dev/source-namespace=<ns>`
   - `pod-security.kubernetes.io/enforce=restricted`
2. 算子检查推送 Secret 是否就绪，并按元数据列出拉取 Secret，然后创建 Job。内联 Dockerfile 通过 Pod 注解和 downward API 投射到 `build` 容器，不再创建 ConfigMap。
3. `push` 容器把镜像 digest 写入终止消息。算子写入 `status.digest` 与 `status.images` 后立即删除成功的 Job。失败的 Job 保留到 `jobTTL`，便于查看日志；带 `imgbuild.scclabs.dev/retain-job=true` 注解的构建会保留 Job。
4. 构建失败时，`status.message` 指出第一个非零退出的容器及其终止消息尾部。终止消息策略为 `FallbackToLogsOnError`，所以没有终止消息时取日志尾部。

## 三阶段特权拆分

| 容器 | 运行用户代码 | 挂载凭据 | 可写卷 |
|---|---|---|---|
| `clone` | 否（`git`，仅 https，不跟随重定向，解析地址固定） | 无 | `src`、`tmp` |
| `build` | 是（`RUN` 在 `proot` 隔离根文件系统中执行） | 拉取 Secret（只读） | `work`、`oci`、`tmp`（`src` 只读） |
| `push` | 否（纯 Go） | 拉取 Secret、推送 Secret（只读） | `tmp`（`oci` 只读） |

- `push` 用 `os.Root` 打开 OCI 布局，并逐个校验 blob 的 sha256 与大小，因此 `build` 阶段即使被攻破，也无法借符号链接或伪造的 blob 让 `push` 读取布局之外的文件。
- 基础镜像层不写入布局。`build` 在 `imgbuild-sources.json` 中记录这些层来自哪个仓库，`push` 推送时跨仓库挂载或直接复制，避免重复下载和上传。
- 所有容器以 UID `1000` 运行，并启用 `readOnlyRootFilesystem`、`allowPrivilegeEscalation: false`、`capabilities.drop: [ALL]` 与 `RuntimeDefault` seccomp。Pod 不挂载 ServiceAccount token，不注入 Service 环境变量。每个 `emptyDir` 都有大小上限。
- 可选 `config.runtimeClassName`（`gvisor`、`kata`）提供内核级隔离。

## 网络防护（SSRF）

- 执行器在建立每条连接前校验解析出的 IP，因此 DNS rebinding 与重定向到内网的请求同样会被拦截。
- loopback、link-local（含 `169.254.169.254`）、组播、未指定地址以及 `localhost`、`metadata.*`、`kubernetes.default` 等名称始终被拒绝。
- 私有网段（RFC 1918、CGNAT、ULA）默认拒绝。只有 `--registry` 主机、镜像代理主机、`--allowed-host` 中的主机以及 `--allowed-cidr` 地址段例外。
- HTTP 重定向最多 5 次，禁止从 https 降级到 http。
- `--registry-insecure` 只对 `--registry` 主机生效，其他仓库始终校验 TLS。
- 控制面在创建 Job 前拒绝两类明显的目标：`spec.source.git.url` 与 `spec.destination.registry` 使用上述被拒绝的名称或 IP 字面量。
- `--build-network-policy` 在每个 `<ns>-build` 中创建 NetworkPolicy `imgbuild-build`，作为网络层兜底：
  - 拒绝所有入站。
  - 出站放行 DNS。
  - 默认拒绝集群内任意业务 Pod 横向流量，仅对 `--build-allowed-namespace` 中显式配置的命名空间放行（例如集群内私有仓库命名空间），防止不可信 `RUN` 命令绕过执行器 Go 层校验扫描集群内服务。
  - 放行除 `--build-denied-cidr` 以外的地址，默认排除 link-local。

## 凭据

- **推送 Secret**：
  - 位于 `<ns>-build`，默认名为 `imgbuild-registry`，可用 `spec.destination.credentialsSecretRef` 改名。
  - 构建开始前读取一次，只校验类型与键。
  - 缺失时构建保持 `Pending`，并在 `status.message` 中说明所缺的 Secret。
- **拉取 Secret**：`<ns>-build` 中带 `imgbuild.scclabs.dev/pull-secret=true` 标签的 `dockerconfigjson` Secret，以 `Optional` projected volume 只读挂载。`build` 通过 `--auth-dir` 读取拉取凭据；`push` 通过 `--pull-auth-dir` 仅在拉取未打包基础层时使用拉取凭据，并通过 `--auth-dir` 仅在推送目标镜像时使用推送凭据，两者物理隔离、互不混用。
- 算子不缓存 Secret，也不复制或合并凭据，对 Secret 只有 `get`/`list` 权限。

## 控制面

- **写操作守卫**：算子的所有写操作都经过 `guardedClient`。只允许写入名称以 `-build` 结尾的命名空间及其中的对象，以及 `ImageBuild` 本身。`kube-system`、`default`、算子所在命名空间等受保护命名空间一律拒绝。
- **跨命名空间清理**：OwnerReference 不能跨命名空间，所以由 finalizer `imgbuild.scclabs.dev/finalizer` 在删除 `ImageBuild` 时清理 `<ns>-build` 中的 Job。
- **命名空间回收**：`imgbuild-namespace-gc` 控制器监听命名空间元数据。业务命名空间被删除时，它删除由算子创建且标签匹配的 `<ns>-build`；删除前会先确认业务命名空间确实已不存在。
- **规模**：
  - 缓存只保存带构建标签的 Job、Pod 与 NetworkPolicy，命名空间只缓存元数据，终态 `ImageBuild` 的 Dockerfile 与脚本会从缓存中裁掉。
  - finalizer 与 status 写入使用 merge patch。
  - 终态构建的调谐不访问 API server。
  - 默认 32 个调谐协程，客户端限速 200 QPS / 400 burst。

## RBAC 角色

- `<fullname>`：算子自身的权限，由 `config/rbac/role.yaml` 生成。
  - `namespaces`：get、list、watch、create、patch、delete。
  - `jobs`：get、list、watch、create、delete。
  - `pods`：只读。
  - `secrets`：get、list。
  - `networkpolicies`：get、list、watch、create、patch。
  - `imagebuilds` 及其 status：读写。
  - `events`：写。
- `imgbuild-edit` / `imgbuild-view`：`ImageBuild` 的读写和只读权限，默认聚合到内置 `admin`/`edit`/`view` 角色（`rbac.aggregateToDefaultRoles`）。
- `imgbuild-build-view`：在 `<ns>-build` 中绑定给需要查看构建日志的用户，只读 `jobs`、`pods` 与 `pods/log`，不含 Secret。

## 相关文档

- [CRD 参考](crd.md)
- [安装与配置](deployment.md)
- [开发与发布](development.md)

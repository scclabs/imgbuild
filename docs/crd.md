# ImageBuild CRD 参考

`ImageBuild`（API Group `imgbuild.scclabs.dev/v1alpha1`，简称 `imb`）的 `spec` 不可变，修改构建配置需创建新的 `ImageBuild` 资源。构建超时时间为 1 小时（含克隆与推送）。

## 资源示例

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

## spec.source

支持三种构建源定义方式：

| 字段 | 说明 |
|---|---|
| `git` | Git 仓库构建源：`url`（仅 `https://`，禁止内嵌凭据或回环/元数据/集群内部地址）、`revision`（默认 `HEAD`，不得以 `-` 开头）、`contextPath`（默认 `.`）、`dockerfilePath`（默认 `Dockerfile`） |
| `dockerfile` | 内联 Dockerfile 内容；与 `git` 并存时优先使用内联内容作为 Dockerfile，构建上下文仍来自 Git 仓库 |
| `baseImage` + `script` | 自动生成在 `baseImage`（不得以 `-` 开头或含空白/控制字符）上以 root 执行 POSIX 脚本的 Dockerfile |

## spec.destination

| 字段 | 说明 |
|---|---|
| `registry` | 可选；覆盖全局 `--registry`，覆盖后不拼接 `registryProjectPrefix`（仍拼接命名空间） |
| `credentialsSecretRef` | 可选；显式指定推送凭据 `kubernetes.io/dockerconfigjson` Secret 名 |
| `repository` | 必填；目标镜像仓库路径 |
| `tags` | 推送的镜像标签列表（1–8 个） |

默认推送地址格式为 `<registry>/<registryProjectPrefix><namespace>/<repository>:<tag>`（`registryProjectPrefix` 默认为空，即 `<registry>/<namespace>/<repository>:<tag>`）。当 `spec.destination.registry` 显式覆盖时，不应用 `registryProjectPrefix`，目标地址为 `<destination.registry>/<namespace>/<repository>:<tag>`。

若全局 `config.registry` 为空且 `spec.destination.registry` 未指定，构建将立即失败。

## status

| 字段 | 说明 |
|---|---|
| `phase` | `Pending` / `Running` / `Succeeded` / `Failed` |
| `message` | 当前阶段或失败原因说明 |
| `images` | 已推送的完整镜像地址列表 |
| `digest` | 构建产物的镜像摘要 |
| `startTime` | 构建开始时间 |
| `completionTime` | 构建完成时间 |

# ImageBuild CRD 参考

`ImageBuild`（API Group `imgbuild.scclabs.dev/v1alpha1`，简称 `imb`）的 `spec` 不可变，修改构建配置需创建新的 `ImageBuild` 资源。默认构建超时时间为 1 小时（可通过 `spec.timeout` 在算子上限内调整）。构建运行在 `<namespace>-build` 中，详见[架构](architecture.md)。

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
    # 或 archive: { url, sha256, stripComponents }（支持 tar / tar.gz / zip）
    # 或 image: { ref, credentialsSecretRef, preserveAllPlatforms }（零解包外部镜像导入）
    # 或内联 dockerfile: "..."（与 git/archive 并存时优先于仓库内 Dockerfile）
    # 或 baseImage + packages / script（自动合成以 root 执行安装并恢复基础镜像原 USER 的 Dockerfile）
  destination:
    # registry: custom.registry.example.com  # 仅当算子开启 --allow-custom-destination-registry 时可用
    # credentialsSecretRef: my-push-secret   # 可选，<namespace>-build 中的推送 Secret，默认 imgbuild-registry
    repository: team/fileserver
    tags:
      - v1
```

## spec.source

支持五种构建/导入源定义方式：

| 字段 | 说明 |
|---|---|
| `git` | Git 仓库构建源：`url`（仅 `https://`，禁止内嵌凭据、回环与元数据地址）、`revision`（默认 `HEAD`）、`contextPath`（默认 `.`）、`dockerfilePath`（默认 `Dockerfile`）、`depth`（默认 `1`，`0` 为完整历史）、`submodules`（逐层 `netguard` 校验的 HTTPS 子模块）、`credentialsSecretRef`（`<ns>-build` 中带 `imgbuild.scclabs.dev/source-secret=true` 标签的源凭据） |
| `archive` | HTTPS 归档构建源（支持 `tar`、`tar.gz` 与 `zip`）：`url`、`sha256`（强校验）、`stripComponents`、`contextPath`、`dockerfilePath`、`credentialsSecretRef` |
| `image` | 外部 OCI 镜像直接导入：`ref`（源镜像地址）、`credentialsSecretRef`（可选 `<ns>-build` 中带 `imgbuild.scclabs.dev/source-secret=true` 标签的 `dockerconfigjson` 源拉取凭据）、`preserveAllPlatforms`（原样拷贝多架构 OCI Image Index，不可与 `spec.platform` 并用）；不可与其他源字段、`spec.build` 或 `spec.cache` 并用 |
| `dockerfile` | 内联 Dockerfile 内容（最大 64 KiB）；与 `git`/`archive` 并存时优先使用内联内容作为 Dockerfile |
| `baseImage` + `packages` / `script` / `shell` | 基于 `baseImage` 安装结构化依赖（`packages.{apt,pip,conda}`，自动清理包缓存）和/或执行 `script`（最大 64 KiB，合成 Dockerfile 内部预算 128 KiB）；`shell` 支持 `auto`（默认，优先 `bash` 回退 `sh`）、`bash`、`sh`；执行后自动恢复基础镜像原有 `USER` |

## spec.build / cache / platform / 资源与超时

| 字段 | 说明 |
|---|---|
| `build.args` / `target` / `labels` / `annotations` | 构建参数、多阶段目标阶段、镜像标签与 OCI 注解 |
| `build.secrets` | 挂载 `<ns>-build` 中带 `imgbuild.scclabs.dev/build-secret=true` 标签的只读 Secret（配合 `RUN --mount=type=secret`） |
| `cache` | 远端 OCI 按步前缀层缓存（`enabled`、`tag` 默认 `buildcache`、`extraSources`；支持 `v2` 步级前缀命中并兼容 `v1` 阶段缓存） |
| `platform` | 可选目标构建平台（`linux/amd64` 或 `linux/arm64`），省略时使用节点原生平台 |
| `timeout` / `resources` / `storageLimit` / `ttlSecondsAfterFinished` | 单次构建超时（至少 `1s`）、CPU/Memory 资源覆盖（仅允许 `cpu`/`memory`）、临时存储上限及终态 CR 自动清理 TTL |

## spec.destination

| 字段 | 说明 |
|---|---|
| `registry` | 可选；覆盖全局 `--registry`（需算子显式开启 `--allow-custom-destination-registry`，覆盖后不拼接 `--default-repository-prefix`，仍拼接命名空间）；不得指向回环或元数据地址 |
| `credentialsSecretRef` | 可选；`<namespace>-build` 中推送凭据 `kubernetes.io/dockerconfigjson` Secret 的名称，默认 `imgbuild-registry` |
| `repository` | 必填；目标镜像仓库路径 |
| `tags` | 推送的镜像标签列表（1–8 个） |

默认推送地址格式为 `<registry>/<prefix><namespace>/<repository>:<tag>`，其中 `<prefix>` 为 `--default-repository-prefix`（默认为空）。当允许并显式覆盖 `spec.destination.registry` 时不应用前缀，目标地址为 `<destination.registry>/<namespace>/<repository>:<tag>`。多个 tag 只上传一次镜像，其余 tag 直接指向同一 manifest。

若全局 `config.registry` 为空且 `spec.destination.registry` 未指定，构建将立即失败。

## status

| 字段 | 说明 |
|---|---|
| `phase` | `Pending` / `Running` / `Succeeded` / `Failed` |
| `stage` | `Cloning` / `Building` / `Pushing` / `Copying` / `Completed` |
| `observedGeneration` | 控制器已观测的最新 `metadata.generation` |
| `message` | 等待原因（如缺少凭据、并发排队）或失败原因（失败容器名、退出码与终止消息尾部） |
| `images` | 已推送的完整镜像地址列表 |
| `digest` | 构建产物（或导入镜像/索引）的摘要 |
| `commit` | Git 构建源解析出的完整 Commit SHA |
| `sizeBytes` | 推送镜像的总压缩字节大小（manifest + config + 全部层） |
| `layerCount` | 推送镜像的层数（导入多架构索引时为子 manifest 数量） |
| `stageDurations` | 各执行阶段（`clone`、`build`、`push`、`copy`）的观测耗时 |
| `warnings` | 构建期非阻塞告警列表（例如检测到镜像打包了宿主 NVIDIA 驱动库 `libcuda.so`） |
| `conditions` | `Ready`、`CredentialsReady`、`Queued` 状态条件 |
| `startTime` | 构建开始时间 |
| `completionTime` | 构建完成时间 |

## 注解

| 注解 | 说明 |
|---|---|
| `imgbuild.scclabs.dev/retain-job: "true"` | 成功后保留 Job 与 Pod 以便排查（仍受 `jobTTL` 约束） |
| `imgbuild.scclabs.dev/cancel: "true"` | 优雅取消排队中或运行中的 `ImageBuild` |

## 事件

算子在 `ImageBuild` 上发出 `BuildRunning`、`BuildSucceeded`（附 digest）与 `BuildFailed`（附原因）事件。

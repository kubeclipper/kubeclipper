# OCI 格式实验：单层包历史基线

下文保留当时单层 gzip 包与其他格式的对照数据。当前 `package-v2-*` 使用逐文件 tar+gzip 层，旧压缩选项已移除，协议与迁移步骤见[交付说明](oci-delivery.md#package-format-migration)。当前 `TestFormatTrialJoin` 记录双架构三层包的按需下载请求，不再复现旧合包。

## 环境与复现

Linux/amd64，Go 1.26.12，go-containerregistry v0.20.2 内存仓库，Helm v3.17.3、ORAS 1.2.3。命令在项目根目录执行，两个 CLI 需在 PATH 中。所有仓库使用本机回环地址。每次冷取用新的临时缓存；时长不含测试制品生成和上传。不要用 `-race` 时间估算性能。

```bash
export KC_FORMAT_TRIALS=1
go test -count=1 -v ./pkg/delivery/fetcher -run '^TestFormatTrial(Join|ORAS)$'
go test -count=1 -v ./pkg/delivery/releasemanifest ./pkg/component/common \
  -run '^(TestFormatTrialHelm|TestFormatTrialAgentHelm|TestLockedRelease|TestChartPackagePublishDiscoverAndAcquire)$'
go test -race -count=1 ./pkg/delivery/{bootstrap,fetcher,indexer,publisher,releasemanifest} ./pkg/component/common
```

不设 `KC_FORMAT_TRIALS=1` 时不运行外部 CLI 和压缩计时用例。压缩 CPU 记录使用 Linux `getrusage`。测试失败时先检查 CLI 版本和错误正文，不能把跳过等同于兼容。

| 候选 | linux/amd64 | linux/arm64 | 多架构索引与消费边界 |
| --- | --- | --- | --- |
| 拆分单层包 | 按选择取回 | 按选择取回 | 从已解析平台摘要开始，不验证拆包后的发布索引；现有快照拒绝单 manifest 多层 |
| Helm OCI | 索引与 Agent 获取一致 | 索引与 Agent 获取一致 | 一个无平台 Chart，投影到两个架构；随含多架构镜像的锁定 bundle 往返 |
| 通用 Artifact | ORAS 正确，Agent 拒绝 | ORAS 正确，Agent 拒绝 | 从同一 OCI index 按平台取回具名文件 |
| gzip / zstd | 两种均能提取 | 两种均能提取 | 分别从两个双架构索引选择子 manifest，用当前快照路径冷取 |

arm64 表示在 amd64 主机上选择、解包和校验 arm64 制品，不代表在 arm64 上运行过二进制。未验证 GHCR、阿里云 ACR、Harbor、历史发行版客户端和真实主机安装、扩容、升级。这些仍是正式迁移的前置条件。

## PR 4：join 实际下载了什么

`joinBootstrapAssets` 只选 `kubeclipper-agent`。旧包中 Agent 和 Server 在同一个压缩层，选文件不会减少层下载。使用固定种子的 1 MiB Agent、3 MiB Server 比较两种布局。每个文件由一段伪随机数据重复两次组成，两个架构仅包元数据不同。统计已解析计划进入 `Fetch` 后仓库响应体字节和请求数，不含索引刷新、TLS、SSH 或远端执行。

| 布局 / 选择 | 冷字节 | 冷请求 | 冷耗时 ms（amd64 / arm64） | 热耗时 ms（amd64 / arm64） |
| --- | ---: | ---: | ---: | ---: |
| 原单层 / join | 4,196,681 | 4 | 154.6 / 141.7 | 5.4 / 8.3 |
| 分包 / join | 1,050,054 | 4 | 92.7 / 82.5 | 5.3 / 5.5 |
| 原单层 / deploy | 4,196,681 | 4 | 145.1 / 163.7 | 17.7 / 23.0 |
| 分包 / deploy | 4,197,423 | 8 | 193.9 / 198.5 | 21.5 / 18.4 |

单次对照，热取均零请求。分包 join 冷字节减少约 75%，由样本的文件比例决定，不是现场节省率。按 Server 层 digest 记录的 GET 次数为 join 0、完整取回 1；逐文件核对摘要。这里的 deploy 只覆盖 kubeclipper 包内两项，不含 etcd、Console 等独立包。

两种方案不同：表中分包使用两个独立 manifest，需不同组件身份，因为计划拒绝重复的 `kind/name/version`。正式采用仍需调整发布清单、锁和引导选择。另一个实验直接按已知 Agent 层摘要读双层 manifest，能只下载 Agent 并完成提取，但当前 `fetchComponent` 要求单 rootfs；手动选择不代表现有 Agent 支持多层。没有明确的层映射和兼容消费者前，继续发原单层包。

## PR 5：Helm OCI

用合成的 `tigera-operator` Chart 验证现有 Calico 映射，不使用上游 Chart 内容。版本 `3.31.5` 经项目发布器、锁定导出、关闭上游、导入另一仓库前缀、普通索引和锁定索引后，`helm pull` 的归档逐字节相同。离线内嵌子 Chart 渲染结果相同，显式传入的镜像为 `mirror.local/project/demo:1`。仅修改 Chart 仓库前缀不会自动改写运行时镜像。独立用例从分仓索引调用 Agent `acquireChart`，核对两个架构按摘要获取的原始归档。

发布器拒绝请求名与 Chart 名不一致，仓库末段必须保留 Chart 名。项目发布器现在将 `3.31.5+build.7` 写为标签 `3.31.5_build.7`，普通和锁定索引将其还原为原版本。两种版本均覆盖断上游换仓、Helm 按版本拉取、离线渲染和 Agent 按摘要获取。无需改写已发布标签；强依赖脚本或配置的组件保留内嵌 `charts.tgz`。

## PR 6a：通用 OCI Artifact

OCI 1.1 manifest 固定 `artifactType=application/vnd.kubeclipper.bootstrap.v1`，配置类型为 `application/vnd.kubeclipper.bootstrap.config.v1+json`，内容为 OS 和架构。两个 `application/octet-stream` 层用 `org.opencontainers.image.title` 命名为 `kubeclipper-agent`、`kubeclipper-server`。ORAS 对两个平台均取回预期文件内容。Agent 使用所选子摘要调用实际 Fetch 时返回 `unsupported package layer layout: want one rootfs layer`。本实验只证明该组合不兼容，不推断所有 OCI Artifact 均不可用。保留现有 rootfs，不引入 ORAS 运行时依赖。

## PR 6b：外层压缩

使用 PR 4 相同 tar，压缩类型分别为 OCI gzip 与 `tar+zstd`，不改变 Helm `.tgz` 或离线归档。三次中位数，单位为 ms。解压阶段从内存压缩字节读出并核对完整 tar；冷取从 `Fetch` 到快照就绪，校验两个文件。CPU 是整个测试进程的用户态加内核态时间，冷取包含进程内仓库开销。

| 平台 / 压缩 | 层字节 | 解压 | 解压 CPU | 冷取 | 冷取 CPU |
| --- | ---: | ---: | ---: | ---: | ---: |
| amd64 gzip | 4,196,254 | 1.430 | 1.513 | 201.307 | 126.978 |
| amd64 zstd | 2,099,571 | 5.842 | 7.582 | 147.507 | 115.510 |
| arm64 gzip | 4,196,254 | 1.273 | 1.307 | 187.068 | 119.027 |
| arm64 zstd | 2,099,571 | 8.030 | 13.487 | 151.114 | 101.571 |

样本有长距离重复，明显有利于 zstd，不能据此推断真实二进制压缩率。

### 真实合包

在 Linux/amd64 上用项目构建函数编译 `6108dc1` 的 Server、Agent 和 kcctl，`v2.0.13` 仅为本地测试版本，不是已发布版本的测量结果。两种算法使用同一份输入，调用实际发布器写入不同的本地仓库前缀。测量的是 OCI 层，不是输入 `.tar.gz` 或整个离线包。每列取三轮中位数，时间单位为 ms。

| 制品 / 压缩 | 层字节 | 解压 | 解压 CPU | 冷取 | 冷取 CPU |
| --- | ---: | ---: | ---: | ---: | ---: |
| amd64 gzip | 136,698,844 | 2576.2 | 2554.7 | 10714.4 | 10497.5 |
| amd64 zstd | 126,081,851 | 826.4 | 1294.5 | 5407.4 | 7269.7 |
| arm64 gzip | 124,064,260 | 2043.6 | 2071.1 | 9458.1 | 9226.2 |
| arm64 zstd | 114,986,038 | 774.0 | 1257.8 | 5155.6 | 6764.5 |

zstd 层分别小 7.8% 和 7.3%，冷取耗时分别减少 49.5% 和 45.5%。解压计时从内存读取压缩内容到预分配缓冲区，不含预读和摘要对比。冷取从新缓存开始到三个文件就绪，包括本机仓库、下载、解压、校验与落盘，不含构建、发布、索引刷新、SSH 或安装。两种格式解压出的完整 tar 摘要一致，三个文件均核对了摘要。这不是生产网络或 arm64 主机的安装加速比。

当前测试只测量多层 gzip 包的总体积与冷取耗时。以下命令在仓库根目录使用 Bash 运行。以下命令在临时目录内构建当前检出版本的合包，不向外部仓库发布。要复用相同的基线，可先在 `6108dc1` 的检出目录执行构建，再回到包含本测试的目录运行 `go test`，保留 `KC_TRIAL_PACKAGES`。

```bash
export KC_TRIAL_PACKAGES="$(mktemp -d)"
(
  source scripts/open-packaging/bootstrap-packages/common.sh
  export KC_SOURCE_REVISION="$(git rev-parse HEAD)"
  version=v2.0.13
  workdir="$KC_TRIAL_PACKAGES"
  artifact_dir="$workdir"
  for arch in amd64 arm64; do
    build_dir="$workdir/$arch"
    mkdir "$build_dir"
    build_core_binaries
    make_bootstrap_package kubeclipper \
      "$build_dir/kubeclipper-server" kubeclipper-server \
      "$build_dir/kubeclipper-agent" kubeclipper-agent \
      "$build_dir/kcctl" kcctl
  done
)
KC_FORMAT_TRIALS=1 go test -count=3 -v ./pkg/delivery/fetcher -run '^TestFormatTrialReleaseCompression$'
go test -count=1 ./pkg/delivery/releasemanifest -run '^(TestLockedPackageCompression|TestLockedRelease)$'
```

`TestLockedPackageCompression` 另用小型双架构包验证锁定导出、关闭上游、导入、深度核对、压缩标识及冷取。`TestLockedRelease` 保留原 gzip 锁重放用例。历史工具和真机冷安装尚未验证，默认仍用 gzip。当前只支持 gzip，见[迁移说明](oci-delivery.md#package-format-migration)。

## 上线与回退

四项实验均未写生产仓库。将来若试点，先用独立引用发布，先升级能读新旧格式的消费端，再通过新清单显式选择。任一必需环境未通过时，后续发布继续选择旧格式；保留旧锁、已发布摘要和在用计划，不覆盖 tag，不在导入时转码。

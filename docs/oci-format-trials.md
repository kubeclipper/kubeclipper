# OCI 格式实验：单层包历史基线

下文保留当时单层 gzip 包与其他格式的对照数据。当前 `package-*` 使用逐文件 tar+gzip 层，旧压缩选项已移除，协议与迁移步骤见[交付说明](oci-delivery.md#package-format-migration)。当前 `TestFormatTrialJoin` 记录双架构三层包的按需下载请求，不再复现旧合包。

## 环境与复现

Linux/amd64，Go 1.26.12，go-containerregistry v0.20.2 内存仓库，Helm v3.17.3、ORAS 1.2.3。命令在项目根目录执行，两个 CLI 需在 PATH 中。所有仓库使用本机回环地址。每次冷取用新的临时缓存；时长不含测试制品生成和上传。不要用 `-race` 时间估算性能。

```bash
export KC_FORMAT_TRIALS=1
go test -count=1 -v ./pkg/delivery/fetcher -run '^TestFormatTrial(Join|ORAS)$'
go test -count=1 -v ./pkg/delivery/releasemanifest ./pkg/component/common \
  -run '^(TestFormatTrialHelm|TestFormatTrialAgentHelm|TestOfflinePackageCompression|TestChartPackagePublishDiscoverAndAcquire)$'
go test -race -count=1 ./pkg/delivery/{bootstrap,fetcher,indexer,publisher,releasemanifest} ./pkg/component/common
```

不设 `KC_FORMAT_TRIALS=1` 时不运行外部 CLI  用例。测试失败时先检查 CLI 版本和错误正文，不能把跳过等同于兼容。

| 候选 | linux/amd64 | linux/arm64 | 多架构索引与消费边界 |
| --- | --- | --- | --- |
| 拆分单层包 | 按选择取回 | 按选择取回 | 从已解析平台摘要开始，不验证拆包后的发布索引；现有快照拒绝单 manifest 多层 |
| Helm OCI | 索引与 Agent 获取一致 | 索引与 Agent 获取一致 | 一个无平台 Chart，投影到两个架构；随含多架构镜像的离线 bundle 往返 |
| 通用 Artifact | ORAS 正确，Agent 拒绝 | ORAS 正确，Agent 拒绝 | 从同一 OCI index 按平台取回具名文件 |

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

用合成的 `tigera-operator` Chart 验证现有 Calico 映射，不使用上游 Chart 内容。版本 `3.31.5` 经项目发布器、离线导出、关闭上游、导入另一仓库前缀、仓库索引后，`helm pull` 的归档逐字节相同。离线内嵌子 Chart 渲染结果相同，显式传入的镜像为 `mirror.local/project/demo:1`。仅修改 Chart 仓库前缀不会自动改写运行时镜像。独立用例从分仓索引调用 Agent `acquireChart`，核对两个架构按摘要获取的原始归档。

发布器拒绝请求名与 Chart 名不一致，仓库末段必须保留 Chart 名。项目发布器现在将 `3.31.5+build.7` 写为标签 `3.31.5_build.7`，仓库索引将其还原为原版本。两种版本均覆盖断上游换仓、Helm 按版本拉取、离线渲染和 Agent 按摘要获取。无需改写已发布标签；强依赖脚本或配置的组件保留内嵌 `charts.tgz`。

## PR 6a：通用 OCI Artifact

OCI 1.1 manifest 固定 `artifactType=application/vnd.kubeclipper.bootstrap.v1`，配置类型为 `application/vnd.kubeclipper.bootstrap.config.v1+json`，内容为 OS 和架构。两个 `application/octet-stream` 层用 `org.opencontainers.image.title` 命名为 `kubeclipper-agent`、`kubeclipper-server`。ORAS 对两个平台均取回预期文件内容。Agent 使用所选子摘要调用实际 Fetch 时返回 `unsupported package layer layout: want one rootfs layer`。本实验只证明该组合不兼容，不推断所有 OCI Artifact 均不可用。保留现有 rootfs，不引入 ORAS 运行时依赖。

## 上线与回退

这些实验均未写生产仓库。将来若试点，先用独立引用发布，先升级能读新旧格式的消费端，再通过新清单显式选择。任一必需环境未通过时，后续发布继续选择旧格式；保留已发布摘要和在用计划，不覆盖 tag，不在导入时转码。

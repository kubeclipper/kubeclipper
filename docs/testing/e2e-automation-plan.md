# KubeClipper OCI 版 E2E 自动化落地方案

以 OCI 工作树 `fe0b59fe` 和打包输入 `v2.0.12` 为基线。沿用 **Go + Ginkgo/Gomega、Cypress 和 GitHub Actions**，从当前候选的 `kcctl`、Go client、API handler 和 Registry 制品重建 E2E 主流程。先自动验 OCI AIO 冷部署、建群、业务和清理，再加备份恢复、多节点和升级。每项断言回填 154 条有效用例的台账。[当前打包输入](../../packaging/resources.yaml) · [OCI 交付说明](../oci-delivery.md) · [用例台账](testcase-inventory-2026-11-19.md#case-catalog)

首批实机回归用 Ubuntu 24.04/amd64 执行 `6-09`。按 OS、架构和候选制品参数复用同一发布生命周期。后续补 ARM64 时用该架构的节点、测试二进制、组件包和镜像，结果记在 `6-09` 对应变体下。

## 当前 OCI 分支能复用什么

- CI 已运行 Go 测试和发布契约。准入规则、版本矩阵、错误输入、操作状态机和制品验证优先补在这些入口。保留少量真实拒绝路径，确认 API/CLI 返回错误，且集群和节点状态符合预期。[Go 测试工作流](../../.github/workflows/go-test-coverage.yml) · [用例执行规格](release-case-specs.md)
- **AIO CI 已能 OCI 部署 KC。** 现有 `ubuntu-24.04` 工作流编译候选、打包锁定 revision 的 Console、推送四个 bootstrap 包、部署 KC 并执行 `make build-e2e`。按当前注册和名称筛选，`[Fast]` 匹配 7 条，覆盖模板、Registry 对象、节点管理和 Region 查询。创建 Kubernetes 的 spec 标成 `[Slow]`。首次接入时用 `-ginkgo.dryRun` 校验选择范围，再执行真实流程。[AIO 工作流](../../.github/workflows/test-aio.yml) · [套件注册](../../test/e2e/e2e_test.go) · [Region spec](../../test/e2e/region/region.go) · [Ginkgo v1 参数](https://github.com/onsi/ginkgo/blob/v1.16.4/config/config.go)
- **复用 Go client 和部分 fixture。** 建群 fixture 已能读取 `ComponentMeta` 来找可装组合。旧测试中的固定资源名、任选空闲 Agent、只等 `Running` 的断言需要替换。两个 AIO 升级 spec 都从同一配置选择版本、用相同维护选项请求升级，`[Online]` 标签对应的镜像来源也相同。把它们收敛成有明确环境和业务判据的场景，受理成功后按本轮 Operation 及 Task 等待。现有 `WaitForUpgrade` 检查 `UpdateFailed`，当前升级失败状态是 `UpgradeFailed`。[KC client](../../pkg/simple/client/kc/api.go) · [建群 fixture](../../test/e2e/cluster/utils.go) · [集群 spec](../../test/e2e/cluster/spec.go) · [状态等待](../../test/framework/cluster/wait.go) · [状态定义](../../pkg/scheme/core/v1/cluster_types.go)
- **候选制品已有 qualification。** 工作流发布完整 OCI 清单并验证镜像同步、重复导入，后续接上干净 Linux 主机真实消费同步目标。`94c69e7c` 的两机历史验收覆盖了 `v1.35.8` 拒绝升级、AIO 显式维护以及双节点 PDB 阻塞后重试，可直接提炼断言。当前工作树的运行结论由新的 CI 产出。[qualification 工作流](../../.github/workflows/publish-oci-qualification.yml) · [OCI 升级验收](../comet/archive/2026-11-17-oci-upgrade-readiness/verification.md)

## OCI 版的调用与验收依据

下表中的集群接口使用 `/api/core.kubeclipper.io/v1` 前缀。Go 编排从当前仓库导入 client 和请求类型，CLI 用例调用本轮构建或发布的 `kcctl`。

| 环节 | 当前用法与应核验的结果 |
| --- | --- |
| 平台安装与交付 | `kcctl deploy --package-registry <prefix>`，本地 HTTP fixture 显式传 `--package-registry-scheme http`。部署创建默认 `kc-package-registry`。安装包来自部署指定的 Package Registry，Kubernetes 和 Calico 等运行镜像由集群 `--image-registry <Registry名称>` 选择，缺省使用平台默认值。先核对地址、服务、进程版本和 Agent 注册，再创建集群。候选在线同步用 `registry sync --manifest ... --target ...`。离线用 `registry export --manifest ... --output ...` 从远程或本地仓库生成两个包，通过 `registry deploy --node ... --bundle <Registry小包>` 自举仓库，再 `registry import --bundle <完整大包> --target ...`。各步显式传入同一可信 `--release-lock`。冷节点阻断公网后实测部署、join 和建群。关联 `1.2-02`、`1.2-05`、`1.1-03`、`1.1-07`、`6-07`。[交付说明](../oci-delivery.md) · [Registry CLI](../../pkg/cli/registry/registry.go) · [导出](../../pkg/cli/registry/export.go) · [导入](../../pkg/cli/registry/import.go) |
| 实际建群与制品 | 先查 `GET /api/config.kubeclipper.io/v1/componentmeta?arch=amd64`，确认本轮固定的版本和默认镜像源可用。AIO 用 `kcctl create cluster --name <name> --master <id> --untaint-master --k8s-version v1.37.0`，API 用 `POST /clusters`。多节点明确传入 `--master`、`--worker`。核对 Cluster 的节点、版本、`status.packagePlan` 各槽位的仓库引用与独立的 `transport.digest` 字段，以及对应 Task 或 Agent 拉取记录。运行镜像另查 Pod 和容器运行时的 RepoDigest，与同架构预期镜像摘要对照。关联 `3-05`、`2.6-01`、`2.6-03`、`2.1-07`。[建群 CLI](../../pkg/cli/create/create_cluster.go) · [版本查询](../../pkg/apis/config/v1/handler.go) · [Cluster 字段](../../pkg/scheme/core/v1/cluster_types.go) |
| 异步操作 | 建群返回 Cluster，普通删除和 Kubernetes 升级返回 HTTP 状态。提交前记同类操作基线，提交后用本轮 Cluster UID 查询 `/api/operations.kubeclipper.io/v1alpha1/operations` 的 `fieldSelector=spec.targetRef.uid=<UID>`，再匹配本次 `spec.action` 和新增 UID。`ListOperationTasks` 已支持按 Operation UID 查询。对成功场景等待 `Succeeded` 并核对实际步骤与目标节点的 Task。重试保留历史失败，核对本轮尝试和最终状态。普通删除可以先以同一 selector 订阅 Operation watch，及时记录终结器清理前的证据。[集群 handler](../../pkg/apis/core/v1/handler.go) · [Operation 查询字段](../../pkg/server/registry/operationv2/strategy.go) · [Operation API](../../pkg/apis/operations/v1alpha1/handler.go) · [KC client](../../pkg/simple/client/kc/api.go) · [集群终结器](../../pkg/controller/clustercontroller/controller.go) |
| Kubernetes 访问 | `GET /clusters/{name}/kubeconfig` 返回直连配置，`?proxy=true` 返回代理配置。测试从该公开接口取得文件，使用原配置实连本轮群，核对 `/readyz`、节点、系统 Pod、Service、DNS 和实际读写。按直连、代理、权限不足分别记录 `4-12` 的结果。`2.1-31` 还需按建群拓扑登记。[集群路由](../../pkg/apis/core/v1/registry.go) · [kubeconfig handler](../../pkg/apis/core/v1/handler.go#L986) |
| 备份、恢复与删除 | `POST /clusters/{name}/backups` 从响应取实际备份名，以 `X-Operation-Name` 或返回对象的 `kubeclipper.io/operation-name` 标签关联任务。`GET /backups/{name}` 核对 `backupStatus.status=available`、实际文件大小和 MD5。`POST /clusters/{name}/recovery` 请求体的 `useBackupName` 指向这份快照，使用响应标签关联 `RecoveryCluster` Operation。写入 A、备份、实读 B、恢复后实读 A。用 `kcctl delete cluster <name>` 或 `DELETE /clusters/{name}` 验证备份保护，再删备份和集群，确认主机复位并用同一节点重建。关联 `2.5-01`、`2.5-03`、`2.4-04`、`2.4-01`。[恢复类型](../../pkg/scheme/core/v1/recovery_types.go) · [集群 handler](../../pkg/apis/core/v1/handler.go) · [删除 CLI](../../pkg/cli/delete/delete.go) |
| 扩缩容与重试 | `PUT /clusters/{name}/nodes` 传当前 `PatchNodes` 的 `operation=add` 或 `operation=remove`、节点和角色。扩容实际消费已存 `status.packagePlan`，检查新增节点 Ready、调度及 digest。失败场景用 `POST /operations/{name}/retry` 走 Operation API，核对同一 UID 的恢复和任务尝试。关联 `2.2-01`、`2.2-02`、`2.2-08`、`5-01`。[扩缩容入参](../../pkg/clusteroperation/node.go) · [集群 handler](../../pkg/apis/core/v1/handler.go) · [Operation 路由](../../pkg/apis/operations/v1alpha1/registry.go) |
| 两类升级 | 平台升级从已有 OCI 版本起步，用 `kcctl upgrade all --manifest <candidate manifest>`，已正式发布的版本可走 `--version` 加发行清单校验。核对主机上的实际组件版本、健康度及回滚结果。旧静态包部署切到 OCI 要重新部署或重新 join。Kubernetes 使用 `kcctl cluster upgrade --cluster-name <name> --version v1.37.0` 或 `POST /clusters/{name}/upgrade`，AIO 额外显式传 `--single-node-maintenance`，API 对应 `singleNodeMaintenance=true`。首批跑 `v1.36.4 → v1.37.0`，`v1.35.8` 作为仍可建群但拒绝升级的对照。普通多节点升级用 PDB 验证真实驱逐和失败重试，检查各节点的实际 kubelet 版本、API 版本及业务恢复。关联 `2.3-01`、`2.3-02`、`2.3-06`、`2.3-08`。[平台升级](../../pkg/cli/upgrade/upgrade.go) · [Kubernetes 升级](../../pkg/cli/cluster/cluster_upgrade.go) · [兼容性说明](../oci-delivery.md#7-compatibility-notes) |

### CI 怎么准备 OCI 制品

- **PR AIO。** 现有临时仓库只有四个 bootstrap 包。继续构建本次 `kcctl`、Server、Agent 和锁定 revision 的 Console，额外复制 amd64 K8s、containerd、Calico、`k8s-extension` 包、运行镜像和探针镜像。用 `packaging/resources.yaml` 对照依赖版本。与已验证的清单一起固定实际平台摘要，只有 tag 的条目在建立依赖基线时核验摘要。每轮把固定内容复制到预期 tag 并核对结果。打包输入变更时重建受影响制品或使用新候选 qualification，遇到缺件明确报错。旧清单的 bootstrap tag 可能与本地候选冲突，完整清单校验要求 `bootstrap/kubeclipper`。PR 准备脚本逐件复制依赖，保留本次构建的 bootstrap。[AIO 工作流](../../.github/workflows/test-aio.yml) · [制品定义](../../packaging/resources.yaml) · [清单校验](../../pkg/delivery/releasemanifest/manifest.go) · [同步实现](../../pkg/delivery/releasemanifest/sync.go)
- **候选验收。** 使用同一候选 qualification 的完整清单和候选 bootstrap 包中的 `kcctl`，通过产品的 import/export、deploy 和 upgrade 入口接入。以候选 Git SHA、清单文件 SHA256 和实际 Registry digest 关联 qualification 结果和实机报告。冷启动查 Registry 拉取和 Agent 的执行结果，后续扩容与重试验证原计划的固定 digest。[qualification 工作流](../../.github/workflows/publish-oci-qualification.yml) · [交付说明](../oci-delivery.md) · [发布 gate](../../scripts/open-packaging/release-gate.sh)
- **单机 Registry。** AIO 工作流从 Registry 镜像提取二进制并独立运行。建群和删群会重启、停止及清理受测节点的 containerd，独立运行使后续用例仍可获取同一批 OCI 制品。[AIO 工作流](../../.github/workflows/test-aio.yml) · [容器运行时安装与清理](../../pkg/scheme/core/v1/cri/containerd.go)

## 每类用例用什么实现

| 用例 | 实现方式 |
| --- | --- |
| 安装、集群、节点、升级、数据恢复、删除 | 在现有 Go/Ginkgo 套件复用 KC client 和公共 fixture。测试部署交付和 CLI 独有行为时调用候选 `kcctl`。通过 KC API 查本次操作，通过 Kubernetes 客户端查工作负载，通过 SSH 查实际主机服务、身份、运行时和清理。两三台独立 Linux VM 足够起步，后续按产品承诺增加原生架构、不同网络和真实故障。 |
| 校验、拒绝路径和制品规则 | `make test`、Go 表驱动测试、现有发布契约与真实候选制品核验。每条用例只在需要的边界上造错，E2E 选代表性的真实请求做接线验证。 |
| 登录、表单提交、进度展示和 Web 终端 | 在 Console 仓库维护单测和 `cypress/e2e/pages/` 下的浏览器用例。E2E 用当前 OCI 页面核对用户操作、请求和显示结果。后端用 Go E2E 校验实际 Operation、网络、版本和数据。[Console 检查点](release-case-specs.md#console) |
| 已有 Kubernetes 集群上的对象、探针或导入 | 可以在 kind 上独立验证已建集群的用例，例如运行探针、查询并修改 Kubernetes 对象，实际支持导入时再核对 KC 导入路径。kind 支持多节点配置。节点是容器，由 kind 自己启动集群，覆盖结论限于该环境。KubeClipper 从干净节点安装、独立 Agent 注册、宿主机路由或 systemd 生命周期继续用 Linux 主机。`kubernetes-sigs/e2e-framework` 提供已建集群的环境回调和对象助手，现阶段已有套件能承载这些断言。[kind 快速入门](https://kind.sigs.k8s.io/docs/user/quick-start/) · [Kubernetes E2E Framework](https://github.com/kubernetes-sigs/e2e-framework) |

首批沿用实际解析到 `v1.16.4` 的 Ginkgo 和 `make build-e2e`，用 `[OCI-AIO]` 选择新增场景。JUnit 使用 v1 自带的 reporter，逐项断言由 JSON 记录。首条 OCI 流程稳定后，再评估按整个 E2E binary 单独迁移 Ginkgo v2，使用 `Label`、`--label-filter`、JUnit 和 JSON 报告。Cluster API 的套件也将拓扑配置、筛选与结果目录作为运行参数，可参考其组织方式。[现有依赖](../../go.mod) · [Ginkgo v1 JUnit Reporter](https://github.com/onsi/ginkgo/blob/v1.16.4/reporters/junit_reporter.go) · [Ginkgo v2 文档](https://onsi.github.io/ginkgo/) · [v2 迁移指南](https://onsi.github.io/ginkgo/MIGRATING_TO_V2) · [Cluster API 测试指南](https://cluster-api.sigs.k8s.io/developer/core/e2e)

<a id="console-e2e"></a>

## Console 测试与发布候选联跑

- **Console 仓库。** 单测覆盖表单校验、组件行为和状态渲染。Cypress 覆盖登录、向导、维护确认、Operation 进度和错误、kubeconfig 下载、终端及 OIDC 页面流程。首条用当前 `imageRegistry` 表单登录并提交建群，核对实际请求和任务状态展示。已有 `online-offline-install.cy.js` 使用旧 `offline` 选择器，需要更新。
- **KubeClipper 仓库。** Go/Ginkgo 验实际 API 鉴权、任务与节点、版本和数据正确性。UI 发起的实际操作可以用同一个 Cluster/Operation UID 给两套断言取证。用例目录和通过判据共用，浏览器子项引用 Console 的 spec 名。
- **kcctl 命令契约。** 通过 `app.NewKubeClipperCommand` 创建一个独立的 Cobra root command，调用 `SetArgs` 和 `ExecuteContext` 检查参数校验、子命令路由、请求和输出。调用 `utils.CheckErr` 的命令会在错误分支直接退出进程，此类错误使用子进程测。真实部署、实际退出码、SIGINT 和制品身份由 Ginkgo 执行候选二进制验收，再按需查实物和 API 状态。[现有 Cobra 命令测试](../../cmd/kcctl/app/release_cli_test.go) · [CheckErr 实现](../../pkg/cli/utils/error.go)
- **候选验收。** 从 `bootstrap.consoleSourceRevision` 检出对应 Console 的用例，对已部署的候选页面运行 Cypress。现有 AIO 和 OCI 打包已按该字段构建 Console，打包脚本校验归档内的 `version.json`。联跑时另从实际入口读取版本信息并比对，记录后端 SHA、Console SHA、候选 manifest 摘要、用例编号及结果。Console PR 用自己的提交和固定测试后端验证页面。[打包配置](../../packaging/resources.yaml) · [AIO 中的 Console 构建](../../.github/workflows/test-aio.yml) · [OCI 打包校验](../../scripts/open-packaging/bootstrap-packages/common.sh)
- **Cypress 入口。** 用 Console 测试配置指定本轮部署地址、前后端 revision 和测试账号，执行 `npm run test:e2e:oci`。该入口运行 `cypress/e2e/oci/` 下的用例并传播失败退出码。运行产物包括 JSON 报告及失败截图。

## 首批场景与通过条件

复用一次环境里的多项业务断言，并为每条台账用例写出独立结果。组合矩阵先选会改变安装、调度、网络或维护路径的代表组合。在交付和升级前顺带检查真实版本组合，查询和格式放在轻量 Go 契约层。每个变体各自登记结果。[台账拓扑矩阵](testcase-inventory-2026-11-19.md#topology-matrix)

| 场景 | 用例与通过条件 |
| --- | --- |
| AIO 建群、业务和清理 | 首条用 Ubuntu 24.04 amd64、K8s v1.37.0、containerd 2.2.4、Calico v3.31.5 VXLAN。在指定节点部署 KC 并冷建单控制面，普通 Pod 可调度，校验 OCI plan、`CreateCluster` Operation、kubeconfig 直连和实际业务。正常删除后检查 kubelet、containerd、节点占用及本轮文件，再按同配置重建。先挂接 `2.1-02`、`3-05`、`2.6-01`、`2.6-03`、`2.1-31` 和 `3-08` 的普通删除。`4-12` 代理和拒绝分支、`2.4-01` 的 `SyncKubeConfig` 并发分支各有用例。仅 Master 且保留污点为独立变体，检查普通 Pod 的调度事件。 |
| AIO FS 恢复与升级 | 在上述 AIO 集群删除前接入 `2.5-01`、`2.5-03`、`2.4-04`，断言真实快照、恢复后的数据和业务健康、删除约束。AIO 升级使用 v1.36.4 基线，依次验证默认拒绝、显式维护允许，观察业务中断与恢复，以及实际组件版本。 |
| 两台机器冷建 1M1W | `2.1-24`、`2.1-18`、`2.1-31`。指定独立 Master、Worker，确认两种角色及 Worker 实际调度，查询 Calico VXLAN 配置。将探针放到不同节点，Master 探针可带容忍。双向实测 Pod IP，校验 Service 和 DNS，记录实际节点名、Pod IP 和响应。 |
| 三台机器的 1M2W、扩缩容与升级 | 先从 1M1W 扩出第二个 Worker，两个 Worker 分布业务副本。`2.2-01`、`2.2-02`、`2.2-08` 检查扩容沿用的 digest、新节点调度、移除时的驱逐、剩余 Worker 接管及主机清理。移除后重新补足两个 Worker，再跑升级。`2.3-01` 的多 Worker 变体先验证多节点携带单节点维护选项被拒，普通滚动升级先升 Master，再逐个升 Worker。持续实测 Service，并验证 PDB、实际版本和升级后数据。改动涉及批量加入或多目标 Task 时，追加 `2.1-24` 的 1M2W 冷建。 |
| 发布拓扑和制品 | `2.1-03` 验 3M0W 的初始化、后续控制面 join、Kubernetes etcd 三成员与单点失效后的多数派读写。按发布范围另跑 3M1W 的 Worker/VIP，3M2W 可复用跨 Worker 和滚动维护断言。平台三 Server HA 也要构造实际入口与平台 etcd 多数派测试。在线安装、私有 CA/认证、冷缓存离线交付和平台升级按候选支持范围在首批 amd64 环境运行。[发布执行规格](release-case-specs.md#delivery) · [升级执行规格](release-case-specs.md#upgrade) |

[P0 执行顺序及其余用例](testcase-inventory-2026-11-19.md#automation) · [两节点验收记录](delivery-twohost-2026-11-06.md) · [三节点验收记录](oci-threehost-2026-11-03.md)

## 环境准备、触发和报告

**环境。** 一次运行拿到候选和一份实际节点清单，包含主机身份、预期角色、OS/架构和端点。AIO 用同一个 GitHub-hosted job 编译、部署和运行。如果拆 job，使用 GitHub Actions artifacts 传递同一份候选，在测试 job 重新部署。多机从可重置的 Linux VM 或专用测试池取得整组租约，先检查资源容量、系统和网络符合产品规格，再分配 Master/Worker，按节点清单创建和清理。历史验收记录适合提炼步骤，机器和自动化权限需要单独核实。GitHub-hosted Runner 的 VM 生命周期和测试集群生命周期应各自管理。[GitHub-hosted Runner](https://docs.github.com/en/actions/concepts/runners/github-hosted-runners) · [GitHub Actions artifacts](https://docs.github.com/en/actions/concepts/workflows-and-actions/workflow-artifacts)

**运行。** 每次生成 run ID，使用隔离的 `kcctl` 配置、唯一集群名、备份名和业务标记。拿到节点后登记归还。按上表关联并保留本轮 Operation UID，用有截止时间的轮询查状态。失败时先抓 Task 日志、事件和主机诊断，再清理本轮资源。备用回收流程处理取消或超时。初期同一组节点上的用例串行，验证复位并聚合报告后释放租约。[现有 fixture 生命周期](../../test/framework/framework.go) · [GitHub Actions concurrency](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/control-workflow-concurrency)

| 什么时候 | 默认执行 |
| --- | --- |
| KubeClipper PR | 运行 Go/发布契约和 OCI AIO 生命周期。AIO 稳定后设为合并检查，并把工作流的目标分支配置覆盖 OCI PR。首条用例先在 GitHub-hosted AIO 上通过，再用一个人为错误的预期值确认测试和 CI 确实失败。 |
| Console PR | 沿用 Console 的单测检查。浏览器检查接入后，用此 PR 的前端与固定测试后端跑受影响页面的 Cypress。 |
| 可信分支合并后、夜间或手动 | 先用 `workflow_dispatch` 接通独占 Linux 测试环境，冷建 1M1W，再按专项扩到 1M2W 跑扩缩容及滚动升级。需要 Console 验收时运行对应 Cypress spec。稳定后启用夜间或合并触发。外部 PR 走 GitHub-hosted 测试，不接触这个专用机器池。 |
| 正式发布候选 | 用同一候选执行制品校验、amd64 平台与集群实机用例，以及当前发布范围内的 HA 和 Console 检查。部署候选中的 Console，调用对应 revision 的 Cypress。逐项记录执行范围及结果，接入现有验收记录。 |

[GitHub Actions 触发事件](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows) · [矩阵配置](https://docs.github.com/en/actions/how-tos/write-workflows/choose-what-workflows-do/run-job-variations) · [Self-hosted Runner 指南](https://docs.github.com/en/actions/reference/security/secure-use#hardening-for-self-hosted-runners)

**报告。** 保留 Markdown 台账和执行规格供评审。机器侧沿用已有证据样例的 `cases.json`，建议补充变体、操作 ID、断言结果和证据相对路径，并增一份运行元数据，记录运行 ID、候选 SHA、Console ref、适用时的 manifest SHA256、实际 digest、拓扑、OS/架构、超时和清理结果。每个期望用例 ID 加变体生成一条结果。一条 spec 覆盖多个 ID 时，分别输出实际完成的断言。报告中明确区分 `PASS`、`FAIL`、`BLOCKED`、`SKIP` 和有理由的 `N/A`。缺依赖、缺证据或未运行的适用 P0 无法通过当轮门禁。现有发布 gate 继续消费候选验收记录，新增 JSON 作为其证据。正常退出或用例失败都上传 JUnit、JSON 和脱敏日志，排除 kubeconfig、认证信息和含凭据的 URL。机器报告和人工记录使用同一个用例 ID。[历史证据格式](evidence/r46/cases.json) · [执行规格的判定规则](release-case-specs.md) · [GitHub Actions artifacts](https://docs.github.com/en/actions/concepts/workflows-and-actions/workflow-artifacts)

## 实施验收

1. **AIO 回归。** 在现有工作流补齐依赖、操作关联和 AIO 建群探针。报告记录实际 OCI digest、API Ready、Pod 调度、Service/DNS、真实写读和正常清理。CI 校验选中了新场景且产出必需断言，检查正常运行通过及错误预期时 CI 失败。再补同环境 FS 恢复和同节点重建。
2. **多机可重复。** 在两台 Linux VM 上跑完 1M1W 两次，核对第二次可以干净重建。再加入第三台形成 1M2W，验证增删 Worker、PDB 和滚动升级。批量加入或多目标 Task 变更时追加 1M2W 冷建。运行一次受控失败或取消，确认租约可回收，诊断可下载。
3. **按 P0 扩展。** 将适用的 P0 ID 和实际环境变体登记到跑批清单。自动化覆盖率按已实现且在 CI 启用全部必需变体的适用 P0 编号计算。候选通过率用当轮实测结果，便于同时追踪接入进度和发布质量。先补尚未有证据的发布、操作控制、权限场景，再加 P1/P2。正式候选生成后走既有 qualification 和发布验收，版本、架构与拓扑承诺依照本轮范围。

本轮核对了当前 OCI CLI、API、已有 CI 和历史实机记录。此文是首批用例与 CI 的实施设计，接入结果以首次运行的候选报告为准。

## 已接入的执行入口

`[OCI-Lifecycle]` 在指定的独占 Agent 上使用真实 `kcctl`、KubeClipper API 和 Kubernetes API。每次生成独立集群名。对 AIO、1M1W 和多节点冷建复用同一条 Ginkgo spec，通过节点清单选择拓扑。运行日志记录具体的 Cluster、Operation 和 Task UID、选定的 OCI digest，以及命中的用例步骤。正式验收逐项对照执行规格中的完整判据。

| 用例 | 当前可执行的检查 |
| --- | --- |
| `2.1-02`、`2.1-24`、`2.1-31` | 指定控制面和 Worker，查询 API Ready、节点角色与版本，在实际节点上调度 Pod，读取标记、访问 Service DNS。多节点还从实际 Pod 双向访问 Pod IP。 |
| `2.1-04`、`2.1-18` | 对照选定的 K8s、containerd 和 Calico 版本，核对 API Server、各节点的 kubelet 和运行时、Calico DaemonSet，以及实际 Pod 网段启用 VXLAN 且禁用 IP-in-IP 的 IPPool。多节点的双向 Pod 流量由生命周期探针验证。其他 Calico 模式分别取证。 |
| `2.1-14` | 普通 AIO 场景验证无容忍 Pod 能在控制面运行。`[OCI-MasterScheduling]` 保留控制面 NoSchedule 污点，要求普通 Pod 的 FailedScheduling 事件明确指出未容忍污点，并验证带容忍的业务探针能在同节点运行。 |
| `2.1-12` 外部 IP | `[OCI-ExternalControlPlane]` 配置 `KC_E2E_EXTERNAL_API_ENDPOINT` 提供测试机可达的控制面 IP 和端口。使用该 IP 的 TLS 身份写读真实 Kubernetes 对象，再用单独配置的 DNS SAN 验证同一端点并读回同一对象。此用例仅安装控制面，外部 DNS 地址变体另验。 |
| `2.1-20` 双地址单节点 | `[OCI-NodeAddressDetection]` 读取 Agent 的管理地址与 Kubernetes 地址，再与集群中 kubelet 上报的 InternalIP 对照并运行工作负载探针。传入 `KC_E2E_EXPECT_MANAGEMENT_IP` 和 `KC_E2E_EXPECT_KUBE_NODE_IP`。跨节点变体另验。 |
| `2.1-15` | `[OCI-DeferredCNI]` 用 `--only-install-kubernetes-component` 创建集群，校验 Operation 未下发 CNI 安装、节点因缺 CNI 未就绪。再从保存的 OCI 计划安装对应 Calico chart，复用完整的节点、Pod、Service 和 DNS 探针。运行机需要 Helm 和指向候选仓库的 `KC_PACKAGE_REGISTRY_CONFIG`。 |
| `2.1-16` | `[OCI-CustomControlPlaneCA]` 生成临时根 CA，经候选 CLI 仅安装控制面，并用该 CA 和请求中的 SAN 校验实际 Kubernetes TLS。通过受信连接写读本次集群的标记，使用错误的 SAN 连接同一端点必须被拒绝。 |
| `2.2-13` 实机 | `[OCI-RegionPlacement]` 使用同 Region 的 1M1W 和一台来自其他 Region 的空闲 Agent（`KC_E2E_OTHER_REGION_NODE`）。核对 Region 过滤、混合 Region 拒绝且无集群、Operation 或节点占用变更，再验证同 Region 集群运行及数据面。 |
| `2.1-08` 实机 | `[OCI-ProxyIPVS]` 和 `[OCI-ProxyIPTables]` 串行使用同一对专用 1M1W Agent。向创建 API 指定模式，检查实时 kube-proxy 配置及就绪副本，从 Master 探针访问 Worker 上的后端，并检查双向 Pod IP、Service DNS、ClusterIP、标记写读和 Master 转发规则。用 `KC_E2E_PROXY_MASTER_SSH` 指定 Master 的 SSH 目标，要求非交互式登录且能通过 `sudo -n` 运行 `ipvsadm` 和 `iptables-save`。 |
| `2.1-19` 实机 | `[OCI-CalicoBGP]`、`[OCI-CalicoIPIP]`、`[OCI-CalicoIPIPCrossSubnet]`、`[OCI-CalicoVXLANCrossSubnet]` 分别用 1M1W 冷建验证实际 IPPool、选定的节点地址、主机路由、双向 Pod 流量、ClusterIP 和 DNS。按 Master、Worker 顺序设置 `KC_E2E_CALICO_NODE_SSH` 和 `KC_E2E_CALICO_UNDERLAY_IPS`。跨子网变体必须使用可互通的不同 underlay 子网，并在两端经路由器访问对端。 |
| `2.1-03` 实机 | `[OCI-KubernetesHA]` 冷建 3M0W，按 Agent UID 核对首台 init 和后两台 join 的执行结果。探针覆盖三个控制面，停活动 etcd leader 和同机 API Server 后，分别从存活的两个 API 写读，恢复后检查原三成员、数据和业务。用 `KC_E2E_DISPOSABLE_NODE=1` 和与 `KC_E2E_MASTERS` 同序的 `KC_E2E_KUBERNETES_HA_SSH` 指定专用节点。 |
| `2.2-04` 实机 | `[OCI-ConvertNode]` 用 `kcctl cluster convert` 将 1M2W 的第二个 Worker 升为 Master，再降回 Worker。核对 Kubernetes 标签、污点、静态 Pod、etcd 身份、原 packagePlan 和保留 Worker 的实际 API 路由。直接调用 API 验证拒绝转换最后一个 Master，并核对无新增 Operation。按 Master、第一个 Worker、第二个 Worker 的顺序设置 `KC_E2E_CONVERT_NODE_SSH`。 |
| `2.2-09`、`2.2-10` 实机 | `[OCI-MasterScale]` 从 1M1W 加入两个专用空闲 Agent 为 Master，核对新 API 能读回原有数据、etcd 三成员和 Worker 的 VIP 后端。普通移除一台后检查剩余两成员、移除节点的静态 Pod 和 Agent 释放，再验证 2→1 被拒且状态与 Operation 不变。用 `KC_E2E_SPARE_MASTERS` 指定两个空闲 Agent，`KC_E2E_MASTER_SCALE_SSH` 按原 Master、Worker、两个空闲 Agent 排列。 |
| `4-01`、`4-20` 实机 | `[OCI-NFS]` 使用专用 1M1W Agent 和 NFS export。设置 `KC_E2E_NFS_EXPORT_SERVER`、`KC_E2E_NFS_EXPORT_ROOT`、`KC_E2E_NFS_EXPORT_SSH`，再按 Master、Worker 顺序设置 `KC_E2E_NFS_NODE_SSH`。测试在 export 下创建和清理每轮独立目录。节点镜像使用 `KC_E2E_NFS_IMAGE_MIRROR` 指定的镜像前缀，按 `KC_E2E_NFS_RELEASE_MANIFEST` 提供的架构 digest 核对。 |
| `3-19` 实机 | `[OCI-RegistryLifecycle]` 在专用 Ubuntu VM 部署实际 Registry，通过 CLI 枚举并删除一个 tag，再用直接拉取核对保留 tag 的摘要和层。清理后核对服务、端口、目录及相邻对照文件。需 `KC_E2E_DISPOSABLE_REGISTRY=1`、`KC_E2E_REGISTRY_LIFECYCLE_NODE`、`KC_E2E_REGISTRY_LIFECYCLE_KEY` 和 `KC_E2E_REGISTRY_LIFECYCLE_PACKAGE_SOURCE`。目标 VM 需要 root SSH 和空闲 TCP 15678。HTTP 包仓库使用 `KC_PACKAGE_REGISTRY_CONFIG` 指定传输。 |
| `2.1-21` 实机 | `[OCI-RegistrySources]` 使用独占测试平台和 `KC_E2E_PARALLEL_MASTERS` 中两个 AIO Agent。设置 `KC_E2E_DISPOSABLE_PLATFORM=1`、`KC_E2E_DEFAULT_IMAGE_REGISTRY`、`KC_E2E_IMAGE_REGISTRY`、`KC_E2E_PACKAGE_REGISTRY_PREFIX` 及按 Agent 顺序排列的 `KC_E2E_REGISTRY_NODE_SSH`。两处镜像前缀需提供候选系统镜像，第三处前缀提供 OCI 安装包。测试会短暂修改并恢复平台默认 Registry。非标准 Agent 缓存可设 `KC_E2E_REGISTRY_PACKAGE_CACHE`。 |
| `2.1-22` 实机 | `[OCI-CRIRegistry]` 使用独占 AIO Agent。将 `KC_E2E_CRI_REGISTRY_SSH` 指向该节点，`KC_E2E_CRI_REGISTRY_FIXTURE` 指向权限为 `0600` 的 JSON 文件，字段为 `host`、`auth.username`、`auth.password`、`images`。Registry 必须启用 HTTPS 和认证，两端均需信任其证书，地址须与系统镜像仓库不同。提供四个不同的原生架构镜像摘要，镜像需有 `/bin/sh` 和 `sleep`，初始均未缓存。用例等待每轮配置 Operation 和 Agent Task，并从实际 Pod 拉取结果验证添加、换错口令、移除和恢复。 |
| `2.1-29` 实机 | `[OCI-NodePreflight]` 使用一次性 AIO VM，设置 `KC_E2E_DISPOSABLE_NODE=1` 和 `KC_E2E_PREFLIGHT_NODE_SSH`。VM 需支持非交互式 sudo、Python 3 和正在同步的系统授时服务。用同一个安装 Operation 分别核对磁盘、授时、非法主机名和 API 端口占用的 Task 错误，逐次恢复 VM，最后确认安装及正常删除。 |
| `1.2-02`、`1.2-05`、`1.3-01`、`1.3-04`、`1.3-05` 实机 | `[OCI-PlatformDeployAIO]` 验证缺 bootstrap 包、SSH 不可达和服务端口占用时部署被拒绝。解除故障后从同机 Server/Agent 冷部署，验证重复部署被拒且进程和数据保持原样，再 join 独立 Worker。`[OCI-PlatformDeploySplit]` 在单独的 Server 和两个 Agent 上直接部署。两个入口都验证平台写读、每个 Agent 的证书和按 UID 分发的真实任务。混部入口核对两个 etcd 监听和磁盘数据。使用候选 `kcctl`、`KC_E2E_DISPOSABLE_PLATFORM=1`、`KC_E2E_PLATFORM_AIO_CONFIG` 和 `KC_E2E_PLATFORM_JOIN_IP` 或 `KC_E2E_PLATFORM_SPLIT_CONFIG`。配置需指定测试 Registry 和 SSH，并让运行机能通过非交互 SSH 连接配置中的 IP。HTTP 测试仓库使用 `KC_PACKAGE_REGISTRY_CONFIG` 指定传输。同机预检使用 Python 3 和 systemd 临时监听端口。测试清理受管集群，测试平台留给夹具回收。 |
| `1.3-02` 实机 | `[OCI-PlatformEtcdColdStart]` 在空数据目录的单节点平台上临时隔离 etcd 客户端端口，记录真实写探针失败和候选 deploy 重试，解除隔离后从同一次 deploy 核对 etcd 和平台 API 实际写读。使用 `KC_E2E_PLATFORM_ETCD_CONFIG`、`KC_E2E_DISPOSABLE_PLATFORM=1`，VM 需允许 SSH、非交互 sudo、iptables 和 systemd。通过后清理平台。 |
| `1.2-03` 实机 | `[OCI-PlatformHA]` 使用 `KC_E2E_PLATFORM_HA_CONFIG` 描述三个干净的 Server 节点，设置 `KC_E2E_DISPOSABLE_PLATFORM=1`。通过每个候选 TLS API 写入 ConfigMap，再逐个停启 Server 和平台 etcd，覆盖活动 leader，验证存活入口在两分钟内可写、三个原成员恢复并读回所有标记。节点需允许非交互 SSH 和 sudo，测试保存 etcd endpoint health/status 及写入时序。 |
| `6-09` 实机 | `[OCI-ReleaseLifecycle]` 通过 `KC_E2E_PLATFORM_RELEASE_CONFIG`、`KC_E2E_PLATFORM_RELEASE_JOIN_IP` 和 `KC_E2E_DISPOSABLE_PLATFORM=1` 使用两个干净节点。将当前候选的带摘要发布清单设为 `KC_E2E_RELEASE_MANIFEST`，同时提供同一发布的 `KC_E2E_RELEASE_KCCTL_SHA256` 及源 revision。设置 `KC_E2E_KUBERNETES_VERSION` 和 `KC_E2E_UPGRADE_VERSION` 为该发布的一组可升级版本。默认按 Ubuntu 24.04/amd64 验收，其他原生变体设 `KC_E2E_RELEASE_OS`（`ID:VERSION_ID`）和 `KC_E2E_RELEASE_ARCH`。用例核对实际进程、包清单与安装/升级固定摘要，检查工作负载和网络，再通过正常删除及 `kcctl clean --all` 回收测试平台。 |
| `1.3-11` 实机 | `[OCI-PlatformSSH]` 使用 `KC_E2E_PLATFORM_SSH_KEY_CONFIG` 和 `KC_E2E_PLATFORM_SSH_PASSWORD_CONFIG` 在空白 VM 上分别 deploy 和 clean。前者只指定密钥，后者只指定非 root 用户的密码和自定义端口，账号须允许密码 sudo。两轮都核对候选版本、平台服务和实际注册的 Agent。设置 `KC_E2E_DISPOSABLE_PLATFORM=1`，并为运行机提供独立的非交互 SSH 检查入口。 |
| `1.3-03`、`1.3-06` 实机 | `[OCI-PlatformClean]` 走在线 `kcctl clean --all`，`[OCI-PlatformForceClean]` 停止 Server 后用保存的部署清单执行 `--force`。两个入口都正常删除受管集群后才清理平台，核对端口、数据目录、CLI 配置和 SSH 进程，再在原主机上登录、join 并创建集群。使用专用双 VM、`KC_E2E_PLATFORM_CLEAN_CONFIG`、`KC_E2E_PLATFORM_CLEAN_JOIN_IP` 和 `KC_E2E_DISPOSABLE_PLATFORM=1`。两轮结束均清理平台。 |
| `2.2-07` 实机 | `[OCI-AgentDrain]` 使用独占平台、一个 AIO Master 和一个待注销的空闲 Agent。设 `KC_E2E_DISPOSABLE_PLATFORM=1`、`KC_E2E_DRAIN_AGENT_IP` 和 `KC_E2E_DRAIN_AGENT_SSH`。平台必须由候选 `kcctl deploy` 部署并保留根 CA 与 SSH 私钥路径，Agent 使用标准 `kc-agent` 单元和日志目录。测试会将目标 Agent 加为 Worker、验证占用保护与取消，再释放、注销、重加并核对证书及新任务。 |
| `7-03` 实机 | `[OCI-ParallelClusters]` 使用 `KC_E2E_PARALLEL_MASTERS` 指定两个空闲专用 Agent（空格分隔）。同时提交两个 AIO 建群请求，验证独立的集群和 Operation UID、两个成功终态以及重叠的运行时间窗。通过各自的 kubeconfig 检查节点、Pod、Service DNS、业务标记及探针命名空间隔离，最后回收两个集群。 |
| `2.6-11` 实机 | `[OCI-ExtensionIsolation]` 复用两个 AIO 集群。用 `KC_E2E_EXTENSION_A_SSH` 和 `KC_E2E_EXTENSION_B_SSH` 指定对应主机，A 需要能通过 `sudo -n` 移动 Helm 文件。只对 A 运行 `kcctl cluster extension`，检查实际 Task 使用原版本、digest 和内容，恢复的 Helm 可以执行，B 的 Helm 文件与两个集群的 package plan 均保持一致。 |
| `5-08` 实机 | `[OCI-OperationIsolation]` 复用两个 AIO 集群和上述 SSH 目标。在 A 的扩展 Task 待执行期间确认第二次请求被拒且只产生一个 Operation。对 B 写读真实业务对象并完成独立 FS 备份，通过时间窗及远端快照摘要核对，最后清理快照和两个集群。A 的 SSH 用户需能短暂停住并恢复专用 Agent，B 需能管理测试快照目录。 |
| `1.1-07` | `[OCI-RegistryImport]` 用候选 CLI 在线导入和重复导入同一候选格式的测试制品，核对实际 index digest 和压缩 layer 内容。关闭源仓库后再从导出的大包导入，验证离线首导与重复导入，另测冲突参数和源 digest 不一致时的退出码。 |
| `1.1-09` CLI | `[OCI-RegistryImport]` 检查所选源仓库缺少工件和停服时的实际退出码、错误原因和目标未写入，Agent 与 API 变体另验。 |
| `3-22` | `[OCI-ResourceRefresh]` 在独立 HTTP OCI Registry 先后通过实际发布逻辑写入两份测试物料，运行候选 `kcctl resource refresh` 和 `inspect`，核对刷新计数及 Registry 返回的 digest。 |
| `3-05`、`2.6-01` | CLI 发起建群，核对 API 持久化的节点、版本和镜像仓库引用，读取每个 OCI 槽位的 digest。 |
| `4-12`、`5-01` | 直连和代理 kubeconfig 读取实际业务标记，按 Cluster UID 核对本轮受理和终态。 |
| `5-02` 实机 | `[OCI-InstallDiagnostics]` 使用专用 1M1W，传入错误 CA 私钥让 Master 的 kubeadm 初始化失败，同时保留 Worker 上成功的准备任务。对照实际 Agent 名称、UID、管理 IP、Operation、步骤和 Task，并检查 `kcctl operation list/describe/logs` 中的结果及失败日志。 |
| `2.4-01` 实机 | `[OCI-DeleteDuringSync]` 复用实际生成的 SyncKubeConfig 步骤，在专用 AIO 节点短暂停住 Agent。同步 Task 下发后通过候选 CLI 提交普通删除，验证删除排队时同步仍持锁。恢复 Agent，验证卸载、Task 回收、集群不复现和同名同节点重建。设置 `KC_E2E_DELETE_SYNC_MASTER_SSH`，要求 SSH 非交互登录及能通过 `sudo -n` 控制测试节点的 Agent 服务。 |
| `5-04`、`5-09` 实机 | `[OCI-AgentTransportFaults]` 在专用 Agent 上通过本机 mTLS 代理注入真实 watch 断开、410 和 Task 终态已提交后丢回包。检查 Agent 重新 list/watch、后续任务到账、重启后相同终态可读且宿主只写一次。用 `go build ./test/e2e/oci/agentfaultproxy` 构建代理，将其放在 Agent 节点，设置 `KC_E2E_AGENT_FAULT_PROXY_BINARY` 和 `KC_E2E_DELETE_SYNC_MASTER_SSH`。服务默认 `kc-agent`，自定义夹具可设 `KC_E2E_AGENT_FAULT_SERVICE=kubeclipper-agent`。 |
| `5-03`、`5-10` 实机 | `[OCI-AgentRestart]`、`[OCI-ServerRestart]` 使用专用 AIO。Runner 观察实际 Task 写入宿主计数后重启 Agent 或 Server；分别核对未知结果显式失败、确认结果成功、原任务身份及一次副作用。Agent 场景设置 `KC_E2E_RESTART_AGENT=1`，Server 场景设置 `KC_E2E_RESTART_SERVER_SSH` 和 `KC_E2E_RESTART_SERVER_UNIT`，两者都设置 `KC_E2E_DELETE_SYNC_MASTER_SSH`。 |
| `2.2-11` 实机 | `[OCI-AgentIdentity]` 使用两台专用 AIO Agent 的证书。仅重新登记空闲的 A，并验证 Node、Task 的所有者限制、旧 UID 和旧 ResourceVersion 拒绝、管理员读到的保存结果。使用双 AIO SSH 夹具，通过 `KC_E2E_AGENT_AUTH_PKI_DIR` 指定 Agent 主机上的证书目录，私钥始终保留在专用主机上。Agent 服务默认是 `kc-agent`，自定义夹具可通过 `KC_E2E_AGENT_AUTH_SERVICE` 使用 `kubeclipper-agent`。 |
| `2.3-02` 实机 | `[OCI-UpgradeRetry]` 用可互通的 1M1W 从 v1.36.4 升到 v1.37.0。为 Worker 的业务 Pod 建立 PDB，核对真实驱逐失败、Pod 保留与各节点版本。移除 PDB 后用候选 CLI 重试原 Operation，核对已成功 Task 保留、Worker 升级和业务恢复。 |
| `2.3-06` 实机 | `[OCI-UpgradeRetryPinned]` 沿用 1M1W 的 PDB 场景。失败后读取原 Operation 的升级包 digest，将目标 tag 临时指向旧版包，确认固定 digest 仍可读。核对原 Operation 重试、成功 Task 保留及实际升级版本，最后还原 tag。设置 `KC_E2E_DISPOSABLE_REGISTRY=1` 和 `KC_E2E_UPGRADE_REGISTRY_CONFIG`，使用只服务本轮的可写 Package Registry。 |
| `2.3-03` 实机 | `[OCI-UpgradeReset]` 用 v1.36.4 AIO 请求升到 v1.37.0，暂时移开专用节点上的 kubectl 使升级预检真实失败。恢复命令后，分别验证状态接口 dry-run 和实际重置，并检查原 Operation/Task、实际二进制版本、Kubernetes 节点和已有 Pod。在 AIO runner 设 `KC_E2E_UPGRADE_RESET=1`、`KC_E2E_DELETE_SYNC_MASTER_SSH`，并使用含两版本套件的仓库。 |
| `2.6-03`、`2.6-04`、`2.6-05`、`2.6-06` 实机 | `[OCI-PackageCache]` 在专用 AIO Agent 使用独立缓存运行实际扩展安装。核对固定 manifest 和所有层的磁盘摘要，再从暖缓存和断网的原始层分别重装。损坏原始层时确认任务失败、未生成工具或快照，恢复仓库后重试原 Operation。设置 `KC_E2E_PACKAGE_CACHE=1` 和 `KC_E2E_DELETE_SYNC_MASTER_SSH`，套件仓库使用明确的 IPv4 地址和端口，测试 Agent 需要 systemd、iptables 和非交互 sudo。 |
| `1.3-08` 正式部署夹具 | `[OCI-Doctor]` 使用经候选 deploy 配置的单 Server、单 Agent 和口令登录上下文。通过独立 SSH/API 检查健康基线、停 Agent 及 etcdctl 暂时不可用的配置，核对真实 doctor 结果和退出码。使用 `KC_E2E_DOCTOR_SERVER_SSH`、`KC_E2E_DOCTOR_AGENT_SSH` 和 `KC_E2E_DOCTOR_AGENT_ID`，SSH 需要非交互 sudo。 |
| `2.4-03` 实机 | `[OCI-DeleteRetry]` 使用同一 AIO SSH 夹具。暂停 Agent 直到已受理的普通删除超时，验证重复 DELETE 没有创建另一次卸载、原任务未执行且集群进入 TerminateFailed。恢复后重试原 Operation，核对任务与节点释放、实际宿主机清理及同名同节点重建。 |
| `2.2-06` 实机 | `[OCI-AgentRecovery]` 使用同一 AIO SSH 夹具。停止 Agent 服务跨过实际 Lease 窗口，要求 Ready 变为 Unknown，原 Lease 停止续约且已派发任务保持 Pending。重启后验证原 Agent 和 Lease 身份、原任务成功、业务探针通过。 |
| `5-14` 实机 | `[OCI-OperationTimeouts]` 复用 AIO SSH 夹具。用候选 API 验证非法删除、插件 timeout 不创建 Operation；同一个真实同步步骤分别触发 Step 超时和 Operation 超时。检查 Task 与 Operation 的持久终态和失败原因，并验证同集群的后续任务及业务探针通过。组件发布中断另由组件状态测试覆盖。 |
| `4-12`、`4-08b` 授权边界 | `[OCI-ClusterAccess]` 验证直连与代理交叉读写，以及经平台代理应用、观察更新和删除单份或多文档 YAML，核对真实对象和无权限、错方法、坏 YAML 的结果。直连 kubeconfig 在建群未就绪时须返回 503。双集群同名变体另验。 |
| `2.3-01` 单节点 | 检查未确认维护的升级被拒且没有新 Operation，显式确认后核对 API、kubelet、PDB 对应 Pod 的替换和业务恢复。 |
| `2.3-08` AIO、`3-11` 查询与日志 | `[OCI-UpgradeAdmission]` 在实际 v1.36.4 集群上验证同版本、降级、跨 minor、畸形版本和缺维护确认均为 400，核对没有升级 Operation、计划及 Pod 保持。同时对照本次建群的 API/Task 与候选 CLI list、describe、logs。低版本管理、多节点误用维护开关及失败操作的诊断和 retry 仍按各自环境补测。 |
| `2.5-01`、`2.5-03`、`2.4-04` FS | 读取真实快照字节和摘要，对照恢复前的 A/B 读写，检查恢复后实际值与业务，并验证有备份时禁止删除集群。 |
| `2.5-04` FS 删除重试 | `[OCI-BackupDeleteRetry]` 在专用目录制造真实文件删除失败，核对 `deleteFailed` 保留原记录和失败 Task。恢复快照路径后重试，等待新 Operation 成功，确认备份记录和实际文件都消失。S3 变体另验。 |
| `2.5-10` FS 写入故障 | `[OCI-BackupDeleteRetry]` 临时移走专用 FS 路径，检查实际备份 Task 失败，且没有可用快照或伪造的文件元数据。恢复路径后在同一集群继续执行真实备份。坏快照恢复和 S3 凭据变体另验。 |
| `2.5-05`、`2.5-06`、`2.5-07`、`2.5-08` FS 定时备份 | `[OCI-CronBackup]` 在 AIO 上核对单次与周期计划生成的实际快照、暂停跨过触发窗口、恢复后新建快照、轮转删除文件及保留手动备份。 |
| `2.1-11`、`2.2-05`、`3-14`、`4-12b` | `[OCI-ClusterSettings]` 覆盖 AIO 节点禁用与重新准入、自定义 Pod 与 Service 网段和 DNS 域、CLI 修改和清空外部端点字段，以及选择不同容器的实际 WebSocket 执行。外部地址的 TLS 连通和多节点变体另验。 |
| `5-06` 安装中取消 | `[OCI-InstallCancellation]` 等一次真实安装进入运行中且 Agent 已开始 Task，调用候选 CLI 取消，核对原 Operation UID、Canceled 终态和控制面初始化 Task 未下发。 |
| `5-07` Failed 变体 | `[OCI-InstallFailureCleanup]` 核对同代两次自动 attempt，调用候选 CLI 手动重试，验证同一 Operation UID、新一代 Task 和已成功步骤的原 Task。错误配置保留时重试仍须失败。TimedOut、Canceled 与拒绝变体另验。 |
| `2.1-30`、`2.4-02` | `[OCI-InstallFailureCleanup]` 使用无法解析的临时 CA key 触发已受理的安装失败，按操作、步骤、Agent 和任务日志定位错误。普通删除后确认对象消失、原 Agent 释放，用原名称和节点重新建群并运行数据面探针。 |
| `3-08` 普通删除 | CLI 发起，Watch 捕获本轮 DeleteCluster 终态，验证集群记录删除及 Agent 归还。 |
| `2.4-05` 目标集群清理 | 普通删除后按 Cluster UID 查询残留 Operation，并按删除前各 Operation 以及 DeleteCluster 的 UID 查询残留 Task。双集群隔离变体仍需实测。 |
| `2.2-01`、`2.2-02`、`2.2-08` | `[OCI-Worker]` 向运行中的集群加入空闲 Worker，验证 AddNodes 的目标 Task、实际调度、网络和原 plan 保持。通过普通移除验证 RemoveNodes、Pod 驱逐、节点释放和剩余业务。配好 1M1W 和一台空闲 Agent 时可跑 1M1W → 1M2W → 1M1W。PDB 阻塞、失联移除、Registry tag 变化和实际拉取摘要还需专项。 |
| `2.3-04` | `[OCI-Certificates]` 触发真实控制面证书更新，从直连 TLS 端点比对叶证书序列号与有效期，并使用原 CA 验证 TLS、读回业务。此入口覆盖 AIO，HA 各端点仍需实测。 |
| `5-13` | `[OCI-BackupReplay]` 向真实 API 并发重放同 key 请求，核对同一 Backup UID、Operation、快照实物。同 key 的不同请求须返回 409。此入口覆盖单集群 FS，跨集群 key 作用域和 S3 仍需实测。 |
| `3-25`、`4-08b` | `[OCI-Access]` 使用两个临时账号验证候选 CLI 登录及错误口令后的上下文。通过实际 API 对照管理员、平台查看者、无角色和匿名身份。确认查看者无法删除测试用户，拒绝后用户的 UID 和资源版本保持一致，管理员可正常删除同一用户。 |
| `4-08d` | `[OCI-Tokens]` 验证一次真实签发、刷新、退出后的 access/refresh token 撤销，以及退出后管理员仍可访问。过期和多设备变体需另跑。 |
| `4-08c` | `[OCI-MFA]` 在候选 Server 所在的专用节点运行，使用已登录的管理上下文。启动时启用 `fake_sms`，设置 `KC_E2E_DISPOSABLE_PLATFORM=1`、`KC_E2E_MFA_UNIT` 为 Server 的 systemd 单元，`KC_E2E_MFA_CODE_TTL` 与该 provider 的配置一致（10–60 秒）。运行身份需要读取该单元的 journal。套件创建并清理临时用户，验证真实访问、错码、发送限流、消费和验证码及挑战分别到期。测试需约 15 分钟。 |
| `4-08` | `[OCI-Accounts]` 由候选 CLI 创建、删除临时角色和账号，检查授权后的 API 访问、改密、禁用、启用以及登录记录。 `[OCI-AccountExistence]` 验证账号与角色的 HEAD 请求对存在和不存在的名称返回正确结果。 |
| `4-09` | `[OCI-ClusterTemplate]` 在 AIO 从临时模板创建真实集群，核对来源、更新模板不改既有集群、未知引用被拒，以及有引用时禁止删除、删群后可删除。按候选 ComponentMeta 选择对应的 containerd 和 Calico 版本。 |
| `2.5-11`、`4-18`、`5-05` 契约 | 在 `make test` 中验证快照描述更新保留元数据，登录失败计数按账号隔离且到期后可继续登录，多目标步骤等齐任务才推进并传递输出。 |
| `2.1-26`、`2.1-28`、`2.2-13`、`6-12` 契约 | `TestClusterCreateRejectsInvalidRequestsBeforeWriting` 将错误的节点、Region、CIDR 与已退役的 CRI 输入发给建群 HTTP handler，验证 400 和对应原因，并确保未进入写路径。 |
| `2.1-17`、`5-12` 契约 | 验证 kubeadm 的节点注册配置只包含指定预检豁免项，使用两个真实 Task 文件验证 UTF-8 分页与独立字节游标。 |
| `3-24`、`3-27`、`3-28`、`7-02` | 在 Fast 之前检查候选 CLI 的策略校验、部署模板、构建身份和 Bash/Zsh 补全输出。 |
| `3-10` JSON / YAML 命名 watch | `[OCI-NamedWatch]` 用两个平台 ConfigMap 验证候选 CLI 只输出目标的真实变更，SIGINT 后正常退出。对照对象验证更新和删除的 dry run 不持久化，实际删除仅移除目标。错误帧由 CLI Watch 解码契约用例验证。 |
| `3-07`、`4-14` Registry 审计 | `[OCI-RegistryAudit]` 使用候选 CLI 和 API 创建、读取、更新、删除 Registry，拒绝无效 scheme，并在审计列表和详情核对更新事件的主体、动作、目标、时间及事件 ID。 |
| `4-10` DNS 管理及同步 | `[OCI-DNSRecords]` 核对新域、根记录 A/AAAA、版本冲突、非法地址和删除状态。`[OCI-DNSSync]` 在选定集群验证 Pod A/AAAA 查询、解绑后的解析及原 Corefile 和 Service 端口。候选 Server 需启用 `dnsManagement`。Console 的 `dns.cy.js` 在传入 `--env dnsManagement=true` 时执行完整 CRUD 与冲突处理。 |
| `3-26`、`4-13`、`4-17` 健康分支 | `[OCI-PlatformDiagnostics]` 直连候选 kc-server 检查 healthz 和可解析的 Prometheus 样本，核对 Agent Ready、组件状态、候选 CLI 的 JSON 状态和配置 API 响应。doctor 和故障状态另验。 |
| `3-20`、`3-21` | 导入 AIO 依赖后，对本轮 Registry 运行候选 CLI 的 `resource list/inspect`，核对筛选、实际 OCI manifest digest 和不存在版本的返回。 |
| `2.6-08`、`2.6-09`、`3-23` 策略与可选版本 | `[OCI-DeliveryPolicy]` 对照初始 API 策略、CLI 模板与 Registry 派生的组件版本。验证 diff 和 validate 保持原状态，应用收窄策略后检查版本列表并恢复原策略。已有集群 plan 保持与真实建群准入另验。 |
| `4-07` 浏览器主流程 | Console 仓 `npm run test:e2e:oci` 覆盖候选版本核对、真实登录、AIO 向导、Operation 日志、显式维护升级和正常删除。 |

当前入口的覆盖范围以此表为准。完整的多节点扩缩容及滚动升级、HA 多数派、独立包源验证、S3 和 NFS、故障注入、权限与专项 Browser 流程仍按上方用例台账和执行规格追踪。

### 验证初始管理员

`[OCI-InitialAdmin]`（`1.3-12`）用临时目录在本机回环地址启动真实 etcd 和候选 Server。验证配置的初始密码能登录并访问管理员 API，并检查默认和错误密码均被拒绝。设置 `KC_E2E_SERVER_BINARY`、`KC_E2E_ETCD_BINARY` 的绝对路径和 `KC_E2E_BACKEND_REVISION`，在没有系统级 kc-server 配置的运行机执行。

```bash
./e2e.test -ginkgo.focus='\[OCI-InitialAdmin\]'
```

### 在已部署的候选上运行

先用本轮 `kcctl` 登录独立测试平台。将对应的已注册 Agent ID、候选提交、版本、Registry 资源名和 BusyBox 探针镜像传给 Ginkgo。AIO 设置一个 Master。1M1W 在 `KC_E2E_WORKERS` 中提供另外一个 Agent ID，多个 ID 用空格分隔。删除会卸载这些专用 Agent 上的 Kubernetes。FS 检查设置 `KC_E2E_FS_BACKUP=1`，并在这台 AIO Agent 上以能读快照的用户运行。升级检查设置 `KC_E2E_UPGRADE_VERSION`，使用支持单节点维护的 AIO。

在 1M1W 环境设置 `KC_E2E_PROXY_MASTER_SSH` 后，可用同一个候选测试二进制串行跑两个代理模式，JUnit 中应有两项结果。

```bash
KC_E2E_JUNIT=proxy-modes.xml ./e2e.test -ginkgo.noColor -ginkgo.v \
  -ginkgo.focus='\[OCI-Proxy(IPVS|IPTables)\]'
```

NFS 场景沿用 1M1W 参数，另需可从两个节点访问的专用 NFS export。镜像仓库应包含架构摘要已锁定的 NFS CSI 镜像。测试需要非交互式 SSH，export 主机须允许测试账号以 `sudo -n` 创建和清理本轮子目录。

```bash
KC_E2E_NFS_NODE_SSH="$master_ssh $worker_ssh" \
KC_E2E_NFS_EXPORT_SSH="$export_ssh" KC_E2E_NFS_EXPORT_SERVER="$export_host" \
KC_E2E_NFS_EXPORT_ROOT="$export_path" KC_E2E_NFS_IMAGE_MIRROR="$image_prefix" \
KC_E2E_NFS_RELEASE_MANIFEST="$release_manifest" KC_E2E_JUNIT=nfs.xml \
  ./e2e.test -ginkgo.noColor -ginkgo.v -ginkgo.focus='\[OCI-NFS\]'
```

多网卡环境可用 `KC_E2E_CALICO_IPV4_DETECTION=interface=^网卡名$` 指定各节点互通的网卡，探针仍会检查跨节点 Pod IP 和 Service DNS。

Calico 的 BGP 和 IPIP 全封装变体可共用同一对专用 Agent。跨子网变体另用具备双向路由的两个 underlay 子网，对应将 focus 改为 `\[OCI-Calico(IPIP|VXLAN)CrossSubnet\]` 并传入该拓扑的节点地址。

```bash
KC_E2E_CALICO_NODE_SSH="$master_ssh $worker_ssh" \
KC_E2E_CALICO_UNDERLAY_IPS="$master_calico_ip $worker_calico_ip" \
KC_E2E_JUNIT=calico-modes.xml ./e2e.test -ginkgo.noColor -ginkgo.v \
  -ginkgo.focus='\[OCI-Calico(BGP|IPIP)\]'
```

权限、Token、账号和命名 watch 套件只需测试平台、候选 CLI 和管理员登录上下文。`KC_E2E_BACKEND_REVISION="$backend_revision" ./dist/e2e.test -ginkgo.focus='\[OCI-(Access|Tokens|Accounts|AccountExistence|NamedWatch)\]'` 使用随机命名的账号或 ConfigMap 执行检查和清理。

三个新增集群入口复用下方通用集群参数，通过各自的 Ginkgo focus 运行。Worker 场景额外设置 `KC_E2E_SPARE_WORKER` 为未分配的 Agent ID。证书和备份重放场景使用 AIO。证书场景设置 `KC_E2E_CONTROL_PLANE_CA_FILE` 为专用控制面节点的公开 CA 文件，默认 kubeadm 路径为 `/etc/kubernetes/pki/ca.crt`。备份重放在分配的 AIO Agent 上运行，测试用户须能读取实际快照。

升级准入场景使用 AIO v1.36.4 和 `-ginkgo.focus='\[OCI-UpgradeAdmission\]'`。它提交应被拒绝的请求，无需提供升级包。

集群访问可在 AIO 运行 `-ginkgo.focus='\[OCI-ClusterAccess\]'`。备份删除重试用 `-ginkgo.focus='\[OCI-BackupDeleteRetry\]'`，和备份重放一样在专用 AIO Agent 上运行，测试用户须能移动和读取该测试创建的快照文件。

定时备份用 `-ginkgo.focus='\[OCI-CronBackup\]'`，测试用户须能读取专用 AIO Agent 上的快照。平台诊断设置 `KC_E2E_SERVER_ENDPOINT` 和 `KC_E2E_SERVER_CA_FILE`，将 healthz 和 metrics 请求发往 kc-server 的 TLS 端口。Console 入口只用于代理已配置的 API 路径。

交付策略检查用 `-ginkgo.focus='\[OCI-DeliveryPolicy\]'`，要求独立部署、初始策略和同时提供 v1.36.4、v1.37.0 的候选包仓库。它会保存、收窄并恢复平台策略，执行期间须独占该平台。

```sh
make build-e2e
KC_E2E_BACKEND_REVISION="${backend_revision:?}" \
KC_E2E_MASTERS="${agent_id:?}" \
KC_E2E_KUBERNETES_VERSION=v1.36.4 \
KC_E2E_UPGRADE_VERSION=v1.37.0 \
KC_E2E_IMAGE_REGISTRY=kc-package-registry \
KC_E2E_PROBE_IMAGE=docker.io/library/busybox:1.36.1 \
KC_E2E_FS_BACKUP=1 \
KC_E2E_JUNIT="$PWD/dist/oci-lifecycle.xml" \
./dist/e2e.test -ginkgo.focus='\[OCI-Lifecycle\]'
```

`e2e-aio-test` 可通过工作流输入或仓库变量 `KC_E2E_DEPENDENCY_MANIFEST_URL`、`KC_E2E_DEPENDENCY_MANIFEST_SHA256` 导入已发布的 AMD64 组件和运行镜像，并构建本次后端和固定 revision 的 Console。两项输入均为空时运行既有 Fast smoke。启用完整 AIO 时，固定的 Console revision 需要包含 `test:e2e:oci`。工作流保留选用的依赖清单摘要、两边 Git SHA、Ginkgo JUnit 及 Cypress 报告。

手动触发工作流时设置 `extended_ginkgo=true`，可在 AIO 主流程之后串行执行扩展用例。也可在已登录的专用 AIO 环境运行 `bash test/e2e/oci/run-aio-ginkgo.sh ./dist/e2e.test dist/oci-evidence`。每条 spec 保留独立日志、JUnit 和退出码。冷缓存或慢磁盘的专用测试机可设置 `KC_E2E_CLUSTER_INSTALL_TIMEOUT=50m`，直接运行测试二进制时使用 `-cluster-install-timeout=50m`。

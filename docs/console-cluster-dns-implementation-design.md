# KubeClipper 集群内 DNS 实现设计

首版在 KubeClipper 管理域名和解析记录，按域选择目标集群，由控制器把记录合并到各目标集群的 `kube-system/coredns` ConfigMap。两仓工作树已有实现草稿，基线分别为 KubeClipper `50c752a6` 和 Console `f5bf6c8`。本文规定预期行为，实机验收见第 8 节。[需求提案](comet/changes/console-cluster-dns/brief.md) · [目标规格](comet/changes/console-cluster-dns/specs/console-cluster-dns/spec.md)

## 1. 用户操作和发布边界

入口放在「集群管理 → DNS 管理」。列表显示域名、记录数和下发概况。详情提供记录表和目标集群表。域名为稳定键，创建后只读。创建域的目标为空，用户可以先录入记录，再打开「同步到集群」明确选目标。目标表显示集群名、状态、上次尝试时间和失败原因。

| 对象 | 标识与作用范围 |
| --- | --- |
| 域名（Domain） | 规范化域名在平台内唯一，例如 `example.test`。它组织一组精确记录，未配置的子域沿用集群原有解析。 |
| 解析记录 | 域内以相对主机名为键，一行可编辑多地址。发布时按完整域名与类型组成 DNS 记录集（RRset），同一集合共享 30 秒 TTL。 |
| 目标集群 | 一个域可绑定零到多个集群，以平台 Cluster UID 标识。绑定作用于整域的所有记录，各目标使用相同的值；解绑只撤回该域在该集群的贡献。 |

例如，给 `example.test` 添加 `api A 192.0.2.42`，只选集群 A。使用集群 DNS 的 A 内 Pod 可在配置生效后查到该地址，集群 B 继续返回原有答案。随后再选 B，B 会收到整域当前记录。首版不提供同一域在不同集群分别填写地址的视图。

绑定期间，域和记录统一在 KubeClipper（KC）维护。每个目标集群的 Corefile 有一个 KC 专用区块，所有绑定域的记录都放在同一对 `BEGIN` / `END` 标记之间。若有人把区块内的 `192.0.2.42` 改为 `192.0.2.99`，下次同步会写回 `192.0.2.42`。手工增加或删除的区块内记录也按 KC 当前配置恢复。解绑后，KC 从该区块移除这个域的记录。

记录按主机名编辑。同一个主机名下可录入多个 IPv4 和 IPv6 地址。输入 `@` 表示域本身，输入 `api` 时预览 `api.example.test`。表格展示实际地址和类型。删除记录、解绑和删除域的确认框列出受影响的集群。删除域后详情在清理完成前显示「正在删除」，仍可查看待清理集群和失败原因，写操作关闭。重试由后端完成，用户无需重复保存。

平台 DNS 权限决定入口、读权限和写操作。候选集群需有读取权限，且处于运行中的 KubeClipper 托管状态。保存绑定后，控制器检查该域在目标上的 CoreDNS 布局和解析路径。已有目标暂时不可用时保留选择和原因。按集群给出普通 Pod 内可执行的查询，例如 `nslookup -type=A api.example.test.`；有 IPv6 记录时也提供 AAAA 查询。「已下发」表示目标 ConfigMap 已收到当前版本，业务 Pod 的解析结果可用该命令验证。

状态按集群展示。例如 A 已下发，再选择 B，只有 B 进入「待下发」。若 B 写入失败，列表显示「1 个已下发，1 个下发失败」，详情在 B 这一行显示原因和最近尝试时间。B 恢复且配置核对一致后自动转为「已下发」。若改的是两个集群共用的记录，A 和 B 都需重新确认。

首版面向运行 KubeClipper 支持布局的 CoreDNS 集群，支持精确 A/AAAA 和根记录。首版从独立、空的 DNS 存储开始。公网托管、旧 API 兼容、旧数据迁移、通配符、CNAME/TXT、任意 Corefile 编辑和持续解析监控超出本次范围。

## 2. 源码基线与改动位置

| 仓库 | 位置 | 现状及改法 |
| --- | --- | --- |
| KubeClipper | [DNS API](../pkg/apis/core/v1/dns.go)、[记录校验](../pkg/scheme/core/validation/dns_records.go) | 工作树已有域、记录和目标写接口。服务端负责归一化、授权和版本检查。 |
| KubeClipper | [Domain 数据](../pkg/scheme/core/v1/dns.go)、[域存储](../pkg/server/registry/domain/rest.go) | 工作树已切换独立存储前缀。记录内嵌于 Domain，当前目标选择仍由状态项反推，第 5 节给出期望与回执的字段归属。 |
| KubeClipper | [控制器](../pkg/controller/dnscontroller/controller.go)、[Corefile 合并](../pkg/controller/dnscontroller/managed_corefile.go) | 基线按域遍历集群并重写全文件。工作树已改为按集群 UID 协调、局部合并。 |
| KubeClipper | [默认 DNS 权限](../pkg/server/config.go) | 复用既有 DNS 查看与管理授权。 |
| Console | `src/pages/cluster/containers/DNS/index.jsx`、`src/core/menu.js`、`src/pages/cluster/routes/index.js` | 域列表、记录编辑、目标选择与下发状态位于 DNS 页面，菜单与路由接入集群管理。 |
| 两仓 | Ginkgo 与 Cypress | 按新契约更新 `4-10` 的 API 请求，复用真实 Pod 解析探针。新增回归对应表见第 8 节。 |

## 3. 对外 API、权限与写入契约

复用 `/api/core.kubeclipper.io/v1/domains` 和 `/domains/{name}/records` 的路由名称及授权资源。请求按新契约实现，写入使用独立存储前缀。创建域接受 `name` 和可选 `description`。更新域提交说明和目标集群标识列表。增改记录通过记录接口提交相对主机名及 A/AAAA 地址集合，删除使用目标记录标识。除创建域以外，所有 DNS 写操作都携带当前 Domain 版本，缺失或格式错误返回 400，版本冲突返回 409。Console 保留输入，重新加载后由用户决定是否提交。

以下路径相对于 `/api/core.kubeclipper.io/v1`。版本统一用 `?resourceVersion=<Domain 版本>`，读取域或记录时返回该 Domain 版本。列表和详情使用相同的记录标识。

| 请求 | 请求体或标识 | 成功状态 |
| --- | --- | --- |
| `POST /domains` | `name`、可选 `description` | 201，返回空记录和空目标的新域 |
| `PUT /domains/{name}` | `description`、`clusterUIDs` | 200，返回保存后的域 |
| `POST /domains/{name}/records` | `host`、`addresses` | 201，返回新记录 |
| `PUT /domains/{name}/records/{host}` | `addresses` | 200，返回更新后的记录 |
| `DELETE /domains/{name}/records/{host}` | 无请求体 | 204，记录已从期望状态移除 |
| `DELETE /domains/{name}` | 无请求体 | 202，进入异步清理 |

`host` 是规范化后的相对名称，根记录使用 `@`，在 URL 中按路径段编码。地址列表中的每项包含 `type` 和 `ip`。未找到被修改的域或记录时返回 404。编辑表单保留打开时的写入版本。列表和下发状态轮询可以更新显示，提交仍使用表单版本，避免把其他人的改动覆盖掉。

`PUT /domains/{name}` 中的 `clusterUIDs` 是完整选择。必填数组，省略或传 `null` 返回 400，显式传 `[]` 才解绑全部集群。记录 PUT 同样替换该主机名的全部 A/AAAA 地址，表单应一起提交两个地址族。读域从 `spec.clusterUIDs` 还原选择，从 `status.syncTargets` 展示下发和待清理情况。客户端将 `resourceVersion` 作为不透明字符串原样回传。[Kubernetes 资源版本](https://kubernetes.io/docs/reference/using-api/api-concepts/#resource-versions)

发生 409 后，以最新对象重新填表，另行保留用户草稿供对照。只改说明时应带回最新目标，只改一个地址族时应带回另一族的最新值。同一字段有并发修改时，由用户在最新值上重新选择后提交。删除操作重新展示最新影响范围；若同名 Domain 的 UID 已变，关闭旧对象的编辑或删除操作。

服务端将域名规范化为 ASCII 小写，移除一个末尾点。记录接受 `@` 或相对标签序列（如 `api.eu`），带末尾点的绝对主机名返回字段错误，避免重复拼接域名。校验拼接后的完整名称长度、各标签、地址族和规范化 IP 的唯一性。拒绝通配符及与 `localhost`、反向区、目标实际 Kubernetes DNS 域有父子或同名关系的域。域名比较按标签边界进行。

冲突键为（目标集群 UID，完整查询名，记录类型）。例如 `example.test` 的 `api.eu` 与 `eu.example.test` 的 `api` 可指向同一 FQDN。两个域在同一集群声明其 A 记录即冲突，即使地址相同也要明确唯一归属。协调器在目标写入前以一致性快照复核，冲突集群标记 `Failed / RecordConflict`，保留上次下发内容。其他集群继续协调。单域内重复创建同一主机名或同名域则在 API 同步返回 409。

删除域受理后标记为正在删除。详情继续显示待清理目标，清理完成后列表才移除该域。系统状态、归属元数据、UID 和 finalizer 只允许服务端维护。
DNS 读取及写入分别走平台现有 RBAC，前端权限仅控制入口与动作。添加目标需拥有 DNS 管理权限和目标集群读取权限，服务端重新检查。修改已绑定域的记录会影响所有现有目标，因此需要对全部在范围内的目标有可见权限。解绑需有目标权限，权限变化后的遗留清理由平台管理员处理。已受理的清理由控制器凭配置所有权完成。用户提交的 IP 仅用作 DNS 应答，目标连接由平台按集群 UID 获取。下发诊断仅返回错误类别和面向操作者的简短提示。

现有权限分别授权 `create`、`update/patch` 和 `delete`。Console 分别判断各操作的权限。创建域请求夹带记录、同步目标或系统字段时返回 400，各动作走对应接口、校验和授权。删除域检查所有受影响目标的权限。只调整说明时不推进 DNS 下发意图。

服务端以当前 `spec.clusterUIDs` 和请求的新绑定计算影响范围。记录写入核对全部期望目标，即使某目标还没有回执；绑定修改核对变更前后的目标；删除再纳入待清理目标。域与记录沿用平台 DNS 读权限，集群名称、UID 和失败诊断按目标集群读权限返回，列表、详情和 watch 遵循同一口径。若只能看到部分目标，界面提示作用范围受限并关闭整表替换操作，后端仍对完整集合鉴权。人工结案单独授权 `create domains/cleanup`，普通 DNS 增删改角色均不应拥有此权限。

对外返回 `status.syncTargets[]`，每项含 `clusterUID`、`clusterName`、`phase`、`desiredRevision`，以及已取得的 `namespaceUID`、`appliedRevision`、`lastAttemptAt`、`reason` 和 `message`。状态使用 `Pending`、`Applied`、`Failed`、`PendingRemoval`、`RemovalFailed`。查询时若裁剪了期望或待清理目标，在响应上计算 `status.targetsRestricted: true`。Console 只汇总可见目标并提示「目标可见范围受限」。只有目标范围完整、选择和待清理项都为空时才显示「未选择集群」。该标志随请求者权限计算，不写入 Domain 存储。错误类别区分目标不可达、布局不支持、记录冲突、配置所有权冲突和规则超限。

## 4. Corefile 局部更新

### 4.1 片段位置与解析语义

在现有 Corefile 的唯一默认 DNS server block 内放置一个 KC 区块，沿用渲染器现有的 `# BEGIN KUBECLIPPER MANAGED DNS v1` 和 `# END KUBECLIPPER MANAGED DNS v1`。首次在默认块开头插入，后续从最新 Corefile 取出这个区块，按所有已绑定域的当前记录重新生成。区块外指令的相对顺序、空格和换行原样保留。解析器按语法层级识别独占一行的标记。挂载须支持更新，CoreDNS 须启用 `reload`。

精确记录使用 CoreDNS `template`，每个已配置的（完整域名，类型）生成一个精确匹配，每个地址生成一条 `answer`。例如只配置 A 时，该名字的 AAAA、TXT 查询以及同域其他名字继续走原有解析链。解绑后同名查询恢复上游原有答案，包括原本就存在的地址。QTYPE=ANY 是特殊查询，CoreDNS 的 `template` 可能用首个匹配模板回答，不能用它枚举地址或验证透传。以下片段位于已有的默认 `.:53` server block 内。[CoreDNS template 匹配实现（v1.13.1）](https://github.com/coredns/coredns/blob/v1.13.1/plugin/template/template.go#L163-L196)

```corefile
    # BEGIN KUBECLIPPER MANAGED DNS v1
    # KubeClipper Domain UID 949a7130-0c1e-4fb2-b641-b6240f8d6d97
    template IN A example.test {
        match (?i)^api[.]example[.]test[.]$
        answer "{{ .Name }} 30 IN A 192.0.2.42"
        fallthrough
    }
    # END KUBECLIPPER MANAGED DNS v1
```

生成仅接收已校验的名字和地址，按目标集群、名称、记录类型和标准地址排序。记录匹配包含完整、锚定的查询名称。普通精确记录不更改 Service 和端口。TTL 30 秒是新受管记录值，已有缓存仍按当时响应规则到期。上线前用候选实际 CoreDNS 镜像确认支持 `template`、插件顺序、fallthrough、多地址和重载行为。 [CoreDNS template](https://coredns.io/plugins/template/) · [CoreDNS reload](https://coredns.io/plugins/reload/)

在支持的默认块中，KC 模板排在手工模板之前。同一完整域名、同一类型两边都有记录时，命中 KC 模板就返回 KC 配置的地址集合。其他查询继续原有链路；解绑后，原有手工模板可以再次应答。手工记录只保留在原处，不导入平台。若另建了更具体的 server block，CoreDNS 会把该查询直接交给它。此时报告布局冲突，提示移除冲突配置。对无法确认的 `import` 或会提前改写查询的插件，同样给出布局原因。[CoreDNS 模板匹配](https://github.com/coredns/coredns/blob/v1.13.1/plugin/template/template.go#L75-L94) · [CoreDNS 选择 server block 的规则](https://coredns.io/manual/toc/#how-queries-are-processed)

每个集群按所有域合计限制模板数与配置字节数。用候选镜像实测普通 Service 查询、未命中转发、末条规则命中和重载，记录延迟、CPU 和重载时间，再确定首版规则上限。

### 4.2 读取、合并、提交

1. 按目标 UID 验证集群身份并读取 `kube-system/coredns` ConfigMap。新增、更新或恢复记录时，还需读取 Deployment `coredns` 和 Service `kube-dns`，检查 Service 指向目标副本并支持 UDP/TCP 53、服务容器读取 `/etc/coredns/Corefile`、ConfigMap 可变并以目录卷投影。使用 `subPath` 的挂载收不到配置更新。发布前核对实际 Kubernetes DNS 域、`reload` 和第 4.3 节的解析路径。只撤回已下发规则时按下文的清理条件处理。[Kubernetes ConfigMap 挂载行为](https://kubernetes.io/docs/concepts/configuration/configmap/#mounted-configmaps-are-updated-automatically)
2. 从平台存储读取目标的最新 Domain 快照，包含当前域及需清理的域。使用一次一致性 List 或同一快照的分页。分页失效时重读，禁止用不同快照的页面拼出期望配置。检查目标和记录冲突。验证标记位置、内容归属及当前 Corefile。受管段按 Domain UID 标明来源，使用字节范围替换。空段删除两个标记及其新增边界行。手工区域以当前读取的字节为准。
3. 对合并结果执行布局与规则校验，以候选已验证的 CoreDNS 镜像和插件集为准。计算 ConfigMap 全部 `data` 与 `binaryData` 值的总大小，上限为 1 MiB。Kubernetes dry-run 只检验 API 更新。以原 `metadata.uid` 和 `metadata.resourceVersion` 为条件，使用 JSON Merge Patch 提交变动的 `data.Corefile`、受管段内容摘要及期望版本标记，保留其他键和元数据。片段未变但需要确认清理时，仅推进版本标记。部署前在真实 kube-apiserver 验证陈旧版本 Patch 会被拒绝。[Kubernetes 更新语义](https://kubernetes.io/docs/reference/using-api/api-concepts/#updates-to-existing-resources) · [ConfigMap 容量](https://kubernetes.io/docs/concepts/configuration/configmap/)
4. 收到 409 后从第 1 步重读。超时或连接断开时先查询当前 ConfigMap。身份、版本、片段内容及模板优先顺序都符合期望时跳过写入；新清理版本仍需推进版本标记，防止旧请求覆盖已确认的清理。
5. PATCH 正常返回时，直接检查响应里的 ConfigMap。例如 KC 要写入 `192.0.2.42`，即使 API 返回成功，如果返回的 KC 区块里仍是 `192.0.2.99`，该次显示下发失败并重试。对象 UID、写入者、修订和实际区块符合本轮预期后才报「已下发」。删除时同理，要看到该域的规则已从区块消失。只有请求超时等结果未知时才额外 GET 回读。Pod 解析仍需等待 CoreDNS 重载及缓存到期。[Kubernetes 动态准入控制](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/)

每次比较目标上实际片段和平台最新记录生成的期望片段，即使 `desiredRevision == appliedRevision` 也执行比较。内容摘要用于发现偏差和减少重复写入。处理方式取决于受管范围能否确定。

| 目标上看到的变化 | 控制器动作 |
| --- | --- |
| 两个标记完整、唯一且位于默认块同一层级，区块内的记录被改、增、删 | 按 KC 当前记录整体重写区块。内容摘要不符会触发纠偏。 |
| 整个区块被删除 | 布局仍受支持且还有绑定记录时自动补回。若只剩清理意图，确认已无该域的 KC 规则后结清。 |
| 区块外的配置被编辑 | 以刚读取的 Corefile 为底稿。区块及其位置正确时跳过写入；若同一默认块内有手工模板排到了 KC 前面，将 KC 区块放回模板首位。 |
| 标记残缺、重复、跨块、圈入 `kubernetes` 或 `forward` 等集群基础指令，或标记消失但仍留有 KC 的 Domain UID 注释 | 报 `OwnershipConflict`，提示修复标记；无法定位的范围不作替换。 |

首次接管检查整个 Corefile 的已有标记和目标配置。先在平台持久化本次接管对应的远端 Namespace UID、ConfigMap UID 和拟写入的修订，再用目标版本条件将写入者注解 `kubeclipper.io/dns-owner-cluster-uid`、修订与首批规则原子写入。该注解取平台 Cluster UID。多个平台集群对象即使连到同一 Kubernetes，也只有一个能在当前版本取得所有权；其余目标报 `OwnershipConflict`，不修改 ConfigMap。写入者匹配后仍须核对结构，摘要与注解都不能单独证明归属。

若首次 PATCH 成功而平台回执丢失，重启后用目标上的写入者、对象 UID 和修订核对已登记的接管尝试，再按当前期望重新生成区块。平台已从 V1 改到 V2 时直接下发 V2。已确认接管的同一对象若丢失写入者注解，核实对象、标记且没有其他写入者后，用 CAS 补回。遇到其他写入者或无法确认的首次接管报告冲突。ConfigMap 换成新 UID 时重新做接入检查。

同一集群里，某域的新配置有冲突时，仍应回收其他域已明确解绑的贡献。局部清理要求实际片段与平台已确认的该 ConfigMap 修订及片段摘要匹配，然后按 Domain UID 移除对应子段。若 UID 注释被改过，不能据此选择删除范围。全量期望可渲染时按最新绑定重建整段；全量渲染也受阻时保留义务并报 `RemovalFailed`。局部清理回执只确认已核实的删除，其余域保留上次已确认版本。

若集群改用了其他 DNS Service 或节点转发路径，仍可从原 ConfigMap 中撤回有明确归属的规则。只撤回时核对原集群身份、ConfigMap 身份、受管边界和写入版本，按上段要求保留其他域；核对返回对象后确认撤回。若对原集群指定 ConfigMap 的 GET 明确返回 NotFound，且以前所有写入都仅按 UID 条件 Patch 该对象，旧对象的义务可以结清。超时、无读取权限或身份不符时保留义务；同名替换对象若存在，须检查是否仍带有旧规则。

### 4.3 哪些 Pod 会使用这些记录

支持范围是使用集群默认 DNS、且该域的查询会经过受管 CoreDNS 的 Pod。典型路径为普通 `ClusterFirst` Pod → `kube-dns` Service → CoreDNS。使用 `dnsPolicy: None`、节点解析器或应用自带 DNS 的工作负载按其实际配置解析。[Kubernetes Pod DNS 策略](https://kubernetes.io/docs/concepts/services-networking/dns-pod-service/#pod-s-dns-policy)

启用 NodeLocal DNSCache 的集群按域核对转发路径。上游标准清单把集群域转给集群 DNS，默认根区可直接转给外部上游。即使直接查询 CoreDNS 得到新值，业务 Pod 查询 `api.example.test.` 也可能绕开它。发布前读取目标的实际 DNS 拓扑和节点缓存配置；若该域绕过 CoreDNS，或布局无法识别，返回 `UnsupportedLayout` 并说明原因。首版不修改节点缓存、kubelet 或工作负载配置。已登记的清理仍按第 4.2 节的所有权执行。[Kubernetes NodeLocal DNSCache 标准清单](https://github.com/kubernetes/kubernetes/blob/master/cluster/addons/dns/nodelocaldns/nodelocaldns.yaml)

## 5. 按集群同步与清理

沿用现有 leader 控制器框架，队列按集群 UID 去重，每个 UID 同时一个协调任务，不同 UID 限量独立执行。域记录、绑定或集群状态变动时入队。启动时重建队列，并周期复查所有仍有绑定或待清理义务的集群，已下发的目标也要复查。即使平台端没有任何编辑，控制器也会发现并纠正集群端的变化；目标恢复连接后按最新意图协调。查询和写入有独立超时，失败退避。

同一 Domain 内，`spec.clusterUIDs` 是当前选择的唯一来源，`status.syncTargets[]` 按集群 UID 保存实际身份、下发回执和待清理义务。解绑时在一次带版本条件的存储更新中从 spec 移除 UID、推进意图版本，并保留对应目标为 `PendingRemoval`。因此表单立即取消勾选，目标表仍可跟踪清理。创建或重新绑定也在同一次更新中登记义务与 finalizer。状态更新冲突时重读对象，仅更新匹配意图的状态项。已确认且内容相同的周期巡检跳过状态写入，避免刷新整个对象版本使编辑表单反复遇到 409。

域意图版本在有效记录、绑定或删除意图改变时递增。本次版本只赋给实际受影响的目标：增绑或解绑 B 只更新 B 的 `desiredRevision`；改记录更新所有当前绑定目标；销毁 A 只移除 A 的引用。其他目标沿用各自的版本、状态和回执。生成某集群的期望标记时，使用该集群各域的 UID、对应目标的 `desiredRevision` 及绑定或移除操作，排序后计算。清理意图也纳入标记，即使记录集为空。回写状态前核对快照与平台对象版本。

| 触发 | 持久化结果 | 用户状态 |
| --- | --- | --- |
| 新建域、未选目标 | 保存域与记录 | 未选择集群 |
| 新增目标、记录修改 | 保存最新意图，目标进入队列 | 待下发 |
| ConfigMap 写入确认 | 写入与当前意图版本匹配的回执 | 已下发 |
| 巡检发现受管记录在集群端被改动 | 按当前意图版本修复，修复失败保留原因并重试 | 修复确认后已下发，失败显示下发失败 |
| 不可达、配置冲突或布局不支持 | 保留最近已确认版本及失败原因 | 下发失败 |
| 解绑或删除域，目标集群仍存在 | 从该集群 Corefile 撤回该域的记录，暂时失联时保留任务并重试 | 待清理，出错显示清理失败，确认撤回后移除目标 |
| 整个 Kubernetes 集群已确认销毁 | 仅在 KC 存储中移除该集群 UID 的绑定、回执和待清理项；无需访问 CoreDNS | 从目标列表移除。若这是最后一个目标且域仍保留，则显示「未选择集群」 |

用 Domain 的删除标记和 finalizer 保留正在清理的对象。目标可能在回执落库前收到配置，先持久化目标义务，再触碰集群。若首次下发前即解绑，仅当持久化的远端身份仍为空、且所有写入路径都先以 CAS 登记该身份时，才能在本地结清。已经登记身份的目标按远端回执或原集群销毁证据结清。解绑和重新绑定通过新意图覆盖旧意图。进程重启后从 Domain 恢复待清理目标。

删除域的 API 在同一对象版本上登记删除意图、清空期望绑定、将原目标转为待清理并保留 Domain 的 finalizer，再发带 UID 与版本前置条件的存储删除请求。中途退出时，控制器可依据已登记的删除意图完成后续步骤。删除意图一旦登记，后续普通编辑返回冲突。全部目标结清后移除本功能的 finalizer，保留其他 finalizer。

正常记录写入使用目标端 CAS。接任 leader 从集群端重新读最新 ConfigMap，再读取平台期望。新意图即使生成相同字节，目标版本标记也不同。最后一个域解绑时先清理受管内容，将该次清理修订及 ConfigMap UID 确认到平台。随后用 CAS 释放写入者，保留最近的清理版本标记，最后结清平台义务。中断可从该回执继续。若已出现新绑定，则重算期望；旧任务不得清空新写入者或删除其内容。

客户端应通过当前平台集群 UID 解析。现有按名字缓存的 client 需要核对对应的 UID。首次远端写入前记录目标的 `kube-system` Namespace UID，后续每次写入核对这一身份，避免平台对象仍在但 kubeconfig 指向另一套 Kubernetes 时误写。首次记录身份与配置义务先落库，再下发。出现身份不一致时阻断写入，要求核对原集群。

**删除整个集群。** 用户可以直接卸载集群，无需先到 DNS 页面解绑。卸载成功后，KC 凭卸载操作中的原集群 UID 移除平台上的目标引用，保留域、解析记录和其他集群的绑定。即使此时关闭 DNS 管理或暂停同步，正常卸载的收尾也要处理已有的平台引用。旧集群的 API 完全不可达也能完成这一步。卸载流程最后删除平台 Cluster 对象时使用同一 UID 作为前置条件，以免旧任务误删同名新建的平台对象。

**强制移出平台。** KC 的强制删除会跳过 Kubernetes 卸载，原集群可能仍在运行。此时保留原目标身份及待核实的 DNS 配置；确认已撤回配置或原集群已销毁后结清。同名新集群不能用于处理旧目标。[集群删除实现](../pkg/apis/core/v1/handler.go)

## 6. 首次启用与回退

Server 默认关闭 DNS 管理。使用配置文件启动时设置 `dnsManagement: true`，使用启动参数时指定 `--dns-management`。暂停协调器时设置 `dnsSyncPaused: true` 或 `--dns-sync-paused`，仍可通过 API 编辑期望状态。变更后重启 Server，多实例使用一致配置。Console 按 `configz.dnsManagement` 与查看权限显示入口，暂停期间在页面提示「同步已暂停」，保留各目标上次回执；期间保存的变更在恢复后按最新版本下发。

原目标遗留了失败的清理项时，平台管理员可通过 `POST /api/core.kubeclipper.io/v1/domains/{name}/cleanup?resourceVersion=<version>` 结案。提交 `clusterUID`、`namespaceUID`、`confirmation` 和 `evidence`，两项 UID 取自该目标。若已从其他途径确认集群销毁，使用 `clusterDestroyed` 并记录依据，即可在平台结清。若集群仍在，使用 `configurationRemoved` 需要有原集群的撤回结果：核对身份和片段归属，移除该 Domain UID 的规则，更新剩余片段的摘要。最后一项按第 5 节释放写入者。KC 正常卸载成功后自动移除目标引用，无需调用这个接口。

- **从空数据启动。** 新控制器只读写新 DNS 存储并管理它创建的 Corefile 区块。已有数据库内容不参与同步。首次接管时保留已有配置，在支持的默认块中按第 4.1 节插入 KC 模板；遇到会绕过该区块的解析布局时显示原因。
- **切换写入者。** 启用前确认旧全量控制器已退出。若无法单独停用旧控制器，安排 Server 维护窗口。运维先只读核对试点集群的配置和挂载，再启用同步并绑定试点集群。控制器在首次写入前执行第 4.2 节的检查。
- **撤回单条变更。** 通过 DNS API 恢复原记录值或解除误选的绑定，等待目标收到新修订，并从业务 Pod 复查目标记录。其他域继续服务。
- **紧急暂停。** 若配置导致 CoreDNS 重载失败，先在所有可接任的 Server 实例暂停协调器，等在途写入结束。检查各副本的重载错误、实际运行配置与 ConfigMap；仍在使用旧配置的副本可继续服务，避免此时批量重启。在 API 保持可用期间先修正期望状态。如需手工抢修，以当前 ConfigMap UID 和版本局部恢复上一份已知可用的受管内容，并同时恢复匹配的所有权元数据。核对保留的其他域、Service 和上游查询后恢复协调，验证各副本及 Pod 的新结果。回退 Server 时继续停用旧全量控制器。[CoreDNS reload](https://coredns.io/plugins/reload/)

## 7. 实施顺序

1. 后端契约与模型。补齐名字与地址校验、权限和版本冲突响应，建立绑定 UID、下发回执及清理义务，先通过 Go 存储和 Handler 测试。
2. 控制器。实现受管片段识别、CAS 合并和按集群重试。用可控存储先跑中断和竞态，再跑真实 CoreDNS。
3. Console。接入菜单、详情、表单、权限和状态列，对接当前 Server 契约。构建 Console 和 KubeClipper 的同候选版本。
4. 验收与试点。两台独占集群分阶段执行：只选 A 时 B 是对照，同时选择 A/B 后验证失败隔离和恢复。通过后验证只撤回受管片段的恢复路径。构建与测试均在 `sh-dev`。

## 8. 验收设计

| 对应项 | 检查 | 必须观察到的结果 |
| --- | --- | --- |
| A1 | Cypress 分动词角色；Go 对创建域接口提交额外字段 | 菜单、表单和后端权限一致。拒绝把记录或目标混入创建域请求。 |
| A1/A2 | 账号仅可读取部分目标或一个目标也不可见；已选目标尚无回执；普通 DNS 管理员尝试人工结案；编辑说明期间另一人新增目标 | 列表、详情和 watch 都隐藏受限目标详情；所有目标不可见时提示范围受限，不能显示为空绑定。依 spec 检查写权限，未授权的记录写入及结案被拒。409 后保留新目标；同名域重建后旧表单无法修改新对象。 |
| A2 | Go API 与存储契约 | 根记录、相对多级名及多地址可用，编辑保留其他记录和原创建时间。拒绝绝对 host、坏标签、保留域、错误地址族、重复和陈旧版本。缺失目标数组返回 400，空数组才清空。解绑后 spec 已移除该 UID，status 保留待清理项。无变化巡检不推进对象版本。 |
| A3 | Ginkgo 先空目标，再只同步 A | 空目标和 B 的 Corefile/Service 未改。A 的普通 Pod 通过默认解析器得到完整 A/AAAA 集合。给仅配置 A 的名字在可控上游预置 AAAA 与 TXT，确认这两类仍返回原值；同域其他名称及 Kubernetes Service 仍可查询。 |
| A3 | NodeLocal DNSCache 转发与绕行布局 | 域经集群 CoreDNS 转发时，普通 Pod 得到新值。当节点缓存把该域直接转给上游时，控制器报告布局原因，目标 ConfigMap 保持原值。 |
| A4 | A 已下发，新增再解绑 B；另一次修改共同记录时让 B 暂时不可达，并在重试中重启控制器 | 仅变动 B 的绑定时，A 的目标版本和「已下发」状态沿用上次确认值，且不会因此 Patch A。共同记录变化时 A、B 各自下发，重启后 B 恢复即可接收最新版本，旧回执不能使状态倒退。 |
| A4 | 两个平台 Cluster UID 指向同一测试集群；首次写入后丢平台回执，再将 V1 修改为 V2 并重启 | 只有一个写入者能持有目标；另一方报告冲突且不改动 Corefile。原写入者在当前 V2 上收敛，已下发的 V1 可恢复归属。 |
| A4/A5 | A 返回预期配置，B 的 API 返回成功但受管内容与预期不同；随后 B 重试成功 | Console 列表汇总一成功一失败，详情中 B 显示原因和最近尝试时间；B 核对通过后自动转为「已下发」。撤回时如清理标记不符则保留清理义务。 |
| A4 | Ginkgo 在已下发的 A 中手改地址，同时改一处段外注释；随后整段删除，全程不保存 KC 表单 | 两次都由自动巡检恢复唯一的期望片段，段外编辑逐字保留。等待重载和缓存到期后，普通 Pod 查回平台地址。平台意图版本不变，下一次无变化协调不再 Patch。 |
| A5 | Go 字节与 CAS 并发、父子域重复声明同一 RRset；Ginkgo 双域数据面 | 只阻断冲突目标。段外的并发编辑保留，另一域能独立清理。纠偏与解绑相遇时最终以解绑为准，旧回执和后续巡检都不会重建已解绑的记录。上游原有同名 A 时，解绑后从 Pod 查回上游值。 |
| A6 | Go 未知块、强制删除与同名重建；Ginkgo 首次启用、局部回退；Cypress 失败状态 | 从空数据启动，未知 Corefile 片段保持不变。强制删除后清理义务仍可追踪，同名新集群不会收到旧写入。 |
| A3/A5 | 同一默认块的手工模板和 KC 都配置相同 FQDN 的 A 记录，但地址不同 | 绑定期间由普通 Pod 查到 KC 的地址集合，解绑后查到手工模板原来的地址。两次写入均保留区块外模板的原始字节。 |
| A5/A6 | 标记残缺或只删除标记而留下 KC 归属注释，在局部清理时改动域归属注释 | 能按完整绑定重建时纠偏；无法确认边界或局部清理范围时保留义务并显示原因。 |
| A5 | 已发布后改换 DNS Service 再解绑；分别测试原 ConfigMap 仍在、确实已删除、读取超时 | 原对象仍在时仅撤回可确认的域规则；已删除时结清旧对象义务；超时保留待清理项。其他域的新配置不能随本次撤回被确认。 |
| A6 | 域绑定 A、B，分别在 DNS 管理开启、关闭及同步暂停时正常卸载 A；恢复功能并重放旧卸载回调，覆盖同名新 UID | 收尾对 A 的 CoreDNS 查询和写入次数均为零。恢复后没有旧目标 A；域、记录、B 的绑定与已确认版本、同名新对象都保留。 |

至少一次从 Console 创建真实记录并选择目标，使用同一候选的真实 Server 和 CoreDNS。按域 UID、集群 UID 和目标版本对齐 API 回执与页面状态，再用普通 Pod 查询核对实际地址。Cypress 拦截响应的用例可验证状态文案，真实下发的结论使用上述联调结果。

实际解析用带末尾点的 FQDN，分别记录每个 Ready CoreDNS 副本、集群 DNS Service 和普通 `ClusterFirst` Pod 默认解析器的结果。Pod 内执行第 1 节的查询命令，不指定 DNS 服务器。按返回码与无序地址集合断言；多地址用例同时覆盖 UDP 响应截断后经 TCP 53 查询完整集合。覆盖新增前缓存 NXDOMAIN、更新或删除前缓存旧地址两种场景。以实际卷投影、重载、正负缓存和候选的 `serve_stale` 设置确定验收等待上限。双集群故障夹具保留 API 回执、受管范围摘要、稳定对照域及查询日志。[CoreDNS 缓存行为](https://coredns.io/plugins/cache/) · [CoreDNS 重载行为](https://coredns.io/plugins/reload/)

## 9. 当前草稿与设计的差距

| 位置 | 实施时需补齐的行为 |
| --- | --- |
| Domain API 与 Console | 工作树从 `status.syncTargets` 推断目标和部分写权限。改用 spec 计算影响范围；409 处理需将最新对象填回表单。记录接口需拒绝带末尾点的绝对 host。 |
| 协调器 | `checkDNSWorkload` 目前在清理前也要求 Service 和 Deployment 可用。发布时补齐 TCP、可变性和 Pod 解析路径判断，撤回时依原对象身份与片段归属；`AdvanceDNSIntent` 只应更新本次受影响的目标。稳定巡检避免仅为更新时间而改写 Domain。 |
| 受管片段纠偏 | 渲染器已有 BEGIN / END 标记，当前草稿会在摘要不符时停写，且不接纳默认块中的手工模板。需按第 4 节让 KC 模板优先并在标记完整时自动重写，覆盖改值、整段删除与解绑并发。 |
| 所有权与写入回执 | 控制器草稿仅写摘要及修订注解，成功 PATCH 的返回对象被丢弃。需补齐目标写入者、首次写入恢复及按实际对象确认回执。 |
| 卸载收尾 | [卸载回调](../pkg/controller/operationv2/business.go) 当前只在启用 DNS 管理时移除旧绑定，需覆盖关闭期间的正常卸载。[Cluster 删除方法](../pkg/models/cluster/cluster.go) 还需在最终存储请求上核对 Operation 目标 UID。 |
| 实机 E2E | 现有 `4-10` 已有 Pod 查询代码，主要断言输出包含某个地址以及解绑后出现 NXDOMAIN。补齐双集群对照、上游原值恢复、精确集合和缓存路径的断言。按实际候选保存结果。 |

# kcctl 安装与日常运维

## 初次安装

单机以 root 运行 `kcctl deploy` 即可在本机安装 Server 和 Agent。无需配置本机 SSH，也无需准备部署文件。建议在多网卡机器上先看预览，确认新节点能访问显示的 Server 地址。

```bash
kcctl deploy --dry-run
kcctl deploy
kcctl get servers
kcctl get nodes
kcctl doctor
```

如需自定义初始管理员密码，安装时使用 `kcctl deploy --initial-password-file ./admin.secret`。将文件限制为仅部署用户可读，内容为一行 8 到 16 个字符的密码，含大小写字母和数字。文件参数和 `--initial-password` 只能选一个。密码文件避免将密码写进命令行参数，安装过程中仍需保护目标主机上的服务配置。

## 多机安装

下面的命令预览三台 Server 和两个 Agent。`192.0.2.1` 同时运行两个角色。请替换示例中的地址、用户名和密钥路径。确认预览后去掉 `--dry-run` 再运行。

```bash
kcctl deploy --server 192.0.2.1,192.0.2.2,192.0.2.3 \
  --agent east:192.0.2.1,192.0.2.4 \
  --ssh-user ops --ssh-key-file ~/.ssh/id_ed25519 --dry-run
```

| 需要指定的内容 | 参数和取值 |
| --- | --- |
| Server | `--server` 后跟逗号分隔的 IPv4 地址。API 端口单独用 `--server-port` 指定 |
| Agent | `--agent east:192.0.2.4,192.0.2.5 --agent west:192.0.2.6`。不同 Region 需要可区分的管理地址 |
| SSH | `--ssh-user`、`--ssh-port`、`--ssh-key-file`。账号和密钥因主机而异时，复用 [ssh.yaml](kcctl-ssh.md) |
| 网卡 | `--ip-detect 'interface=^ens192$'` 选择 Agent 地址。Kubernetes 节点可用 `--node-ip-detect 'cidr=10.20.0.0/16'` 单独选址。详见[网络规则](kcctl-network.md) |
| 私有 OCI 包源 | `--package-registry registry.example.com/kc` 不带协议。另用 `--package-registry-username reader --package-registry-password-file ./registry.secret` 提供认证，按需指定 `--package-registry-ca-file` |

## 已有平台

`kcctl get servers` 查看 Server ID、入口与状态。`kcctl get nodes -c id,ip,region` 查看已注册的 Agent。Server 可以单独运行。删除一个角色时请先核对对应的 ID。

```bash
# 查看扩容沿用的 Region、网络规则和包源
kcctl join --agent 192.0.2.8 --dry-run

# 仅本批新主机使用 eth0
kcctl join --agent 192.0.2.8 --ip-detect 'interface=^eth0$' \
  --ssh-user ops --ssh-key-file ~/.ssh/id_ed25519

# 预览 Server 扩容
kcctl join --server 192.0.2.9,192.0.2.10 --dry-run

# 预览移除一个角色或卸载整个平台
kcctl drain --agent NODE_ID --dry-run
kcctl drain --server SERVER_ID --dry-run
kcctl clean --all --dry-run
```

| 预览 | 实际检查范围 |
| --- | --- |
| `deploy --dry-run` | 管理机解析本地参数和连接设置，检查角色、目录、同机端口冲突。不会验证远程 SSH、端口占用、证书签发或仓库连通性 |
| `join --agent --dry-run` | 查询平台并解析本批参数。已注册主机重试时会复用原有安装，预览的网络设置只用于新装 |
| `drain --agent --dry-run` | 通过 API 查找 Agent 和集群占用情况。未连接目标主机 |
| `join/drain --server --dry-run` | 还会访问 etcd 并通过 SSH 或本地连接执行预检。需要相应的证书和主机权限。不会改变成员关系 |
| `clean --all --dry-run` | 列出平台记录中的主机及角色 ID。正式清理还会验证主机身份和目录。`clean` 不加 `--all` 只检查访问和身份 |

换管理机后，平台登录只提供当前账号获准的 API 访问。实际安装还需要目标主机访问权限、签发证书所需的材料和包源访问权限。API 不可用时先恢复访问，批量清理不会从本机 SSH 地址簿推断目标。

例如，在新管理机上用 `kcctl login --host https://kc.example.org:8080 --username admin --certificate-authority ./ca.crt` 登录。请用证书覆盖的实际 API 地址。

`clean --all` 先清理独立 Agent，再处理 Server 及同机 Agent。独立 Agent 失败时先修复该主机，再重跑命令。若首次安装在登记前中断，请对照原安装参数逐台确认主机服务，平台无法列出尚未登记的安装。

升级前先运行 `kcctl doctor`。用 `kcctl upgrade --help` 核对组件和版本来源。升级没有 `--dry-run`，不要用安装预览代替升级检查。

## 多控制面 etcd 快照恢复

该流程适用于成员拓扑保持一致、每个 master 由 kubeadm 运行一个本地静态 etcd 的集群。外置 etcd、改成员后的恢复和失去整个控制面的灾难重建需要单独的恢复方案。单 master 继续使用单节点恢复。

### 升级顺序

1. 暂停提交恢复，检查现有 RecoveryCluster Operation 和每台 Agent 上的恢复任务。等待或按维护流程确认这些任务和本地恢复进程已停止。旧 Server 仍会创建没有全员准备屏障的任务。
2. 先升级所有目标 Agent，保持恢复入口暂停。再升级 Server 及其 Agent 访问策略，确认 Agent 可以通过现有 HTTPS 身份获取自己的恢复快照。新的任务命令带独立版本，旧 Agent 收到时会拒绝执行。
3. 恢复入口开放后，从可用备份新建一次恢复。旧的多 master 恢复计划和失败后的 HA 计划都不能通过 Operation 的通用重试复用任务。维护前安排业务停写，记录 Operation UID、恢复 ID、成员身份和可用空间。

每个 master 在改动实时目录前读取同一个逻辑快照，核对长度、已有摘要和本次 SHA-256，并在同卷私有目录完成真实的离线还原。FS 备份必须在每个 master 可读。S3 用平台现有备份点凭据，由 Server 通过 Agent 的任务授权传输快照，Operation 和 Task 无须保存 S3 凭据。所有准备回执都匹配后才投递切换。等待本地 etcd 停稳后，Agent 再核对两份准备产物及目录身份，才移动原 etcd 数据和发布替换目录。切换完成后统一核验成员、各端点、各节点的 kubelet 和 API，再执行原有的 worker、CNI 和代理步骤。备份格式只含 MD5 时，本次 SHA-256 校验用于比对本次读取，历史来源仍由备份保管流程保证。

准备、切换和验证期间，Agent 独占本次恢复的 `0700` 私有工作区。维护脚本、其他进程及人员应停止写入这些目录，包括改权限、移动目录或修改替换数据。若停稳后的复核发现差异，该节点停止切换，已保存的原清单和仍在原位的 etcd 数据按同一恢复 ID 保留。查阅节点记录和失败路径后再处置。复核与发布分步进行，仍需维持工作区独占直到验证结束。

### 处理失败与保留数据

- 准备失败且确认没有切换任务、旧执行器均已停稳时，修复备份源或目标节点，再新建 Operation 和恢复 ID。命令超时、任务终态或节点失联本身不能证明本地进程已经退出。
- 切换开始后可能只完成部分节点。平台会保留恢复限制，阻止同一集群的新恢复与冲突操作，并保留每台机器的原目录。暂停业务写入，按同一恢复 ID 核对 Operation/Task、实际进程和各节点记录。记录位于 `/var/lib/kube-restore/<cluster>/.ha-recovery-<id>/state.json`。原目录在实时目录的同卷父目录下，形如 `.kc-recovery-…/original`。应以对应节点记录及日志里的实际位置和身份为准。
- 确认执行器均已停稳，成员和备份身份一致后，由维护者统一选择使用同批已准备的数据向前完成，或在全体替换实例停止且可以丢弃新写入时恢复同一批原件。已接收新写入或状态不明时保留现场，禁止让单个节点自行回旧数据。若仅后置验证失败，确认已切换成员后补做健康和后置检查。
- 人工处置完成后，持平台特权身份可调用现有集群状态重置接口 `PATCH /api/core.kubeclipper.io/v1/clusters/{name}/status?confirmHARecovery=<operation-uid>`。请求必须对应已失败、取消或超时的终态恢复且没有活动任务。确认会解除平台限制和恢复 Running 状态，由提交确认的维护者负责核实主机现场。保留副本仍需按现场容量和备份保管流程另行处理。

同卷原子改名只保护单节点的文件系统转换。切换期间可能有节点仍运行旧实例，恢复状态不能代替应用停写。实时目录本身是挂载点、含子挂载、路径存在链接或冲突、以及文件系统不支持不覆盖的原子更名时，节点会拒绝准备或切换。正式验收须在隔离集群验证真实 FS/S3 同源、控制面及业务数据读回和部分故障处置。

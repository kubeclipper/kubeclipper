# kcctl 的 SSH 部署与运维

## 从单机扩容

在原 AIO 主机上，以部署时的用户运行 kcctl。新节点只需要能通过 SSH 登录，无需预装 kcctl。
示例假定已将核对过的服务器公钥写入 known_hosts。

```bash
export KC_SSH_KNOWN_HOSTS="$HOME/.ssh/known_hosts"
kcctl join --agent 192.168.1.11,192.168.1.12 \
  --ssh-user ops --ssh-port 2222 --ssh-key-file "$HOME/.ssh/id_ed25519"
kcctl get node
```

- 默认 AIO 部署在本机执行。运行 kcctl 的本机进程需要 root 权限。只对新增节点进行 join 预检和安装。
- 没有 SSH 凭据时，只允许对回环地址、localhost 或本机网卡上的 IP 进行本地操作。远端缺少凭据时会直接失败。
  对已有 SSH 配置的节点仍通过 SSH 连接。

## 本机连接配置

普通部署无需手写配置。kcctl 在部署预检通过后、开始安装前写入 `~/.kc/ssh.yaml`，方便中断后执行清理。
扩容时，每成功加入一个节点就更新该节点的本地记录。registry 部署也使用这份文件。
kc-server 上的部署 ConfigMap 和本地的 `deploy-config.yaml` 只记录部署信息，不保存 SSH 连接信息。

如果多个目标使用不同账号、密钥或端口，可以提前准备同一份 `~/.kc/ssh.yaml`。

```yaml
defaults:
  user: ops
  port: 22
  privateKey: /root/.ssh/id_ed25519

hosts:
  192.168.1.10:
    connection: local
  192.168.1.11:
    user: ubuntu
    port: 2222
    privateKey: /root/.ssh/key-b
  192.168.1.12:
    user: admin
    passwordFile: /run/secrets/node12-login
    sudoPasswordFile: /run/secrets/node12-sudo
```

此时可在 192.168.1.10 上一次加入三个节点。192.168.1.13 使用默认值。

```bash
kcctl join --agent 192.168.1.11,192.168.1.12,192.168.1.13
```

- `connection: local` 仅允许用于本机地址。原 AIO 节点使用本地权限执行，不受批量 SSH 参数影响。
- 远程连接按本次显式参数、节点配置、`defaults` 的顺序取值。
  首次 deploy 或 join 如显式提供含凭据的命令输入文件，其中的 SSH 登录信息作为本次统一配置，优先于本机文件。混合账号时请省略统一登录参数。
- `privateKey` 与 `passwordFile` 二选一。节点配置了其中一种，就不继承默认的另一种。
  密码文件位于运行 kcctl 的主机，仅包含一行密码，建议权限为 0600。请使用绝对路径。
- upgrade、drain、clean 和 doctor 均读取本机文件。doctor 没有 SSH 覆盖参数。运维不会从旧部署记录恢复 SSH 配置。
  换机器或换系统用户时，需准备对应的本机配置和凭据文件，检查原来的 local 地址是否仍属于本机。
- 同一系统用户按目标地址共用记录。清理平台或移除节点后，本机连接配置保留。复用 IP 前请核对登录信息和服务器公钥。

## 密码保存与更新

首次使用 SSH 登录密码、加密私钥口令或独立 sudo 密码时，kcctl 在节点通过权限预检后自动保存凭据。
即使后面的安装步骤失败，已经通过认证的凭据也可能保留。后续在同一台管理机器上以同一系统用户执行命令即可复用。

- `~/.kc/ssh.yaml` 按节点保存连接参数和主机公钥指纹。
  `password` 保存 SSH 登录密码，`privateKeyPassword` 保存私钥口令。
  `sudoPassword` 保存 sudo 密码。私钥本身仍从原路径读取。
- **Base64 编码不提供保密性。** 任何能读取文件的人都能还原密码。
  kcctl 创建文件时使用 `0600` 权限，若组或其他用户有访问权限则拒绝读取。
  手动创建文件后请运行 `chmod 600 ~/.kc/ssh.yaml`。请勿把该文件提交到仓库或放进诊断包。
- 在 ssh.yaml 里手动配置的 `passwordFile` 和 `sudoPasswordFile` 继续按路径读取。
  命令行传入的 `--sudo-password-file` 会在预检通过后以 Base64 保存内容。
  命令行明文参数可能出现在进程列表或 shell 历史中。
- 交互式预检按节点询问被拒绝的密码或缺失的私钥口令。输入不回显，每类凭据最多重试两次，直接回车取消。只有预检命令 `id -u` 会重试。
  认证和提权通过后更新该节点的本机记录，失败时保留原记录。
- 非交互运行时会返回错误，并提示使用 `--ssh-password`、`--ssh-key-passphrase` 或 `--sudo-password-file`。
  doctor 只读取现有凭据。可在同一用户的交互式终端运行 `kcctl clean` 做权限预检并更新失效密码，**请勿添加 `--all`**。
- 网络断开、主机密钥不符、私钥文件不存在或 sudo 明确拒绝授权时，先排查对应问题。不要通过重复输入密码解决这些问题。

## 禁止 root 直登时

用 `--ssh-user` 指定普通账号。
需要安装软件、管理服务或删除文件时，远端账号必须获准在没有远程 TTY 的情况下通过 sudo 以 root 身份运行完整的 `/bin/sh -c` 脚本。
这相当于授予 root 命令执行能力，请先确认符合目标环境的授权策略。仅允许少数固定命令、强制 TTY 或没有 sudo 权限的账号无法执行这类运维。

| 环境 | 操作 |
| --- | --- |
| 允许免密 sudo | 使用 SSH 密钥即可 |
| SSH 密码与 sudo 密码相同 | 使用 SSH 密码登录时，默认复用该密码 |
| SSH 密钥登录且 sudo 需要密码 | 交互式预检按需提示输入，自动化时传入密码文件 |
| SSH 和 sudo 使用不同密码 | 用 `--sudo-password-file` 明确指定 sudo 密码 |

```bash
kcctl join --agent 192.168.1.13 --ssh-user ops \
  --ssh-key-file "$HOME/.ssh/id_ed25519" \
  --sudo-password-file /run/secrets/kc-sudo
```

密码文件位于运行 kcctl 的主机上，仅包含一行密码，建议权限为 0600。命令行显式提供的密码文件会覆盖所有远程目标的 sudo 密码文件。
分节点配置时，请省略该参数。sudo 请求密码后才通过 SSH 标准输入发送密码，命令参数中不包含 sudo 密码。

## 预检与故障排查

运行 `kcctl clean` 可以检查当前部署的目标和执行权限。**不要加 `--all`**，该参数会执行卸载。
要在控制面不可用时使用本地记录进行预检，可运行以下命令。

```bash
kcctl clean --force --deploy-config "$HOME/.kc/deploy-config.yaml"
```

| 报错或现象 | 检查项 |
| --- | --- |
| requires SSH credentials | 核对目标 IP、私钥路径和当前用户，必要时显式指定认证参数 |
| key is unknown 或 key mismatch | 核对指纹和 known_hosts。非标准端口用 `[host]:port` 条目 |
| a password is required | 无终端时提供密码文件，核对目标账号的 sudo 策略 |
| check sudo | 使用相同账号检查有效 UID、sudo 授权和 TTY 限制。自动确认不会跳过权限预检 |
| incomplete file transfer 或 checksum mismatch | 检查网络、目标磁盘空间以及源包是否在传输期间改变 |
| rollback failed | 同时检查原始错误与恢复错误。按日志中的目录定位备份，核对服务状态后再处理 |

首次连接前建议设置 `KC_SSH_KNOWN_HOSTS` 并预先核对主机公钥。未设置时首次连接会信任对端。保存通过预检的 SSH 连接时会记录主机公钥指纹。
后续连接相同地址和端口时，即使切换账号，指纹变化也会阻止认证。切换账号或端口时不会沿用原来的密码、口令或密码文件。
更换主机或重装系统后应先独立核实新指纹，再清除该节点的旧记录并重新认证。

## 执行约定

- `join` 在 SSH 预检前拒绝已部署的 Agent 地址，避免重复加入覆盖现有凭据。
- `drain` 每移除一个节点就同步部署记录。`--force` 允许移除集群正在使用的节点，SSH 或清理失败时仍会停止并保留该节点记录。
- `registry clean` 先从目标机读取并校验数据目录。若配置丢失或无法读取，需先恢复配置，再执行清理。
- 批量执行器最多并发处理 8 个节点，按输入顺序汇总失败。网络中断时，命令可能已经在远端生效，先检查状态再重试。
- SSH 建连与握手默认共用 1 分钟，sudo 密码交互最多 1 分钟，远程命令默认 10 分钟，上传默认 30 分钟。调用方可设置更短的上下文期限。
- 通过 SSH 标准输入传输文件。目标目录内的私有临时文件通过长度检查和可选的包校验后再重命名，单个文件的替换具备原子性。
  需要 Linux 常用工具，包括 mktemp、wc、mv -T 和包校验使用的 md5sum。配置权限为 0600，systemd 单元文件为 0644。
  安装包解压和升级备份仍需要工作目录。
- 升级为每次执行分配独立的 `/var/lib/kubeclipper-upgrade/<随机标识>` 目录。上传和备份完成后才停止服务。
  失败时保留现场，回滚仅针对本次失败的节点，先前成功的节点保持已升级状态。

## 回归验证

在仓库根目录运行下列命令。容器镜像应包含 Ubuntu、openssh-server、sudo、util-linux 的 script 和常用系统工具。
脚本仅在一次性、无外部网络的容器中配置测试账号和 sudo 规则。

```bash
go test ./cmd/kcctl/... ./pkg/cli/... ./pkg/utils/sshutils \
  ./pkg/delivery/bootstrap ./pkg/clustermanage/kubeadm
KC_SSH_TEST_IMAGE=kc-ssh-test:local test/e2e/kcctl/ssh/run.sh
```

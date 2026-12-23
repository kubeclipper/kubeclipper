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

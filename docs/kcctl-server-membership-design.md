# KubeClipper 2.0 Server 管理

## 部署和查询

全新部署在本机运行 `kcctl deploy`，默认同时安装 Server 和 Agent。多机安装、网络选址和私有仓库参数见[运维指南](kcctl-operations.md)。

| 查询 | 数据来源 | 用途 |
| --- | --- | --- |
| `kcctl get servers` | 每台 Server 的专用 Lease | 查看安装 ID、管理地址、API 入口和健康状态。心跳过期仍保留记录 |
| `kcctl get nodes` | Agent 注册的 Node | 查看 Agent。卸载同机 Server 时保留 Agent |
| `kcctl doctor` | 平台记录及现场检查 | 排查服务与 etcd 状态 |

平台在首次部署时写入 `kubeclipper-config`。其中保存默认 Region、Agent/Kubernetes/Calico 网络规则、Console 和 etcd 端口、etcd 数据目录、临时目录及操作日志设置。扩容沿用这些公共设置。Server 记录只保存身份、地址、etcd 成员绑定和运行状态。Agent 通过独立的 HTTPS 发现接口查询入口。

## 在线增删

同一平台一次只由一位管理员操作。变更期间请勿同时扩缩容、升级或卸载。确保所有现有 Server 正常，按运维要求自行备份 etcd 和证书。确认后，kcctl 在当前管理地址按字符串排序的第一台 Server 上临时占用 `/run/kcctl-server-change.lock`，然后重读成员。请勿绕过 kcctl 并行修改成员。

```bash
kcctl get servers
kcctl join --server 192.0.2.9,192.0.2.10 --dry-run
kcctl join --server 192.0.2.9,192.0.2.10
kcctl get servers
kcctl drain --server SERVER_ID --dry-run
kcctl drain --server SERVER_ID
```

- 新增指定 IPv4 地址，移除指定 Server ID。换机先加入新机，确认就绪后再移除旧机。
- 预检需要可验证的 HTTPS 连接、管理权限、主机访问权限、etcd 客户端证书和网络连通性。新增还需要签发证书的材料及包源访问权限。登录平台不会获得这些凭据。
- 确认后逐台操作。新增时先加入 learner 并登记 `joining`，追平后再提升为投票成员。移除时先从 Agent 发现列表撤下入口，再检查仲裁并移除成员。移除前会在剩余主机上用 `bash` 和 `timeout` 双向检查 etcd 对等端口。变更后会检查成员并执行线性一致读。最后一台 Server 只能通过全平台卸载移除。
- 直接连接待移除地址时，kcctl 会验证并切换本机当前 API 入口。隧道、负载均衡和其他管理机的入口由管理员维护。退役会停用 Server、Console 和 etcd，并保留它们的 systemd unit、配置、证书和 etcd 数据。在原主机重新部署 Server 前，先将旧配置和数据归档并移出部署路径，移走三个已停用的 unit，再执行 `systemctl daemon-reload`。同机的 Agent 配置和服务应保留。

| 投票成员数 | 最少在线 | 可容忍离线 |
| --- | --- | --- |
| 1 | 1 | 0 |
| 2 | 2 | 0 |
| 3 | 2 | 1 |
| 4 | 3 | 1 |
| 5 | 3 | 2 |

偶数规模可运行，变更前会提示并要求确认。`--yes` 只能跳过确认，不能跳过身份和仲裁检查。

## 中断与失败

先执行 `kcctl get servers` 和 `kcctl doctor`，对照同一平台的 `etcdctl member list -w table` 和主机服务。批量操作逐台生效，不会自动回滚。

- **joining**。确认主机安装 ID、etcd 成员 ID 和地址一致后，仅对该 IP 重跑 `kcctl join --server IP`。已提升的成员会跳过提升。
- **draining**。确认仍要移除后，仅对该 ID 重跑 `kcctl drain --server SERVER_ID`。已退出 etcd 的成员只完成剩余清理。
- **占用目录残留**。仅在确认没有其他管理员正在变更且已核对成员后，才可在报错主机用 `rmdir` 清除提示的空目录。
- **未登记的 learner、身份冲突或多数派不可用**。停止扩缩容。先恢复原有服务和网络，核对 etcd 和各主机的身份。不要根据 IP 猜测成员、删除数据目录或重复安装。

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

同一平台一次只由一位管理员操作。变更期间请勿同时扩缩容、升级或卸载。确保所有现有 Server 正常，按运维要求自行备份 etcd 和证书。kcctl 不会加分布式锁或自动备份。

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
- 确认后逐台操作。新增时先将 etcd 成员作为 learner 加入，追平后再提升为投票成员。移除时先从 Agent 发现列表撤下入口，再检查仲裁并移除成员。最后一台 Server 只能通过全平台卸载移除。
- 直接连接待移除地址时，kcctl 会验证并切换本机当前 API 入口。隧道、负载均衡和其他管理机的入口由管理员维护。退役主机保留 etcd 数据和证书，复用前请妥善处置。

| 投票成员数 | 最少在线 | 可容忍离线 |
| --- | --- | --- |
| 1 | 1 | 0 |
| 2 | 2 | 0 |
| 3 | 2 | 1 |
| 4 | 3 | 1 |
| 5 | 3 | 2 |

偶数规模可运行，变更前会提示并要求确认。`--yes` 只能跳过确认，不能跳过身份和仲裁检查。

## 中断与失败

命令遇错停止，已完成的步骤保留。没有自动回滚或断点续跑。先用 `kcctl get servers`、`kcctl doctor` 核对状态，再检查实际 etcd 成员和目标机服务。预检失败可修正后重试。已发生变更时，只对确认尚未操作的主机重新执行。

若存在未提升的 learner、成员缺失、登记与主机不匹配或 Server 停在 draining，先人工核对和修复，避免重复安装或删除。离线成员需先恢复在线。若 API 或多数派不可用，先恢复原服务和网络。

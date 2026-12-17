# KC v1.8 新部署与排查

本流程用于在新主机上用 kcctl 部署 systemd 服务。离线总包按架构和 Kubernetes 版本构建，kcctl 负责主机预检、证书、配置、安装和启动。KC 管理面的 etcd 与业务 Kubernetes 集群的 etcd 独立。此流程不做存量数据迁移。

## 准备

使用同版本的 kcctl 和按新脚本重建的总包。部署会核对目标架构、包内 `kc/release.json` 的版本组合和 `kc/SHA256SUMS`，旧版无清单总包不能直接使用。建议把同名 `.sha256` 文件与离线包放在一起。在线下载按完整 URL 和摘要隔离缓存，缺少远端摘要时会重新下载。新集群可以选 Kubernetes v1.36.8、v1.37.4、v1.38.0，默认 v1.38.0，搭配 containerd 2.3.8 和 Calico 3.33.1。下面以 amd64 离线部署为例。

```bash
umask 077
kcctl deploy config > deploy-config.yaml
```

编辑配置，填写服务器、Agent、SSH 凭据和总包路径，例如 `pkg: /opt/packages/kc-v1.38.0-amd64.tar.gz`。选择 1 台或奇数台服务器，每台使用不同的主机名。确认时间同步服务已启动，主机有 ss 或 netstat 以及 ip 或 ifconfig。

| 服务 | 默认 TCP 端口 | 配置 |
| --- | --- | --- |
| kc-etcd 3.6.18 | 12379 客户端、12380 成员通信、12381 本机指标 | /etc/kubeclipper-server/etcd.yaml |
| kc-server | 8080 HTTPS、8081 静态资源 | /etc/kubeclipper-server/kubeclipper-server.yaml |
| kc-console（Caddy 2.11.9） | 80 | /etc/kc-console/Caddyfile |
| kc-agent | 按节点的日志端口配置 | /etc/kubeclipper-agent/kubeclipper-agent.yaml |
| kc-registry 3.1.4（单独部署） | 5000 | /etc/kubeclipper-registry/kubeclipper-registry.yaml |

部署机要能访问所有服务器的 etcd 客户端端口和 KC API。服务器间需要互通 etcd 客户端和成员端口。12381 仅在回环地址监听。Agent 要能访问 KC API 和静态资源。把 `deploy-config.yaml` 和 `~/.kc` 视为凭据保管。

## 执行

```bash
kcctl deploy --deploy-config deploy-config.yaml
```

1. 命令检查已有服务、etcd 成员数据、端口和时间同步。遇到已有 `/var/lib/kc-etcd/member` 时会停止。自定义数据目录时检查对应的 `member`。
2. 先保存本地部署恢复配置，再校验包传输结果，在独立目录解压并检查必要文件。通过后分发证书和二进制。纯 Agent 主机只安装 Agent 二进制。
3. 所有成员准备好配置后，分别提交 etcd 启动任务。kcctl 用双向 TLS 逐个检查端点，全部通过后启动 KC Server 并验证 HTTPS 健康响应，再启动 Agent 和 Console。Agent 检查本机日志端口及服务状态，Console 从本机请求 `/index.html` 并要求 HTTP 200。浏览器入口继续使用 HTTP。
4. 上传配置并保存本地访问凭据。临时解压目录会清理，已安装服务和数据不会自动回滚。独立镜像仓库使用 `kcctl registry deploy`，命令参数见 `kcctl registry deploy -h`。

## 排查

先在报错主机检查对应服务。以下命令使用默认路径和端口，需有读取私钥的权限。

```bash
systemctl status kc-etcd kc-server kc-console --no-pager
journalctl -u kc-etcd -u kc-server -b -n 100 --no-pager
curl -fsS http://127.0.0.1:12381/readyz
pki=/etc/kubeclipper-server/pki
etcdctl --endpoints=https://127.0.0.1:12379 --cacert="$pki/ca.crt" \
  --cert="$pki/etcd/kube-etcd-healthcheck-client.crt" \
  --key="$pki/etcd/kube-etcd-healthcheck-client.key" endpoint health --cluster
caddy validate --config /etc/kc-console/Caddyfile
```

浮动 IP 环境可将 etcdctl 的端点改为该节点的通告地址。启动超时先检查成员互通、时钟和证书，再按需调整 `--etcd-health-check-timeout`（默认 2 分钟）和 `--kc-server-health-check-timeout`（默认 30 秒）。如果已有成员数据，先确认所属集群和备份状态，不要为通过预检直接删除目录。

## 新建集群后的检查

在 KC 管理机上用 `kcctl get node` 核对 Agent 地址，使用 `kcctl operation list -c <集群名>` 和 `kcctl operation logs <操作ID> -m 0` 查看安装记录。即使 KC 已显示 Running，仍建议在 Kubernetes 控制面检查节点和系统 Pod。

```bash
kubectl get nodes -o wide
kubectl get pods -A -o wide
kubectl get tigerastatus
kubectl -n kube-system logs -l k8s-app=kube-dns --tail=15
stat -c '%a %n' /root/.kube/config
```

节点应为 Ready，Calico 各项应为 Available，控制面管理员 kubeconfig 权限应为 600。在不同节点的测试 Pod 中互访对端 Pod IP，并解析 `kubernetes.default.svc.cluster.local`。

若 CoreDNS 报 `plugin/loop`，检查节点的 `/var/lib/kubelet/config.yaml` 中的 `resolvConf` 和对应文件的 nameserver。隔离网络也要为节点提供可达的内网 DNS。使用 systemd-resolved 时可用 `resolvectl status` 核对上游，修正后再滚动重启 CoreDNS 并复测解析。

## 重试镜像导入

Registry 安装前会检查端口和已有数据。服务健康后会先保存仓库地址。如果后续镜像导入失败，修复网络、磁盘或包文件后直接重试导入，无需清除已有数据。若首次使用了 `--tag-suffix`，重试时也要带上同一参数。

```bash
kcctl registry import --node 192.0.2.10 --registry-port 5000 --pkg /opt/packages/kc-v1.38.0-amd64.tar.gz
```

此命令只访问运行中的 Registry API，重放总包中的镜像导入，沿用原有跳过 kc-extension 的规则。单独推送 docker save 格式的镜像包仍使用 `kcctl registry push`。

## 发布前回归

在一次性测试环境中部署对应的离线包并确认 `kcctl get node` 能列出空闲节点。真实集群 E2E 会创建和删除资源，使用独立环境及其登录配置。终端用例从环境变量 `KC_E2E_SSH_USER`、`KC_E2E_SSH_PASSWORD` 获取测试账号，运行前通过测试环境注入，不要将密码提交到仓库。连接 KC HTTPS API 时使用 WSS，Console 的 HTTP 入口保持不变。

```bash
make test
go vet ./...
make build-e2e
./dist/e2e.test -cluster-install-short-timeout=10m -ginkgo.focus='\[Fast\]|\[Containerd\]|list region'
```

这组用例使用 1.38.0 离线包。1.36.8 和 1.37.4 需要各自的总包，分别新建集群后核对默认 CRI、CNI 版本、节点状态、DNS 和 Tigera 状态。检查镜像仓库变更时，除了查看 KC 中的仓库列表，还应查看对应 InstallComponents 操作是否成功，并核对节点上 `/etc/containerd/certs.d` 内的配置文件。

若新集群已显示 Running，但 `kubectl get tigerastatus` 持续报告 NetworkPolicy 已存在，先保留 Operator 日志和策略清单，核实 Calico API 可用性。一次 1.36.8 隔离测试中，重启 tigera-operator 后恢复。不要据此自动删除网络策略或把一次恢复视为通过首次部署验收。

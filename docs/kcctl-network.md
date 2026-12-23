# kcctl 网络选址

单网卡主机通常可以直接执行 `kcctl deploy`。如果后续要扩容，先确认新节点能访问 AIO 主机选出的平台地址。多网卡主机先运行 `ip -br -4 addr`，确认管理网和 Kubernetes 节点网各用哪个地址。

## 哪个地址填在哪里

| 参数 | 用途 | 省略时的行为 |
| --- | --- | --- |
| `deploy/join --agent` | kcctl 连接目标主机安装 Agent 的地址 | AIO 不填。扩容时用 `--agent` 指定，可重复传入 |
| `deploy/join --ip-detect` | Agent 上报给平台的 IP，也是 `get nodes -c ip` 展示的地址。AIO 还用它选本机 Server 地址 | 部署时默认 `first-found`，扩容时继承平台保存的规则 |
| `deploy/join --node-ip-detect` | Kubernetes 节点 IP | 部署时跟随 `--ip-detect`。扩容时优先用平台保存的节点规则，未保存才跟随 Agent |
| `deploy/join --float-ip` | 为将要承担 Kubernetes 控制面角色的主机指定 kc-server 能访问的映射 IPv4 地址 | 默认不填，使用 Kubernetes 节点 IP |
| `create cluster --calico-ip-detect` | Calico 在各节点上用于节点间通信的本地 IP | 独立使用 `first-found`，不会继承前两项 |

`first-found` 跳过常见容器接口，包括名称符合 `br-` 加 12 个小写十六进制字符的 Docker 网桥，再取首个符合条件的地址。它并不保证使用默认路由。多网卡时先运行 `kcctl deploy --dry-run` 核对本机地址。三项选址参数都接受 `interface=^ens192$`，用正则精确匹配网卡名。网卡名不同可以按以下方式选择。

- Agent 和 Kubernetes 支持 `cidr=10.20.0.0/16`，在本机已有地址中选择落在该网段内的 IP。
- Calico 支持 `can-reach=10.20.0.1`，选择本机访问目标时使用的源 IP。可在每台机器运行 `ip route get 10.20.0.1` 查看 `src`。目标应当让所有节点都从预期的网卡出站。

## 双网卡示例

假设两台机器管理网地址为 192.168.10.123 和 192.168.10.124，Kubernetes 和 Calico 走 ens192 上的 10.20.0.0/16 网络。请先替换成实际地址和网卡名。以下命令都在管理端执行。

```bash
# 在第一台主机部署 AIO
kcctl deploy --ip-detect 'cidr=192.168.10.0/24' --node-ip-detect 'cidr=10.20.0.0/16'

# 登录平台后，通过 SSH 加入第二台主机，按需补充 SSH 参数
kcctl join --agent 192.168.10.124

# 核对 Agent IP 和 Kubernetes 节点 IP
kcctl get nodes -c id,ip
kcctl get nodes -o json

# 用上表的 Agent IP 指定节点，预览创建请求
kcctl create cluster --name demo --master 192.168.10.123 --worker 192.168.10.124 \
  --calico-ip-detect 'interface=^ens192$' --calico-net-mode Overlay-Vxlan-All --dry-run
```

检查 JSON 中每个节点的 `status.ipv4DefaultIP` 属于管理网，`status.nodeIpv4DefaultIP` 属于节点网。创建时也可以统一使用节点 ID。确认预览结果后去掉 `--dry-run` 提交。预览无法验证安装后的跨节点 Pod 通信。

### 扩容从哪里继承

`kcctl join` 通过当前登录的平台读取 `kubeclipper-config` ConfigMap 中的 `data.PlatformConfiguration`。其中 `networking.ipDetect` 和 `networking.nodeIPDetect` 分别保存 Agent 和 Kubernetes 节点的规则。两项独立取值，优先级从高到低为命令行、平台保存的配置。都没设置时，Agent 取 `first-found`，Kubernetes 跟随本次 Agent 的规则。

新节点网卡不同时，可以只覆盖本次扩容的设置。成功后平台会记录新增节点，原有的选址默认值保持不变。

```bash
kcctl join --agent 192.168.10.125 --ip-detect 'interface=^eth0$' --node-ip-detect 'interface=^eth1$'
```

如果平台已保存单独的 Kubernetes 规则，只传 `--ip-detect` 会保留该规则。

### 多区域重名地址

先运行 `kcctl get nodes -c region,id,ip`。kcctl 在提交集群创建请求前会将 IP 转成 ID。若选中的 IP 对应多个节点，请按照区域找到正确的节点，统一用 ID 填写 `--master` 和 `--worker`。其他节点的重复 IP 不影响本次创建。

## Calico 模式怎么选

默认 Pod 网段为 `172.25.0.0/16`，Service 网段为 `10.96.0.0/12`。如果两者互相重叠或与现有节点网、业务网冲突，用 `--pod-subnet` 和 `--service-subnet` 调整。使用 `--skip-cni` 需要自行安装网络插件。

| `--calico-net-mode` | 节点之间的 Pod 流量 | 适用条件 |
| --- | --- | --- |
| `Overlay-Vxlan-All`（默认） | 全部使用 VXLAN | 底层网络允许 VXLAN，无需配置 BGP |
| `Overlay-Vxlan-Cross-Subnet` | 仅跨节点子网使用 VXLAN | 同一子网可以直接转发 Pod 流量 |
| `Overlay-IPIP-All` | 全部使用 IP-in-IP | 网络允许 IP-in-IP 和 BGP |
| `Overlay-IPIP-Cross-Subnet` | 仅跨节点子网使用 IP-in-IP | 同一子网可直接转发，网络允许 IP-in-IP 和 BGP |
| `BGP` | 不封装，通过 BGP 交换路由 | 节点之间可直接路由 Pod 流量 |

这里的子网指 Calico 所选节点 IP 所在的子网。按所选模式检查节点间的双向连通性，VXLAN 默认使用 UDP 4789，BGP 使用 TCP 179，IP-in-IP 使用 IP 协议号 4（无需开放 TCP 或 UDP 的 4 号端口）。

详见 Calico 官方的[地址选择](https://docs.tigera.io/calico/latest/networking/ipam/ip-autodetection)、[封装模式](https://docs.tigera.io/calico/latest/networking/configuring/vxlan-ipip)和[网络要求](https://docs.tigera.io/calico/latest/getting-started/kubernetes/requirements)。可用参数以 kcctl 帮助为准。

## 跨网段访问 Kubernetes 控制面

如果 kc-server 能直接访问控制面节点的 `6443` 端口，省略 `--float-ip`。多网卡本身不需要这个参数。

例如，管理机通过 `10.0.0.11` 安装 Agent。kc-server 无法直连该节点的 Kubernetes IP，但网络管理员已将 `192.0.2.11:6443` 映射到该节点的 API。首次安装 Agent 时可以指定映射。

```bash
kcctl join --agent 10.0.0.11 --float-ip 10.0.0.11:192.0.2.11
```

左侧是本次 `--agent` 的目标地址。右侧用于 KC 生成访问该控制面节点的 kubeconfig，以及逐台探测 `/livez`。已有且凭据有效的 kubeconfig 可能被复用。KC 不创建地址映射，不为多个节点切换 VIP，也不会据此改变 SSH 和 Kubernetes 节点选址。

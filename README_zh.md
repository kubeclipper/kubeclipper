<p align="center">
<a href="https://kubeclipper.io/"><img src="docs/img/kubeclipper.gif" alt="banner" width="200px"></a>
</p>

<p align="center">
<b>Manage kubernetes in the most light and convenient way</b>
</p>

<p align="center">
  <img alt="repo status" src="https://img.shields.io/badge/-Repo_Status_>-000000?style=flat-square&logo=github&logoColor=white" />
  <a href="https://codecov.io/gh/kubeclipper/kubeclipper" target="_blank"><img alt="coverage" src="https://codecov.io/gh/kubeclipper/kubeclipper/branch/master/graph/badge.svg"/></a>
  <img alt="Go Report Card" src="https://goreportcard.com/badge/github.com/kubeclipper/kubeclipper"/>
  <a href="https://www.codacy.com/gh/kubeclipper/kubeclipper/dashboard?utm_source=github.com&amp;utm_medium=referral&amp;utm_content=kubeclipper/kubeclipper&amp;utm_campaign=Badge_Grade"><img src="https://app.codacy.com/project/badge/Grade/6d077c30cb3e4e269b891380c22d5fc0"/></a>
  <img alt="last commit" src="https://img.shields.io/github/last-commit/kubeclipper/kubeclipper?style=flat-square">
  <img alt="Issues" src="https://img.shields.io/github/issues/kubeclipper/kubeclipper?style=flat-square&labelColor=343b41"/>
  <img alt="Pull Requests" src="https://img.shields.io/github/issues-pr/kubeclipper/kubeclipper?style=flat-square&labelColor=343b41"/>
  <img alt="contributors" src="https://img.shields.io/github/contributors/kubeclipper/kubeclipper?style=flat-square"/>
  <img alt="apache2.0" src="https://img.shields.io/badge/License-Apache_2.0-blue?style=flat-square" />
  <img alt="OpenSSF Best Practices" src="https://www.bestpractices.dev/badge_static/81" />
  <img alt="Stars" src="https://img.shields.io/github/stars/kubeclipper/kubeclipper?style=flat-square&labelColor=343b41"/>
  <img alt="Forks" src="https://img.shields.io/github/forks/kubeclipper/kubeclipper?style=flat-square&labelColor=343b41"/>
</p>

<p align="center">
  <img alt="github actions" src="https://img.shields.io/badge/-Github_Actions_>-000000?style=flat-square&logo=github-actions&logoColor=white" />
  <img alt="go-test-coverage" src="https://github.com/kubeclipper/kubeclipper/actions/workflows/go-test-coverage.yml/badge.svg" />
  <img alt="build-kc" src="https://github.com/kubeclipper/kubeclipper/actions/workflows/build-kc.yml/badge.svg" />
  <img alt="generate-kcctl-docs" src="https://github.com/kubeclipper/kubeclipper/actions/workflows/generate-kcctl-docs.yml/badge.svg" />
</p>

---

## 什么是 KubeClipper

> 中文 | [English](README.md)

[KubeClipper](https://kubeclipper.io/) 是一个轻量级的 Web 服务，为 **Kubernetes 集群生命周期管理**
提供友好的 Web 控制台 GUI、API 和 CLI 工具。\
KubeClipper 提供灵活的 Kubernetes 即服务（KaaS），允许用户在任何地方（云、虚拟机、裸机）快速部署 K8S
集群，并提供持续的生命周期管理功能（安装、删除、升级、备份和恢复、集群扩展、远程访问、插件管理、应用商店）。详细信息见 [功能列表](https://github.com/kubeclipper/kubeclipper/blob/master/README_zh.md#features)。

**🎯 项目目标**：以最轻松便捷的方式管理 Kubernetes。

## 🌟 CNCF 沙箱项目

![logo](https://landscape.cncf.io/images/cncf-landscape-horizontal-color.svg)

KubeClipper 是 Cloud Native Computing Foundation (CNCF) 的沙箱项目和 [landscape](https://landscape.cncf.io/?item=platform--certified-kubernetes-installer--kubeclipper) 项目。

KubeClipper 已通过 [CNCF Kubernetes 一致性认证](https://www.cncf.io/certification/software-conformance/)。

## Features

<details>
  <summary><b>☸️ 集群生命周期管理</b></summary>
  支持在任何基础设施上部署 Kubernetes，并提供完整的集群生命周期管理。

<ul>
  <li>生命周期管理：支持集群创建、删除、备份、恢复、升级、增删节点</li>
  <li>多部署方式：在线/离线部署支持</li>
  <li>多架构：x86/64&arm64 支持</li>
  <li>集群导入：支持外部集群（非Kubeclipper创建）注册&管理</li>
  <li>...</li>
  </ul>
</details>

<details>
  <summary><b>🌐 节点管理</b></summary>
  <ul>
  <li>节点自动注册</li>
  <li>节点信息收集</li>
  <li>节点终端</li>
  <li>...</li>
  </ul>
</details>

<details>
  <summary><b>🚪 身份和访问管理（IAM）</b></summary>
  提供统一的认证鉴权与细粒度的基于角色的授权系统。

<ul>
  <li>基于 RBAC 的用户权限系统</li>
  <li>OIDC 集成</li>
  <li>...</li>
  </ul>
</details>

## 支持的版本

| Kubernetes | Calico | Containerd |
|------------|--------|------------|
| v1.38.0 (默认) | v3.33.1 | v2.3.8 |
| v1.37.4 | v3.33.1 | v2.3.8 |
| v1.36.8 | v3.33.1 | v2.3.8 |

## Roadmap & Todo list

- 🚀 集群安装优化
  - 使用 OCI 镜像封装离线安装包，降低复杂度
- 💻 Kubernetes web console
  - 工作负载 & 监控显示
  - 基于租户的集群访问控制
- 📦 应用商店
  - 应用生命周期管理
  - 支持 Web UI 和 CLI 工具
- 🧩 常见应用程序和插件集成
  - LB & Ingress
  - Monitor
  - Kubernetes Dashboard
  - KubeEdge
  - ...
- 🕸 托管集群
  - 支持 KoK 集群

## Architecture

### Core

![kc-arch1](docs/img/kc-arch.png)

### Node

![kc-arch2](docs/img/kc-arch2.png)

### Network

![kc-network](docs/img/kc-network.png)

更多 Kubeclipper 架构信息见 [kubeclipper.io](https://kubeclipper.io/docs/overview/)。

## Quick Start

对于初次接触 KubeClipper 并想快速上手的用户，建议使用 All-in-One
安装模式，它能够帮助您零配置快速部署 KubeClipper。

### 准备工作

KubeClipper 本身并不会占用太多资源，但是为了后续更好的运行 Kubernetes 建议硬件配置不低于最低要求。

您仅需参考以下对机器硬件和操作系统的要求准备一台主机。

#### 硬件推荐配置

- 确保您的机器满足最低硬件要求：CPU >= 2 核，内存 >= 2GB。
- 操作系统：CentOS 7.x / Ubuntu 18.04 / Ubuntu 20.04。

#### 节点要求

- 默认 AIO 部署在本机执行，无需开启 SSH。添加远程节点时，运行 kcctl 的机器需要能通过 SSH 连接新节点。
- 节点上可以使用 `sudo` / `curl` / `wget` / `tar` 命令。

> 建议您的操作系统处于干净状态（不安装任何其他软件），否则可能会发生冲突。

### 部署 KubeClipper

#### 下载 kcctl

KubeClipper 提供了命令行工具🔧 kcctl 以简化运维工作，您可以直接使用以下命令下载最新版 kcctl：

```bash
# 脚本统一从 OSS 获取，kcctl 默认从 GitHub Release 下载
curl -sfLk https://oss.kubeclipper.io/get-kubeclipper.sh | bash
# 国内用户从 OSS 下载 kcctl，OCI 物料使用阿里云仓库
export KCZONE=cn
curl -sfLk https://oss.kubeclipper.io/get-kubeclipper.sh | bash
# 下载指定版本，请将 vX.Y.Z 替换为已发布版本
curl -sfLk https://oss.kubeclipper.io/get-kubeclipper.sh | KC_VERSION=vX.Y.Z bash
```

安装脚本支持 Linux amd64、arm64，并校验 SHA256。
`KC_BIN_DIR` 可指定安装目录，`KCZONE=cn` 选择脚本的国内下载源，
`KC_DOWNLOAD_URL` 可覆盖版本下载前缀，例如 `https://downloads.example.com/kc`。
GitHub、OSS 和自定义下载站使用同名文件，各版本目录包含
`kcctl-linux-amd64`、`kcctl-linux-arm64`、校验文件、发布清单和该版本的安装脚本。
版本脚本默认安装对应版本，根脚本默认安装最新稳定版，均可通过 `KC_VERSION` 覆盖。
`KCZONE=cn` 同时选择阿里云 OCI 仓库。部署、Registry 部署、导出、导入和升级均使用该预设。
显式 `--package-registry <仓库>` 可以覆盖仓库地址；部署配置中的已有仓库优先于环境预设。

OCI 平台升级默认从 GitHub 下载发布清单，`KCZONE=cn` 时从 OSS 下载。
`KC_DOWNLOAD_URL` 可同时覆盖安装脚本和升级清单的下载前缀，升级命令的 `--release-base-url`
优先于该环境变量。升级复用已有部署配置中的仓库，`--package-registry` 可显式覆盖。详见
[OCI 升级说明](docs/oci-delivery.md#44-platform-upgrade-kcctl-upgrade)。

> 强烈建议您安装最新的发布版本，体验更多功能特性。\
> 您也可以在 **[GitHub Release Page](https://github.com/kubeclipper/kubeclipper/releases)**
> 下载指定版本。

通过以下命令检查是否安装成功：

```bash
kcctl version
```

#### 开始安装

单机以 root 执行 `kcctl deploy` 即可在本机安装 Server 和 Agent，无需配置本机 SSH。
多网卡机器建议先预览，确认地址可供后续加入的节点访问。

```bash
kcctl deploy --dry-run
kcctl deploy
kcctl get servers
kcctl get nodes
kcctl doctor
```

如需自定义初始管理员密码，请在首次部署时使用以下命令。

```bash
kcctl deploy --initial-password-file ./admin.secret
```

请限制密码文件的读取权限。文件只写一行，密码长度为 8 到 16 个字符，须包含大写字母、小写字母和数字。

多机部署时分别列出 Server 和 Agent。同一地址出现在两组参数里表示混部。
以下命令只在管理机校验参数。确认角色、网卡规则和端口后，去掉 `--dry-run` 执行安装。

```bash
kcctl deploy --server 192.0.2.1,192.0.2.2,192.0.2.3 \
  --agent east:192.0.2.1,192.0.2.4 \
  --ssh-user ops --ssh-key-file ~/.ssh/id_ed25519 --dry-run
```

安装成功时会显示平台 API 地址。
使用 `kcctl get servers` 查看所有 Server，包括没有安装 Agent 的主机。
使用 `kcctl get nodes` 查看已注册的 Agent。

详见[常用命令与预览范围](docs/kcctl-operations.md)。

#### 从 AIO 扩容（可选）

在原 AIO 主机上使用部署时的用户执行以下命令，将示例地址和密钥路径替换为实际值。

```bash
kcctl join --agent 192.168.1.11,192.168.1.12 --ssh-key-file ~/.ssh/id_ed25519
kcctl get node
```

kcctl 只对新增节点执行 SSH 预检和安装。远程账户默认为 root，其他账户可通过 `--ssh-user` 指定并需要 sudo 权限。
原 AIO 主机继续本地执行。kcctl 在运行命令的机器上用 `~/.kc/ssh.yaml` 管理连接信息。
多个节点使用不同账号、端口、密钥或密码文件时，在其中设置 `defaults` 和 `hosts` 即可一次加入。
通过权限预检后，kcctl 会将 SSH 密码、私钥口令和 sudo 密码按节点用 Base64 编码，保存在本机 `~/.kc/ssh.yaml`。
任何能读取该文件的人都能还原密码。请将权限保持为 `0600`，并保留私钥文件。交互式预检发现认证失败时会提示重新输入。
命令行密码可能出现在进程列表或 shell 历史中。

如需独立 sudo 密码，可指定 `--sudo-password-file`。生产环境建议设置 `KC_SSH_KNOWN_HOSTS` 启用主机密钥校验。
详见 [SSH 部署与运维指南](docs/kcctl-ssh.md)和[网络选址指南](docs/kcctl-network.md)。

### 登录控制台

安装完成后，打开浏览器，访问 `http://$IP` 即可进入 KubeClipper 控制台。

![console](docs/img/console-login.png)

您可以使用默认帐号密码 `admin / Thinkbig1` 进行登录。

> 您可能需要配置端口转发规则并在安全组中开放端口，以便外部用户访问控制台。

### 创建 k8s 集群

部署成功后您可以使用 **kcctl 工具**或者通过**控制台**创建 k8s 集群。在本快速入门教程中使用 kcctl
工具进行创建。

先列出节点 ID 和 IP。单节点 AIO 可直接运行下面的创建命令。
有多个节点时，请将 `NODE` 设为选中的一个 ID 或 IP。

```bash
kcctl get node -c id,ip
NODE=$(kcctl get node --columns id --no-headers)
kcctl create cluster --master "$NODE" --name demo --untaint-master
```

大概 3 分钟左右即可完成集群创建,也可以使用以下命令查看集群状态

```bash
kcctl get cluster demo -w -c name,status
```

> 您也可以进入控制台查看实时日志。

进入 Running 状态即表示集群安装完成,您可以使用 `kubectl get cs` 命令来查看集群健康状况。

## 开发和调试

参考：[开发笔记](docs/dev-guide.md)

1. fork repo and clone
2. 本地运行 etcd, 通常使用 docker / podman 启动 etcd 容器，启动命令参考如下

   ```bash
   export HostIP="Your-IP"
   docker run -d \
   --net host \
   k8s.gcr.io/etcd:3.5.0-0 etcd \
   --advertise-client-urls http://${HostIP}:2379 \
   --initial-advertise-peer-urls http://${HostIP}:2380 \
   --initial-cluster=infra0=http://${HostIP}:2380 \
   --listen-client-urls http://${HostIP}:2379,http://127.0.0.1:2379 \
   --listen-metrics-urls http://127.0.0.1:2381 \
   --listen-peer-urls http://${HostIP}:2380 \
   --name infra0 \
   --snapshot-count=10000 \
   --data-dir=/var/lib/etcd
   ```

3. 更新 `kubeclipper-server.yaml` 中 etcd 的配置
4. `make build`
5. `./dist/kubeclipper-server serve`

## Contributing

请参考 [Community](https://github.com/kubeclipper/community) 的相关文档，加入我们

---

Copyright © contributors to KubeClipper, established as KubeClipper a Series of LF Projects, LLC.

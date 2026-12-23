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

## What is KubeClipper

> English | [中文](README_zh.md)

[KubeClipper](https://kubeclipper.io/) is a lightweight web service that provides a friendly web
console GUI, APIs, and a CLI tool for **Kubernetes cluster lifecycle management**. KubeClipper
provides flexible Kubernetes as a Service (KaaS), which allows users to rapidly deploy K8S clusters
anywhere (cloud, hypervisor, bare metal) and provides continuous lifecycle management capabilities
(installation, deletion, upgrades, backup and restoration, cluster scaling, remote access, plugin
management, application store). See
[Feature List](https://github.com/kubeclipper/kubeclipper#features) for details.

**🎯 Project Goal**：Manage Kubernetes in the most light and convenient way.

## 🌟 CNCF Sandbox Project

![logo](https://landscape.cncf.io/images/cncf-landscape-horizontal-color.svg)

KubeClipper is a sandbox and [landscape](https://landscape.cncf.io/?item=platform--certified-kubernetes-installer--kubeclipper) project of Cloud Native Computing Foundation (CNCF).

KubeClipper has passed the [CNCF Kubernetes Conformance Certification](https://www.cncf.io/certification/software-conformance/).

## Features

<details>
  <summary><b>☸️ Cluster Lifecycle Management</b></summary>
  Supports deployment of Kubernetes on any infrastructure and provides comprehensive cluster lifecycle management.

<ul>
  <li>Lifecycle Management: cluster creation, deletion, backup, restoration, upgrade, and node manipulation</li>
  <li>Multiple Deployment Modes: online/offline deployment support</li>
  <li>Multi-Architecture: x86/64 &amp; arm64 support</li>
  <li>Cluster Import: registration and management of external clusters (non-Kubeclipper created)</li>
  <li>...</li>
  </ul>
</details>

<details>
  <summary><b>🌐 Node Management</b></summary>
  <ul>
  <li>Automatic node registration</li>
  <li>Node information collection</li>
  <li>Node terminal</li>
  <li>...</li>
  </ul>
</details>

<details>
  <summary><b>🚪 Identity and Access Management (IAM)</b></summary>
  Provides a unified authentication and authorization system with fine-grained role-based access control.

<ul>
  <li>RBAC-based user permission system</li>
  <li>OIDC integration</li>
  <li>...</li>
  </ul>
</details>

## Supported Versions

| Kubernetes | Calico | Containerd |
|------------|--------|------------|
| v1.38.0 (default) | v3.33.1 | v2.3.8 |
| v1.37.4 | v3.33.1 | v2.3.8 |
| v1.36.8 | v3.33.1 | v2.3.8 |

## Roadmap & Todo list

- 🚀 Cluster Installation Optimization
  - Use images to encapsulate installation package resources to reduce complexity. Reuse mature
    image technology
- 💻 Kubernetes Web Console
  - Workload resources & monitoring presentation
  - Tenant based cluster access control
- 📦 Application Store
  - Application lifecycle management
  - Support web UI & CLI interface
- 🧩 Common Application and Plugin Integrations
  - LB & Ingress
  - Monitoring
  - Kubernetes Dashboard
  - KubeEdge
- 🕸 Managed Clusters
  - Support KoK clusters.

## Architecture

### Core

![kc-arch1](docs/img/kc-arch.png)

### Node

![kc-arch2](docs/img/kc-arch2.png)

### Network

![kc-network](docs/img/kc-network.png)

Explore the architecture of Kubeclipper on [kubeclipper.io](https://kubeclipper.io/docs/overview/).

## Quick Start

For users who are new to KubeClipper and want to get started quickly, it is recommended to use the
All-in-One installation mode, which can help you quickly deploy KubeClipper with zero configuration.

### Preparations

KubeClipper itself does not take up too many resources, but in order to run Kubernetes better in the
future, it is recommended that the hardware configuration should not be lower than the minimum
requirements.

You only need to prepare a host with reference to the following requirements for machine hardware
and operating system.

#### Hardware recommended configuration

- Make sure your machine meets the minimum hardware requirements: CPU >= 2 cores, RAM >= 2GB.
- Operating System: CentOS 7.x / Ubuntu 18.04 / Ubuntu 20.04.

#### Node requirements

- Default AIO deployment runs locally without SSH. The kcctl host needs SSH
  access to new remote nodes.

- You can use the `sudo` / `curl` / `wget` / `tar` command on this node.

> It is recommended that your operating system is in a clean state (no additional software is
> installed), otherwise, conflicts may occur.

### Deploy KubeClipper

#### Download kcctl

KubeClipper provides command line tools 🔧 kcctl to simplify operations.

You can download the latest version of `kcctl` directly with the following command:

```bash
# Fetch the shared installer from OSS; kcctl defaults to GitHub Releases
curl -sfLk https://oss.kubeclipper.io/get-kubeclipper.sh | bash
# In China, fetch kcctl from OSS and OCI artifacts from Aliyun
export KCZONE=cn
curl -sfLk https://oss.kubeclipper.io/get-kubeclipper.sh | bash
# Download a specific published release (replace vX.Y.Z)
curl -sfLk https://oss.kubeclipper.io/get-kubeclipper.sh | KC_VERSION=vX.Y.Z bash
```

The installer supports Linux amd64 and arm64 and verifies SHA256.
Set `KC_BIN_DIR` to choose the install directory and
`KCZONE=cn` to select its domestic download source. `KC_DOWNLOAD_URL` overrides the
version download base URL, for example `https://downloads.example.com/kc`.
GitHub, OSS and custom download sites use the same filenames, including
`kcctl-linux-amd64` and `kcctl-linux-arm64`, under each release version.
Each version also provides its installer script with that version as the default.
`KC_VERSION` overrides the default in either the root or versioned installer.
`KCZONE=cn` also selects the Aliyun OCI registry for deploy, Registry deploy, export, import and
upgrade. Explicit `--package-registry <registry>` overrides the registry, and a saved deployment
registry takes precedence over the environment preset.

For OCI platform upgrades, manifests are downloaded from GitHub by default and OSS with `KCZONE=cn`.
`KC_DOWNLOAD_URL` overrides both installer and upgrade manifest download bases. The upgrade flag
`--release-base-url` takes precedence over that variable. Upgrades reuse the saved deployment
registry, with an explicit `--package-registry` override available. See
[OCI upgrade instructions](docs/oci-delivery.md#44-platform-upgrade-kcctl-upgrade).

> It is highly recommended that you install the latest release to experience more features. You can
> also download the specified version on the
> **[GitHub Release Page](https://github.com/kubeclipper/kubeclipper/releases)**.

Check if the installation is successful with the following command:

```bash
kcctl version
```

#### Get Started with Installation

Run `kcctl deploy` as root to install both roles locally without SSH.
The optional preview shows the selected address and ports before installation.

```bash
kcctl deploy --dry-run
kcctl deploy
kcctl get servers
kcctl get nodes
kcctl doctor
```

To set the initial administrator password during deployment, run

```bash
kcctl deploy --initial-password-file ./admin.secret
```

Restrict access to the password file. Use one line of 8 to 16 characters,
including uppercase and lowercase letters and a digit.

For multiple hosts, specify the two roles separately. To run both roles on
one host, include its address in both flags.
The preview validates local settings only. Remove `--dry-run` to install.

```bash
kcctl deploy --server 192.0.2.1,192.0.2.2,192.0.2.3 \
  --agent east:192.0.2.1,192.0.2.4 \
  --ssh-user ops --ssh-key-file ~/.ssh/id_ed25519 --dry-run
```

On success, kcctl prints the API address. Use `kcctl get servers` to list
all servers and `kcctl get nodes` to list registered agents.

#### Expand an AIO deployment (optional)

On the original AIO host, use the account that deployed KubeClipper.
Substitute your node addresses and key path.

```bash
kcctl join --agent 192.168.1.11,192.168.1.12 --ssh-key-file ~/.ssh/id_ed25519
kcctl get node
```

Only the new nodes need SSH for preflight checks and installation. The
default remote user is root.
Use `--ssh-user` for an account with sudo access. The original AIO host
continues to run commands locally.

kcctl keeps connection settings in `~/.kc/ssh.yaml` on the machine running
kcctl. Configure `defaults` and `hosts` there to mix users, ports, keys and
password files in one command. Keep the referenced files available.

After successful preflight, kcctl saves SSH passwords, private key
passphrases and sudo passwords in `~/.kc/ssh.yaml` using Base64. Anyone who
can read the file can recover these passwords. Keep its permissions at 0600.
Interactive preflight prompts for rejected credentials. Keep private key
files available. Command-line arguments may appear in process listings and
shell history.

For non-root accounts, use `--ssh-user` and, if needed, `--sudo-password-file`.
Set `KC_SSH_KNOWN_HOSTS` to a trusted known_hosts file to enable host key
verification.
See the [SSH operations guide](docs/kcctl-ssh.md) and [networking guide](docs/kcctl-network.md) (Chinese).


### Login Console

When deployed successfully, you can open a browser and visit `http://$IP` to enter the KubeClipper
console.

![](docs/img/console-login.png)

You can log in with the default account and password `admin / Thinkbig1`.

> You may need to configure port forwarding rules and open ports in security groups for external
> users to access the console.

### Create a k8s cluster

When `kubeclipper` is deployed successfully, you can use the **kcctl** **tool** or **console** to
create a k8s cluster. In the quick start tutorial, we use the kcctl tool to create.

List node IDs and IPs. For single-node AIO, run the example below.
With multiple nodes, set `NODE` to one selected ID or IP instead.

```bash
kcctl get node -c id,ip
NODE=$(kcctl get node --columns id --no-headers)
kcctl create cluster --master "$NODE" --name demo --untaint-master
```

The cluster creation will be completed in about 3 minutes, or you can use the following command to
view the cluster status:

```bash
kcctl get cluster demo -w -c name,status
```

> You can also enter the console to view real-time logs.

Once the cluster enter the `Running` state , it means that the creation is complete. You can use
`kubectl get cs` command to view the cluster status.

## Development and Debugging

Reference：[development-guide](docs/dev-guide.md)

1. fork repo and clone
2. run etcd locally, usually use docker / podman to run etcd container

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

3. change `kubeclipper-server.yaml` etcd.serverList to your locally etcd cluster
4. `make build`
5. `./dist/kubeclipper-server serve`

## Contributing

Please follow [Community](https://github.com/kubeclipper/community) to join us.

See [GOVERNANCE.md](./GOVERNANCE.md) for project governance and decision-making process.

## Code of Conduct

This project follows the
[CNCF Code of Conduct](https://github.com/cncf/foundation/blob/main/code-of-conduct.md). Please read
our [CODE_OF_CONDUCT.md](./CODE_OF_CONDUCT.md) for details.

## Star History

![Star History Chart](https://star-history.dera.page/svg?repos=kubeclipper/kubeclipper&type=Date)

---

Copyright © contributors to KubeClipper, established as KubeClipper a Series of LF Projects, LLC.

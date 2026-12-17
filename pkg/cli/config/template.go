/*
 *
 *  * Copyright 2021 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package config

const KcConsoleServiceTmpl = `[Unit]
Description=kc-console
Documentation=https://caddyserver.com/docs/
Wants=network-online.target
After=network-online.target kc-server.service

[Service]
Type=simple
Restart=on-failure
RestartSec=5s
ExecStartPre=/usr/local/bin/caddy validate --config /etc/kc-console/Caddyfile
ExecStart=/usr/local/bin/caddy run --config /etc/kc-console/Caddyfile
TimeoutStopSec=75s
LimitNOFILE=1048576
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full
AmbientCapabilities=CAP_NET_BIND_SERVICE

[Install]
WantedBy=multi-user.target`

const KcCaddyTmpl = `{
	admin off
	grace_period 1m
}
:{{.ConsolePort}} {
	root * /etc/kc-console/dist
	encode zstd gzip
	log {
		output stdout
	}
	uri replace /apis/cluster/ /apis/cluster-proxy/
	uri strip_prefix /apis
	route {
		@kc {
			path /api/*
			path /oauth/*
			path /version
			path /cluster-proxy/*
		}
		reverse_proxy @kc {
			to {{.ServerUpstream}}
			lb_policy round_robin
			health_uri /healthz
			health_interval 10s
			health_timeout 5s
			health_status 2xx
{{- if .TLS }}
			transport http {
				tls_trust_pool file {
					pem_file {{.CACert}}
				}
				tls_server_name {{.TLSServerName}}
			}
{{- end}}
		}
		try_files {path} {path}/ /index.html
		file_server
	}
}`

const EtcdServiceTmpl = `[Unit]
Description=KubeClipper etcd
Documentation=https://etcd.io/docs/v3.6/
Wants=network-online.target
After=network-online.target

[Service]
Type=notify
Restart=on-failure
RestartSec=5s
TimeoutStartSec=120s
TimeoutStopSec=60s
LimitNOFILE=65536
UMask=0077
NoNewPrivileges=true
ExecStart=/usr/local/bin/etcd --config-file=/etc/kubeclipper-server/etcd.yaml

[Install]
WantedBy=multi-user.target`

const EtcdConfigTmpl = `name: {{printf "%q" .NodeName}}
data-dir: {{printf "%q" .DataDIR}}
initial-cluster: {{printf "%q" .InitialCluster}}
initial-cluster-token: kc-etcd-cluster
initial-cluster-state: new
listen-client-urls: {{printf "%q" .ClientURLs}}
advertise-client-urls: "https://{{.AdvertiseAddress}}"
listen-peer-urls: {{printf "%q" .PeerURLs}}
initial-advertise-peer-urls: "https://{{.PeerAddress}}"
listen-metrics-urls: {{printf "%q" .MetricsURLs}}
client-transport-security:
  cert-file: {{printf "%q" .ServerCertPath}}
  key-file: {{printf "%q" .ServerCertKeyPath}}
  trusted-ca-file: {{printf "%q" .CaPath}}
  client-cert-auth: true
peer-transport-security:
  cert-file: {{printf "%q" .PeerCertPath}}
  key-file: {{printf "%q" .PeerCertKeyPath}}
  trusted-ca-file: {{printf "%q" .CaPath}}
  client-cert-auth: true
auto-compaction-mode: periodic
auto-compaction-retention: "1h"
quota-backend-bytes: 8589934592
logger: zap
log-level: info
log-outputs: ["stderr"]
`

const KcServerService = `# /usr/lib/systemd/system/kc-server.service
[Unit]
Description=kc-server
Wants=network-online.target kc-etcd.service
After=network-online.target kc-etcd.service

[Service]
Environment="HOME=/root"
Type=simple
Restart=on-failure
RestartSec=5s
LimitNOFILE=65536
TimeoutStopSec=60s
ExecStart=/usr/local/bin/kubeclipper-server serve
KillMode=control-group

[Install]
WantedBy=multi-user.target`

const KcAgentService = `# /usr/lib/systemd/system/kc-agent.service
[Unit]
Description=kubeclipper-agent
Wants=network-online.target
After=network-online.target

[Service]
Environment="HOME=/root"
Type=simple
Restart=on-failure
RestartSec=5s
LimitNOFILE=65536
TimeoutStopSec=60s
ExecStart=/usr/local/bin/kubeclipper-agent serve
KillMode=control-group

[Install]
WantedBy=multi-user.target`

const KcRegistryService = `# /usr/lib/systemd/system/kc-registry.service
[Unit]
Description=kc-registry
Wants=network-online.target
After=network-online.target

[Service]
Environment="HOME=/root"
Type=simple
Restart=on-failure
RestartSec=5s
LimitNOFILE=65536
TimeoutStopSec=60s
NoNewPrivileges=true
Environment=OTEL_TRACES_EXPORTER=none
ExecStart=/usr/local/bin/registry serve /etc/kubeclipper-registry/kubeclipper-registry.yaml
KillMode=control-group

[Install]
WantedBy=multi-user.target`

const KcServerConfigTmpl = `generic:
  bindAddress: {{.ServerAddress}}
{{- if .TLS }}
  insecurePort: 0
  securePort: {{.ServerPort}}
  tlsCertFile: "{{.TLSCertFile}}"
  tlsPrivateKey: "{{.TLSPrivateKey}}"
  caCertFile: "{{.CACertFile}}"
{{- else }}
  insecurePort: {{.ServerPort}}
  securePort: 0
  tlsCertFile: ""
  tlsPrivateKey: ""
  caCertFile: ""
{{- end}}
authentication:
  authenticateRateLimiterMaxTries: {{.AuthenticateRateLimiterMaxTries}}
  authenticateRateLimiterDuration: {{.AuthenticateRateLimiterDuration}}
  loginHistoryMaximumEntries: {{.LoginHistoryMaximumEntries}}
  loginHistoryRetentionPeriod: {{.LoginHistoryRetentionPeriod}}
  maximumClockSkew: 10s
  multipleLogin: true
  jwtSecret: {{printf "%q" .JwtSecret}}
  initialPassword: {{printf "%q" .InitialPassword}}
audit:
  retentionPeriod: {{.RetentionPeriod}}
  maximumEntries: {{.MaximumEntries}}
  auditLevel: {{.AuditLevel}}
staticServer:
  bindAddress: {{.ServerAddress}}
  insecurePort: {{.StaticServerPort}}
  securePort: 0
  tlsCertFile: ""
  tlsPrivateKey: ""
  path: {{printf "%q" .StaticServerPath}}
log:
  logFile: ""
  logFileMaxSizeMB: 100
  toStderr: true
  level: {{.LogLevel}}
  encodeType: json
  maxBackups: 5
  maxAge: 30
  compress: false
  useLocalTime: true
etcd:
  serverList:
  {{range .EtcdEndpoints -}}
  - {{.}}
  {{end -}}
  keyFile: {{.EtcdKeyPath}}
  certFile: {{.EtcdCertPath}}
  trustedCAFile: {{.EtcdCaPath}}
  prefix: "/registry/kc-server"
  paging: true
  compactionInterval: 5m
  countMetricPollPeriod: 1m
  defaultStorageMediaType: "application/json"
  deleteCollectionWorkers: 1
  enableGarbageCollection: true
  enableWatchCache: true
  defaultWatchCacheSize: 100
`

const KcAgentConfigTmpl = `agentID: {{printf "%q" .AgentID}}
ipDetect: {{printf "%q" .IPDetect}}
nodeIPDetect: {{printf "%q" .NodeIPDetect}}
metadata:
  region: {{printf "%q" .Region}}
{{- if .FloatIP}}
  floatIP: {{.FloatIP}}
{{- end}}
registerNode: true
nodeStatusUpdateFrequency: 1m
downloader:
  address: {{.StaticServerAddress}}
  tlsCertFile: ""
  tlsPrivateKey: ""
log:
  logFile: ""
  logFileMaxSizeMB: 100
  toStderr: true
  level: {{.LogLevel}}
  encodeType: json
  maxBackups: 5
  maxAge: 30
  compress: false
  useLocalTime: true
apiServer:
  endpoint: {{.APIServerEndpoint}}
  caFile: {{.APIServerCAFile}}
  certFile: {{.AgentCertFile}}
  keyFile: {{.AgentKeyFile}}
  serverName: server.kubeclipper.io
  logAddress: ":{{.AgentLogPort}}"
oplog:
  dir: {{printf "%q" .OpLogDir}}
  oplog-threshold: {{.OpLogThreshold}}
backupStore:
  type: fs
  provider:
    rootdir: /opt/kc/backups
imageProxy:
  kcImageRepoMirror: {{printf "%q" .KcImageRepoMirror}}
`

const DockerDaemonTmpl = `
{
    "insecure-registries": ["{{.Node}}"],
    "data-root": "{{.DataRoot}}",
    "exec-opts": ["native.cgroupdriver=systemd"]
}
`

const KcRegistryConfigTmpl = `
# https://github.com/distribution/distribution/blob/main/docs/configuration.md
version: 0.1
log:
  level: info # error, warn, info, and debug
  formatter: text
  fields:
    service: registry
storage:
  filesystem:
    rootdirectory: {{printf "%q" .DataRoot}}
    maxthreads: 100
  delete:
    enabled: true
  cache:
    blobdescriptor: inmemory
http:
  addr: ":{{ .RegistryPort }}"
  secret: "{{.HTTPSecret}}"
  headers:
    X-Content-Type-Options: [nosniff]
`

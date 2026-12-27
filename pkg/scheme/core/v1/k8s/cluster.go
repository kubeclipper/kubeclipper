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

package k8s

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"

	"github.com/pkg/errors"
	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeclipper/kubeclipper/pkg/agent/config"
	"github.com/kubeclipper/kubeclipper/pkg/component"
	componentcommon "github.com/kubeclipper/kubeclipper/pkg/component/common"
	"github.com/kubeclipper/kubeclipper/pkg/component/utils"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/cni"
	bs "github.com/kubeclipper/kubeclipper/pkg/simple/backupstore"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
	"github.com/kubeclipper/kubeclipper/pkg/utils/cmdutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/fileutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/netutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/strutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sysutil"
)

var (
	_ component.StepRunnable = (*UpgradePackage)(nil)
	_ component.StepRunnable = (*ActBackup)(nil)
	_ component.StepRunnable = (*Recovery)(nil)
)

const (
	upgradePackage = "rollingUpgradePackage"
	actBackup      = "actBackup"
	recovery       = "Recovery"
)

func init() {
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, upgradePackage, version, component.TypeStep), &UpgradePackage{}); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, actBackup, version, component.TypeStep), &ActBackup{}); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, recovery, version, component.TypeStep), &Recovery{}); err != nil {
		panic(err)
	}
}

type Upgrade struct {
	SingleNodeMaintenance bool           `json:"singleNodeMaintenance,omitempty"`
	Kubeadm               *KubeadmConfig `json:"kubeadm"`
	Version               string         `json:"version"`
	installSteps          []v1.Step
}

type UpgradePackage struct {
	PrepareOnly bool   `json:"prepareOnly,omitempty"`
	BackupID    string `json:"backupID,omitempty"`
	*Package
}

type ActBackup struct {
	BackupFileName     string
	BackupPointRootDir string
	StoreType          string
	Bucket             string
	Endpoint           string
	AccessKeyID        string
	AccessKeySecret    string
	Region             string
	SSL                bool

	installSteps   []v1.Step
	uninstallSteps []v1.Step
}

type CheckFile struct {
	BackupFileSize int64
	BackupFileMD5  string
}

type FileDir struct {
	TmpStaticYaml  string
	ManifestsYaml  string
	EtcdDataDir    string
	TmpEtcdDataDir string
}

type Recovery struct {
	NodeNameList       []string
	NodeIPList         []string
	RestoreDir         string
	BackupFileName     string
	BackupPointRootDir string
	StoreType          string
	Bucket             string
	Endpoint           string
	AccessKeyID        string
	AccessKeySecret    string
	Region             string
	SSL                bool
	BackupFileSize     int64
	BackupFileMD5      string
	FileDir

	installSteps []v1.Step
}

type AfterRecovery struct{}

func (stepper *Upgrade) InitStepper(metadata *component.ExtraMetadata, c *v1.Cluster) {
	apiServerDomain := APIServerDomainPrefix + strutil.StringDefaultIfEmpty("cluster.local", c.Networking.DNSDomain)
	cpEndpoint := fmt.Sprintf("%s:6443", apiServerDomain)

	stepper.Kubeadm = &KubeadmConfig{
		ClusterConfigAPIVersion:     "",
		IncludeUpgradeConfiguration: true,
		ContainerRuntime:            c.ContainerRuntime.Type,
		Etcd:                        c.Etcd,
		Networking:                  c.Networking,
		KubeProxy:                   c.KubeProxy,
		Kubelet:                     c.Kubelet,
		ClusterName:                 metadata.ClusterName,
		KubernetesVersion:           c.KubernetesVersion,
		ControlPlaneEndpoint:        cpEndpoint,
		CertSANs:                    c.GetAllCertSANs(),
		ImageRegistry:               c.ResolvedImageRegistry,
		FeatureGates:                c.FeatureGates,
		IgnorePreflightErrors:       parseIgnorePreflightErrors(c.Annotations[common.AnnotationOnlyIgnorePreflightErrors]),
	}
	stepper.Version = metadata.KubeVersion
	stepper.Kubeadm.ImageRegistry = metadata.ImageRegistry
}

func (stepper *Upgrade) Validate() error {
	if stepper.Kubeadm == nil {
		return fmt.Errorf("upgrade kubeadm object is empty")
	}
	if stepper.Kubeadm.KubernetesVersion == "" {
		return fmt.Errorf("upgrade version must be valid")
	}
	logger.Debug("validate upgrade kubeadm struct", zap.Any("kubeadm", stepper.Kubeadm))
	return nil
}

func (stepper *Upgrade) InitSteps(ctx context.Context) error {
	extraMetadata := component.GetExtraMetadata(ctx)
	if len(extraMetadata.Masters) == 0 {
		return fmt.Errorf("init step error, cluster contains at least one master node")
	}
	if len(stepper.installSteps) != 0 {
		return nil
	}
	const readControlPlane = `api=$(kubectl --server="https://$local_ip:6443" get --raw=/version | sed -n 's/.*"gitVersion":[[:space:]]*"\([^"]*\)".*/\1/p')
test -n "$api"
aligned=true
for component in kube-controller-manager kube-scheduler; do
  image=$(kubectl -n kube-system get "pod/$component-$node" -o jsonpath='{.status.containerStatuses[0].image}' --request-timeout=10s)
  test -n "$image"
  if [[ "$image" != *":$target" ]]; then
    echo "$component on $node runs $image, expected $target" >&2
    aligned=false
  fi
done`
	waitForControlPlaneReady := `
ready_samples=0
ready_deadline=$((SECONDS + 240))
while (( SECONDS < ready_deadline && ready_samples < 7 )); do
  if kubectl --server="https://$local_ip:6443" get --raw=/readyz --request-timeout=3s >/dev/null 2>&1 &&
     kubectl wait --for=condition=Ready "node/$node" --timeout=3s >/dev/null 2>&1 &&
     kubectl wait --for=condition=Ready "pod/kube-apiserver-$node" -n kube-system --timeout=3s >/dev/null 2>&1; then
    ready_samples=$((ready_samples + 1))
  else
    ready_samples=0
  fi
  if (( ready_samples < 7 )); then sleep 5; fi
done
if (( ready_samples < 7 )); then
  echo "control plane API did not remain ready for 30 seconds after kubelet restart" >&2
  exit 1
fi
`

	masters := extraMetadata.Masters
	workers := extraMetadata.Workers
	preflightCommand := "kubectl get --raw=/readyz --request-timeout=10s; kubectl get nodes; kubectl get pods,pdb -A"
	drainOptions := ""
	if stepper.SingleNodeMaintenance {
		if len(masters) != 1 || len(workers) != 0 {
			return fmt.Errorf("single-node maintenance requires exactly one cluster node")
		}
		drainOptions = " --disable-eviction"
		preflightCommand += `; test "$(kubectl get nodes -o name | wc -l)" -eq 1`
	}
	packageDownload := &UpgradePackage{
		Package: &Package{
			Version: stepper.Version,
			CriType: stepper.Kubeadm.ContainerRuntime,
		},
	}
	if resolved, ok := componentcommon.FindResolvedComponent(component.GetResolvedArtifactPlan(ctx), K8s, K8s, stepper.Version); ok {
		packageDownload.Arch = resolved.Arch
		packageDownload.Transport = resolved.Transport
		packageDownload.Contents = resolved.Contents
	}

	packageDownload.PrepareOnly = true
	download, err := json.Marshal(packageDownload)
	if err != nil {
		return err
	}
	identity := fmt.Sprintf(component.RegisterStepKeyFormat, upgradePackage, version, component.TypeStep)
	shell := func(script string) v1.Command {
		return v1.Command{Type: v1.CommandShell, ShellCommand: []string{"/bin/bash", "-euo", "pipefail", "-c", script}}
	}
	add := func(name string, nodes []v1.StepNode, minutes time.Duration, commands ...v1.Command) {
		stepper.installSteps = append(stepper.installSteps, v1.Step{ID: strutil.GetUUID(), Name: name, Nodes: nodes, Action: v1.ActionInstall, Timeout: metav1.Duration{Duration: minutes * time.Minute}, Commands: commands})
	}
	first := utils.UnwrapNodeList(masters)[:1]
	add("UpgradePreflight", first, 2, shell(preflightCommand))
	add("DownloadUpgradePackage", utils.UnwrapNodeList(extraMetadata.GetAllNodes()), 15, v1.Command{Type: v1.CommandCustom, Identity: identity, CustomCommand: download})
	kubeadmBytes, err := json.Marshal(stepper.Kubeadm)
	if err != nil {
		return err
	}
	add("RenderUpgradeKubeadm", first, 10, v1.Command{Type: v1.CommandTemplateRender, Template: &v1.TemplateCommand{Identity: fmt.Sprintf(component.RegisterTemplateKeyFormat, kubeadmConfig, version, component.TypeTemplate), Data: kubeadmBytes}})
	packageDownload.PrepareOnly = false
	for i, n := range extraMetadata.GetAllNodes() {
		target := utils.UnwrapNodeList(component.NodeList{n})
		host := n.Hostname
		add("DrainNode-"+host, first, 6, v1.Command{Type: v1.CommandShell, ShellCommand: append([]string{"kubectl", "drain", host, "--ignore-daemonsets", "--delete-emptydir-data", "--force", "--timeout=5m"}, strings.Fields(drainOptions)...)})
		packageDownload.BackupID = fmt.Sprintf("%x", sha256.Sum256([]byte(extraMetadata.OperationID+"/"+n.ID)))
		install, err := json.Marshal(packageDownload)
		if err != nil {
			return err
		}
		add("InstallUpgradePackage-"+host, target, 15, v1.Command{Type: v1.CommandCustom, Identity: identity, CustomCommand: install}, shell("chmod +x /usr/bin/kubelet-pre-start.sh /usr/bin/kubelet /usr/bin/kubeadm /usr/bin/kubectl /usr/bin/conntrack"))
		command := "kubeadm upgrade node"
		if i == 0 {
			command = fmt.Sprintf("kubeadm upgrade apply %s -y --ignore-preflight-errors all --config /tmp/.k8s/kubeadm.yaml", stepper.Version)
		}
		if i < len(masters) {
			ip := n.NodeIPv4
			if ip == "" {
				ip = n.IPv4
			}
			command = fmt.Sprintf(`set -euo pipefail
node=%q
local_ip=%q
target=%q
`+readControlPlane+`
if [[ "$api" != "$target" || "$aligned" != true ]]; then
  %s
fi`, host, ip, stepper.Version, command)
			add("UpgradeControlPlane-"+host, target, 15, shell(command))
		} else {
			add("UpgradeWorker-"+host, target, 10, shell(command))
		}
		add("RestartKubelet-"+host, target, 5, shell("systemctl daemon-reload\nsystemctl restart kubelet"))
		verify := fmt.Sprintf(`node=%q
kubectl wait --for=condition=Ready "node/$node" --timeout=5m >/dev/null
kubectl wait --for=jsonpath='{.status.nodeInfo.kubeletVersion}'=%s "node/$node" --timeout=3m >/dev/null
kubelet=$(kubectl get node "$node" -o jsonpath='{.status.nodeInfo.kubeletVersion}')
[[ "$kubelet" == %q ]]
api=""
`, host, stepper.Version, stepper.Version)
		observer := first
		if i < len(masters) {
			observer = target
			ip := n.NodeIPv4
			if ip == "" {
				ip = n.IPv4
			}
			verify += fmt.Sprintf("local_ip=%q\n", ip) + waitForControlPlaneReady + fmt.Sprintf(`target=%q
kubectl wait -n kube-system --for=condition=Ready "pod/kube-controller-manager-$node" "pod/kube-scheduler-$node" --timeout=3m >/dev/null
`+readControlPlane+`
[[ "$api" == "$target" && "$aligned" == true ]] || exit 1
`, stepper.Version)
		}
		verify += `echo "$node $kubelet $api"`
		add("VerifyUpgrade-"+host, observer, 15, shell(verify))
	}
	return nil
}

func (stepper *Upgrade) GetInstallSteps() []v1.Step {
	return stepper.installSteps
}

func (stepper *UpgradePackage) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	if stepper.Package == nil || stepper.Transport.Type == "" {
		return nil, fmt.Errorf("upgrade requires resolved OCI artifact transport")
	}
	if stepper.PrepareOnly {
		result, err := fetchResolvedPackage(ctx, stepper.Package, opts)
		if err != nil {
			return nil, err
		}
		defer result.Release()
		_, err = cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-euo", "pipefail", "-c", `needed=$(gzip -dc "$1" | wc -c)
available=$(df -Pk /usr/bin | awk 'NR==2 {print $4}')
(( available * 1024 > needed ))`, "check", result.Files["configs"])
		return nil, err
	}
	if len(stepper.BackupID) != 64 || strings.Trim(stepper.BackupID, "0123456789abcdef") != "" {
		return nil, fmt.Errorf("invalid upgrade backup identity")
	}
	_, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-euo", "pipefail", "-c", `dir=/var/lib/kubeclipper/upgrade-backups/$1
if [[ ! -d "$dir" ]]; then
 mkdir -p -m 700 "$dir.tmp"
 cp -p /usr/bin/{kubeadm,kubelet,kubectl} "$dir.tmp/"
 mv -T "$dir.tmp" "$dir"
fi`, "backup", stepper.BackupID)
	if err != nil {
		return nil, err
	}
	return nil, downloadAndUnpackResolvedPackage(ctx, stepper.Package, opts)
}

func (stepper *UpgradePackage) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	// remove upgrade package
	if _, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c", fmt.Sprintf("rm -rf %s", filepath.Join(downloader.BaseDstDir, K8s))); err != nil {
		return nil, err
	}
	// remove image file
	return nil, nil
}

func (stepper *UpgradePackage) NewInstance() component.ObjectMeta {
	return &UpgradePackage{}
}

func (stepper *ActBackup) NewInstance() component.ObjectMeta {
	return &ActBackup{}
}

func (stepper *ActBackup) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	agentConfig, err := config.TryLoadFromDisk()
	if err != nil {
		return nil, errors.WithMessage(err, "load agent config")
	}
	ip, err := netutil.GetDefaultIP(true, agentConfig.IPDetect)
	if err != nil {
		logger.Errorf("get node ip failed: %s", err.Error())
		return nil, err
	}

	if stepper.StoreType == bs.FSStorage {
		if !fileutil.PathExist(stepper.BackupPointRootDir) {
			fErr := fmt.Errorf("'%s' directory does not exist. Please go to all node create this directory and mount it", stepper.BackupPointRootDir)
			// call RunCmdWithContext function in order to log the operation
			_, _ = cmdutil.CheckContextAndAppendStepLogFile(ctx, []byte(fmt.Sprintf("[%s] + %s %s\n\n", time.Now().Format(time.RFC3339), "backup pre-check", fErr.Error())))
			return nil, fErr
		}
	}

	// etcdctl snapshot save
	cmd := fmt.Sprintf("etcdctl --endpoints=https://%s:2379 --cacert=/etc/kubernetes/pki/etcd/ca.crt  --cert=/etc/kubernetes/pki/etcd/server.crt --key=/etc/kubernetes/pki/etcd/server.key snapshot save %s",
		ip.String(), stepper.BackupFileName)
	ec, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c", cmd)
	if err != nil {
		if ec != nil {
			logger.Errorf("etcdctl snapshot save failed: %s", ec.StdErr())
		}
		return nil, err
	}

	render, err := os.Open(stepper.BackupFileName)
	if err != nil {
		logger.Errorf("open backup file %s failed: %s", stepper.BackupFileName, err.Error())
		return nil, err
	}
	defer render.Close()

	store, err := stepper.BackupStoreCreate()
	if err != nil {
		logger.Errorf("create backup store failed: %s", err.Error())
		return nil, err
	}
	err = store.Save(ctx, render, stepper.BackupFileName)
	if err != nil {
		logger.Errorf("save backup file %s failed: %s", stepper.BackupFileName, err.Error())
		return nil, err
	}

	logger.Info("etcd backup file save successfully")

	// get the backup file's file size and md5 value
	fileInfo, err := render.Stat()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(stepper.BackupPointRootDir, stepper.BackupFileName))
	if err != nil {
		return nil, err
	}
	md5Value := md5.Sum(data)
	checkFile := CheckFile{
		BackupFileSize: fileInfo.Size(),
		BackupFileMD5:  fmt.Sprintf("%x", md5Value),
	}
	cfJSON, err := json.Marshal(checkFile)
	if err != nil {
		return nil, err
	}

	// delete the local backup file
	ec, err = cmdutil.RunCmdWithContext(ctx, opts.DryRun, "rm", "-rf", stepper.BackupFileName)
	if err != nil {
		if ec != nil {
			logger.Errorf("delete local backup file failed: %s", ec.StdErr())
		}
		return nil, err
	}

	logger.Info("etcd backup file save successfully")

	return cfJSON, nil
}

func (stepper *ActBackup) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	store, err := stepper.BackupStoreCreate()
	if err != nil {
		logger.Errorf("create %v backup store failed: %s", stepper.StoreType, err.Error())
		return nil, err
	}
	err = store.Delete(ctx, filepath.Base(stepper.BackupFileName))
	if err != nil {
		logger.Errorf("delete backup file %s failed: %s", stepper.BackupFileName, err.Error())
		return nil, err
	}

	logger.Info("etcd backup file delete successfully")

	return nil, nil
}

func (stepper *ActBackup) InitSteps(ctx context.Context) error {
	extraMetadata := component.GetExtraMetadata(ctx)
	if len(extraMetadata.Masters) == 0 {
		return fmt.Errorf("init step error, create/delete backup cluster contains at least one master node")
	}

	if len(stepper.installSteps) == 0 {
		if err := stepper.makeInstallSteps(&extraMetadata); err != nil {
			return err
		}
	}
	if len(stepper.uninstallSteps) == 0 {
		if err := stepper.makeUninstallSteps(&extraMetadata); err != nil {
			return err
		}
	}

	return nil
}

func (stepper *ActBackup) GetStep(action v1.StepAction) []v1.Step {
	switch action {
	case v1.ActionInstall:
		return stepper.GetInstallSteps()
	case v1.ActionUninstall:
		return stepper.GetUninstallSteps()
	}

	return nil
}

func (stepper *ActBackup) GetInstallSteps() []v1.Step {
	return stepper.installSteps
}

func (stepper *ActBackup) GetUninstallSteps() []v1.Step {
	return stepper.uninstallSteps
}

func (stepper *ActBackup) makeInstallSteps(metadata *component.ExtraMetadata) error {
	rBytes, err := json.Marshal(stepper)
	if err != nil {
		return err
	}
	avaMasters, err := metadata.Masters.AvailableKubeMasters()
	if err != nil {
		return err
	}
	step := v1.Step{
		ID:         strutil.GetUUID(),
		Name:       "createBackup",
		Timeout:    metav1.Duration{Duration: 5 * time.Minute},
		ErrIgnore:  false,
		RetryTimes: 0,
		Nodes:      utils.UnwrapNodeList(avaMasters[:1]),
		Action:     v1.ActionInstall,
		Commands: []v1.Command{
			{
				Type:          v1.CommandCustom,
				Identity:      fmt.Sprintf(component.RegisterTemplateKeyFormat, actBackup, version, component.TypeStep),
				CustomCommand: rBytes,
			},
		},
	}

	stepper.installSteps = append(stepper.installSteps, step)

	return nil
}

func (stepper *ActBackup) makeUninstallSteps(metadata *component.ExtraMetadata) error {
	rBytes, err := json.Marshal(stepper)
	if err != nil {
		return err
	}

	avaMasters, err := metadata.Masters.AvailableKubeMasters()
	if err != nil {
		return err
	}
	step := v1.Step{
		ID:         strutil.GetUUID(),
		Name:       "deleteBackup",
		Timeout:    metav1.Duration{Duration: 2 * time.Minute},
		ErrIgnore:  false,
		RetryTimes: 0,
		Nodes:      utils.UnwrapNodeList(avaMasters[:1]),
		Action:     v1.ActionUninstall,
		Commands: []v1.Command{
			{
				Type:          v1.CommandCustom,
				Identity:      fmt.Sprintf(component.RegisterTemplateKeyFormat, actBackup, version, component.TypeStep),
				CustomCommand: rBytes,
			},
		},
	}

	stepper.uninstallSteps = append(stepper.uninstallSteps, step)

	return nil
}

func (stepper *ActBackup) BackupStoreCreate() (bs.BackupStore, error) {
	if stepper.StoreType == bs.S3Storage {
		store := &bs.ObjectStore{
			Bucket:          stepper.Bucket,
			Endpoint:        stepper.Endpoint,
			AccessKeyID:     stepper.AccessKeyID,
			AccessKeySecret: stepper.AccessKeySecret,
		}
		return store.Create()
	}
	store := &bs.FilesystemStore{
		RootDir: stepper.BackupPointRootDir,
	}
	return store.Create()
}

func (stepper *Recovery) InitSteps(ctx context.Context) error {
	extraMetadata := component.GetExtraMetadata(ctx)
	if len(extraMetadata.Masters) == 0 {
		return fmt.Errorf("init step error, recovery cluster contains at least one master node")
	}

	err := stepper.Validate()
	if err != nil {
		return err
	}

	if len(stepper.installSteps) == 0 {
		if err := stepper.MakeInstallSteps(ctx, &extraMetadata); err != nil {
			return err
		}
	}

	return nil
}

func (stepper *Recovery) Validate() error {
	if len(stepper.NodeIPList) == 0 || len(stepper.NodeNameList) == 0 {
		return fmt.Errorf("number of master nodes cannot be empty")
	}
	if stepper.RestoreDir == "" {
		return fmt.Errorf("restore cannot be empty")
	}
	if stepper.EtcdDataDir == "" {
		return fmt.Errorf("etcd data dir cannot be empty")
	}
	if stepper.BackupFileName == "" {
		return fmt.Errorf("backup file cannot be empty")
	}

	return nil
}

func (stepper *Recovery) GetInstallSteps() []v1.Step {
	return stepper.installSteps
}

func (stepper *Recovery) MakeInstallSteps(ctx context.Context, metadata *component.ExtraMetadata) error {
	avaMasters, _ := metadata.Masters.AvailableKubeMasters()
	if len(avaMasters) != len(metadata.Masters) {
		return errors.New("there is an unavailable master node in the cluster, please check the cluster master node status")
	}
	rBytes, err := json.Marshal(stepper)
	if err != nil {
		return err
	}

	stepper.installSteps = append(stepper.installSteps, v1.Step{
		ID:         strutil.GetUUID(),
		Name:       "recovery",
		Timeout:    metav1.Duration{Duration: 7 * time.Minute},
		ErrIgnore:  false,
		RetryTimes: 0,
		Nodes:      utils.UnwrapNodeList(metadata.Masters),
		Action:     v1.ActionInstall,
		Commands: []v1.Command{
			{
				Type:          v1.CommandCustom,
				Identity:      fmt.Sprintf(component.RegisterTemplateKeyFormat, recovery, version, component.TypeStep),
				CustomCommand: rBytes,
			},
		},
	})
	if len(metadata.Workers) > 0 {
		stepper.installSteps = append(stepper.installSteps,
			v1.Step{
				ID:         strutil.GetUUID(),
				Name:       "restartWorkerKubelet",
				Timeout:    metav1.Duration{Duration: 1 * time.Minute},
				ErrIgnore:  false,
				RetryTimes: 1,
				Nodes:      utils.UnwrapNodeList(metadata.Workers),
				Action:     v1.ActionInstall,
				Commands: []v1.Command{
					{
						Type:         v1.CommandShell,
						ShellCommand: []string{"bash", "-c", "systemctl restart kubelet"},
					},
				},
			})
	}

	restart := v1.Step{
		ID:         strutil.GetUUID(),
		Name:       "restartCniAndKubeProxy",
		Timeout:    metav1.Duration{Duration: 5 * time.Minute},
		ErrIgnore:  false,
		RetryTimes: 1,
		Nodes:      []v1.StepNode{utils.UnwrapNodeList(avaMasters)[0]},
		Action:     v1.ActionInstall,
		Commands: []v1.Command{
			{
				Type:         v1.CommandShell,
				ShellCommand: []string{"/bin/bash", "-c", "while true; do kubectl get po -n kube-system && break;sleep 5; done"},
			},
			{
				Type:         v1.CommandShell,
				ShellCommand: []string{"/bin/bash", "-c", "while true; do if [ 0 == $(kubectl get po -n kube-system | grep kube | grep -v Running | wc -l) ]; then break; else sleep 5 && kubectl get po -n kube-system | grep kube | grep -v Running ;fi ; done"},
			},
		},
	}

	cmdList, err := cni.RecoveryCNICmd(metadata)
	if err == nil {
		restart.Commands = append(restart.Commands, v1.Command{
			Type:         v1.CommandShell,
			ShellCommand: []string{"/bin/bash", "-c", cmdList["restart"]},
		})
	}

	restart.Commands = append(restart.Commands, v1.Command{
		Type:         v1.CommandShell,
		ShellCommand: []string{"/bin/bash", "-c", "kubectl rollout restart ds kube-proxy -n kube-system"},
	})

	if err == nil {
		restart.Commands = append(restart.Commands, v1.Command{
			Type: v1.CommandShell,
			// since the daemon-set controller restarts the pods asynchronously, we try to get the pod status running 3 times in a row and the restart is considered complete
			// for((i=1;i<=3;i++));do sleep 5;while true; do if [ 0 == $(kubectl get po -n kube-system | grep calico | grep -v Running | wc -l) ]; then break; else sleep 5 && kubectl get po -n kube-system | grep calico | grep -v Running ; fi ; done;done;
			ShellCommand: []string{"/bin/bash", "-c", fmt.Sprintf("for((i=1;i<=3;i++));do sleep 5;while true; do if [ 0 == $(%s | grep -v Running | wc -l) ]; then break; else sleep 5 && %s | grep -v Running ; fi ; done;done;", cmdList["get"], cmdList["get"])},
		})
	}

	restart.Commands = append(restart.Commands, v1.Command{
		Type: v1.CommandShell,
		// Since the daemon-set controller restarts the pods asynchronously, we try to get the pod status running 3 times in a row and the restart is considered complete
		ShellCommand: []string{"/bin/bash", "-c", "for((i=1;i<=3;i++));do sleep 5;while true; do if [ 0 == $(kubectl get po -n kube-system | grep kube-proxy | grep -v Running | wc -l) ]; then break; else sleep 5 && kubectl get po -n kube-system | grep kube-proxy | grep -v Running ; fi ; done;done;"},
	})

	if err != nil {
		note := fmt.Sprintf("===== WARNING: The daemon-set of this cni-%s cannot be restarted, please use kubectl to restart the daemon-set service of this cni-%s- =====", metadata.CNI, metadata.CNI)
		restart.Commands = append(restart.Commands, v1.Command{
			Type: v1.CommandShell,
			// Since the daemon-set controller restarts the pods asynchronously, we try to get the pod status running 3 times in a row and the restart is considered complete
			ShellCommand: []string{"/bin/bash", "-c", fmt.Sprintf("echo %s", note)},
		})
	}

	stepper.installSteps = append(stepper.installSteps, restart)
	return nil
}

func (stepper *Recovery) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	_, err := stepper.Download(ctx, opts)
	if err != nil {
		return nil, err
	}
	_, err = stepper.BeforeRecovery(ctx, opts)
	if err != nil {
		return nil, err
	}
	result, err := stepper.Recovering(ctx, opts)
	if err != nil {
		return nil, stepper.rollback(ctx, opts, true, err)
	}
	return result, nil
}

func (stepper *Recovery) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	return nil, fmt.Errorf("recovery does not support uninstall")
}

func (stepper *Recovery) NewInstance() component.ObjectMeta {
	return stepper
}

func (stepper *Recovery) Download(ctx context.Context, _ component.Options) ([]byte, error) {
	b, err := stepper.backupStoreCreate(ctx)
	if err != nil {
		logger.Errorf("create backup store failed: %s", err.Error())
		return nil, err
	}
	downloadFile := filepath.Join(stepper.RestoreDir, filepath.Base(stepper.BackupFileName))
	const snapshotMode = 0600
	err = downloader.AtomicWriteContext(ctx, downloadFile, snapshotMode, func(writer io.Writer) error {
		if stepper.BackupFileMD5 == "" && stepper.BackupFileSize == 0 {
			return b.Download(ctx, stepper.BackupFileName, writer)
		}
		checksum := newSnapshotChecksum()
		if downloadErr := b.Download(ctx, stepper.BackupFileName, io.MultiWriter(writer, checksum)); downloadErr != nil {
			return downloadErr
		}
		return stepper.checkSnapshot(checksum)
	})
	if err != nil {
		logger.Errorf("download backup file failed: %s", err.Error())
		return nil, err
	}

	logger.Info("download backup file successfully")

	return nil, nil
}

func (stepper *Recovery) BeforeRecovery(ctx context.Context, opts component.Options) ([]byte, error) {
	// check the download file's size and md5 value
	downloadFile := filepath.Join(stepper.RestoreDir, filepath.Base(stepper.BackupFileName))
	render, err := os.Open(downloadFile)
	if err != nil {
		logger.Errorf("open backup file %s failed: %s", downloadFile, err.Error())
		return nil, err
	}
	defer render.Close()

	fileInfo, err := render.Stat()
	if err != nil {
		return nil, err
	}
	if fileInfo.Size() != stepper.BackupFileSize {
		logger.Errorf("download backup file size is different from backup file size")
		return nil, fmt.Errorf("download backup file size is different from backup file size")
	}

	checksum := newSnapshotChecksum()
	if _, err := io.Copy(checksum, render); err != nil {
		logger.Errorf("read download backup file failed: %v", err)
		return nil, err
	}
	if err := stepper.checkSnapshot(checksum); err != nil {
		return nil, err
	}
	if _, err := recoveryEtcdRunning(ctx, opts.DryRun); err != nil {
		return nil, fmt.Errorf("check local etcd runtime before moving manifests: %w", err)
	}

	if err := moveRecoveryDirectory(ctx, opts.DryRun, stepper.ManifestsYaml, stepper.TmpStaticYaml); err != nil {
		return nil, fmt.Errorf("move static manifests: %w", err)
	}

	if err := retryFunc(ctx, recoveryPollInterval, "wait for local etcd to stop", func(ctx context.Context) error {
		return checkRecoveryEtcdStopped(ctx, opts.DryRun)
	}); err != nil {
		return nil, stepper.rollback(ctx, opts, false, err)
	}

	if err := moveRecoveryDirectory(ctx, opts.DryRun, stepper.EtcdDataDir, stepper.TmpEtcdDataDir); err != nil {
		return nil, stepper.rollback(ctx, opts, false, fmt.Errorf("move etcd data: %w", err))
	}

	logger.Info("before-recovery successfully")

	return nil, nil
}

type snapshotChecksum struct {
	hash.Hash
	bytes int64
}

func newSnapshotChecksum() *snapshotChecksum {
	return &snapshotChecksum{Hash: md5.New()} //nolint:gosec // Existing backup metadata stores an MD5 checksum.
}

func (c *snapshotChecksum) Write(p []byte) (int, error) {
	n, err := c.Hash.Write(p)
	c.bytes += int64(n)
	return n, err
}

func (stepper *Recovery) checkSnapshot(checksum *snapshotChecksum) error {
	if checksum.bytes != stepper.BackupFileSize {
		return fmt.Errorf("download backup file size is different from backup file size")
	}
	if fmt.Sprintf("%x", checksum.Sum(nil)) != stepper.BackupFileMD5 {
		return fmt.Errorf("download backup file md5 value is different from backup file md5 value")
	}
	return nil
}

// Older resource packages only ship etcdctl. Since etcd 3.6 the offline
// restore command is available exclusively in etcdutl.
func snapshotRestoreCommand(hasEtcdutl bool, name, cluster, ip, snapshot, dataDir string) (tool string, args []string) {
	tool = "etcdctl"
	if hasEtcdutl {
		tool = "etcdutl"
	}
	return tool, []string{"snapshot", "restore", snapshot, "--name", name, "--initial-cluster", cluster,
		"--initial-cluster-token", "etcd-cluster", "--initial-advertise-peer-urls", "https://" + ip + ":2380", "--data-dir", dataDir}
}

func (stepper *Recovery) Recovering(ctx context.Context, opts component.Options) ([]byte, error) {
	// etcd snapshot
	hostInfo, err := sysutil.HostInfo()
	if err != nil {
		logger.Errorf("get host info failed: %s", err.Error())
		return nil, err
	}
	agentConfig, err := config.TryLoadFromDisk()
	if err != nil {
		return nil, errors.WithMessage(err, "load agent config")
	}
	ip, err := netutil.GetDefaultIP(true, agentConfig.IPDetect)
	if err != nil {
		logger.Errorf("get node ip failed: %s", err.Error())
		return nil, err
	}

	ec, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "mkdir", "-p", stepper.EtcdDataDir)
	if err != nil {
		if ec != nil {
			logger.Errorf("mkdir etcd data dir failed: %s", ec.StdErr())
		}
		return nil, err
	}

	etcdCluster := fmt.Sprintf("%s=https://%s:2380",
		stepper.NodeNameList[len(stepper.NodeNameList)-1], stepper.NodeIPList[len(stepper.NodeIPList)-1])
	etcdHost := fmt.Sprintf("https://%s:2379", stepper.NodeIPList[len(stepper.NodeIPList)-1])
	for i := len(stepper.NodeNameList) - 2; i >= 0; i-- {
		etcdCluster = fmt.Sprintf("%s=https://%s:2380,%s",
			stepper.NodeNameList[i], stepper.NodeIPList[i], etcdCluster)
		etcdHost = fmt.Sprintf("https://%s:2379,%s", stepper.NodeIPList[i], etcdHost)
	}

	// etcd snapshot cmd
	downloadFile := filepath.Join(stepper.RestoreDir, filepath.Base(stepper.BackupFileName))
	_, lookupErr := exec.LookPath("etcdutl")
	tool, args := snapshotRestoreCommand(lookupErr == nil, hostInfo.Hostname, etcdCluster, ip.String(), downloadFile, stepper.EtcdDataDir)
	ec, err = cmdutil.RunCmdWithContext(ctx, opts.DryRun, tool, args...)
	if err != nil {
		if ec != nil {
			logger.Errorf("etcd snapshot cmd failed: %s", ec.StdErr())
		}
		return nil, err
	}

	// Publish the complete manifests together so kubelet cannot observe a partial copy.
	if err = copyRecoveryDirectory(ctx, opts.DryRun, stepper.TmpStaticYaml, stepper.ManifestsYaml); err != nil {
		return nil, fmt.Errorf("restore static manifests: %w", err)
	}

	// check etcd cluster health
	err = retryFunc(ctx, recoveryPollInterval, "check etcd cluster status", func(ctx context.Context) error {
		return checkRecoveryEtcd(ctx, opts.DryRun, etcdHost)
	})
	if err != nil {
		logger.Errorf("check etcd cmd failed: %s", err.Error())
		return nil, err
	}

	// systemctl restart kubelet
	ec, err = cmdutil.RunCmdWithContext(ctx, opts.DryRun, "systemctl", "restart", "kubelet")
	if err != nil {
		if ec != nil {
			logger.Errorf("restart kubelet cmd failed: %s", ec.StdErr())
		}
		return nil, err
	}

	err = retryFunc(ctx, recoveryPollInterval, "check kubelet status", func(ctx context.Context) error {
		return checkRecoveryKubelet(ctx, opts.DryRun)
	})
	if err != nil {
		logger.Errorf("check kubelet status cmd failed: %s", err.Error())
		return nil, err
	}

	logger.Info("recovering successfully")

	return nil, nil
}

func checkRecoveryEtcd(ctx context.Context, dryRun bool, endpoints string) error {
	_, err := cmdutil.RunCmdWithContext(ctx, dryRun, "env", "ETCDCTL_API=3", "etcdctl",
		"--endpoints="+endpoints, "--cacert="+etcdCACertPath, "--cert="+etcdServerCertPath,
		"--key="+etcdServerKeyPath, "endpoint", "health")
	return err
}

func checkRecoveryKubelet(ctx context.Context, dryRun bool) error {
	status, err := cmdutil.RunCmdWithContext(ctx, dryRun, "systemctl", "is-active", "kubelet")
	if err != nil || dryRun {
		return err
	}
	if state := strings.TrimSpace(status.StdOut()); state != "active" {
		return fmt.Errorf("kubelet is %q, expected active", state)
	}
	return nil
}

func checkRecoveryEtcdStopped(ctx context.Context, dryRun bool) error {
	running, err := recoveryEtcdRunning(ctx, dryRun)
	if err != nil {
		return err
	}
	if running {
		return errors.New("local etcd container is still running")
	}
	return nil
}

func recoveryEtcdRunning(ctx context.Context, dryRun bool) (bool, error) {
	if dryRun {
		return false, nil
	}
	result, err := cmdutil.RunCmdWithContext(ctx, false, "crictl", "ps", "--name", "^etcd$", "-q")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(result.StdOut()) != "", nil
}

func (stepper *Recovery) BackupStoreCreate() (bs.BackupStore, error) {
	return stepper.backupStoreCreate(context.Background())
}

func (stepper *Recovery) backupStoreCreate(ctx context.Context) (bs.BackupStore, error) {
	if stepper.StoreType == bs.S3Storage {
		store := &bs.ObjectStore{
			Bucket:          stepper.Bucket,
			Endpoint:        stepper.Endpoint,
			AccessKeyID:     stepper.AccessKeyID,
			AccessKeySecret: stepper.AccessKeySecret,
		}
		return store.CreateWithContext(ctx)
	}
	store := &bs.FilesystemStore{
		RootDir: stepper.BackupPointRootDir,
	}
	return store.Create()
}

const (
	recoveryPollInterval    = 5 * time.Second
	recoveryRollbackTimeout = 5 * time.Minute
)

func moveRecoveryDirectory(ctx context.Context, dryRun bool, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Let the move report its outcome before acting on cancellation. Across
	// filesystems mv must finish copying before it removes the source.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryRollbackTimeout)
	defer cancel()
	_, err := cmdutil.RunCmdWithContext(ctx, dryRun, "bash", "-c",
		`test -d "$1" && mv --backup=numbered -T -- "$1" "$2"`, "move-aside", src, dst)
	return err
}

func copyRecoveryDirectory(ctx context.Context, dryRun bool, src, dst string) error {
	_, err := cmdutil.RunCmdWithContext(ctx, dryRun, "bash", "-c", `
		stage=$(mktemp -d -- "$2.kc-restore.XXXXXXXX") || exit
		trap 'rm -rf -- "$stage"' EXIT
		cp -aT -- "$1" "$stage/data" &&
			rm -rf -- "$2" &&
			mv -T -- "$stage/data" "$2"`, "restore-directory", src, filepath.Clean(dst))
	return err
}

// Roll back only directories moved by this attempt, even if the task timed out.
func (stepper *Recovery) rollback(ctx context.Context, opts component.Options, etcdMoved bool, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryRollbackTimeout)
	defer cancel()

	err := stepper.restoreMovedDirectories(ctx, opts.DryRun, etcdMoved)
	if err != nil {
		return fmt.Errorf("%w; rollback failed (saved manifests %s, saved etcd %s): %w",
			cause, stepper.TmpStaticYaml, stepper.TmpEtcdDataDir, err)
	}
	return cause
}

func (stepper *Recovery) restoreMovedDirectories(ctx context.Context, dryRun, etcdMoved bool) error {
	if !etcdMoved {
		// Live etcd was never moved. Never touch it, or replace a live manifests directory here.
		_, err := cmdutil.RunCmdWithContext(ctx, dryRun, "bash", "-c",
			`test ! -e "$2" && test ! -L "$2" && mv -T -- "$1" "$2"`,
			"restore-manifests", stepper.TmpStaticYaml, stepper.ManifestsYaml)
		return err
	}

	// Check both backups before changing either live path. Retain manifests
	// from the failed restore while kubelet stops those static pods.
	_, err := cmdutil.RunCmdWithContext(ctx, dryRun, "bash", "-c", `
		test -d "$1" && test -d "$2" || exit 1
		if test -e "$3" || test -L "$3"; then
			mv --backup=numbered -T -- "$3" "$1.failed"
		fi`, "quiesce-restore", stepper.TmpStaticYaml, stepper.TmpEtcdDataDir, stepper.ManifestsYaml)
	if err != nil {
		return err
	}
	if err := retryFunc(ctx, recoveryPollInterval, "wait for local etcd to stop before rollback", func(ctx context.Context) error {
		return checkRecoveryEtcdStopped(ctx, dryRun)
	}); err != nil {
		return err
	}
	if err := copyRecoveryDirectory(ctx, dryRun, stepper.TmpEtcdDataDir, stepper.EtcdDataDir); err != nil {
		return fmt.Errorf("restore original etcd data: %w", err)
	}
	return copyRecoveryDirectory(ctx, dryRun, stepper.TmpStaticYaml, stepper.ManifestsYaml)
}

func retryFunc(ctx context.Context, intervalTime time.Duration, funcName string, fn func(ctx context.Context) error) error {
	var lastErr error
	for {
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("%s: %w (last check: %w)", funcName, ctx.Err(), lastErr)
			}
			return fmt.Errorf("%s: %w", funcName, ctx.Err())
		case <-time.After(intervalTime):
			lastErr = fn(ctx)
			if lastErr == nil {
				return ctx.Err()
			}
			logger.Warnf("function '%s' running error: %s. about to enter retry", funcName, lastErr.Error())
		}
	}
}

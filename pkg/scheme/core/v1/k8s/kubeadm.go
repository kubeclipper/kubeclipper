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
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/txn2/txeh"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/homedir"

	"github.com/kubeclipper/kubeclipper/pkg/agent/config"
	"github.com/kubeclipper/kubeclipper/pkg/component"
	componentcommon "github.com/kubeclipper/kubeclipper/pkg/component/common"
	"github.com/kubeclipper/kubeclipper/pkg/component/utils"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	deliveryfetcher "github.com/kubeclipper/kubeclipper/pkg/delivery/fetcher"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/downloader"
	"github.com/kubeclipper/kubeclipper/pkg/utils/cmdutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/fileutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/ipvsutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/netutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/strutil"
	"github.com/kubeclipper/kubeclipper/pkg/utils/systemctl"
	tmplutil "github.com/kubeclipper/kubeclipper/pkg/utils/template"
)

func init() {
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, packages, version, component.TypeStep), &Package{}); err != nil {
		panic(err)
	}
	if err := component.RegisterTemplate(fmt.Sprintf(component.RegisterTemplateKeyFormat, kubeadmConfig, version, component.TypeTemplate), &KubeadmConfig{}); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, kubeadmConfig, version, component.TypeStep), &KubeadmConfig{}); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, controlPlane, version, component.TypeStep), &ControlPlane{}); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, clusterNode, version, component.TypeStep), &ClusterNode{}); err != nil {
		panic(err)
	}
	if err := component.RegisterTemplate(fmt.Sprintf(component.RegisterTemplateKeyFormat, kubectlTerminal, version, component.TypeTemplate), &KubectlTerminal{}); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, health, version, component.TypeStep), &Health{}); err != nil {
		panic(err)
	}
	clusterAccessKey := fmt.Sprintf(component.RegisterStepKeyFormat, clusterAccess, version, component.TypeStep)
	if err := component.RegisterAgentStep(clusterAccessKey, &KubeConfigToken{}); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(
		fmt.Sprintf(component.RegisterStepKeyFormat, addedNodesReady, version, component.TypeStep),
		&AddedNodesReady{},
	); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, container, version, component.TypeStep), &Container{}); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, kubectl, version, component.TypeStep), &Kubectl{}); err != nil {
		panic(err)
	}
	if err := component.RegisterAgentStep(fmt.Sprintf(component.RegisterStepKeyFormat, kubeadmConfigUpdaterName, kubeadmConfigUpdaterVersion, component.TypeStep), &KubeadmConfigUpdater{}); err != nil {
		panic(err)
	}
}

const (
	kubeletSystemdUnitName = "kubelet.service"
)

var DefaultKubeConfigPath = filepath.Join(homedir.HomeDir(), ".kube/config")

var (
	_ component.StepRunnable   = (*Package)(nil)
	_ component.TemplateRender = (*KubeadmConfig)(nil)
	_ component.StepRunnable   = (*KubeadmConfig)(nil)
	_ component.StepRunnable   = (*ControlPlane)(nil)
	_ component.StepRunnable   = (*ClusterNode)(nil)
	_ component.TemplateRender = (*KubectlTerminal)(nil)
	_ component.StepRunnable   = (*Health)(nil)
	_ component.StepRunnable   = (*KubeConfigToken)(nil)
	_ component.StepRunnable   = (*AddedNodesReady)(nil)
	_ component.StepRunnable   = (*Container)(nil)
	_ component.StepRunnable   = (*Kubectl)(nil)
)

type Package struct {
	Version       string                         `json:"version"`
	Arch          string                         `json:"arch,omitempty"`
	CriType       string                         `json:"criType"`
	ImageRegistry string                         `json:"imageRegistry"`
	KubeletDir    string                         `json:"kubeletDir"`
	Transport     deliveryapis.TransportRef      `json:"transport,omitempty"`
	Contents      []deliveryapis.ArtifactContent `json:"contents,omitempty"`
}

type KubeadmConfig struct {
	ClusterConfigAPIVersion string `json:"clusterConfigAPIVersion"`
	// If both Docker and containerd are detected, Docker takes precedence,so we must specify cri.
	// https://v1-20.docs.kubernetes.io/docs/setup/production-environment/tools/kubeadm/install-kubeadm/#installing-runtime
	ContainerRuntime            string          `json:"containerRuntime"`
	Etcd                        v1.Etcd         `json:"etcd"`
	Networking                  v1.Networking   `json:"networking"`
	KubeProxy                   v1.KubeProxy    `json:"kubeProxy"`
	Kubelet                     v1.Kubelet      `json:"kubelet"`
	ClusterName                 string          `json:"clusterName"`
	KubernetesVersion           string          `json:"kubernetesVersion"`
	ControlPlaneEndpoint        string          `json:"controlPlaneEndpoint"`
	CertSANs                    []string        `json:"certSANs"`
	ImageRegistry               string          `json:"imageRegistry"`
	IsControlPlane              bool            `json:"isControlPlane,omitempty"`
	CACertHashes                string          `json:"caCertHashes,omitempty"`
	BootstrapToken              string          `json:"bootstrapToken,omitempty"`
	CertificateKey              string          `json:"certificateKey,omitempty"`
	AdvertiseAddress            string          `json:"advertiseAddress,omitempty"`
	FeatureGates                map[string]bool `json:"featureGates,omitempty"`
	IncludeUpgradeConfiguration bool            `json:"includeUpgradeConfiguration,omitempty"`
	// FeatureGatesArg is the sorted "k=v,k=v" form handed to the kubeadm-
	// managed components. kubeadm v1beta4 no longer accepts a top-level
	// ClusterConfiguration featureGates map — it rejects every name with
	// "not a valid feature name" — so the gates travel as component
	// extraArgs instead (R24).
	FeatureGatesArg       string   `json:"featureGatesArg,omitempty"`
	IgnorePreflightErrors []string `json:"ignorePreflightErrors,omitempty"`
}

type ControlPlane struct {
	// KubeConfig file
	APIServerDomainName   string
	EtcdDataPath          string
	ContainerRuntime      string
	ExternalCaCert        string
	ExternalCaKey         string
	IgnorePreflightErrors string
}

type ClusterNode struct {
	// use type enum instead
	NodeRole      string
	WorkerNodeVIP string
	// master ip
	Masters             map[string]string // for IPVS rules
	ImageRegistry       string
	APIServerDomainName string
	JoinMasterIP        string
	EtcdDataPath        string
}

type Health struct {
	KubernetesVersion string
	Clientset         kubernetes.Interface `json:"-"`
}

// KubeConfigToken returns the credential used by kc-server to access a
// KubeClipper-managed Kubernetes cluster. It is only scheduled by the
// cluster controller after the cluster's ServiceAccount has been created.
type KubeConfigToken struct{}

// AddedNodesReady waits until the API server reports every node added by the
// current operation as Ready. It intentionally does not evaluate unrelated
// nodes or workload Pods.
type AddedNodesReady struct {
	NodeNames []string `json:"nodeNames"`
}

type Certification struct{}

type SAN struct{}

type Container struct {
	CriType string
}

type Kubectl struct{}

func (stepper *Package) NewInstance() component.ObjectMeta {
	return &Package{}
}

func (stepper *Package) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	if stepper.Transport.Type != "" {
		return stepper.installResolved(ctx, opts)
	}
	if resolved, ok := componentcommon.FindResolvedComponent(component.GetResolvedArtifactPlan(ctx), K8s, K8s, stepper.Version); ok {
		stepper.Arch = resolved.Arch
		stepper.Transport = resolved.Transport
		stepper.Contents = resolved.Contents
		return stepper.installResolved(ctx, opts)
	}
	return nil, fmt.Errorf("install Kubernetes %s requires resolved OCI artifact transport", stepper.Version)
}

func (stepper *Package) installResolved(ctx context.Context, opts component.Options) ([]byte, error) {
	if err := downloadAndUnpackResolvedPackage(ctx, stepper, opts); err != nil {
		return nil, err
	}
	if err := stepper.enableKubeletService(ctx, opts.DryRun); err != nil {
		return nil, err
	}
	logger.Debug("k8s packages resolved install successfully")
	return nil, nil
}

func fetchResolvedPackage(ctx context.Context, stepper *Package, opts component.Options) (deliveryfetcher.ComponentFetchResult, error) {
	contents := packageConfigContents(stepper.Contents)
	return deliveryfetcher.FetchComponent(ctx, runtime.GOARCH, deliveryapis.ResolvedComponent{
		Kind:      K8s,
		Name:      K8s,
		Version:   stepper.Version,
		Arch:      stepper.Arch,
		Transport: stepper.Transport,
		Contents:  contents,
	}, opts.DryRun)
}

func downloadAndUnpackResolvedPackage(ctx context.Context, stepper *Package, opts component.Options) error {
	result, err := fetchResolvedPackage(ctx, stepper, opts)
	if err != nil {
		return err
	}
	defer result.Release()
	if err = os.MkdirAll(Kubelet10KubeadmDir, 0755); err != nil {
		if !opts.DryRun {
			return err
		}
	}
	configs := result.Files[deliveryapis.ContentConfigs]
	if configs == "" {
		return fmt.Errorf("resolved k8s configs content is missing")
	}
	if _, err = cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c", fmt.Sprintf("tar -zxvf %s -C /", configs)); err != nil {
		return err
	}
	return nil
}

func packageConfigContents(contents []deliveryapis.ArtifactContent) []deliveryapis.ArtifactContent {
	if len(contents) == 0 {
		return []deliveryapis.ArtifactContent{{Name: deliveryapis.ContentConfigs, File: downloader.ConfigFilename}}
	}
	return contents
}

func (stepper *Package) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	stepper.disableKubeletService(ctx, opts.DryRun)

	// remove related binary configuration files
	if err := downloader.CleanupPackage(K8s, K8s, stepper.Version, archOrRuntime(stepper.Arch), opts.DryRun); err != nil {
		logger.Error("remove k8s configs and images compressed files failed", zap.Error(err))
	}

	if err := removeKubeletConfig(filepath.Join(KubeletDefaultDataDir, "config.yaml"), opts.DryRun); err != nil {
		logger.Errorf("remove config.yaml failed,err:%v", err.Error())
	}

	err := unmountKubeletDirectory(stepper.KubeletDir)
	if err != nil {
		logger.Warn("unmount kubelet dir failed", zap.Error(err))
		return nil, err
	}
	if _, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "rm", "-rf", stepper.KubeletDir); err != nil {
		logger.Warn("clean kubelet dir failed", zap.Error(err))
	}
	// reload systemd daemon
	if err := systemctl.ReloadDeamon(ctx); err != nil {
		logger.Warn("failed to reload systemd daemon", zap.Error(err))
	}

	return nil, nil
}

func removeKubeletConfig(path string, dryRun bool) error {
	if dryRun {
		return nil
	}
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func archOrRuntime(arch string) string {
	if arch != "" {
		return deliveryapis.DefaultPackageOS + "-" + arch
	}
	return deliveryapis.DefaultPackageOS + "-" + runtime.GOARCH
}

func (stepper *Package) enableKubeletService(ctx context.Context, dryRun bool) error {
	if dryRun {
		logger.Debugf("dry run enable and restart systemd unit %s", kubeletSystemdUnitName)
		return nil
	}

	// chmod 711
	files := []string{"kubelet-pre-start.sh", "kubelet", "kubeadm", "kubectl", "conntrack"}
	for _, f := range files {
		if err := os.Chmod(filepath.Join(KubeBinaryDir, f), 0711); err != nil {
			return err
		}
	}

	if err := systemctl.ReloadDeamon(ctx); err != nil {
		return err
	}
	logger.Debug("reload systemd daemon successfully")
	if err := systemctl.EnableUnit(ctx, kubeletSystemdUnitName); err != nil {
		return err
	}
	logger.Debugf("enable systemd unit %s successfully", kubeletSystemdUnitName)
	if err := systemctl.RestartUnit(ctx, kubeletSystemdUnitName); err != nil {
		return err
	}
	logger.Debugf("restart systemd unit %s successfully", kubeletSystemdUnitName)
	return nil
}

func (stepper *Package) disableKubeletService(ctx context.Context, dryRun bool) {
	if dryRun {
		logger.Debugf("dry run stop and disable systemd unit %s", kubeletSystemdUnitName)
		return
	}

	if err := systemctl.StopUnit(ctx, kubeletSystemdUnitName); err != nil {
		logger.Warnf("failed to stop systemd unit %s", kubeletSystemdUnitName, zap.Error(err))
	} else {
		logger.Debugf("stop systemd unit %s successfully", kubeletSystemdUnitName)
	}
	if err := systemctl.DisableUnit(ctx, kubeletSystemdUnitName); err != nil {
		logger.Warnf("failed to disable systemd unit %s", kubeletSystemdUnitName, zap.Error(err))
	} else {
		logger.Debugf("disable systemd unit %s successfully", kubeletSystemdUnitName)
	}
}

func (stepper KubeadmConfig) NewInstance() component.ObjectMeta {
	return &KubeadmConfig{}
}

func (stepper KubeadmConfig) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	v := component.GetExtraData(ctx)
	if v == nil {
		return nil, fmt.Errorf("no join command received")
	}

	logger.Debug("get join command", zap.ByteString("cmd", v))
	cmdStr := strings.ReplaceAll(string(v), "\\n", "")
	cmds := strings.Split(cmdStr, ",")
	if len(cmds) != 2 {
		return nil, fmt.Errorf("join command invalid")
	}

	apiVersion, err := stepper.matchClusterConfigAPIVersion()
	if err != nil {
		return nil, err
	}
	stepper.ClusterConfigAPIVersion = apiVersion
	stepper.FeatureGatesArg = renderFeatureGatesArg(stepper.FeatureGates)
	if stepper.Kubelet.RootDir == "" {
		stepper.Kubelet.RootDir = KubeletDefaultDataDir
	}
	agentIP, err := stepper.getAgentNodeIP()
	if err != nil {
		logger.Errorf("get node ip failed: %s", err.Error())
		return nil, err
	}
	// NodeIP is used for kubelet communication and api-server host ip
	stepper.Kubelet.NodeIP = agentIP
	// kubeadm join apiserver.cluster.local:6443 --token s9afr8.tsibqbmgddqku6xu --discovery-token-ca-cert-hash sha256:e34ec831f206237b38a1b29d46b5df599018c178959b874f6b14fe2438194f9d --control-plane --certificate-key 46518267766fc19772ecc334c13190f8131f1bf48a213538879f6427f74fe8e2
	// kubeadm join apiserver.cluster.local:6443 --token s9afr8.tsibqbmgddqku6xu --discovery-token-ca-cert-hash sha256:e34ec831f206237b38a1b29d46b5df599018c178959b874f6b14fe2438194f9d
	if stepper.IsControlPlane {
		masterJoinCmd := strings.Split(cmds[0], " ")
		if len(masterJoinCmd) < 10 {
			return nil, fmt.Errorf("master join command invalid")
		}
		stepper.BootstrapToken = masterJoinCmd[4]
		stepper.CACertHashes = masterJoinCmd[6]
		stepper.CertificateKey = masterJoinCmd[9]
		stepper.AdvertiseAddress = agentIP
	} else {
		workerJoinCmd := strings.Split(cmds[1], " ")
		if len(workerJoinCmd) < 6 {
			return nil, fmt.Errorf("worker join command invalid")
		}
		stepper.BootstrapToken = workerJoinCmd[4]
		stepper.CACertHashes = workerJoinCmd[6]
	}
	// check resolv-conf
	ok, err := isServiceActive("systemd-resolved")
	if err != nil {
		logger.Warnf("cannot determine if systemd-resolved is active: %v", err)
	}
	if ok {
		stepper.Kubelet.ResolvConf = KubeletSystemdResolverConfig
	} else {
		stepper.Kubelet.ResolvConf = KubeletDefaultResolvConf
	}

	if err := os.MkdirAll(ManifestDir, 0755); err != nil {
		return nil, err
	}
	manifestFile := filepath.Join(ManifestDir, "kubeadm-join.yaml")
	return v, fileutil.WriteFileWithContext(ctx, manifestFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644,
		stepper.renderJoin, opts.DryRun)
}

func (stepper KubeadmConfig) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	return nil, nil
}

func (stepper KubeadmConfig) Render(ctx context.Context, opts component.Options) error {
	apiVersion, err := stepper.matchClusterConfigAPIVersion()
	if err != nil {
		return err
	}
	stepper.ClusterConfigAPIVersion = apiVersion
	stepper.FeatureGatesArg = renderFeatureGatesArg(stepper.FeatureGates)
	stepper.Networking.Services.CIDRBlocks = []string{strings.Join(stepper.Networking.Services.CIDRBlocks, ",")}
	stepper.Networking.Pods.CIDRBlocks = []string{strings.Join(stepper.Networking.Pods.CIDRBlocks, ",")}

	if stepper.Kubelet.RootDir == "" {
		stepper.Kubelet.RootDir = KubeletDefaultDataDir
	}

	agentIP, err := stepper.getAgentNodeIP()
	if err != nil {
		logger.Errorf("get node ip failed: %s", err.Error())
		return err
	}
	stepper.Kubelet.NodeIP = agentIP

	if err := os.MkdirAll(ManifestDir, 0755); err != nil {
		return err
	}
	manifestFile := filepath.Join(ManifestDir, "kubeadm.yaml")
	return fileutil.WriteFileWithContext(ctx, manifestFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644,
		stepper.renderTo, opts.DryRun)
}

func (stepper *KubeadmConfig) renderTo(w io.Writer) error {
	// Derive the arg here as well so a directly constructed stepper (tests,
	// dry-run) renders the same config as the Render path.
	stepper.FeatureGatesArg = renderFeatureGatesArg(stepper.FeatureGates)
	at := tmplutil.New()
	_, err := at.RenderTo(w, kubeadmTemplate, stepper)
	return err
}

func (stepper *KubeadmConfig) renderJoin(w io.Writer) error {
	at := tmplutil.New()
	_, err := at.RenderTo(w, KubeadmJoinTemplate, stepper)
	return err
}

// TODO: use kubeadm migrate
// renderFeatureGatesArg renders the gates in a deterministic order so the
// rendered kubeadm config is stable across runs.
func renderFeatureGatesArg(gates map[string]bool) string {
	if len(gates) == 0 {
		return ""
	}
	keys := make([]string, 0, len(gates))
	for k := range gates {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, fmt.Sprintf("%s=%t", k, gates[k]))
	}
	return strings.Join(pairs, ",")
}

func (stepper *KubeadmConfig) matchClusterConfigAPIVersion() (string, error) {
	version := stepper.KubernetesVersion

	version = strings.ReplaceAll(version, "v", "")
	version = strings.ReplaceAll(version, ".", "")

	version = strings.Join(strings.Split(version, "")[0:3], "")
	ver, err := strconv.Atoi(version)
	if err != nil {
		return "", err
	}

	if ver < 118 {
		return "v1beta1", nil
	}

	if ver >= 118 && ver <= 121 {
		return "v1beta2", nil
	}
	if ver > 121 && ver <= 131 {
		return "v1beta3", nil
	}
	// +1.31.x version
	return "v1beta4", nil
}

func (stepper *KubeadmConfig) getAgentNodeIP() (string, error) {
	agentConfig, err := config.TryLoadFromDisk()
	if err != nil {
		return "", errors.WithMessage(err, "load agent config")
	}
	ip, err := netutil.GetDefaultIP(true, agentConfig.NodeIPDetect)
	if err != nil {
		return "", err
	}
	if ip.String() == "" {
		return "", fmt.Errorf("agent node ip is empty, adjust the node-ip-detect configuration")
	}
	return ip.String(), nil
}

func (stepper *ControlPlane) NewInstance() component.ObjectMeta {
	return &ControlPlane{}
}

func (stepper *ControlPlane) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	// 1. add kubeadm config render
	// 2. systemctl enable kubelet --now
	// 3. kubeadm init --config xxx --upload-certs
	// 4. remove kubeconfig to $HOME/.kube
	// 5. return kubeadm join command

	clearCmd := fmt.Sprintf("kubeadm reset -f && rm -rf %s", strutil.StringDefaultIfEmpty(EtcdDefaultDataDir, stepper.EtcdDataPath))
	_, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c", clearCmd)
	if err != nil {
		logger.Warnf("clean init node env error: %s", err.Error())
	}

	err = stepper.externalCa(filepath.Join(K8SDefaultConfigDir, "pki"), opts.DryRun)
	if err != nil {
		return nil, err
	}

	hosts, err := txeh.NewHostsDefault()
	if err != nil {
		return nil, err
	}
	agentConfig, err := config.TryLoadFromDisk()
	if err != nil {
		return nil, errors.WithMessage(err, "load agent config")
	}
	ipnet, err := netutil.GetDefaultIP(true, agentConfig.NodeIPDetect)
	if err != nil {
		return nil, err
	}
	// add apiserver domain name to /etc/hosts
	hosts.AddHost(ipnet.String(), stepper.APIServerDomainName)
	if err := hosts.Save(); err != nil {
		return nil, err
	}

	// before run 'kubeadm init', clean the processes 'kube-controller, kube-apiserver, kube-proxy, kube-scheduler, containerd-shim, etcd'
	pids, err := getProcessID(ctx, opts.DryRun)
	if err != nil {
		logger.Error("get process id error", zap.Error(err))
		return nil, err
	}

	if len(pids) > 0 {
		err = killProcess(ctx, opts.DryRun, pids)
		if err != nil {
			logger.Error("kill process error", zap.Error(err))
			return nil, err
		}
	}

	ec, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "kubeadm", "init", "--config", "/tmp/.k8s/kubeadm.yaml", "--upload-certs")
	if err != nil {
		logger.Error("run kubeadm init error", zap.Error(err))
		return nil, err
	}

	joinControlPlaneCMD := "dry run join control plane"
	joinWorkerCMD := "dry run join worker"
	if !opts.DryRun {
		joinControlPlaneCMD, joinWorkerCMD = extractJoinCommands(ec.StdOut())
		if err := generateKubeConfig(ctx); err != nil {
			return nil, err
		}
	}
	return []byte(fmt.Sprintf("%s,%s", joinControlPlaneCMD, joinWorkerCMD)), nil
}

func (stepper *ControlPlane) externalCa(directory string, dryRun bool) error {
	if stepper.ExternalCaCert == "" || stepper.ExternalCaKey == "" {
		return nil
	}
	cert, err := base64.StdEncoding.DecodeString(stepper.ExternalCaCert)
	if err != nil {
		return fmt.Errorf("decode external CA certificate: %w", err)
	}
	key, err := base64.StdEncoding.DecodeString(stepper.ExternalCaKey)
	if err != nil {
		return fmt.Errorf("decode external CA key: %w", err)
	}
	if dryRun {
		return nil
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return fmt.Errorf("create external CA directory: %w", err)
	}
	// Shell command arguments are recorded in Operation logs.
	// Write the private key directly and restrict the mode before replacing its contents.
	keyPath := filepath.Join(directory, "ca.key")
	f, err := os.OpenFile(keyPath, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("open external CA key: %w", err)
	}
	defer f.Close()
	if err := f.Chmod(0600); err != nil {
		return fmt.Errorf("secure external CA key: %w", err)
	}
	if err := f.Truncate(0); err != nil {
		return fmt.Errorf("truncate external CA key: %w", err)
	}
	if _, err := f.Write(key); err != nil {
		return fmt.Errorf("write external CA key: %w", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "ca.crt"), cert, 0644); err != nil {
		return fmt.Errorf("write external CA certificate: %w", err)
	}
	return nil
}

func getProcessID(ctx context.Context, dryRun bool) ([]string, error) {
	var (
		err error
		ec  *cmdutil.ExecCmd
	)
	pids := make([]string, 0)
	processes := []string{"kube-proxy", "kube-apiserver", "kube-controller", "kube-scheduler", "containerd-shim", "etcd"}

	for _, process := range processes {
		command := "ps -ef | grep " + process + " | grep -v grep | awk '{print $2}'"
		if strings.Contains(process, "etcd") {
			command = "ps -ef | grep -E \"[[:space:]]" + process +
				"([[:space:]]|$)\" | grep -v grep | grep -v \"/usr\" | awk '{print $2}'"
		}
		ec, err = cmdutil.RunCmdWithContext(ctx, dryRun, "/bin/bash", "-c", command)
		if err != nil {
			logger.Error("run ps -ef error", zap.Error(err))
			return pids, err
		}
		if ec.StdOut() != "" {
			p := strings.Split(ec.StdOut(), "\n")
			for i, v := range p {
				if v == "" {
					p = append(p[:i], p[i+1:]...)
				}
			}
			pids = append(pids, p...)
		}
	}

	return deduplicateProcessIDs(pids), nil
}

func deduplicateProcessIDs(pids []string) []string {
	result := make([]string, 0, len(pids))
	seen := make(map[string]struct{}, len(pids))
	for _, pid := range pids {
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		result = append(result, pid)
	}
	return result
}

func killProcess(ctx context.Context, dryRun bool, pids []string) error {
	for _, pid := range deduplicateProcessIDs(pids) {
		ec, err := cmdutil.RunCmdWithContext(ctx, dryRun, "kill", "-9", pid)
		if err != nil {
			// A process can exit between ps and kill. That is already the
			// desired state for cleanup, so do not fail the whole operation.
			if ec != nil && strings.Contains(ec.StdErr(), "No such process") {
				continue
			}
			logger.Error("kill the process error", zap.Error(err))
			return err
		}
	}
	return nil
}

func (stepper *ControlPlane) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	// just need deal with dynamic pv
	// 1.delete all pod
	// 2.delete all pv
	// 3.wait pv reclaim

	// get the namespace containing the pvc
	ec, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c",
		`kubectl get pvc -A  -o=custom-columns=NAMESPACE:.metadata.namespace`)
	if err != nil {
		logger.Warn("run 'kubectl get pvc' error", zap.Error(err))
	}
	// remove first line 'NAMESPACE'
	nsList := strings.Split(strings.Replace(ec.StdOut(), " ", "", -1), "\n")[1:]
	// removal of duplicates
	namespaces := make([]string, 0)
	tmpMap := make(map[string]interface{})
	for _, namespace := range nsList {
		// ignore kube-system namespace
		if namespace == "kube-system" || namespace == "" {
			continue
		}
		if _, ok := tmpMap[namespace]; !ok {
			namespaces = append(namespaces, namespace)
			tmpMap[namespace] = nil
		}
	}

	// delete pods and controllers
	_ = stepper.deletePodsAndCtls(ctx, opts, namespaces...)
	// delete pvcs
	_ = stepper.deletePVC(ctx, opts, namespaces...)
	_ = stepper.waitPVReclaim(ctx, opts)

	// clean the processes 'kube-controller, kube-apiserver, kube-proxy, kube-scheduler, containerd-shim, etcd'
	pids, err := getProcessID(ctx, opts.DryRun)
	if err != nil {
		logger.Error("get process id error", zap.Error(err))
		return nil, err
	}

	if len(pids) > 0 {
		err = killProcess(ctx, opts.DryRun, pids)
		if err != nil {
			logger.Error("kill process error", zap.Error(err))
			return nil, err
		}
	}
	return nil, nil
}

func (stepper *ControlPlane) deletePodsAndCtls(ctx context.Context, opts component.Options, namespaces ...string) error {
	for _, ns := range namespaces {
		// delete controller
		_, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c",
			fmt.Sprintf(`kubectl delete --force=true --all=true deploy,sts,ds,rc,rs,cronjob,job,pod -n %s`, ns))
		if err == nil {
			logger.Infof("resources under the %s namespace are being deleted", ns)
		}
	}

	for _, ns := range namespaces {
		if err := utils.RetryFunc(ctx, opts, 5*time.Second, "get-resources", func(ctx context.Context, opts component.Options) error {
			ec, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c",
				fmt.Sprintf(`kubectl get deploy,sts,ds,rc,rs,cronjob,job,pod -n %s`, ns))
			if err != nil {
				logger.Warnf("kubectl get error: %s", err.Error())
			}
			if ec != nil && ec.StdOut() == "" {
				return nil
			}
			return nil
		}); err != nil {
			return err
		}
	}
	logger.Info("clear pvc pod and controller finish!")
	return nil
}

func (stepper *ControlPlane) deletePVC(ctx context.Context, opts component.Options, namespaces ...string) error {
	for _, ns := range namespaces {
		_, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c",
			fmt.Sprintf(`kubectl delete --force=true --all=true pvc -n %s`, ns))
		if err == nil {
			logger.Infof("resources under the %s namespace are being deleted", ns)
		}
	}
	return nil
}

func (stepper *ControlPlane) waitPVReclaim(ctx context.Context, opts component.Options) error {
	// wait for provisioner reclaim all delete mode's pv
	if err := utils.RetryFunc(ctx, opts, 5*time.Second, "get-resources", func(ctx context.Context, opts component.Options) error {
		ec, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c",
			`kubectl get pv | awk {'print "pv",$1,"wait",$4'} | grep MODES -v | grep Delete`)
		if err != nil {
			logger.Warnf("kubectl get error: %s", err.Error())
		}
		if ec != nil {
			if ec.StdOut() == "" {
				return nil
			}
			return fmt.Errorf("wait for provisioner reclaim all delete mode's pv")
		}
		return nil
	}); err != nil {
		return err
	}
	logger.Info("all pv reclaimed!")
	return nil
}

func (stepper *ClusterNode) NewInstance() component.ObjectMeta {
	return &ClusterNode{}
}

func (stepper *ClusterNode) setRole(role string) {
	stepper.NodeRole = role
}

func (stepper *ClusterNode) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	// before join node, clean the processes 'kube-controller, kube-apiserver, kube-proxy, kube-scheduler, containerd-shim, etcd'
	pids, err := getProcessID(ctx, opts.DryRun)
	if err != nil {
		logger.Error("get process id error", zap.Error(err))
		return nil, err
	}

	if len(pids) > 0 {
		err = killProcess(ctx, opts.DryRun, pids)
		if err != nil {
			logger.Error("kill process error", zap.Error(err))
			return nil, err
		}
	}
	joincmd := []string{"kubeadm", "join", "--config", filepath.Join(ManifestDir, "kubeadm-join.yaml")}
	_, err = cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c", "modprobe br_netfilter && modprobe nf_conntrack")
	if err != nil {
		logger.Warnf("modprobe command error: %s", err.Error())
	}

	hosts, err := txeh.NewHostsDefault()
	if err != nil {
		return nil, err
	}
	if stepper.NodeRole == NodeRoleMaster {
		clearCmd := fmt.Sprintf("kubeadm reset -f && rm -rf %s && rm -rf %s",
			strutil.StringDefaultIfEmpty(EtcdDefaultDataDir, stepper.EtcdDataPath), K8SDefaultConfigDir)
		_, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c", clearCmd)
		if err != nil {
			logger.Warnf("clean init node env error: %s", err.Error())
		}
		// add apiserver domain name to /etc/hosts
		hosts.AddHost(stepper.JoinMasterIP, stepper.APIServerDomainName)
		if err := hosts.Save(); err != nil {
			return nil, err
		}
		_, err = cmdutil.RunCmdWithContext(ctx, opts.DryRun, joincmd[0], joincmd[1:]...)
		if err != nil {
			return nil, err
		}
		agentConfig, err := config.TryLoadFromDisk()
		if err != nil {
			return nil, errors.WithMessage(err, "load agent config")
		}
		ipnet, err := netutil.GetDefaultIP(true, agentConfig.NodeIPDetect)
		if err != nil {
			return nil, err
		}
		// add apiserver domain name to /etc/hosts
		hosts.AddHost(ipnet.String(), stepper.APIServerDomainName)
		if err := hosts.Save(); err != nil {
			return nil, err
		}

		// copy kubeconfig file
		if err := generateKubeConfig(ctx); err != nil {
			return nil, err
		}
	}
	if stepper.NodeRole == NodeRoleWorker {
		clearCmd := fmt.Sprintf("kubeadm reset -f && rm -rf %s", K8SDefaultConfigDir)
		_, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, "bash", "-c", clearCmd)
		if err != nil {
			logger.Warnf("clean init node env error: %s", err.Error())
		}
		hosts.AddHost(stepper.WorkerNodeVIP, stepper.APIServerDomainName)
		if len(stepper.Masters) == 1 {
			hosts.AddHost(stepper.JoinMasterIP, stepper.APIServerDomainName)
		}

		if err := hosts.Save(); err != nil {
			return nil, err
		}

		if len(stepper.Masters) > 1 && stepper.WorkerNodeVIP != "" {
			var rsList []ipvsutil.RealServer
			for _, ip := range stepper.Masters {
				dest := ipvsutil.RealServer{
					Address: ip,
					Port:    6443,
				}
				rsList = append(rsList, dest)
			}

			// TODO: refactor ipvs utils
			vs := ipvsutil.VirtualServer{
				Address:     stepper.WorkerNodeVIP,
				Port:        6443,
				RealServers: rsList,
			}
			err = ipvsutil.Clear(opts.DryRun)
			if err != nil {
				logger.Warnf("ipvs clear service error info: %v", err)
			}
			err = ipvsutil.CreateIPVS(&vs, opts.DryRun)
			if err != nil {
				return nil, err
			}
		}
		if _, err := cmdutil.RunCmdWithContext(ctx, opts.DryRun, joincmd[0], joincmd[1:]...); err != nil {
			return nil, err
		}

		if len(stepper.Masters) > 1 && stepper.WorkerNodeVIP != "" && !opts.DryRun {
			err = stepper.generatesIPSOCareStaticPod(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	return nil, nil
}

func (stepper *ClusterNode) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	return nil, fmt.Errorf("ClusterNode does not support uninstall")
}

func (stepper *ClusterNode) generatesIPSOCareStaticPod(ctx context.Context) error {
	if err := os.MkdirAll("/etc/kubernetes/manifests", 0755); err != nil {
		return err
	}
	manifestFile := filepath.Join("/etc/kubernetes/manifests", "kube-lvscare.yaml")
	return fileutil.WriteFileWithContext(ctx, manifestFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644,
		stepper.renderIPVSCarePod, false)
}

func (stepper *ClusterNode) renderIPVSCarePod(w io.Writer) error {
	_, err := tmplutil.New().RenderTo(w, lvscareV111, stepper)
	return err
}

func (stepper *Health) NewInstance() component.ObjectMeta {
	return &Health{}
}

func (stepper *Health) Install(ctx context.Context, opts component.Options) (b []byte, err error) {
	if stepper.Clientset, err = utils.BuildKubeClientset(DefaultKubeConfigPath); err != nil {
		return nil, fmt.Errorf("failed to create clientset: %v", err)
	}

	return nil, stepper.waitForReady(ctx, opts, 10*time.Second)
}

func (stepper *Health) waitForReady(ctx context.Context, opts component.Options, interval time.Duration) error {
	var lastErr error
	err := wait.PollImmediateUntilWithContext(ctx, interval, func(ctx context.Context) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		lastErr = stepper.allNodesReady(ctx, opts)
		if podErr := stepper.kubeSystemPodsReady(ctx, opts); podErr != nil {
			if lastErr == nil {
				lastErr = podErr
			} else {
				lastErr = fmt.Errorf("%v; %w", lastErr, podErr)
			}
		}
		if lastErr != nil {
			logger.Warnf("waiting for cluster health: %v", lastErr)
		}
		return lastErr == nil, nil
	})
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return fmt.Errorf("cluster health wait ended: %w; last observation: %v", err, lastErr)
	}
	return nil
}

func (*KubeConfigToken) NewInstance() component.ObjectMeta {
	return &KubeConfigToken{}
}

func (*KubeConfigToken) Install(ctx context.Context, _ component.Options) ([]byte, error) {
	clientset, err := utils.BuildKubeClientset(DefaultKubeConfigPath)
	if err != nil {
		return nil, fmt.Errorf("build kube clientset: %w", err)
	}
	return waitForKubeConfigToken(ctx, func(ctx context.Context) (*corev1.Secret, error) {
		return clientset.CoreV1().Secrets("kube-system").Get(ctx, "kc-server-secret", metav1.GetOptions{})
	})
}

func waitForKubeConfigToken(ctx context.Context, getSecret func(context.Context) (*corev1.Secret, error)) ([]byte, error) {
	var token []byte
	var tokenErr error
	err := wait.PollImmediateUntilWithContext(ctx, 500*time.Millisecond, func(ctx context.Context) (bool, error) {
		secret, err := getSecret(ctx)
		if err != nil {
			return false, fmt.Errorf("get kc-server ServiceAccount secret: %w", err)
		}
		// The token controller populates the existing Secret asynchronously.
		token, tokenErr = kubeConfigTokenFromSecret(secret)
		return tokenErr == nil, nil
	})
	if err != nil {
		if tokenErr != nil && ctx.Err() != nil {
			return nil, fmt.Errorf("wait for kc-server ServiceAccount token: %v: %w", tokenErr, ctx.Err())
		}
		return nil, err
	}
	return token, nil
}

func kubeConfigTokenFromSecret(secret *corev1.Secret) ([]byte, error) {
	if secret == nil {
		return nil, fmt.Errorf("kc-server ServiceAccount secret is nil")
	}
	token := secret.Data["token"]
	if len(token) == 0 {
		return nil, fmt.Errorf("kc-server ServiceAccount token is empty")
	}
	return token, nil
}

func (*KubeConfigToken) Uninstall(context.Context, component.Options) ([]byte, error) {
	return nil, fmt.Errorf("KubeConfigToken does not support uninstall")
}

func (stepper *Health) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	// clear ipvs
	if err := ipvsutil.Clear(opts.DryRun); err == nil {
		logger.Info("clear ipvs successfully")
	}
	return nil, nil
}

func (stepper *Health) allNodesReady(ctx context.Context, opts component.Options) (err error) {
	logger.Info("check status of all nodes in the cluster")
	nodes, err := stepper.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to get nodes: %v", err)
	}
	if len(nodes.Items) == 0 {
		return fmt.Errorf("no cluster nodes have registered")
	}
	for _, node := range nodes.Items {
		if !nodeReady(&node) {
			return fmt.Errorf("node %s is not ready", node.Name)
		}
	}

	logger.Info("all nodes in the cluster are ready")
	return
}

func (stepper *Health) kubeSystemPodsReady(ctx context.Context, opts component.Options) (err error) {
	logger.Info("check status of all Pods in kube-system namespace")
	pods, err := stepper.Clientset.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to get pods: %v", err)
	}
	if len(pods.Items) == 0 {
		return fmt.Errorf("no kube-system Pods have been created")
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded {
			continue
		}
		ready := false
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		if pod.Status.Phase == corev1.PodRunning && ready && pod.DeletionTimestamp == nil {
			continue
		}
		for _, status := range append(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses...) {
			if status.State.Waiting != nil {
				return fmt.Errorf("pod %s container %s image %s: %s", utils.NamespacedKey(pod.Namespace, pod.Name), status.Name, status.Image, status.State.Waiting.Reason)
			}
		}
		return fmt.Errorf("pod %s is not ready (phase %s)", utils.NamespacedKey(pod.Namespace, pod.Name), pod.Status.Phase)
	}

	logger.Info("all Pods in kube-system namespace are ready")
	return
}

func (*AddedNodesReady) NewInstance() component.ObjectMeta {
	return &AddedNodesReady{}
}

func (stepper *AddedNodesReady) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	if len(stepper.NodeNames) == 0 {
		return nil, fmt.Errorf("at least one added node is required")
	}
	clientset, err := utils.BuildKubeClientset(DefaultKubeConfigPath)
	if err != nil {
		return nil, fmt.Errorf("build kube clientset: %w", err)
	}
	return nil, utils.RetryFunc(
		ctx, opts, addedNodesReadyRetryInterval, "addedNodesReady",
		func(ctx context.Context, _ component.Options) error {
			for _, name := range stepper.NodeNames {
				node, err := clientset.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					return fmt.Errorf("get added node %q: %w", name, err)
				}
				if !nodeReady(node) {
					return fmt.Errorf("added node %q is not Ready", name)
				}
			}
			return nil
		},
	)
}

func (*AddedNodesReady) Uninstall(context.Context, component.Options) ([]byte, error) {
	return nil, fmt.Errorf("AddedNodesReady does not support uninstall")
}

func nodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func (stepper *Health) getRegisterServiceAccountCommands() ([]v1.Command, error) {
	commands := []v1.Command{
		{
			Type:         v1.CommandShell,
			ShellCommand: []string{"kubectl", "create", "sa", "kc-server", "-n", "kube-system"},
		},
		{
			Type:         v1.CommandShell,
			ShellCommand: []string{"kubectl", "create", "clusterrolebinding", "kc-server", "--clusterrole=cluster-admin", "--serviceaccount=kube-system:kc-server"},
		},
	}
	ver, err := strutil.StealKubernetesMajorVersionNumber(stepper.KubernetesVersion)
	if err != nil {
		return nil, err
	}
	// Kubernetes does not automatically create a secret for `ServiceAccount` after v1.24. You need to do so yourself.
	if ver >= 124 {
		secretJSON := `{"apiVersion":"v1","kind":"Secret","metadata":{"annotations":{"kubernetes.io/service-account.name":"kc-server"},"name":"kc-server-secret","namespace":"kube-system"},"type":"kubernetes.io/service-account-token"}`
		filePath := filepath.Join(ManifestDir, "kc-server-secret.json")
		createSecretCmd := fmt.Sprintf("echo '%s' > %s | kubectl create -f %s -n kube-system", secretJSON, filePath, filePath)
		// 1. create service-account-token secret
		// 2. patch service-account secrets
		patchCommand := []v1.Command{
			{
				Type:         v1.CommandShell,
				ShellCommand: []string{"bash", "-c", createSecretCmd},
			},
			{
				Type:         v1.CommandShell,
				ShellCommand: []string{"bash", "-c", `kubectl patch sa kc-server -n kube-system -p '{"secrets":[{"name":"kc-server-secret"}]}'`},
			},
		}
		commands = append(commands[:1], append(patchCommand, commands[1])...)
	}
	return commands, nil
}

func (stepper *Certification) NewInstance() component.ObjectMeta {
	return &Certification{}
}

func (stepper *Certification) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	return nil, nil
}

func (stepper *Certification) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	return nil, nil
}

func (stepper *Container) NewInstance() component.ObjectMeta {
	return &Container{}
}

func (stepper *Container) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	return nil, fmt.Errorf("Container does not support install")
}

func (stepper *Container) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	var err error
	switch stepper.CriType {
	case "containerd":
		err = deleteContainer("k8s.io")
		if err != nil {
			logger.Warnf("delete containerd container error: %s", err.Error())
		}
	case "docker":
		// Docker cleanup is intentionally skipped here because this step only removes containerd-managed containers.
	default:
		logger.Errorf("current cri type is '%s', '%s' is not supported clean", stepper.CriType, stepper.CriType)
	}
	return nil, err
}

func (stepper *Kubectl) NewInstance() component.ObjectMeta {
	return &Kubectl{}
}

func (stepper *Kubectl) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	return nil, fmt.Errorf("Kubectl does not support install")
}

func (stepper *Kubectl) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	// remove kubeconfig
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if err := os.RemoveAll(filepath.Join(home, KubeConfigDir)); err != nil {
		return nil, err
	}
	logger.Debug("remove kubeconfig successfully")
	return nil, nil
}

type KubectlTerminal struct {
	ImageRegistryAddr string
}

func (stepper *KubectlTerminal) NewInstance() component.ObjectMeta {
	return &KubectlTerminal{}
}

func (stepper *KubectlTerminal) renderTo(w io.Writer) error {
	at := tmplutil.New()
	_, err := at.RenderTo(w, KubectlPodTemplate, stepper)
	return err
}

func (stepper *KubectlTerminal) Render(ctx context.Context, opts component.Options) error {
	if err := os.MkdirAll(ManifestDir, 0755); err != nil {
		return err
	}
	manifestFile := filepath.Join(ManifestDir, "kc-kubectl.yaml")
	return fileutil.WriteFileWithContext(ctx, manifestFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644,
		stepper.renderTo, opts.DryRun)
}

func (stepper *SAN) NewInstance() component.ObjectMeta {
	return &SAN{}
}

func (stepper *SAN) Install(ctx context.Context, opts component.Options) ([]byte, error) {
	return nil, nil
}

func (stepper *SAN) Uninstall(ctx context.Context, opts component.Options) ([]byte, error) {
	return nil, nil
}

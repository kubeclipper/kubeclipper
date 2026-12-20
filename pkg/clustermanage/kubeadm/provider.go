/*
 *
 *  * Copyright 2024 KubeClipper Authors.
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

package kubeadm

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apimachineryErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	kuberuntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/rand"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	k8sversion "k8s.io/component-base/version"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	agentconfig "github.com/kubeclipper/kubeclipper/pkg/agent/config"
	"github.com/kubeclipper/kubeclipper/pkg/cli/config"
	cliutils "github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/clustermanage"
	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/bootstrap"
	deliveryregistry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	certutils "github.com/kubeclipper/kubeclipper/pkg/utils/certs"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
	tmplutil "github.com/kubeclipper/kubeclipper/pkg/utils/template"
)

func init() {
	clustermanage.RegisterProvider(&Kubeadm{})
}

const ProviderKubeadm = "kubeadm"

type Kubeadm struct {
	Operator  clustermanage.Operator
	Provider  v1.CloudProvider
	Config    Config
	Clientset kubernetes.Clientset
}

type KubeNode struct {
	ip   string
	cri  string
	arch string
}

// ClusterType get cluster type
func (r *Kubeadm) ClusterType() string {
	return ProviderKubeadm
}

// InitCloudProvider init cloud provider
func (r *Kubeadm) InitCloudProvider(operator clustermanage.Operator, provider v1.CloudProvider) (clustermanage.CloudProvider, error) {
	return NewKubeadm(operator, provider)
}

// GetKubeConfig get it by kc's own kubeadm method, without any processing here
func (r *Kubeadm) GetKubeConfig(ctx context.Context, clusterName string) (string, error) {
	return "", nil
}

// GetCertification get it by kc's own kubeadm method, without any processing here
func (r *Kubeadm) GetCertification(ctx context.Context, clusterName string) ([]v1.Certification, error) {
	return nil, nil
}

type Config struct {
	// APIEndpoint kubeadm apiServer address
	APIEndpoint string `json:"apiEndpoint,omitempty"`
	KubeConfig  string `json:"kubeConfig"`
	ClusterName string `json:"clusterName"`
}

func NewKubeadm(operator clustermanage.Operator, provider v1.CloudProvider) (clustermanage.CloudProvider, error) {
	conf, err := rawToConfig(provider.Config)
	if err != nil {
		return nil, err
	}
	r := Kubeadm{
		Operator: operator,
		Provider: provider,
		Config:   conf,
	}
	return &r, nil
}

// ToWrapper init wrapper param
func (r *Kubeadm) ToWrapper() (Wrapper, error) {
	var err error
	w := Wrapper{}
	w.KubeCli, err = NewKubeClient(r.Provider.Config)
	if err != nil {
		return w, err
	}
	w.ProviderName = r.Provider.Name
	w.APIEndpoint = r.Config.APIEndpoint
	w.KubeConfig = r.Config.KubeConfig
	w.Region = r.Provider.Region
	w.ClusterName = r.Config.ClusterName

	r.Clientset = *w.KubeCli

	return w, nil
}

// Sync keep cluster consistent in kc and kubeadm.
/*
1. client-go connect kube-apiServer
2. get cluster info
3. create or update kc cluster
*/
func (r *Kubeadm) Sync(ctx context.Context) error {
	log := logger.FromContext(ctx)
	log.Debugf("beginning sync provider %s", r.Provider.Name)

	w, err := r.ToWrapper()
	if err != nil {
		return err
	}
	// 1.get kubeadm cluster info
	clu, err := w.ClusterInfo()
	if err != nil {
		return err
	}

	err = r.patch(clu)
	if err != nil {
		return err
	}

	err = r.importClusterToKC(ctx, clu)
	if err != nil {
		return err
	}

	log.Debugf("sync provider %s successfully", r.Provider.Name)

	return nil
}

// Cleanup clean provider's all cluster & node in kc.
/*
1.list kc clusters
2.drain cluster's node
3.delete cluster
*/
func (r *Kubeadm) Cleanup(ctx context.Context) error {
	log := logger.FromContext(ctx)
	log.Debugf("beginning cleanup provider %s", r.Provider.Name)

	// 2. drain nodes first
	clu, err := r.Operator.ClusterLister.Get(r.Config.ClusterName)
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			logger.Debugf("get cluster result: %v", err)
			return nil
		}
		return errors.WithMessage(err, "get cluster failed")
	}
	nodes, err := r.listKCNode(clu.Name)
	if err != nil {
		return errors.WithMessagef(err, "load cluster %s's node", clu.Name)
	}
	log.Debugf("[cleanup] drain cluster %s's node count:%#v", clu.Name, len(nodes))

	for _, node := range nodes {
		log.Debugf("[cleanup] drain cluster %s's nodes:%v", clu.Name, node.Name)
		// origin node use deployConfig.ssh,others use provider.ssh
		if _, isOriginNode := node.Annotations[common.AnnotationOriginNode]; isOriginNode {
			delete(node.Labels, common.LabelNodeRole)
			_, err = r.Operator.NodeWriter.UpdateNode(ctx, node)
			if err != nil {
				log.Errorf("origin node(%s) update failed", node.Name)
				return err
			}
			continue
		}
		if err = r.drainAgent(node.Status.Ipv4DefaultIP, node.Name, r.ssh()); err != nil {
			return errors.WithMessagef(err, "drain cluster %s's node %s", clu.Name, node.Name)
		}
	}

	err = r.clusterAddon(ctx, v1.ActionUninstall)
	if err != nil {
		logger.Warnf("cluster addons %s failed: %v", v1.ActionInstall, err)
	}

	if err = r.Operator.ClusterWriter.DeleteCluster(ctx, clu.Name, clu.UID); err != nil {
		return errors.WithMessagef(err, "delete cluster  %s", clu.Name)
	}

	log.Debugf("cleanup provider %s successfully", r.Provider.Name)
	return nil
}

func rawToConfig(config kuberuntime.RawExtension) (Config, error) {
	var conf Config
	data, err := config.MarshalJSON()
	if err != nil {
		return conf, err
	}
	if err = json.Unmarshal(data, &conf); err != nil {
		return conf, err
	}
	return conf, nil
}

func (r *Kubeadm) importClusterToKC(ctx context.Context, clu *v1.Cluster) error {
	log := logger.FromContext(ctx)
	log.Debugf("beginning import provider %s's cluster [%s] to kc", r.Provider.Name, clu.Name)

	// when the node synchronization is complete, the nodeID will be replaced with the nodeIP
	err := r.syncNode(ctx, clu)
	if err != nil {
		return errors.WithMessagef(err, "sync cluster %s's node", clu.Name)
	}
	// then,import cluster
	oldClu, err := r.Operator.ClusterLister.Get(clu.Name)
	if err != nil {
		// create, if not exists
		if apimachineryErrors.IsNotFound(err) {
			if _, err = r.Operator.ClusterWriter.CreateCluster(context.TODO(), clu); err != nil {
				return errors.WithMessagef(err, "create cluster %s", clu.Name)
			}
			return nil
		}

		return errors.WithMessagef(err, "check cluster %s exits", clu.Name)
	}

	log.Debugf("create import provider %s's cluster [%v] successfully", r.Provider.Name, clu.Name)

	err = r.clusterAddon(ctx, v1.ActionInstall)
	if err != nil {
		logger.Debugf("cluster addon service create failed: %v", err)
	}
	// update,if exists
	// get resourceVersion for update
	clu.ObjectMeta.ResourceVersion = oldClu.ObjectMeta.ResourceVersion
	clu.Annotations[common.AnnotationDescription] = oldClu.Annotations[common.AnnotationDescription]
	if bp := oldClu.Labels[common.LabelBackupPoint]; bp != "" {
		clu.Labels[common.LabelBackupPoint] = bp
	}
	_, err = r.Operator.ClusterWriter.UpdateCluster(context.TODO(), clu)
	if err != nil {
		return errors.WithMessagef(err, "update cluster %s", clu.Name)
	}

	log.Debugf("update import provider %s's cluster [%v] successfully", r.Provider.Name, clu.Name)
	return nil
}

func (r *Kubeadm) ssh() *sshutils.SSH {
	ssh := &sshutils.SSH{
		User:              r.Provider.SSH.User,
		Port:              r.Provider.SSH.Port,
		ConnectionTimeout: nil,
	}
	if r.Provider.SSH.PrivateKey != "" {
		decodeString, _ := base64.StdEncoding.DecodeString(r.Provider.SSH.PrivateKey)
		ssh.PrivateKey = string(decodeString)
	}

	if r.Provider.SSH.Password != "" {
		decodeString, _ := base64.StdEncoding.DecodeString(r.Provider.SSH.Password)
		ssh.Password = string(decodeString)
	}

	if r.Provider.SSH.PrivateKeyPassword != "" {
		decodeString, _ := base64.StdEncoding.DecodeString(r.Provider.SSH.PrivateKeyPassword)
		ssh.PkPassword = string(decodeString)
	}

	return ssh
}

func (r *Kubeadm) listKCNode(clusterName string) ([]*v1.Node, error) {
	requirement, err := labels.NewRequirement(common.LabelClusterName, selection.Equals, []string{clusterName})
	if err != nil {
		return nil, err
	}
	return r.Operator.NodeLister.List(labels.NewSelector().Add(*requirement))
}

// syncNode keep cluster's node consistent in kc and kubeadm.
/*
1.list cluster's nodes
2.sync node
	if not exists, means it's a new node,we need deploy kc-agent to it.
	if node already exists,do nothing,but if add origin to kubeadm cluster,will match this case,we need check node's label.
3.delete legacy node from kc: in kc but not in kubeadm,it's a legacy node,we need delete it.
	not origin node,drain it
	origin node,just clean label&annotations to mark node free
*/
func (r *Kubeadm) syncNode(ctx context.Context, clu *v1.Cluster) error {
	// first import
	addNodes, delNodes, err := r.NodeDiff(clu)
	if err != nil {
		return err
	}

	for _, no := range addNodes {
		// deploy the kc-agent on the joining external node over SSH so it
		// registers with the platform; the node IP becomes the agent ID
		// (replaced by the reported node ID after the agent checks in)
		if err := r.deployKCAgent(ctx, no, clu.Labels[common.LabelTopologyRegion]); err != nil {
			return errors.WithMessagef(err, "node(%s) deploy kc-agent in kc", no.ID)
		}
	}
	for _, no := range delNodes {
		if _, isOriginNode := no.Annotations[common.AnnotationOriginNode]; isOriginNode {
			// mark to free
			if err = r.markToFree(ctx, no); err != nil {
				return errors.WithMessagef(err, "mark node to free")
			}
			logger.Infof("sync cluster %s's node,mark origin node %s to free,because not in rancher", clu.Name, no.Name)
			continue
		}
		err = r.drainAgent(no.Status.Ipv4DefaultIP, no.Name, r.ssh())
		if err != nil {
			return errors.WithMessagef(err, "node(%s) drain kc-agent in kc", no.Status.Ipv4DefaultIP)
		}
	}

	for i := range clu.Masters {
		r.replaceIDToIP(&clu.Masters[i])
	}
	for i := range clu.Workers {
		r.replaceIDToIP(&clu.Workers[i])
	}

	logger.Debugf("sync cluster %s's node successfully", clu.Name)
	return nil
}

func (r *Kubeadm) markToFree(ctx context.Context, node *v1.Node) error {
	delete(node.Labels, common.LabelNodeRole)
	delete(node.Labels, common.LabelClusterName)
	delete(node.Annotations, common.AnnotationProviderNodeID)
	delete(node.Annotations, common.AnnotationOriginNode)
	_, err := r.Operator.NodeWriter.UpdateNode(ctx, node)
	return err
}

// deployKCAgent installs the kc-agent on the joining external cluster node via
// SSH so the node registers with the platform and the import can proceed
// (restores the pre-migration behavior, adapted to the v2 delivery: the agent
// binary comes from the package registry and the agent authenticates with a
// CA-signed agent certificate instead of NATS client certs).
func (r *Kubeadm) deployKCAgent(ctx context.Context, node *v1.WorkerNode, region string) error {
	ip := node.ID
	node.ID = uuid.New().String()
	log := logger.FromContext(ctx)
	log.Debugf("beginning deploy kc agent to node agent:%s ip:%s", node.ID, ip)

	deployConfig, err := r.getDeployConfig()
	if err != nil {
		return errors.WithMessage(err, "getDeployConfig")
	}

	originalID, originalRegion, active := r.agentStatus(ip)
	if originalID != "" {
		// keep the existing agent identity instead of minting a new one
		node.ID = originalID
	}
	no, nodeErr := r.Operator.NodeLister.Get(originalID)
	if nodeErr != nil && !apimachineryErrors.IsNotFound(nodeErr) {
		return nodeErr
	}
	if active && no != nil && no.Labels[common.LabelTopologyRegion] == originalRegion {
		// agent already running and registered in the same region; only the
		// deploy-config agent list may need updating
		if !deployConfig.Agents.Exists(ip) {
			meta := options.Metadata{Region: region, AgentID: node.ID}
			if err = r.updateDeployConfigAgents(ip, &meta, "add"); err != nil {
				logger.Errorf("add agent ip to deploy config failed: %v", err)
				return err
			}
		}
		return nil
	}

	// 1. install the agent binary for the running server's version tag
	registryConfig, err := deliveryregistry.Resolve(deployConfig.PackageRegistry)
	if err != nil {
		return errors.WithMessage(err, "resolve package registry config")
	}
	if err := bootstrap.InstallBootstrapAssetsFromRegistry(ctx, bootstrap.BootstrapInstallOptions{
		Registry:       deployConfig.PackageRegistry,
		Arch:           bootstrap.RuntimeArch(),
		Version:        k8sversion.Get().GitVersion,
		SSH:            r.ssh(),
		Hosts:          []string{ip},
		NeedAgent:      false,
		RegistryConfig: registryConfig,
		RemoteTempDir:  deployConfig.TempDir,
	}); err != nil {
		return errors.WithMessage(err, "install bootstrap agent from registry")
	}

	// 2. sign the agent certificate with the platform CA on this server node
	// and send ca.crt/agent.crt/agent.key to the node
	if err := r.sendAgentCerts(ip, node.ID); err != nil {
		return err
	}

	// 3. write the agent config + systemd unit and start the agent
	agentConfig, err := deployConfig.GetKcAgentConfigTemplateContent(options.Metadata{Region: region, AgentID: node.ID})
	if err != nil {
		return errors.WithMessage(err, "GetKcAgentConfigTemplateContent")
	}
	cmdList := []string{
		sshutils.WrapEcho(config.KcAgentService, "/usr/lib/systemd/system/kc-agent.service"),
		"mkdir -pv /etc/kubeclipper-agent",
		sshutils.WrapEcho(agentConfig, "/etc/kubeclipper-agent/kubeclipper-agent.yaml"),
		"systemctl daemon-reload && systemctl enable kc-agent && systemctl restart kc-agent",
	}
	for _, cmd := range cmdList {
		ret, err := sshutils.SSHCmdWithSudo(r.ssh(), ip, cmd)
		if err != nil {
			return errors.WithMessagef(err, "run %s cmd", cmd)
		}
		if err = ret.Error(); err != nil {
			return errors.WithMessage(err, ret.String())
		}
	}

	// 4. record the agent in the deploy-config agent list
	if !deployConfig.Agents.Exists(ip) {
		meta := options.Metadata{Region: region}
		if err = r.updateDeployConfigAgents(ip, &meta, "add"); err != nil {
			logger.Errorf("add agent ip to deploy config failed: %v", err)
			return err
		}
	}

	log.Debugf("deploy kc agent to node agent:%s ip:%s successfully", node.ID, ip)
	return nil
}

// sendAgentCerts signs an agent client certificate for the node with the
// platform CA (read from this server node's PKI directory) and copies the
// chain to the node's agent config directory.
func (r *Kubeadm) sendAgentCerts(ip, agentID string) error {
	caPath := filepath.Join(options.DefaultKcServerConfigPath, options.DefaultCaPath)
	sources, err := signAgentCerts(caPath, ip, agentID)
	if err != nil {
		return err
	}
	destination := filepath.Join(options.DefaultKcAgentConfigPath, options.DefaultAgentPKIPath)
	for _, source := range sources {
		if err := cliutils.SendPackageV2WithTempDir(r.ssh(), source, []string{ip}, destination, nil, nil, r.deployTempDir()); err != nil {
			return err
		}
	}
	return nil
}

func signAgentCerts(caPath, ip, agentID string) ([]string, error) {
	caConfig := certutils.Config{Path: caPath, BaseName: options.Ca, CommonName: options.Ca}
	caCert, caKey, err := certutils.LoadCaCertAndKeyFromDisk(caConfig)
	if err != nil {
		return nil, fmt.Errorf("load KubeClipper CA: %w", err)
	}
	altNames := certutils.AltNames{DNSNames: map[string]string{agentID: agentID}, IPs: map[string]net.IP{}}
	if parsed := net.ParseIP(ip); parsed != nil {
		altNames.IPs[parsed.String()] = parsed
	}
	certConfig := certutils.Config{
		Path: filepath.Join(caPath, "agents", agentID), BaseName: "agent",
		CAName: options.Ca, CommonName: "system:kc-agent:" + agentID, Organization: []string{"system:kc-agents"},
		Year: 100, AltNames: altNames, Usages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	cert, key, err := certutils.NewCaCertAndKeyFromRoot(certConfig, caCert, caKey)
	if err != nil {
		return nil, err
	}
	if err := certutils.WriteCertAndKey(certConfig.Path, certConfig.BaseName, cert, key); err != nil {
		return nil, err
	}
	return []string{
		filepath.Join(caPath, options.Ca+".crt"),
		filepath.Join(certConfig.Path, "agent.crt"),
		filepath.Join(certConfig.Path, "agent.key"),
	}, nil
}

func (r *Kubeadm) deployTempDir() string {
	deployConfig, err := r.getDeployConfig()
	if err != nil || strings.TrimSpace(deployConfig.TempDir) == "" {
		return config.DefaultPkgPath
	}
	return deployConfig.TempDir
}

// drainAgent remote kc-agent for node,and delete node from kc-server
func (r *Kubeadm) drainAgent(nodeIP, agentID string, ssh *sshutils.SSH) error {
	// 1. remove agent
	cmdList := []string{
		"systemctl disable kc-agent --now || true", // 	// disable agent service
		"rm -rf /usr/local/bin/kubeclipper-agent /etc/kubeclipper-agent /usr/lib/systemd/system/kc-agent.service ", // remove agent files
	}

	for _, cmd := range cmdList {
		ret, err := sshutils.SSHCmdWithSudo(ssh, nodeIP, cmd)
		if err != nil {
			return errors.WithMessagef(err, "run cmd %s on %s failed", cmd, nodeIP)
		}
		if err = ret.Error(); err != nil {
			return errors.WithMessage(err, ret.String())
		}
	}

	// 2. delete from etcd
	err := r.Operator.NodeWriter.DeleteNode(context.TODO(), agentID)
	if err != nil {
		return errors.WithMessagef(err, "delete node %s failed", agentID)
	}

	// 1.download kc-agent binary from kc-server & get certs from configmap.
	deployConfig, err := r.getDeployConfig()
	if err != nil {
		return errors.WithMessage(err, "getDeployConfig")
	}

	// Gate on the IP key: deploy-config entries written before the AgentID
	// was recorded (or entries whose ID is unknown here) must still be
	// removable, otherwise the orphan entry leaks into upgrade plans.
	if deployConfig.Agents.Exists(nodeIP) {
		err = r.updateDeployConfigAgents(nodeIP, nil, "del")
		if err != nil {
			logger.Errorf("add agent ip to deploy config failed: %v", err)
			return err
		}
	}

	return nil
}

func (r *Kubeadm) getDeployConfig() (*options.DeployConfig, error) {
	configMap, err := r.Operator.ConfigmapLister.Get("deploy-config")
	if err != nil {
		return nil, err
	}

	var c options.DeployConfig
	err = yaml.Unmarshal([]byte(configMap.Data["DeployConfig"]), &c)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// PreCheck precheck import-cluster
func (r *Kubeadm) PreCheck(ctx context.Context) (bool, error) {
	clu, err := r.Operator.ClusterReader.GetCluster(ctx, r.Config.ClusterName)
	if err != nil && !apimachineryErrors.IsNotFound(err) {
		return false, err
	}
	if clu != nil {
		return false, fmt.Errorf("cluster %s already exists", clu.Name)
	}

	providers, err := r.Operator.CloudProviderReader.ListCloudProviders(ctx, &query.Query{})
	if err != nil {
		return false, err
	}
	for _, prov := range providers.Items {
		if prov.Type != ProviderKubeadm {
			continue
		}
		if strings.Contains(prov.Config.String(), r.Config.ClusterName) {
			return false, fmt.Errorf("cluster name %s already exists", r.Config.ClusterName)
		}
		if strings.Contains(prov.Config.String(), r.Config.APIEndpoint) &&
			strings.Contains(prov.Config.String(), r.Config.KubeConfig) {
			return false, fmt.Errorf("cluster %s already exists", r.Config.ClusterName)
		}
	}
	cli, err := NewKubeClient(r.Provider.Config)
	if err != nil {
		return false, err
	}
	_, err = cli.ServerVersion()
	if err != nil {
		return false, err
	}
	return true, nil
}

// NodeDiff Comparison of prior and subsequent cluster nodes
func (r *Kubeadm) NodeDiff(clu *v1.Cluster) (addNodes []*v1.WorkerNode, delNodes []*v1.Node, err error) {
	oldNodes, err := r.listKCNode(clu.Name)
	if err != nil {
		return nil, nil, errors.WithMessagef(err, "list cluster %s's node in kc", clu.Name)
	}
	newNodes := make([]*v1.WorkerNode, 0)
	for i := range clu.Masters {
		newNodes = append(newNodes, &clu.Masters[i])
	}
	for i := range clu.Workers {
		newNodes = append(newNodes, &clu.Workers[i])
	}

	newNodeMap := make(map[string]*v1.WorkerNode)
	oldNodeMap := make(map[string]*v1.Node)
	delNodeMap := make(map[string]struct{})

	for i := range newNodes {
		newNodeMap[newNodes[i].ID] = newNodes[i]
	}
	for i := range oldNodes {
		oldNodeMap[oldNodes[i].Status.Ipv4DefaultIP] = oldNodes[i]
	}

	for k, v := range newNodeMap {
		if _, ok := oldNodeMap[k]; !ok {
			addNodes = append(addNodes, v)
		}
	}

	for k, v := range oldNodeMap {
		if _, ok := newNodeMap[k]; !ok {
			delNodes = append(delNodes, v)
			delNodeMap[v.Status.Ipv4DefaultIP] = struct{}{}
		}
	}

	return
}

func (r *Kubeadm) agentStatus(ip string) (id, region string, active bool) {
	// check if kc-agent is running
	ret, err := sshutils.SSHCmdWithSudo(r.ssh(), ip,
		"systemctl --all --type service | grep kc-agent | grep running | wc -l")
	if err != nil {
		logger.Warnf("check node %s failed: %s", ip, err.Error())
		return "", "", false
	}
	if ret.StdoutToString("") == "0" {
		logger.Debugf("kc-agent service not exist on %s", ip)
		return "", "", false
	}

	ret, err = sshutils.SSHCmdWithSudo(r.ssh(), ip,
		"cat /etc/kubeclipper-agent/kubeclipper-agent.yaml")
	if err != nil {
		logger.Warnf("check node %s failed: %s", ip, err.Error())
		return "", "", true
	}

	agentConf, err := agentconfig.LoadFromBytes([]byte(ret.Stdout))
	if err != nil {
		logger.Warnf("node(%s) agent agentConf unmarshal failed: %s", ip, err.Error())
		return "", "", true
	}

	return agentConf.AgentID, agentConf.Metadata.Region, true
}

func (r *Kubeadm) updateDeployConfigAgents(ip string, meta *options.Metadata, action string) error {
	deploy, err := r.Operator.ConfigmapLister.Get(constatns.DeployConfigConfigMapName)
	if err != nil {
		return fmt.Errorf("get deploy config failed: %v", err)
	}
	confString := deploy.Data[constatns.DeployConfigConfigMapKey]
	deployConfig := &options.DeployConfig{}
	err = yaml.Unmarshal([]byte(confString), deployConfig)
	if err != nil {
		return fmt.Errorf("deploy-config unmarshal failed: %v", err)
	}

	switch action {
	case "add":
		deployConfig.Agents.Add(ip, *meta)
	case "del":
		deployConfig.Agents.DeleteByIP(ip)
	}

	dcData, err := yaml.Marshal(deployConfig)
	if err != nil {
		return fmt.Errorf("deploy config marshal failed: %v", err)
	}
	deploy.Data[constatns.DeployConfigConfigMapKey] = string(dcData)
	_, err = r.Operator.ConfigmapWriter.UpdateConfigMap(context.TODO(), deploy)
	return err
}

func (r *Kubeadm) replaceIDToIP(no *v1.WorkerNode) {
	address := net.ParseIP(no.ID)
	if address != nil {
		remoteID, _, _ := r.agentStatus(no.ID)
		if remoteID != "" {
			no.ID = remoteID
		}
	}
}

func (r *Kubeadm) clusterAddon(ctx context.Context, action v1.StepAction) error {
	err := r.clusterServiceAccount(ctx, action)
	if err != nil {
		// the failure to delete the service account due to an exception is tolerated, so ignore this error
		logger.Debugf("%s the cluster %s's service accounts failed: %v", action, r.Config.ClusterName, err)
		return err
	}

	masters, err := listMaster(ctx, &r.Clientset)
	if err != nil {
		return fmt.Errorf("list cluster(%s) master node failed: %v", r.Config.ClusterName, err)
	}
	for _, master := range masters {
		err = r.kubectlTerminal(ctx, master, action)
		if err != nil {
			// the failure to delete the service account due to an exception is tolerated, so ignore this error
			logger.Debugf("%s the cluster %s's kubectl terminal service failed: %v", action, r.Config.ClusterName, err)
		}
	}

	return nil
}

const providerOwnerAnnotation = "kubeclipper.io/cloudprovider-uid"

func (r *Kubeadm) clusterServiceAccount(ctx context.Context, action v1.StepAction) error {
	w, err := r.ToWrapper()
	if err != nil {
		return err
	}
	return syncProviderServiceAccount(ctx, w.KubeCli, string(r.Provider.UID), action)
}

func syncProviderServiceAccount(ctx context.Context, client kubernetes.Interface, owner string, action v1.StepAction) error {
	if owner == "" {
		return fmt.Errorf("provider UID is required for cluster resource ownership")
	}
	if action == v1.ActionUninstall {
		return deleteProviderAccess(ctx, client, owner, "kc-server", "kc-server")
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name: "kc-server", Annotations: map[string]string{providerOwnerAnnotation: owner},
	}}
	kcSa, err := client.CoreV1().ServiceAccounts("kube-system").Create(ctx, sa, metav1.CreateOptions{})
	if apimachineryErrors.IsAlreadyExists(err) {
		kcSa, err = client.CoreV1().ServiceAccounts("kube-system").Get(ctx, sa.Name, metav1.GetOptions{})
	}
	if err != nil {
		return err
	}
	// Existing credentials can belong to the source platform. Never mutate
	// their secrets or claim them as resources of the importing provider.
	if kcSa.Annotations[providerOwnerAnnotation] == owner && len(kcSa.Secrets) == 0 {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("kc-server-secret-%s", rand.String(4)),
				Annotations: map[string]string{
					"kubernetes.io/service-account.name": sa.Name,
					providerOwnerAnnotation:              owner,
				},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "ServiceAccount", Name: kcSa.Name, UID: kcSa.UID}},
			},
			Type: corev1.SecretTypeServiceAccountToken,
		}
		created, createErr := client.CoreV1().Secrets("kube-system").Create(ctx, secret, metav1.CreateOptions{})
		if createErr != nil {
			return createErr
		}
		kcSa.Secrets = []corev1.ObjectReference{{Name: created.Name, Namespace: "kube-system"}}
		if _, err = client.CoreV1().ServiceAccounts("kube-system").Update(ctx, kcSa, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}
	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "kc-server", Annotations: map[string]string{providerOwnerAnnotation: owner}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "kc-server", Namespace: "kube-system"}},
	}
	_, err = client.RbacV1().ClusterRoleBindings().Create(ctx, crb, metav1.CreateOptions{})
	if apimachineryErrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func deleteProviderAccess(ctx context.Context, client kubernetes.Interface, owner, saName, bindingName string) error {
	sa, err := client.CoreV1().ServiceAccounts("kube-system").Get(ctx, saName, metav1.GetOptions{})
	if err != nil && !apimachineryErrors.IsNotFound(err) {
		return err
	}
	if err == nil && sa.Annotations[providerOwnerAnnotation] == owner {
		if err = client.CoreV1().ServiceAccounts("kube-system").Delete(ctx, saName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &sa.UID}}); err != nil && !apimachineryErrors.IsNotFound(err) {
			return err
		}
	}
	binding, err := client.RbacV1().ClusterRoleBindings().Get(ctx, bindingName, metav1.GetOptions{})
	if err != nil && !apimachineryErrors.IsNotFound(err) {
		return err
	}
	if err == nil && binding.Annotations[providerOwnerAnnotation] == owner {
		if err = client.RbacV1().ClusterRoleBindings().Delete(ctx, bindingName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &binding.UID}}); err != nil && !apimachineryErrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (r *Kubeadm) kubectlTerminal(ctx context.Context, _ KubeNode, action v1.StepAction) error {
	owner := string(r.Provider.UID)
	if owner == "" {
		return fmt.Errorf("provider UID is required for terminal resource ownership")
	}
	if action == v1.ActionUninstall {
		return deleteProviderTerminal(ctx, &r.Clientset, owner)
	}
	dep, err := r.Clientset.AppsV1().Deployments("kube-system").Get(ctx, "kc-kubectl", metav1.GetOptions{})
	if err != nil && !apimachineryErrors.IsNotFound(err) {
		return err
	}
	if err == nil && (dep.Annotations[providerOwnerAnnotation] != owner || dep.Status.AvailableReplicas >= 1) {
		return nil
	}
	cluster, err := r.Operator.ClusterReader.GetCluster(ctx, r.Config.ClusterName)
	if err != nil {
		return err
	}
	if cluster.ResolvedImageRegistry == "" {
		return fmt.Errorf("kubectl terminal extension requires cluster imageRegistry; image tarball loading has been removed")
	}
	manifest, err := tmplutil.New().Render(k8s.KubectlPodTemplate, k8s.KubectlTerminal{ImageRegistryAddr: cluster.ResolvedImageRegistry})
	if err != nil {
		return err
	}
	return createProviderTerminal(ctx, &r.Clientset, owner, manifest)
}

func createProviderTerminal(ctx context.Context, client kubernetes.Interface, owner, manifest string) error {
	decoder := yamlutil.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var object map[string]interface{}
		if err := decoder.Decode(&object); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if len(object) == 0 {
			continue
		}
		data, err := json.Marshal(object)
		if err != nil {
			return err
		}
		annotations := map[string]string{providerOwnerAnnotation: owner}
		switch object["kind"] {
		case "ServiceAccount":
			var sa corev1.ServiceAccount
			if err = json.Unmarshal(data, &sa); err != nil {
				return err
			}
			sa.Annotations = annotations
			_, err = client.CoreV1().ServiceAccounts("kube-system").Create(ctx, &sa, metav1.CreateOptions{})
		case "ClusterRoleBinding":
			var binding rbacv1.ClusterRoleBinding
			if err = json.Unmarshal(data, &binding); err != nil {
				return err
			}
			binding.Annotations = annotations
			_, err = client.RbacV1().ClusterRoleBindings().Create(ctx, &binding, metav1.CreateOptions{})
		case "Deployment":
			var deployment appsv1.Deployment
			if err = json.Unmarshal(data, &deployment); err != nil {
				return err
			}
			deployment.Annotations = annotations
			_, err = client.AppsV1().Deployments("kube-system").Create(ctx, &deployment, metav1.CreateOptions{})
		default:
			return fmt.Errorf("unsupported kubectl terminal resource kind %v", object["kind"])
		}
		if err != nil && !apimachineryErrors.IsAlreadyExists(err) {
			return err
		}
	}
}

func deleteProviderTerminal(ctx context.Context, client kubernetes.Interface, owner string) error {
	dep, err := client.AppsV1().Deployments("kube-system").Get(ctx, "kc-kubectl", metav1.GetOptions{})
	if err != nil && !apimachineryErrors.IsNotFound(err) {
		return err
	}
	if err == nil && dep.Annotations[providerOwnerAnnotation] == owner {
		if err = client.AppsV1().Deployments("kube-system").Delete(ctx, dep.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &dep.UID}}); err != nil && !apimachineryErrors.IsNotFound(err) {
			return err
		}
	}
	return deleteProviderAccess(ctx, client, owner, "kc-kubectl", "kc-kubectl-rolebind")
}

const (
	unknownValue = "unknown"
)

func (r *Kubeadm) patch(clu *v1.Cluster) error {
	err := r.patchCRI(clu)
	if err != nil {
		logger.Warnf("patch kubelet failed: %v", err)
		return err
	}
	err = r.patchKubelet(clu)
	if err != nil {
		logger.Warnf("patch kubelet failed: %v", err)
		clu.Kubelet.RootDir = unknownValue
	}
	err = r.patchCNI(clu)
	if err != nil {
		logger.Warnf("patch cni failed: %v", err)
		clu.CNI.Type = unknownValue
		clu.CNI.Namespace = unknownValue
	}

	return nil
}

func (r *Kubeadm) patchCRI(clu *v1.Cluster) error {
	// Only containerd clusters exist since the Docker CRI entry was removed;
	// no runtime-type specific patching is needed.
	return nil
}

func (r *Kubeadm) patchKubelet(clu *v1.Cluster) error {
	rootDirPrx := "--root-dir="
	res, err := sshutils.SSHCmdWithSudo(r.ssh(), clu.Masters[0].ID, fmt.Sprintf(`cat /var/lib/kubelet/kubeadm-flags.env | grep -e %s`, rootDirPrx))
	if err != nil {
		return err
	}
	if err = res.Error(); err != nil && res.Stderr != "" {
		return err
	}
	out := res.StdoutToString("")
	if out == "" {
		clu.Kubelet.RootDir = "/var/lib/kubelet"
		return nil
	}
	out = strings.ReplaceAll(out, "KUBELET_KUBEADM_ARGS=", "")
	out = strings.ReplaceAll(out, `"`, "")
	arr := strings.Split(out, " ")
	for _, val := range arr {
		if strings.Contains(val, rootDirPrx) {
			clu.Kubelet.RootDir = strings.ReplaceAll(val, rootDirPrx, "")
			break
		}
	}
	return nil
}

// cluster multi cni is not supported at this time
func (r *Kubeadm) patchCNI(clu *v1.Cluster) error {
	// The file naming of cni usually starts with ".conflist".
	// The following is an example of a calico file "/etc/cni/net.d/10-calico.conflist"
	filePrx := ".conflist"
	cmd := fmt.Sprintf(`ls /etc/cni/net.d | grep %s`, filePrx)
	res, err := sshutils.SSHCmdWithSudo(r.ssh(), clu.Masters[0].ID, cmd)
	if err != nil {
		return err
	}
	if err = res.Error(); err != nil && res.Stderr != "" {
		return err
	}

	if res.StdoutToString("") == "" {
		return nil
	}
	// 10-calico.conflist
	out := res.Stdout
	out = strings.Split(out, "\n")[0]
	out = strings.Split(out, filePrx)[0]
	out = strings.Split(out, "-")[1]
	clu.CNI.Type = out

	pods, err := r.Clientset.CoreV1().Pods("").List(context.TODO(), metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, po := range pods.Items {
		if strings.Contains(po.Name, clu.CNI.Type) {
			clu.CNI.Namespace = po.Namespace
			break
		}
	}

	return nil
}

func listMaster(ctx context.Context, cli *kubernetes.Clientset) ([]KubeNode, error) {
	nodeList, err := cli.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	knodeList := make([]KubeNode, 0)
	for _, node := range nodeList.Items {
		if _, ok := node.Labels["node-role.kubernetes.io/worker"]; ok {
			continue
		}

		ip := ""
		for _, addr := range node.Status.Addresses {
			if string(addr.Type) == "InternalIP" {
				ip = addr.Address
			}
		}

		// containerRuntimeVersion: docker://20.10.20
		cri := strings.ReplaceAll(node.Status.NodeInfo.ContainerRuntimeVersion, " ", "")
		cri = strings.Split(cri, ":")[0]
		knode := KubeNode{
			ip:   ip,
			cri:  cri,
			arch: node.Status.NodeInfo.Architecture,
		}
		knodeList = append(knodeList, knode)
	}

	return knodeList, nil
}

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

package create

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/kubeclipper/kubeclipper/pkg/constatns"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	"github.com/kubeclipper/kubeclipper/pkg/utils/autodetection"
	"github.com/kubeclipper/kubeclipper/pkg/utils/netutil"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"

	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"

	"github.com/kubeclipper/kubeclipper/pkg/utils/sliceutil"

	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
)

const (
	annotationValTrue      = "true"
	clusterLongDescription = `
  Validate the cluster configuration on the server, then submit the cluster for creation.`
	createClusterExample = `
  # Create cluster using the platform default image registry.
  kcctl create cluster --name demo --master 192.168.10.123


  # Create cluster with taint manage
  kcctl create cluster --name demo --master 192.168.10.123 --untaint-master

  # Create cluster with worker.
  kcctl create cluster --name demo --master 192.168.10.123 --worker 192.168.10.124

  # Create cluster with cri registry.
  kcctl create cluster --name demo --master 192.168.10.123 --worker 192.168.10.124 --cri-registry myregistry

  Please read 'kcctl create cluster -h' get more create cluster flags.`
)

const CalicoNetModeDescription = `
The following sections describe the available calico network modes.

1. BGP
Using the pod network in BGP mode, the pod network can be easily connected to the physical network with the best 
performance. It is suitable for bare metal environments and network environments that support the BGP protocol.

2. Overlay-IPIP-All
A pod network in overlay mode using IP-in-IP technology, suitable for environments where all underlying platforms support IPIP.

3. Overlay-IPIP-Cross-Subnet
Use the overlay mode pod network of IP-in-IP technology when communicating on different network segments, host routing 
when communicating on the same network segment, suitable for bare metal environments with complex network environments.

4. Overlay-Vxlan-All
The overlay mode pod network using vxlan technology is suitable for almost all platforms but the performance is reduced.

5. Overlay-Vxlan-Cross-Subnet
Use the overlay mode pod network of vxlan technology when communicating on different network segments, and host routing 
when communicating on the same network segment, suitable for bare metal environments with complex network environments.
`

const IPDetectDescription = `
When Calico is used for routing, each node must be configured with an IPv4 address and/or an IPv6 address that 
will beused to route between nodes. To eliminate node specific IP address configuration, the calico/node container
can be configuredto autodetect these IP addresses. In many systems, there might be multiple physical interfaces on
a host, or possibly multipleIP addresses configured on a physical interface. In these cases, there are multiple
addresses to choose from and so autodetectionof the correct address can be tricky.

The IP autodetection methods are provided to improve the selection of the correct address, by limiting the 
selection basedon suitable criteria for your deployment.

The following sections describe the available IP autodetection methods.

1. first-found
The first-found option enumerates all interface IP addresses and returns the first valid IP address 
(based on IP versionand type of address) on the first valid interface. 
Certain known “local” interfaces are omitted, such as the docker bridge.The order that both the interfaces 
and the IPaddresses are listed is system dependent.

This is the default detection method. 
However, since this method only makes a very simplified guess,it is recommended to either configure the node with
a specific IP address,or to use one of the other detection methods.

2. interface=INTERFACE-REGEX
The interface method uses the supplied interface regular expression to enumerate matching interfaces and to 
return thefirst IP address on the first matching interface. 
The order that both the interfaces and the IP addresses are listed is system dependent.

Example with valid IP address on interface eth0, eth1, eth2 etc.:
interface=eth.*

3. can-reach=DESTINATION
The can-reach method uses your local routing to determine which IP address will be used to reach the supplied
destination.Both IP addresses and domain names may be used.

Example using IP addresses:
IP_AUTODETECTION_METHOD=can-reach=8.8.8.8
IP6_AUTODETECTION_METHOD=can-reach=2001:4860:4860::8888

Example using domain names:
IP_AUTODETECTION_METHOD=can-reach=www.google.com
IP6_AUTODETECTION_METHOD=can-reach=www.google.com`

type CreateClusterOptions struct {
	DryRun                  bool
	AcceptPreflightWarnings bool
	componentMetadata       *kc.ComponentMeta
	BaseOptions
	Masters                          []string
	Workers                          []string
	UntaintMaster                    bool
	ImageRegistry                    string
	CRIRegistries                    []string
	CRI                              string
	CRIVersion                       string
	K8sVersion                       string
	CNI                              string
	CNIVersion                       string
	Name                             string
	createdByIP                      bool
	CertSans                         []string
	ExternalIP                       string
	ExternalDomain                   string
	ExternalPort                     string
	ExternalDomainPort               string
	CaCertFile                       string
	CaKeyFile                        string
	DNSDomain                        string
	CalicoNetMode                    string
	IPv4AutoDetection                string
	ServiceSubnet                    string
	PodSubnet                        string
	KubeadmInitIgnorePreflightErrors string // kubeadm init --ignore-preflight-errors
	OnlyInstallKubernetesComp        bool
	FeatureGatesString               []string
	FeatureGates                     map[string]bool
}

var (
	allowedCRI = sets.NewString("containerd")
	allowedCNI = sets.NewString("calico")
)

func NewCreateClusterOptions(streams options.IOStreams) *CreateClusterOptions {
	return &CreateClusterOptions{
		BaseOptions: BaseOptions{
			PrintFlags: printer.NewPrintFlags(),
			CliOpts:    options.NewCliOptions(),
			IOStreams:  streams,
		},
		UntaintMaster:     false,
		CRI:               "containerd",
		CNI:               "calico",
		createdByIP:       false,
		DNSDomain:         "cluster.local",
		CalicoNetMode:     "Overlay-Vxlan-All",
		IPv4AutoDetection: autodetection.MethodFirst,
		ServiceSubnet:     "10.96.0.0/12",
		PodSubnet:         "172.25.0.0/16",
		FeatureGates:      map[string]bool{},
	}
}

func NewCmdCreateCluster(streams options.IOStreams) *cobra.Command {
	o := NewCreateClusterOptions(streams)
	cmd := &cobra.Command{
		Use:                   "cluster (--name) <name> (-m|--master) <id or ip> [(--cri <containerd>)] [(--cni <calico> | <others> )] [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "create kubeclipper cluster resource",
		Long:                  clusterLongDescription,
		Example:               createClusterExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.PrintFlags.Validate(); err != nil {
				return err
			}
			if err := o.Complete(o.CliOpts); err != nil {
				return err
			}
			if err := o.PreRun(); err != nil {
				return err
			}
			if err := o.ValidateArgs(cmd); err != nil {
				return err
			}
			return o.RunCreate()
		},
	}
	cmd.Flags().BoolVar(&o.DryRun, "dry-run", false, "show the OCI artifact plan and node checks without creating the cluster")
	cmd.Flags().BoolVar(&o.AcceptPreflightWarnings, "accept-preflight-warnings", false,
		"allow cluster creation when node preflight reports only warnings")
	cmd.Flags().StringVar(&o.Name, "name", "", "k8s cluster name")
	cmd.Flags().StringSliceVarP(&o.Masters, "master", "m", o.Masters, "k8s master node id or ip")
	cmd.Flags().StringSliceVar(&o.Workers, "worker", o.Workers, "k8s worker node id or ip")
	cmd.Flags().BoolVar(&o.UntaintMaster, "untaint-master", o.UntaintMaster, "untaint master node after cluster create")
	cmd.Flags().StringVar(
		&o.ImageRegistry, "image-registry", o.ImageRegistry,
		"Registry resource for Kubernetes, Calico and other component images (defaults to the platform registry)")
	cmd.Flags().StringSliceVar(&o.CRIRegistries, "cri-registry", o.CRIRegistries, "specify internal cri registry name to add registry config to containerd,run command [kcctl get registry] to show internal cri registry")
	cmd.Flags().StringVar(&o.CRI, "cri", o.CRI, "k8s cri type, containerd")
	cmd.Flags().StringVar(&o.CRIVersion, "cri-version", o.CRIVersion, "k8s cri version")
	cmd.Flags().StringVar(&o.K8sVersion, "k8s-version", o.K8sVersion, "k8s version")
	cmd.Flags().StringVar(&o.CNI, "cni", o.CNI, "k8s cni type, calico or others")
	cmd.Flags().StringVar(&o.CNIVersion, "cni-version", o.CNIVersion, "k8s cni version")
	cmd.Flags().StringSliceVar(&o.CertSans, "cert-sans", o.CertSans, "k8s cluster certificate signing ipList or domainList")
	cmd.Flags().StringVar(&o.ExternalIP, "external-ip", o.ExternalIP, "k8s apiserver external ip")
	cmd.Flags().StringVar(&o.ExternalDomain, "external-domain", o.ExternalDomain, "k8s apiserver external domain")
	cmd.Flags().StringVar(&o.ExternalPort, "external-port", o.ExternalPort, "k8s apiserver external port (1-65535)")
	cmd.Flags().StringVar(&o.ExternalDomainPort, "external-domain-port", o.ExternalDomainPort, "k8s apiserver external domain port (1-65535)")
	cmd.Flags().StringVar(&o.CaCertFile, "ca-cert", o.CaCertFile, "k8s external root-ca cert file")
	cmd.Flags().StringVar(&o.CaKeyFile, "ca-key", o.CaKeyFile, "k8s external root-ca key file")
	cmd.Flags().StringVar(&o.DNSDomain, "cluster-dns-domain", o.DNSDomain, "k8s cluster domain")
	cmd.Flags().StringVar(&o.IPv4AutoDetection, "calico.ipv4-auto-detection", o.IPv4AutoDetection, fmt.Sprintf("node ipv4 auto detection. \n%s", IPDetectDescription))
	cmd.Flags().StringVar(&o.CalicoNetMode, "calico.net-mode", o.CalicoNetMode, "calico network mode, support [BGP|Overlay-IPIP-All|Overlay-IPIP-Cross-Subnet|Overlay-Vxlan-All|Overlay-Vxlan-Cross-Subnet] now. \n"+CalicoNetModeDescription)
	cmd.Flags().StringVar(&o.ServiceSubnet, "service-subnet", o.ServiceSubnet, "serviceSubnet is the subnet used by Kubernetes Services. Defaults to '10.96.0.0/12'")
	cmd.Flags().StringVar(&o.PodSubnet, "pod-subnet", o.PodSubnet, "podSubnet is the subnet used by Pods. Defaults to '172.25.0.0/16'")
	cmd.Flags().StringVar(&o.KubeadmInitIgnorePreflightErrors, "kubeadm-init-ignore-preflight-errors", o.KubeadmInitIgnorePreflightErrors, "A list of checks whose errors will be shown as warnings. Example: 'IsPrivilegedUser,Swap'. Value 'all' ignores errors from all checks.,kubeadm init --ignore-preflight-errors=xxx")
	cmd.Flags().BoolVar(&o.OnlyInstallKubernetesComp, "only-install-kubernetes-component", o.OnlyInstallKubernetesComp, "only install kubernetes component, not install cni")
	cmd.Flags().StringSliceVar(&o.FeatureGatesString, "feature-gates", o.FeatureGatesString, "k8s feature gates, format as: --feature-gates=xxx=true|false")
	o.CliOpts.AddFlags(cmd.Flags())
	o.PrintFlags.AddFlags(cmd)

	utils.CheckErr(cmd.RegisterFlagCompletionFunc("master", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listNode(toComplete, append(o.Masters, o.Workers...)), cobra.ShellCompDirectiveNoFileComp
	}))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("worker", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listNode(toComplete, append(o.Masters, o.Workers...)), cobra.ShellCompDirectiveNoFileComp
	}))
	imageRegistryCompletion := func(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listImageRegistry(toComplete), cobra.ShellCompDirectiveNoFileComp
	}
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("image-registry", imageRegistryCompletion))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("cri", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return allowedCRI.List(), cobra.ShellCompDirectiveNoFileComp
	}))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("cni", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return allowedCNI.List(), cobra.ShellCompDirectiveNoFileComp
	}))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("cri-version", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listCRI(toComplete), cobra.ShellCompDirectiveNoFileComp
	}))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("cni-version", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listCNI(toComplete), cobra.ShellCompDirectiveNoFileComp
	}))
	utils.CheckErr(cmd.RegisterFlagCompletionFunc("k8s-version", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return o.listK8s(toComplete), cobra.ShellCompDirectiveNoFileComp
	}))

	utils.CheckErr(cmd.MarkFlagRequired("name"))
	utils.CheckErr(cmd.MarkFlagRequired("master"))
	return cmd
}

func (l *CreateClusterOptions) Complete(opts *options.CliOptions) error {
	if err := opts.Complete(); err != nil {
		return err
	}
	c, err := kc.FromConfig(opts.ToRawConfig())
	if err != nil {
		return err
	}
	l.Client = c
	return nil
}

func (l *CreateClusterOptions) PreRun() error {
	if l.K8sVersion == "" {
		k8s := l.componentVersions("k8s", "")
		if len(k8s) == 0 {
			return errors.New("no valid k8s-version")
		}
		l.K8sVersion = k8s[0]
		for _, version := range k8s[1:] {
			if order, ok := deliveryapis.CompareVersions(version, l.K8sVersion); ok && order > 0 {
				l.K8sVersion = version
			}
		}
		logger.Infof("use default k8s version %s", l.K8sVersion)
	}
	// The delivery policy pairs every Kubernetes version with the component
	// versions it allows. Defaults must come from that pairing, otherwise the
	// first published component version (belonging to another Kubernetes
	// rule) is sent and the server rejects the combination.
	var metas *kc.ComponentMeta
	if l.CRIVersion == "" || l.CNIVersion == "" {
		metas = l.componentMeta()
	}
	if l.CRIVersion == "" {
		versions := policySlotVersions(metas, l.K8sVersion, "cri", l.CRI)
		if len(versions) == 0 {
			// No rule covers this Kubernetes version: fall back to the first
			// published version; the server answers with a readable 400.
			versions = l.listCRI("")
		}
		if len(versions) == 0 {
			return errors.New("no valid cri-version")
		}
		l.CRIVersion = versions[0]
		logger.Infof("use default %s version %s", l.CRI, l.CRIVersion)
	}
	if l.CNIVersion == "" {
		versions := policySlotVersions(metas, l.K8sVersion, "cni", l.CNI)
		if len(versions) == 0 {
			versions = l.listCNI("")
		}
		if len(versions) == 0 {
			return errors.New("no valid cni-version")
		}
		l.CNIVersion = versions[0]
		logger.Infof("use default %s version %s", l.CNI, l.CNIVersion)
	}
	return nil
}

func (l *CreateClusterOptions) componentMeta() *kc.ComponentMeta {
	if l.componentMetadata != nil {
		return l.componentMetadata
	}
	metas, err := l.Client.GetComponentMeta(context.TODO(), l.metaQuery())
	if err != nil {
		logger.Errorf("get component meta failed: %s. please check .kc/config", err)
		return nil
	}
	l.componentMetadata = metas
	return metas
}

func (l *CreateClusterOptions) metaQuery() url.Values { return nil }

// policySlotVersions returns the versions of the given slot component that
// the delivery policy allows for the Kubernetes version, policy defaults
// first. Returns nil when no rule covers the version or the meta is missing.
func policySlotVersions(metas *kc.ComponentMeta, k8sVersion, slot, componentName string) []string {
	if metas == nil {
		return nil
	}
	defaults := sets.NewString()
	others := sets.NewString()
	for _, rule := range metas.Rules {
		if version, _ := rule["version"].(string); version != k8sVersion {
			continue
		}
		control, _ := rule["version_control"].(map[string]interface{})
		entries, _ := control[slot].([]interface{})
		for _, raw := range entries {
			entry, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := entry["name"].(string)
			ver, _ := entry["version"].(string)
			if name != componentName || ver == "" {
				continue
			}
			if isDefault, _ := entry["default"].(bool); isDefault {
				defaults.Insert(ver)
				continue
			}
			others.Insert(ver)
		}
	}
	if defaults.Len() == 0 && others.Len() == 0 {
		return nil
	}
	return append(defaults.List(), others.List()...)
}

func (l *CreateClusterOptions) ValidateArgs(cmd *cobra.Command) error {
	if !allowedCRI.Has(l.CRI) {
		if l.CRI == "docker" {
			return utils.UsageErrorf(cmd, "Docker CRI is not supported, use containerd (the Docker CRI entry was removed; dockershim has no supported Kubernetes release)")
		}
		return utils.UsageErrorf(cmd, "unsupported cri,support %v now", allowedCRI.List())
	}
	if !allowedCNI.Has(l.CNI) {
		return utils.UsageErrorf(cmd, "unsupported cni,support %v now", allowedCNI.List())
	}
	if len(l.Masters)%2 == 0 {
		return utils.UsageErrorf(cmd, "master node must be odd")
	}
	if l.CalicoNetMode != "" && !sliceutil.HasString([]string{
		"BGP", "Overlay-IPIP-All", "Overlay-IPIP-Cross-Subnet", "Overlay-Vxlan-All", "Overlay-Vxlan-Cross-Subnet",
	}, l.CalicoNetMode) {
		return utils.UsageErrorf(cmd, "unsupported calico net mode, support [BGP|Overlay-IPIP-All|Overlay-IPIP-Cross-Subnet|Overlay-Vxlan-All|Overlay-Vxlan-Cross-Subnet] now")
	}
	if l.IPv4AutoDetection != "" && !autodetection.CheckCalicoMethod(l.IPv4AutoDetection) {
		return utils.UsageErrorf(cmd, "unsupported ip detect method, support [first-found,interface=xxx,can-reach=xxx] now")
	}
	if l.Name == "" {
		return utils.UsageErrorf(cmd, "cluster name must be specified")
	}
	k8sVersions := l.listK8s("")
	if !sliceutil.HasString(k8sVersions, l.K8sVersion) {
		if missing := l.missingPackagesMessage(); missing != "" {
			return utils.UsageErrorf(cmd, "k8s version %s unavailable, %s", l.K8sVersion, missing)
		}
		return utils.UsageErrorf(cmd, "unsupported k8s version,support %v now", k8sVersions)
	}
	criVersions := l.listCRI("")
	if !sliceutil.HasString(criVersions, l.CRIVersion) {
		return utils.UsageErrorf(cmd, "unsupported cri version,support %v now", criVersions)
	}
	cniVersions := l.listCNI("")
	if !sliceutil.HasString(cniVersions, l.CNIVersion) {
		return utils.UsageErrorf(cmd, "unsupported cni version,support %v now", cniVersions)
	}
	// R6/R7 found overlapping pod/service CIDRs were accepted pre-creation
	// and left the cluster stuck in Installing; reject them here.
	if err := netutil.ValidateSubnetOverlap([]string{l.PodSubnet}, []string{l.ServiceSubnet}); err != nil {
		return utils.UsageErrorf(cmd, "%v", err)
	}

	if l.ImageRegistry == "" {
		meta := l.componentMeta()
		if meta == nil || meta.DefaultImageRegistry == "" {
			return utils.UsageErrorf(cmd, "platform default image registry is not configured; specify --image-registry")
		}
		l.ImageRegistry = meta.DefaultImageRegistry
	}
	criRegistries := l.listCRIRegistry()

	if l.ImageRegistry != "" && !sliceutil.HasString(criRegistries, l.ImageRegistry) {
		return utils.UsageErrorf(cmd, "image registry [%s] not found,has %v now,use [kcctl get registry] to show", l.ImageRegistry, criRegistries)
	}
	for _, registry := range l.CRIRegistries {
		if !sliceutil.HasString(criRegistries, registry) {
			return utils.UsageErrorf(cmd, "cri registry [%s] not found,has %v now,use [kcctl get registry] to show", registry, criRegistries)
		}
	}

	nodes := make([]string, 0)
	nodes = append(nodes, l.Masters...)
	nodes = append(nodes, l.Workers...)
	pre := net.ParseIP(nodes[0])
	for i := 1; i < len(nodes); i++ {
		cur := net.ParseIP(nodes[i])
		if pre == nil && cur != nil || pre != nil && cur == nil {
			return errors.New("only enter id or ip")
		}
		pre = cur
	}
	if pre != nil {
		l.createdByIP = true
	}

	// check is masters and workers conflict
	if hasConflict(l.Masters, l.Workers) {
		return errors.New("master and worker conflict")
	}

	if l.CaCertFile != "" || l.CaKeyFile != "" {
		caCert, err := os.ReadFile(l.CaCertFile)
		if err != nil {
			return err
		}
		caKey, err := os.ReadFile(l.CaKeyFile)
		if err != nil {
			return err
		}

		l.CaCertFile = base64.StdEncoding.EncodeToString(caCert)
		l.CaKeyFile = base64.StdEncoding.EncodeToString(caKey)
	}

	for _, fg := range l.FeatureGatesString {
		if strings.Contains(fg, "=") {
			arr := strings.Split(fg, "=")
			if len(arr) != 2 {
				continue
			}
			k := strings.TrimSpace(arr[0])
			v := strings.TrimSpace(arr[1])
			boolValue, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("invalid value %v for feature-gate key: %s, use true|false instead", v, k)
			}
			l.FeatureGates[k] = boolValue
		}
	}

	// validate external IP
	if l.ExternalIP != "" {
		if !netutil.IsValidIP(l.ExternalIP) {
			return utils.UsageErrorf(cmd, "invalid external IP: %s", l.ExternalIP)
		}
	}

	// validate external domain
	if l.ExternalDomain != "" {
		if err := netutil.IsValidDomain(l.ExternalDomain); err != nil {
			return utils.UsageErrorf(cmd, "invalid external domain: %s: %s", l.ExternalDomain, err)
		}
	}

	// validate external port
	if l.ExternalPort != "" {
		if err := netutil.IsValidPortStr(l.ExternalPort); err != nil {
			return utils.UsageErrorf(cmd, "invalid external port: %s", err)
		}
	}

	// validate external domain port
	if l.ExternalDomainPort != "" {
		if err := netutil.IsValidPortStr(l.ExternalDomainPort); err != nil {
			return utils.UsageErrorf(cmd, "invalid external domain port: %s", err)
		}
	}

	return nil
}

func (l *CreateClusterOptions) RunCreate() error {
	if err := l.transformNodeIP(); err != nil {
		return err
	}
	c := l.newCluster()
	ctx := context.TODO()
	preview, err := l.Client.PreflightCluster(ctx, c)
	if err != nil {
		return fmt.Errorf("cluster preflight failed: %w", err)
	}
	if preview.Confirmation == nil || !v1.ValidPreflightConfirmation(preview.Confirmation.HeaderValue()) {
		return fmt.Errorf("server did not return a supported preflight confirmation; check server version")
	}
	if preview.Preflight == nil {
		return fmt.Errorf("server did not return a node preflight report")
	}
	plan, err := deliveryapis.DecodeResolvedArtifactPlan(preview.Status.PackagePlan)
	if err != nil {
		return err
	}
	report := preflightPrinter{Preflight: *preview.Preflight, PackagePlan: plan}
	if l.PrintFlags.Format() == "table" {
		if printErr := printClusterPreflight(l.Out, plan); printErr != nil {
			return printErr
		}
		if printErr := l.PrintFlags.Print(report, l.Out); printErr != nil {
			return printErr
		}
	} else if l.DryRun {
		return l.PrintFlags.Print(report, l.Out)
	}
	if l.DryRun {
		return nil
	}
	if !preview.Preflight.AllowsCreate(l.AcceptPreflightWarnings) {
		if preview.Preflight.Status == v1.PreflightWarning {
			return fmt.Errorf("node preflight warnings require --accept-preflight-warnings")
		}
		return fmt.Errorf("node preflight %s; run with --dry-run to see the node report", preview.Preflight.Status)
	}
	resp, err := l.Client.CreateClusterWithPreflightWarnings(ctx, c, l.AcceptPreflightWarnings, preview.Confirmation)
	if err != nil {
		var preflightErr *kc.ClusterPreflightError
		if errors.As(err, &preflightErr) && preflightErr.Code == 409 && preflightErr.Confirmation != nil {
			updated, decodeErr := deliveryapis.DecodeResolvedArtifactPlan(preflightErr.PackagePlan)
			if decodeErr != nil {
				return errors.Join(err, decodeErr)
			}
			if l.PrintFlags.Format() == "table" {
				if printErr := printClusterPreflight(l.Out, updated); printErr != nil {
					return errors.Join(err, printErr)
				}
			}
			if printErr := l.PrintFlags.Print(preflightPrinter{Preflight: preflightErr.Report, PackagePlan: updated}, l.Out); printErr != nil {
				return errors.Join(err, printErr)
			}
			return fmt.Errorf("%w; plan %s -> %s, warnings %s -> %s; review and rerun kcctl", err, preview.Confirmation.PlanDigest, preflightErr.Confirmation.PlanDigest, preview.Confirmation.WarningDigest, preflightErr.Confirmation.WarningDigest)
		}
		if errors.As(err, &preflightErr) && l.PrintFlags.Format() == "table" {
			if printErr := l.PrintFlags.Print(preflightPrinter{Preflight: preflightErr.Report}, l.Out); printErr != nil {
				return errors.Join(err, printErr)
			}
		}
		return err
	}
	if err := l.PrintFlags.Print(resp, l.IOStreams.Out); err != nil {
		return err
	}
	if l.PrintFlags.Format() == "table" {
		_, err = fmt.Fprintf(l.Out, "cluster %s creation requested; view progress with: kcctl operation list --cluster %s\n", l.Name, l.Name)
	}
	return err
}

func printClusterPreflight(out io.Writer, plan *deliveryapis.ResolvedArtifactPlan) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "OCI artifact plan")
	if plan != nil && len(plan.Components) > 0 {
		fmt.Fprintln(w, "COMPONENT\tVERSION\tARCH")
		for _, component := range plan.Components {
			arch := component.Arch
			if arch == "" {
				arch = plan.Arch
			}
			fmt.Fprintf(w, "%s\t%s\t%s\n", component.Name, component.Version, arch)
		}
	}
	fmt.Fprintln(w)
	return w.Flush()
}

func (l *CreateClusterOptions) transformNodeIP() error {
	if !l.createdByIP {
		return nil
	}
	q := query.New()
	nodes, err := l.Client.ListNodes(context.TODO(), kc.Queries(*q))
	if err != nil {
		return err
	}
	trans := make(map[string]string)
	for _, item := range nodes.Items {
		trans[item.Status.Ipv4DefaultIP] = item.Name
	}
	var (
		i  string
		ok bool
	)
	master := make([]string, 0)
	worker := make([]string, 0)
	for _, m := range l.Masters {
		if i, ok = trans[m]; !ok {
			return fmt.Errorf("node %s does not exist", m)
		}
		master = append(master, i)
	}
	for _, w := range l.Workers {
		if i, ok = trans[w]; !ok {
			return fmt.Errorf("node %s does not exist", w)
		}
		worker = append(worker, i)
	}
	l.Masters = master
	l.Workers = worker
	return nil
}

func (l *CreateClusterOptions) newCluster() *v1.Cluster {
	var annotations = map[string]string{}

	if l.OnlyInstallKubernetesComp {
		annotations[common.AnnotationOnlyInstallKubernetesComp] = annotationValTrue
	}

	if l.KubeadmInitIgnorePreflightErrors != "" {
		annotations[common.AnnotationOnlyIgnorePreflightErrors] = l.KubeadmInitIgnorePreflightErrors
	}

	if l.ServiceSubnet == "" {
		l.ServiceSubnet = constatns.ClusterServiceSubnet
	}
	if l.PodSubnet == "" {
		l.PodSubnet = constatns.ClusterPodSubnet
	}
	c := &v1.Cluster{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Cluster",
			APIVersion: "core.kubeclipper.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        l.Name,
			Annotations: annotations,
			Labels:      make(map[string]string),
		},

		Masters:           nil,
		Workers:           nil,
		KubernetesVersion: l.K8sVersion,
		CertSANs:          l.CertSans,
		ExternalCaCert:    l.CaCertFile,
		ExternalCaKey:     l.CaKeyFile,
		ImageRegistry:     l.ImageRegistry,
		ContainerRuntime:  v1.ContainerRuntime{},
		Networking: v1.Networking{
			IPFamily:      v1.IPFamilyIPv4,
			Services:      v1.NetworkRanges{CIDRBlocks: []string{l.ServiceSubnet}},
			Pods:          v1.NetworkRanges{CIDRBlocks: []string{l.PodSubnet}},
			DNSDomain:     l.DNSDomain,
			ProxyMode:     "ipvs",
			WorkerNodeVip: "169.254.169.100",
		},

		KubeProxy: v1.KubeProxy{},
		Etcd:      v1.Etcd{},
		CNI: v1.CNI{
			Type:    l.CNI,
			Version: l.CNIVersion,
			Calico: &v1.Calico{
				IPv4AutoDetection: l.IPv4AutoDetection,
				IPv6AutoDetection: "first-found",
				Mode:              l.CalicoNetMode,
				IPManger:          true,
				MTU:               1440,
			},
		},
		FeatureGates: l.FeatureGates,

		Status: v1.ClusterStatus{},
	}

	if l.ExternalIP != "" {
		c.Labels[common.LabelExternalIP] = l.ExternalIP
	}
	if l.ExternalDomain != "" {
		c.Labels[common.LabelExternalDomain] = l.ExternalDomain
	}
	if l.ExternalPort != "" {
		c.Labels[common.LabelExternalPort] = l.ExternalPort
	}
	if l.ExternalDomainPort != "" {
		c.Labels[common.LabelExternalDomainPort] = l.ExternalDomainPort
	}

	masters := make([]v1.WorkerNode, 0)
	for _, n := range l.Masters {
		if l.UntaintMaster {
			masters = append(masters, v1.WorkerNode{
				ID:     n,
				Labels: nil,
				Taints: nil,
			})
		} else {
			masters = append(masters, v1.WorkerNode{
				ID:     n,
				Labels: nil,
				Taints: []v1.Taint{
					{
						// kubeadm already applies the control-plane taint;
						// re-applying it here is idempotent and keeps the
						// node tainted for workloads. The legacy master taint
						// must NOT be added: modern kubeadm-rendered addons
						// (coredns) tolerate control-plane only, so a
						// single-master cluster would deadlock at the health
						// check with both taints present (R21).
						Key:    "node-role.kubernetes.io/control-plane",
						Value:  "",
						Effect: v1.TaintEffectNoSchedule,
					},
				},
			})
		}
	}
	workers := make([]v1.WorkerNode, 0)
	for _, n := range l.Workers {
		workers = append(workers, v1.WorkerNode{
			ID:     n,
			Labels: nil,
			Taints: nil,
		})
	}
	c.Masters = masters
	c.Workers = workers
	var criRegistry []v1.CRIRegistry
	for _, registry := range l.CRIRegistries {
		r := registry
		criRegistry = append(criRegistry, v1.CRIRegistry{
			RegistryRef: &r,
		})
	}

	switch l.CRI {
	case "containerd":
		c.ContainerRuntime = v1.ContainerRuntime{
			Type:       v1.CRIContainerd,
			Version:    l.CRIVersion,
			Registries: criRegistry,
		}
	default:
		// Unreachable through ValidateArgs (the gate above rejects
		// unsupported CRI types first); kept as a hard stop so future
		// callers cannot silently build a non-containerd cluster object.
		panic(fmt.Sprintf("unsupported cri %q passed the validation gate", l.CRI))
	}
	return c
}

func (l *CreateClusterOptions) listCRI(toComplete string) []string {
	utils.CheckErr(l.Complete(l.CliOpts))

	if !allowedCRI.Has(l.CRI) {
		logger.V(2).Infof("unsupported cri %s,support %s now", l.CRI, allowedCRI)
		return nil
	}
	return l.componentVersions(l.CRI, toComplete)
}

func (l *CreateClusterOptions) listCNI(toComplete string) []string {
	utils.CheckErr(l.Complete(l.CliOpts))

	if !allowedCNI.Has(l.CNI) {
		logger.V(2).Infof("unsupported cni %s,support %s now", l.CNI, allowedCNI)
		return nil
	}
	return l.componentVersions(l.CNI, toComplete)
}

func (l *CreateClusterOptions) listK8s(toComplete string) []string {
	utils.CheckErr(l.Complete(l.CliOpts))

	return l.componentVersions("k8s", toComplete)
}

func (l *CreateClusterOptions) listCRIRegistry() []string {
	registries, err := l.Client.ListRegistries(context.Background(), kc.Queries{})
	if err != nil {
		logger.Errorf("list cri registry failed: %s.", err)
		return nil
	}
	names := make([]string, 0)
	for i := range registries.Items {
		registry := &registries.Items[i]
		names = append(names, registry.Name)
	}
	return names
}

func (l *CreateClusterOptions) listImageRegistry(toComplete string) []string {
	utils.CheckErr(l.Complete(l.CliOpts))
	registries, err := l.Client.ListRegistries(context.Background(), kc.Queries{})
	if err != nil {
		logger.Errorf("list image registry failed: %s.", err)
		return nil
	}
	completions := make([]string, 0, len(registries.Items))
	for i := range registries.Items {
		registry := &registries.Items[i]
		if strings.HasPrefix(registry.Name, toComplete) {
			completions = append(completions, fmt.Sprintf("%s\t%s://%s", registry.Name, registry.Scheme, registry.ImageRepository()))
		}
	}
	return completions
}

func (l *CreateClusterOptions) componentVersions(component, toComplete string) []string {
	metas := l.componentMeta()
	if metas == nil {
		return nil
	}
	set := sets.NewString()
	if component == "k8s" {
		// Kubernetes versions come from the delivery rules, which only list
		// versions whose required component slots are all publishable, so a
		// partially populated registry does not offer versions that would be
		// rejected by the server anyway.
		for _, rule := range metas.Rules {
			if kind, _ := rule["type"].(string); kind != "k8s" {
				continue
			}
			if version, _ := rule["version"].(string); strings.HasPrefix(version, toComplete) {
				set.Insert(version)
			}
		}
		return set.List()
	}
	for _, resource := range metas.Addons {
		if resource.Name == component && strings.HasPrefix(resource.Version, toComplete) {
			set.Insert(resource.Version)
		}
	}
	return set.List()
}

// missingPackagesMessage explains why the requested Kubernetes version is not
// offered: the delivery policy requires components whose packages are absent
// from the configured OCI package registry. Returns "" when the server did
// not report version-specific missing packages.
func (l *CreateClusterOptions) missingPackagesMessage() string {
	metas := l.componentMeta()
	if metas == nil {
		return ""
	}
	missing := sets.NewString()
	for _, item := range metas.Unavailable {
		if item.KubernetesVersion != l.K8sVersion {
			continue
		}
		pkg := item.Name
		if item.Version != "" {
			pkg = fmt.Sprintf("%s %s", pkg, item.Version)
		}
		if item.Arch != "" {
			pkg = fmt.Sprintf("%s (%s)", pkg, item.Arch)
		}
		missing.Insert(pkg)
	}
	if missing.Len() == 0 {
		return ""
	}
	target := "the OCI package registry"
	if metas.Registry != "" {
		target = fmt.Sprintf("OCI package registry %s", metas.Registry)
	}
	return fmt.Sprintf("missing packages: %s; publish or sync them to %s first", strings.Join(missing.List(), ", "), target)
}

func (l *CreateClusterOptions) listNode(toComplete string, exclude []string) []string {
	utils.CheckErr(l.Complete(l.CliOpts))

	nodes := l.nodes(toComplete)
	completions := sliceutil.RemoveString(nodes, func(item string) bool {
		return sliceutil.HasString(exclude, item)
	})
	return completions
}

func (l *CreateClusterOptions) nodes(toComplete string) []string {
	list := make([]string, 0)
	q := query.New()
	q.LabelSelector = fmt.Sprintf("!%s", common.LabelNodeRole)
	data, err := l.Client.ListNodes(context.TODO(), kc.Queries(*q))
	if err != nil {
		return nil
	}
	for _, v := range data.Items {
		if strings.HasPrefix(v.Status.Ipv4DefaultIP, toComplete) {
			list = append(list, v.Status.Ipv4DefaultIP)
		}
	}
	return list
}

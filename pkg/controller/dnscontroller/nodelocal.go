package dnscontroller

import (
	"context"
	"encoding/json"
	"maps"
	"net"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/validation"
)

func checkNodeLocalDNS(ctx context.Context, kube kubernetes.Interface, dns *corev1.Service, dnsContainer corev1.Container, desired []*v1.Domain) *syncFailure {
	sets, err := kube.AppsV1().DaemonSets(dnsNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return &syncFailure{"TargetUnavailable", "Could not inspect the NodeLocal DNSCache workload."}
	}
	bad := &syncFailure{"UnsupportedLayout", "Could not verify that NodeLocal DNSCache forwards the managed names to CoreDNS."}
	found := false
	for _, set := range sets.Items {
		pod := set.Spec.Template.Spec
		for _, container := range pod.Containers {
			if set.Name != "node-local-dns" && container.Name != "node-cache" && !strings.Contains(container.Image, "k8s-dns-node-cache") {
				continue
			}
			if found || !pod.HostNetwork {
				return bad
			}
			found = true
			configName, stubConfigName := "", ""
			for _, mount := range container.VolumeMounts {
				if mount.SubPath != "" || mount.SubPathExpr != "" {
					continue
				}
				for _, volume := range pod.Volumes {
					if volume.Name != mount.Name || volume.ConfigMap == nil {
						continue
					}
					if mount.MountPath == "/etc/kube-dns" {
						stubConfigName = volume.ConfigMap.Name
					}
					if mount.MountPath == "/etc/coredns" &&
						slices.ContainsFunc(volume.ConfigMap.Items, func(item corev1.KeyToPath) bool {
							return item.Key == "Corefile" && item.Path == "Corefile.base"
						}) {
						configName = volume.ConfigMap.Name
					}
				}
			}
			if configName == "" {
				return bad
			}
			cm, err := kube.CoreV1().ConfigMaps(dnsNamespace).Get(ctx, configName, metav1.GetOptions{})
			if err != nil {
				return &syncFailure{"TargetUnavailable", "Could not read the NodeLocal DNSCache ConfigMap."}
			}
			// Node-local DNS intercepts kube-dns on some clusters. Only accept
			// upstream Services that bypass that interception.
			ips := []string{}
			upstreamName := "kube-dns"
			if i := slices.Index(container.Args, "-upstreamsvc"); i >= 0 && i+1 < len(container.Args) {
				upstreamName = container.Args[i+1]
			}
			if upstreamName == "kube-dns" {
				return bad
			}
			upstream, err := kube.CoreV1().Services(dnsNamespace).Get(ctx, upstreamName, metav1.GetOptions{})
			if err != nil || !maps.Equal(upstream.Spec.Selector, dns.Spec.Selector) || !dnsServicePorts(upstream) ||
				!dnsContainerTargets(upstream, dnsContainer) || net.ParseIP(upstream.Spec.ClusterIP) == nil {
				return bad
			}
			ips = append(ips, upstream.Spec.ClusterIP)
			ips = append(ips, upstream.Spec.ClusterIPs...)
			var stubs map[string][]string
			if stubConfigName != "" {
				config, err := kube.CoreV1().ConfigMaps(dnsNamespace).Get(ctx, stubConfigName, metav1.GetOptions{})
				if err != nil && !apierrors.IsNotFound(err) {
					return &syncFailure{"TargetUnavailable", "Could not read the NodeLocal DNSCache upstream configuration."}
				}
				if err == nil && config.Data["stubDomains"] != "" && json.Unmarshal([]byte(config.Data["stubDomains"]), &stubs) != nil {
					return bad
				}
			}
			for _, domain := range desired {
				for host := range domain.Spec.Records {
					_, name, err := validation.DNSRecordHost(domain.Name, host)
					for zone := range stubs {
						if validation.DNSSubtree(name, strings.ToLower(strings.TrimSuffix(zone, "."))) {
							return bad
						}
					}
					if err != nil || !nodeLocalForwards(cm.Data["Corefile"], name, ips) {
						return &syncFailure{"UnsupportedLayout", "NodeLocal DNSCache does not forward a managed name to the CoreDNS upstream Service."}
					}
				}
			}
		}
	}
	return nil
}

func nodeLocalForwards(corefile, name string, upstreamIPs []string) bool {
	depth := 0
	zone := ""
	forwardBlock := false
	best := -1
	forwards := false
	routes := make(map[string]bool)
	seenForward := make(map[string]bool)
	for _, line := range strings.Split(corefile, "\n") {
		fields, err := corefileFields(line)
		if err != nil {
			return false
		}
		if len(fields) == 0 {
			continue
		}
		if depth == 0 {
			if len(fields) != 2 || fields[1] != "{" {
				return false
			}
			rawZone := strings.TrimSuffix(fields[0], ":53")
			if rawZone != "." && rawZone != "__PILLAR__DNS__DOMAIN__" {
				if _, err := validation.DNSName(rawZone); err != nil {
					return false
				}
			}
			zone = strings.TrimSuffix(strings.ToLower(rawZone), ".")
			if _, exists := routes[zone]; exists {
				return false
			}
			routes[zone] = false
		} else if depth == 1 {
			switch fields[0] {
			case "forward":
				if seenForward[zone] || len(fields) < 3 || fields[1] != "." {
					return false
				}
				seenForward[zone] = true
				addresses := fields[2:]
				forwardBlock = addresses[len(addresses)-1] == "{"
				if forwardBlock {
					addresses = addresses[:len(addresses)-1]
				}
				routes[zone] = len(addresses) > 0 && !slices.ContainsFunc(addresses, func(address string) bool {
					if address == "__PILLAR__CLUSTER__DNS__" {
						return false
					}
					if host, port, err := net.SplitHostPort(address); err == nil {
						return port != "53" || !slices.Contains(upstreamIPs, host)
					}
					return !slices.Contains(upstreamIPs, address)
				})
			case "}", "bind", "cache", "errors", "health", "loop", "prometheus", "reload", "log", "debug", "ready":
			default:
				return false
			}
		} else if depth == 2 && forwardBlock {
			switch fields[0] {
			case "}":
				forwardBlock = false
			case "force_tcp", "prefer_udp", "max_concurrent", "expire", "health_check", "policy":
			default:
				return false
			}
		}
		for _, field := range fields {
			switch field {
			case "import":
				return false
			case "{":
				depth++
			case "}":
				depth--
				if depth < 0 {
					return false
				}
			}
		}
	}
	for zone, usesCoreDNS := range routes {
		if (zone == "" || validation.DNSSubtree(name, zone)) && len(zone) > best {
			best, forwards = len(zone), usesCoreDNS
		}
	}
	return depth == 0 && forwards
}

package validation

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	kvalidation "k8s.io/apimachinery/pkg/util/validation"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

func DNSName(input string) (string, error) {
	for _, value := range input {
		if value > 127 {
			return "", fmt.Errorf("DNS names must be ASCII")
		}
	}
	name := strings.ToLower(strings.TrimSuffix(input, "."))
	if err := kvalidation.IsDNS1123Subdomain(name); len(err) != 0 {
		return "", fmt.Errorf("invalid DNS name: %s", strings.Join(err, ", "))
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) > 63 {
			return "", fmt.Errorf("DNS labels must be at most 63 characters")
		}
	}
	return name, nil
}

// DNSSubtree includes the name itself and descendants at a DNS label boundary.
func DNSSubtree(name, root string) bool {
	return name == root || strings.HasSuffix(name, "."+root)
}

func DNSRecordHost(domain, host string) (string, string, error) {
	if host == "@" {
		return "@", domain, nil
	}
	if strings.HasSuffix(host, ".") {
		return "", "", fmt.Errorf("host must be relative and cannot end with a dot")
	}
	host, err := DNSName(host)
	if err != nil {
		return "", "", err
	}
	fqdn, err := DNSName(host + "." + domain)
	return host, fqdn, err
}

func DNSAddresses(input []corev1.ParseRecord) ([]corev1.ParseRecord, error) {
	if len(input) == 0 {
		return nil, fmt.Errorf("addresses must contain at least one A or AAAA value")
	}
	addresses := make([]corev1.ParseRecord, 0, len(input))
	seen := make(map[netip.Addr]bool, len(input))
	for _, item := range input {
		address, err := netip.ParseAddr(item.IP)
		if err != nil || address.Zone() != "" || address.Is4In6() {
			return nil, fmt.Errorf("invalid IP address %q", item.IP)
		}
		if item.Type != "A" && item.Type != "AAAA" {
			return nil, fmt.Errorf("unsupported record type %q", item.Type)
		}
		if (item.Type == "A") != address.Is4() {
			return nil, fmt.Errorf("address %s does not match record type %s", address, item.Type)
		}
		if seen[address] {
			return nil, fmt.Errorf("duplicate address %s", address)
		}
		seen[address] = true
		addresses = append(addresses, corev1.ParseRecord{Type: item.Type, IP: address.String()})
	}
	slices.SortFunc(addresses, func(a, b corev1.ParseRecord) int {
		if order := strings.Compare(a.Type, b.Type); order != 0 {
			return order
		}
		return strings.Compare(a.IP, b.IP)
	})
	return addresses, nil
}

func CheckDNSReservedName(name, clusterDomain string) error {
	for _, reserved := range []string{"localhost", "in-addr.arpa", "ip6.arpa", clusterDomain} {
		if reserved != "" && (DNSSubtree(name, reserved) || DNSSubtree(reserved, name)) {
			return fmt.Errorf("domain %q overlaps reserved DNS zone %q", name, reserved)
		}
	}
	return nil
}

package dnscontroller

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strings"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/validation"
)

const (
	managedBegin        = "    # BEGIN KUBECLIPPER MANAGED DNS v1\n"
	managedEnd          = "    # END KUBECLIPPER MANAGED DNS v1\n"
	digestKey           = "kubeclipper.io/dns-managed-digest"
	ownershipPrefix     = "    # KubeClipper Domain UID "
	revisionKey         = "kubeclipper.io/dns-managed-revision"
	ownerKey            = "kubeclipper.io/dns-owner-cluster-uid"
	maxManagedTemplates = 1024
)

func corefileDigest(data string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

func managedDNSBounds(corefile string) (int, int, error) {
	begin := strings.Index(corefile, managedBegin)
	end := strings.Index(corefile, managedEnd)
	if begin == -1 && end == -1 && !strings.Contains(corefile, "KUBECLIPPER MANAGED DNS") &&
		!strings.Contains(corefile, strings.TrimSpace(ownershipPrefix)) {
		return -1, -1, nil
	}
	if begin == -1 || end < begin || strings.Count(corefile, "KUBECLIPPER MANAGED DNS") != 2 ||
		(begin > 0 && corefile[begin-1] != '\n') || (end > 0 && corefile[end-1] != '\n') ||
		strings.Contains(corefile[:begin], strings.TrimSpace(ownershipPrefix)) ||
		strings.Contains(corefile[end:], strings.TrimSpace(ownershipPrefix)) {
		return 0, 0, fmt.Errorf("invalid managed DNS markers")
	}
	if !insideDefaultDNSBlock(corefile[:begin]) {
		return 0, 0, fmt.Errorf("managed DNS fragment is outside the default CoreDNS block")
	}
	depth := 0
	for _, line := range strings.Split(corefile[begin+len(managedBegin):end], "\n") {
		fields, err := corefileFields(line)
		if err != nil {
			return 0, 0, err
		}
		if len(fields) == 0 {
			continue
		}
		if depth == 0 && fields[0] == "template" && fields[len(fields)-1] == "{" &&
			!slices.Contains(fields[:len(fields)-1], "{") && !slices.Contains(fields, "}") {
			depth = 1
		} else if depth == 1 && slices.Equal(fields, []string{"}"}) {
			depth = 0
		} else if depth != 1 || !slices.Contains([]string{"match", "answer", "fallthrough"}, fields[0]) ||
			slices.Contains(fields, "{") || slices.Contains(fields, "}") {
			return 0, 0, fmt.Errorf("managed DNS markers enclose an unsupported directive")
		}
	}
	if depth != 0 {
		return 0, 0, fmt.Errorf("managed DNS marks cross a template boundary")
	}
	return begin, end + len(managedEnd), nil
}

func removeManagedDNS(corefile, digest string) (string, error) {
	begin, end, err := managedDNSBounds(corefile)
	if err != nil {
		return "", err
	}
	if begin == -1 {
		return corefile, nil
	}
	if digest == "" || corefileDigest(corefile[begin:end]) != digest {
		return "", fmt.Errorf("managed DNS fragment differs from its recorded digest")
	}
	return corefile[:begin] + corefile[end:], nil
}

func defaultDNSBlock(fields []string) bool {
	return len(fields) == 2 && (fields[0] == ".:53" || fields[0] == ".") && fields[1] == "{"
}

func insideDefaultDNSBlock(prefix string) bool {
	depth := 0
	root := false
	for _, line := range strings.Split(prefix, "\n") {
		fields, err := corefileFields(line)
		if err != nil {
			return false
		}
		if len(fields) != 0 && depth == 0 {
			root = defaultDNSBlock(fields)
		}
		for _, token := range fields {
			switch token {
			case "{":
				depth++
			case "}":
				depth--
			}
		}
	}
	return root && depth == 1
}

// The supported layout has a conventional default server block, kubeadm's
// ordinary plugins, and optional disjoint server blocks. Reject syntax whose
// ownership and routing cannot be established without interpreting imports.
func dnsInsertOffset(corefile string, zones []string) (int, error) {
	offset, insert, depth := 0, -1, 0
	root, seenRoot, reload, kubernetes := false, false, false, false
	for _, line := range strings.SplitAfter(corefile, "\n") {
		fields, err := corefileFields(line)
		if err != nil {
			return 0, err
		}
		if len(fields) != 0 {
			switch {
			case depth == 0:
				if fields[len(fields)-1] != "{" || len(fields) < 2 {
					return 0, fmt.Errorf("unsupported CoreDNS server block header")
				}
				root = defaultDNSBlock(fields)
				if root {
					if seenRoot {
						return 0, fmt.Errorf("multiple default CoreDNS blocks")
					}
					seenRoot = true
					insert = offset + len(line)
				} else {
					for _, binding := range fields[:len(fields)-1] {
						zone := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(binding, ":53"), "."))
						if _, err := validation.DNSName(zone); err != nil {
							return 0, fmt.Errorf("unsupported CoreDNS server binding %q", binding)
						}
						for _, desired := range zones {
							if validation.DNSSubtree(desired, zone) || validation.DNSSubtree(zone, desired) {
								return 0, fmt.Errorf("existing CoreDNS zone %q overlaps %q", zone, desired)
							}
						}
					}
				}
			case depth == 1 && root:
				switch fields[0] {
				case "}":
				case "reload":
					reload = true
				case "kubernetes":
					if len(fields) < 2 || fields[1] == "{" {
						return 0, fmt.Errorf("the kubernetes directive must declare its DNS zones")
					}
					kubernetes = true
					for _, configured := range fields[1:] {
						for _, desired := range zones {
							if configured != "{" {
								if err := validation.CheckDNSReservedName(desired, strings.TrimSuffix(strings.ToLower(configured), ".")); err != nil {
									return 0, err
								}
							}
						}
					}
				case "errors", "health", "ready", "prometheus", "forward", "cache", "loop", "loadbalance", "log", "template":
				default:
					return 0, fmt.Errorf("unsupported directive %q in the default CoreDNS block", fields[0])
				}
			}
			for _, field := range fields {
				switch field {
				case "import":
					return 0, fmt.Errorf("CoreDNS imports are unsupported")
				case "{":
					depth++
				case "}":
					depth--
					if depth < 0 {
						return 0, fmt.Errorf("unbalanced CoreDNS block")
					}
				}
			}
		}
		offset += len(line)
	}
	if depth != 0 || insert < 0 || !reload || !kubernetes {
		return 0, fmt.Errorf("a default CoreDNS block with kubernetes and reload is required")
	}
	return insert, nil
}

func corefileFields(line string) ([]string, error) {
	// The supported subset leaves server headers and directives unquoted.
	// Quoted values are opaque, including any template braces inside them.
	var fields []string
	for len(line) > 0 {
		line = strings.TrimLeft(line, " \t\r\n")
		if line == "" || line[0] == '#' {
			break
		}
		if line[0] == '"' {
			end := 1
			for end < len(line) && line[end] != '"' {
				if line[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(line) {
				return nil, fmt.Errorf("unsupported multiline or unterminated CoreDNS value")
			}
			fields = append(fields, line[:end+1])
			line = line[end+1:]
			continue
		}
		end := strings.IndexAny(line, " \t\r\n#")
		if end < 0 {
			end = len(line)
		}
		field := line[:end]
		if field != "{" && field != "}" && strings.ContainsAny(field, "{}`\\") {
			return nil, fmt.Errorf("unsupported CoreDNS token %q", field)
		}
		fields = append(fields, field)
		line = line[end:]
	}
	return fields, nil
}

func renderManagedDNS(domains []*corev1.Domain) (string, []string, error) {
	var fragment strings.Builder
	var zones []string
	seen := map[string]bool{}
	ordered := slices.Clone(domains)
	slices.SortFunc(ordered, func(a, b *corev1.Domain) int { return strings.Compare(a.Name, b.Name) })
	for _, domain := range ordered {
		if len(domain.Spec.Records) == 0 {
			continue
		}
		zone, err := validation.DNSName(domain.Name)
		if err != nil {
			return "", nil, err
		}
		if domain.UID == "" || strings.ContainsAny(string(domain.UID), " \t\r\n") {
			return "", nil, fmt.Errorf("invalid DNS resource UID")
		}
		fmt.Fprintln(&fragment, ownershipPrefix+string(domain.UID))
		zones = append(zones, zone)
		keys := make([]string, 0, len(domain.Spec.Records))
		for key := range domain.Spec.Records {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			record := domain.Spec.Records[key]
			_, name, err := validation.DNSRecordHost(zone, record.RR)
			if err != nil {
				return "", nil, err
			}
			addresses, err := validation.DNSAddresses(record.ParseRecord)
			if err != nil {
				return "", nil, err
			}
			for _, family := range []string{"A", "AAAA"} {
				if !slices.ContainsFunc(addresses, func(value corev1.ParseRecord) bool { return value.Type == family }) {
					continue
				}
				identity := family + " " + name
				if seen[identity] {
					return "", nil, fmt.Errorf("multiple DNS records own %s", identity)
				}
				if len(seen) >= maxManagedTemplates {
					return "", nil, fmt.Errorf("managed DNS template count exceeds the cluster limit of %d", maxManagedTemplates)
				}
				seen[identity] = true
				pattern := strings.ReplaceAll(regexp.QuoteMeta(name), "\\.", "[.]")
				fmt.Fprintf(&fragment, "    template IN %s %s {\n        match (?i)^%s[.]$\n", family, zone, pattern)
				for _, value := range addresses {
					if value.Type == family {
						fmt.Fprintf(&fragment, "        answer \"{{ .Name }} 30 IN %s %s\"\n", family, value.IP)
					}
				}
				fragment.WriteString("        fallthrough\n    }\n")
			}
		}
	}
	if fragment.Len() == 0 {
		return "", nil, nil
	}
	return managedBegin + fragment.String() + managedEnd, zones, nil
}

// mergeManagedDNS renders the full desired state after the caller has
// verified ownership of the ConfigMap.
func mergeManagedDNS(corefile string, domains []*corev1.Domain) (string, string, error) {
	begin, end, err := managedDNSBounds(corefile)
	if err != nil {
		return "", "", err
	}
	base := corefile
	if begin >= 0 {
		base = corefile[:begin] + corefile[end:]
	}
	fragment, zones, err := renderManagedDNS(domains)
	if err != nil {
		return "", "", err
	}
	if fragment == "" && len(domains) == 0 {
		return base, "", nil
	}
	offset, err := dnsInsertOffset(base, zones)
	if err != nil {
		return "", "", err
	}
	if fragment == "" {
		return base, "", nil
	}
	updated := base[:offset] + fragment + base[offset:]
	if len(updated) > 1<<20 {
		return "", "", fmt.Errorf("rendered Corefile exceeds the ConfigMap size limit")
	}
	return updated, corefileDigest(fragment), nil
}

// pruneManagedDNS removes known contributions without activating any pending
// record edits. It is used when a different domain prevents a normal render.
func pruneManagedDNS(corefile, digest string, removing []string) (string, string, error) {
	base, err := removeManagedDNS(corefile, digest)
	if err != nil || base == corefile {
		return base, "", err
	}
	begin := strings.Index(corefile, managedBegin)
	end := strings.Index(corefile, managedEnd)
	groups := strings.Split(corefile[begin+len(managedBegin):end], ownershipPrefix)
	if len(groups) < 2 || groups[0] != "" {
		return "", "", fmt.Errorf("missing managed domain ownership")
	}
	var kept strings.Builder
	for _, group := range groups[1:] {
		uid, _, ok := strings.Cut(group, "\n")
		if !ok || uid == "" {
			return "", "", fmt.Errorf("invalid managed domain ownership")
		}
		if !slices.Contains(removing, uid) {
			kept.WriteString(ownershipPrefix)
			kept.WriteString(group)
		}
	}
	if kept.Len() == 0 {
		return base, "", nil
	}
	next := managedBegin + kept.String() + managedEnd
	return base[:begin] + next + base[begin:], corefileDigest(next), nil
}

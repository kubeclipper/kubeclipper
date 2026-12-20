package apis

import (
	"fmt"
	"slices"
)

// BuildUpgradePlan checks the installed choices against the target policy.
// Only Kubernetes is looked up in the current inventory.
func BuildUpgradePlan(installed *ResolvedArtifactPlan, inventory *PackageInventory, policy *SupportPolicy, req ResolveRequest) (*ResolvedArtifactPlan, error) {
	if installed == nil || installed.KubernetesVersion == "" || installed.Arch == "" || installed.Arch != req.Arch || installed.OS != packageOS(req.OS) {
		return nil, fmt.Errorf("missing or incompatible installed package plan")
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	if err := inventory.Validate(); err != nil {
		return nil, err
	}
	rule, err := selectSupportPolicy(policy, req)
	if err != nil {
		return nil, err
	}
	slots := map[string]int{}
	out := *installed
	out.Components = slices.Clone(installed.Components)
	choices := map[string]ComponentChoice{}
	for i, c := range installed.Components {
		if _, ok := slots[c.Slot]; ok {
			return nil, fmt.Errorf("duplicate installed slot %q", c.Slot)
		}
		if c.OS != installed.OS || c.Arch != installed.Arch || c.Transport.Digest == "" || c.Transport.Ref == "" || !isClusterInstallSlot(c.Slot) {
			return nil, fmt.Errorf("invalid installed slot %q", c.Slot)
		}
		slots[c.Slot] = i
		out.Components[i].Contents = slices.Clone(c.Contents)
		if c.Slot != "k8s" {
			choices[c.Slot] = ComponentChoice{Name: c.Name, Version: c.Version}
		}
	}
	index, ok := slots["k8s"]
	if !ok || installed.Components[index].Version != installed.KubernetesVersion || installed.Components[index].Name != "k8s" || installed.Components[index].Kind != "k8s" {
		return nil, fmt.Errorf("installed k8s slot does not match source version")
	}
	for slot, want := range req.Components {
		if choices[slot] != want {
			return nil, fmt.Errorf("installed slot %q differs from cluster configuration", slot)
		}
	}
	req.Components = choices
	selected, err := selectComponents(rule, req)
	if err != nil {
		return nil, err
	}
	var actual []selectedComponent
	for _, s := range filterClusterInstallComponents(selected) {
		i, present := slots[s.Slot]
		if !present && !s.Required {
			continue
		}
		if !present || installed.Components[i].Kind != s.Kind {
			return nil, fmt.Errorf("target policy requires changing slot %q", s.Slot)
		}
		actual = append(actual, s)
	}
	if err = validateRelations(rule.Constraints, actual); err != nil {
		return nil, err
	}
	target := selectedComponent{Slot: "k8s", Kind: "k8s", Name: "k8s", Version: req.KubernetesVersion, Required: true}
	if err = validateSelectedComponentIdentities(append(actual, target)); err != nil {
		return nil, err
	}
	pkg, err := resolvePackage(inventory, req, target)
	if err != nil {
		return nil, err
	}
	out.KubernetesVersion = req.KubernetesVersion
	out.Components[index] = ResolvedComponent{Slot: "k8s", Kind: "k8s", Name: "k8s", Version: req.KubernetesVersion, Required: true, Arch: pkg.Arch, OS: pkg.OS, Transport: pkg.Transport, Contents: slices.Clone(pkg.Contents)}
	return &out, nil
}

package app

import (
	"bytes"
	"io"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Exercise help through Cobra so inherited flags and templates are checked too.
func TestCommandHelp(t *testing.T) {
	names := regexp.MustCompile("^[a-z][a-z0-9]*(-[a-z0-9]+)*$")
	root := NewKubeClipperCommand(strings.NewReader(""), io.Discard, io.Discard)
	var visit func(*cobra.Command)
	visit = func(cmd *cobra.Command) {
		path := cmd.CommandPath()
		if cmd.HasParent() && (!names.MatchString(cmd.Name()) || cmd.Short == "" || cmd.Example == "") {
			t.Errorf("%s: expected a command name, summary and example", path)
		}
		cmd.LocalFlags().VisitAll(func(f *pflag.Flag) {
			if !f.Hidden && (!names.MatchString(f.Name) || strings.TrimSpace(f.Usage) == "") {
				t.Errorf("%s: invalid name or missing help for --%s", path, f.Name)
			}
		})
		for _, child := range cmd.Commands() {
			visit(child)
		}
		var out bytes.Buffer
		check := NewKubeClipperCommand(strings.NewReader(""), &out, &out)
		check.SetArgs(append(strings.Fields(path)[1:], "--help"))
		if err := check.Execute(); err != nil || !strings.Contains(out.String(), "Usage:\n  "+path) || strings.Contains(out.String(), "<no value>") {
			t.Errorf("%s: %v\n%s", path, err, out.String())
		}
	}
	visit(root)
}

func TestFlagAliases(t *testing.T) {
	for _, tc := range []struct{ command, old, current, value string }{
		{"deploy", "user", "ssh-user", "ops"},
		{"deploy", "authenticate-rate-limiter-duration", "login-lockout-duration", "5m"},
		{"join", "pk-file", "ssh-key-file", "key"},
		{"upgrade", "pk-passwd", "ssh-key-passphrase", "test"},
		{"registry deploy", "passwd", "ssh-password", "test"},
		{"registry export", "output", "output-dir", "out"},
		{"cluster upgrade", "cluster-name", "cluster", "demo"},
		{"cluster extension", "cluster-name", "cluster", "demo"},
		{"cluster convert", "cluster-name", "cluster", "demo"},
		{"create cluster", "calico.net-mode", "calico-net-mode", "BGP"},
		{"create cluster", "calico.ipv4-auto-detection", "calico-ip-detect", "first-found"},
		{"create cluster", "only-install-kubernetes-component", "skip-cni", "true"},
		{"create cluster", "kubeadm-init-ignore-preflight-errors", "ignore-preflight-errors", "Swap"},
	} {
		root := NewKubeClipperCommand(strings.NewReader(""), io.Discard, io.Discard)
		cmd, _, err := root.Find(strings.Fields(tc.command))
		if err != nil {
			t.Fatal(err)
		}
		flags := cmd.Flags()
		if err = flags.Parse([]string{"--" + tc.old + "=" + tc.value}); err != nil {
			t.Fatal(err)
		}
		f := flags.Lookup(tc.current)
		if f == nil || !f.Changed || f.Name != tc.current || flags.Lookup(tc.old) != f || f.Hidden {
			t.Errorf("%s: --%s did not resolve to --%s", tc.command, tc.old, tc.current)
		}
	}
}

func TestNetworkHelp(t *testing.T) {
	root := NewKubeClipperCommand(strings.NewReader(""), io.Discard, io.Discard)
	for path, terms := range map[string][]string{
		"deploy": {"first-found", "interface=REGEX", "cidr=CIDR", "--node-ip-detect", "local server address"},
		"join":   {"first-found", "interface=REGEX", "cidr=CIDR", "--node-ip-detect", "saved"},
		"create cluster": {
			"can-reach=HOST", "interface=REGEX", "first-found", "Overlay-Vxlan-All",
			"Overlay-Vxlan-Cross-Subnet", "Overlay-IPIP-All", "Overlay-IPIP-Cross-Subnet", "BGP",
		},
	} {
		cmd, _, err := root.Find(strings.Fields(path))
		if err != nil {
			t.Fatal(err)
		}
		for _, term := range terms {
			if !strings.Contains(cmd.Long, term) {
				t.Errorf("%s help missing %q", path, term)
			}
		}
	}
}

// Package resources shares typed resource queries between kcctl commands.
package resources

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/printer"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	iam "github.com/kubeclipper/kubeclipper/pkg/scheme/iam/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

type Resource struct {
	Path     string
	Snapshot func(printer.ResourcePrinter) (string, []metav1.Object)
	List     func(*kc.Client, context.Context, kc.Queries) (printer.ResourcePrinter, error)
	Describe func(*kc.Client, context.Context, string) (printer.ResourcePrinter, error)
	Headers  []string
	Event    func(json.RawMessage) (printer.ResourcePrinter, error)
}

// Use the same table schema for list, detail and individual watch objects.
func define[L printer.ResourcePrinter, E any, P interface {
	*E
	metav1.Object
}](path string,
	list func(*kc.Client, context.Context, kc.Queries) (L, error),
	describe func(*kc.Client, context.Context, string) (L, error),
	wrap func([]E) L, unwrap func(L) (string, []E)) Resource {
	headers, _ := wrap(nil).TablePrint()
	return Resource{
		Path: path, Headers: headers,
		Snapshot: func(result printer.ResourcePrinter) (string, []metav1.Object) {
			typed, ok := result.(L)
			if !ok {
				return "", nil
			}
			version, items := unwrap(typed)
			objects := make([]metav1.Object, len(items))
			for i := range items {
				objects[i] = P(&items[i])
			}
			return version, objects
		},
		List: func(c *kc.Client, ctx context.Context, q kc.Queries) (printer.ResourcePrinter, error) {
			return list(c, ctx, q)
		},
		Describe: func(c *kc.Client, ctx context.Context, name string) (printer.ResourcePrinter, error) {
			return describe(c, ctx, name)
		},
		Event: func(raw json.RawMessage) (printer.ResourcePrinter, error) {
			items := make([]E, 1)
			if err := json.Unmarshal(raw, &items[0]); err != nil {
				return nil, err
			}
			return wrap(items), nil
		},
	}
}

var Types = map[string]Resource{
	"server": {Headers: []string{"ID", "HOSTNAME", "IP", "ENDPOINT", "VERSION", "STATUS"},
		List: func(c *kc.Client, ctx context.Context, _ kc.Queries) (printer.ResourcePrinter, error) {
			return c.Servers(ctx)
		},
		Describe: func(c *kc.Client, ctx context.Context, id string) (printer.ResourcePrinter, error) {
			list, err := c.Servers(ctx)
			if err != nil {
				return nil, err
			}
			return list.Find(id)
		}},
	options.ResourceNode: define(kc.ListNodesPath, (*kc.Client).ListNodes, (*kc.Client).DescribeNode,
		func(items []v1.Node) *kc.NodesList { return &kc.NodesList{Items: items} },
		func(l *kc.NodesList) (string, []v1.Node) { return l.ResourceVersion, l.Items }),
	options.ResourceCluster: define("/api/core.kubeclipper.io/v1/clusters", (*kc.Client).ListClusters, (*kc.Client).DescribeCluster,
		func(items []v1.Cluster) *kc.ClustersList { return &kc.ClustersList{Items: items} },
		func(l *kc.ClustersList) (string, []v1.Cluster) { return l.ResourceVersion, l.Items }),
	options.ResourceConfigMap: define("/api/core.kubeclipper.io/v1/configmaps", (*kc.Client).ListConfigMaps, (*kc.Client).DescribeConfigMap,
		func(items []v1.ConfigMap) *kc.ConfigMapList { return &kc.ConfigMapList{Items: items} },
		func(l *kc.ConfigMapList) (string, []v1.ConfigMap) { return l.ResourceVersion, l.Items }),
	options.ResourceRegistry: define("/api/core.kubeclipper.io/v1/registries", (*kc.Client).ListRegistries, (*kc.Client).DescribeRegistries,
		func(items []v1.Registry) *v1.RegistryList { return &v1.RegistryList{Items: items} },
		func(l *v1.RegistryList) (string, []v1.Registry) { return l.ResourceVersion, l.Items }),
	options.ResourceUser: define("/api/iam.kubeclipper.io/v1/users", (*kc.Client).ListUsers, (*kc.Client).DescribeUser,
		func(items []iam.User) *kc.UsersList { return &kc.UsersList{Items: items} },
		func(l *kc.UsersList) (string, []iam.User) { return l.ResourceVersion, l.Items }),
	options.ResourceRole: define("/api/iam.kubeclipper.io/v1/roles", (*kc.Client).ListRoles, (*kc.Client).DescribeRole,
		func(items []iam.GlobalRole) *kc.RoleList { return &kc.RoleList{Items: items} },
		func(l *kc.RoleList) (string, []iam.GlobalRole) { return l.ResourceVersion, l.Items }),
}

// Singular accepts only the documented singular and plural resource names.
func Singular(kind string) string {
	switch kind {
	case "registries":
		return options.ResourceRegistry
	case "servers", "nodes", "clusters", "users", "roles", "configmaps":
		return strings.TrimSuffix(kind, "s")
	default:
		return kind
	}
}

func CompleteNames(ctx context.Context, client *kc.Client, kind, prefix string, q *query.Query) ([]string, cobra.ShellCompDirective) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	result, err := Types[kind].List(client, ctx, kc.Queries(*q))
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	// All resource tables use metadata.name (node ID for nodes) as the first field.
	_, rows := result.TablePrint()
	var names []string
	for _, row := range rows {
		if strings.HasPrefix(row[0], prefix) {
			names = append(names, row[0])
		}
	}
	return names, cobra.ShellCompDirectiveNoFileComp
}

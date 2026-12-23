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

package kc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	apimachineryversion "k8s.io/apimachinery/pkg/version"

	corev1 "github.com/kubeclipper/kubeclipper/pkg/apis/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/clusteroperation"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/oplog"
	"github.com/kubeclipper/kubeclipper/pkg/platformstatus"
	"github.com/kubeclipper/kubeclipper/pkg/query"

	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	iamv1 "github.com/kubeclipper/kubeclipper/pkg/scheme/iam/v1"
	operationsv1alpha1 "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
)

const (
	healthzPath          = "/healthz"
	platformStatusPath   = "/api/config.kubeclipper.io/v1/status"
	ListNodesPath        = "/api/core.kubeclipper.io/v1/nodes"
	clustersPath         = "/api/core.kubeclipper.io/v1/clusters"
	clustersCertPath     = "/api/core.kubeclipper.io/v1/clusters/%s/certification"
	componentPath        = "/api/core.kubeclipper.io/v1/clusters/%s/plugins"
	backupPath           = "/api/core.kubeclipper.io/v1/backups"
	backupPonitPath      = "/api/core.kubeclipper.io/v1/backuppoints"
	usersPath            = "/api/iam.kubeclipper.io/v1/users"
	rolesPath            = "/api/iam.kubeclipper.io/v1/roles"
	platformPath         = "/api/config.kubeclipper.io/v1/template"
	deliveryPolicyPath   = "/api/config.kubeclipper.io/v1/deliverypolicy"
	publicKeyPath        = "/api/config.kubeclipper.io/v1/terminal.key"
	versionPath          = "/version"
	componentMetaPath    = "/api/config.kubeclipper.io/v1/componentmeta"
	configmapPath        = "/api/core.kubeclipper.io/v1/configmaps"
	templatePath         = "/api/core.kubeclipper.io/v1/templates"
	registryPath         = "/api/core.kubeclipper.io/v1/registries"
	describeRegistryPath = "/api/core.kubeclipper.io/v1/registry/%s"
	regionPath           = "/api/core.kubeclipper.io/v1/regions"

	operationPath     = "/api/operations.kubeclipper.io/v1alpha1/operations"
	operationTaskPath = "/api/operations.kubeclipper.io/v1alpha1/operationtasks"
)

func (cli *Client) Healthz(ctx context.Context) error {
	serverResp, err := cli.get(ctx, healthzPath, nil, nil)
	defer ensureReaderClosed(serverResp)
	return err
}

func (cli *Client) PlatformStatus(ctx context.Context) (*platformstatus.PlatformStatus, error) {
	serverResp, err := cli.get(ctx, platformStatusPath, nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	result := &platformstatus.PlatformStatus{}
	if err := json.NewDecoder(serverResp.body).Decode(result); err != nil {
		return nil, err
	}
	if err := result.Validate(); err != nil {
		return nil, fmt.Errorf("invalid platform status response: %w", err)
	}
	return result, nil
}

func (cli *Client) ListNodes(ctx context.Context, query Queries) (*NodesList, error) {
	serverResp, err := cli.get(ctx, ListNodesPath, query.ToRawQuery(), nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	nodes := NodesList{}
	err = json.NewDecoder(serverResp.body).Decode(&nodes)
	return &nodes, err
}

func (cli *Client) DescribeNode(ctx context.Context, name string) (*NodesList, error) {
	serverResp, err := cli.get(ctx, fmt.Sprintf("%s/%s", ListNodesPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	node := v1.Node{}
	err = json.NewDecoder(serverResp.body).Decode(&node)
	nodes := NodesList{
		Items: []v1.Node{node},
	}
	return &nodes, err
}

func (cli *Client) DeleteNode(ctx context.Context, name string) error {
	return cli.DeleteNodeBound(ctx, name, "")
}
func (cli *Client) DeleteNodeBound(ctx context.Context, name, uid string) error {
	q := url.Values{}
	if uid != "" {
		q.Set("uid", uid)
	}
	serverResp, err := cli.delete(ctx, fmt.Sprintf("%s/%s", ListNodesPath, name), q, nil)
	defer ensureReaderClosed(serverResp)
	return err
}

func (cli *Client) EnableNode(ctx context.Context, name string) error {
	serverResp, err := cli.patch(ctx, fmt.Sprintf("%s/%s/%s", ListNodesPath, name, "enable"), nil, nil, nil)
	defer ensureReaderClosed(serverResp)
	return err
}

func (cli *Client) DisableNode(ctx context.Context, name string) error {
	serverResp, err := cli.patch(ctx, fmt.Sprintf("%s/%s/%s", ListNodesPath, name, "disable"), nil, nil, nil)
	defer ensureReaderClosed(serverResp)
	return err
}

func (cli *Client) ListUsers(ctx context.Context, query Queries) (*UsersList, error) {
	serverResp, err := cli.get(ctx, usersPath, query.ToRawQuery(), nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	users := UsersList{}
	err = json.NewDecoder(serverResp.body).Decode(&users)
	return &users, err
}

func (cli *Client) DescribeUser(ctx context.Context, name string) (*UsersList, error) {
	serverResp, err := cli.get(ctx, fmt.Sprintf("%s/%s", usersPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	user := iamv1.User{}
	err = json.NewDecoder(serverResp.body).Decode(&user)
	users := UsersList{
		Items: []iamv1.User{user},
	}
	return &users, err
}

func (cli *Client) ListClusters(ctx context.Context, query Queries) (*ClustersList, error) {
	serverResp, err := cli.get(ctx, clustersPath, query.ToRawQuery(), nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	users := ClustersList{}
	err = json.NewDecoder(serverResp.body).Decode(&users)
	return &users, err
}

func (cli *Client) DescribeCluster(ctx context.Context, name string) (*ClustersList, error) {
	serverResp, err := cli.get(ctx, fmt.Sprintf("%s/%s", clustersPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	cluster := v1.Cluster{}
	err = json.NewDecoder(serverResp.body).Decode(&cluster)
	clusters := ClustersList{
		Items: []v1.Cluster{cluster},
	}
	return &clusters, err
}

// ClusterKubeconfig downloads the direct or proxied kubeconfig for a cluster.
func (cli *Client) ClusterKubeconfig(ctx context.Context, name string, proxy bool) ([]byte, error) {
	query := url.Values{}
	if proxy {
		query.Set("proxy", "true")
	}
	response, err := cli.get(ctx, fmt.Sprintf("%s/%s/kubeconfig", clustersPath, name), query, nil)
	defer ensureReaderClosed(response)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(response.body)
}

// OperationListOptions contains the Kubernetes-style list options supported by
// the Operation V2 endpoint. Continue is opaque and must be passed back to
// the server unchanged when fetching the next page.
type OperationListOptions struct {
	LabelSelector   string
	FieldSelector   string
	Limit           int64
	Continue        string
	ResourceVersion string
}

func (cli *Client) ListOperations(ctx context.Context, options OperationListOptions) (*OperationList, error) {
	query := url.Values{}
	if options.LabelSelector != "" {
		query.Set("labelSelector", options.LabelSelector)
	}
	if options.FieldSelector != "" {
		query.Set("fieldSelector", options.FieldSelector)
	}
	if options.Limit > 0 {
		query.Set("limit", fmt.Sprintf("%d", options.Limit))
	}
	if options.Continue != "" {
		query.Set("continue", options.Continue)
	}
	if options.ResourceVersion != "" {
		query.Set("resourceVersion", options.ResourceVersion)
	}

	serverResp, err := cli.get(ctx, operationPath, query, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}

	opList := OperationList{}
	err = json.NewDecoder(serverResp.body).Decode(&opList)
	return &opList, err
}

func (cli *Client) DescribeOperation(ctx context.Context, name string) (*operationsv1alpha1.Operation, error) {
	serverResp, err := cli.get(ctx, fmt.Sprintf("%s/%s", operationPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	operation := operationsv1alpha1.Operation{}
	err = json.NewDecoder(serverResp.body).Decode(&operation)
	return &operation, err
}

func (cli *Client) ListOperationTasks(ctx context.Context, operationUID string) (*operationsv1alpha1.OperationTaskList, error) {
	v := url.Values{}
	v.Set("fieldSelector", fmt.Sprintf("spec.operationRef.uid=%s", operationUID))
	serverResp, err := cli.get(ctx, operationTaskPath, v, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	tasks := operationsv1alpha1.OperationTaskList{}
	err = json.NewDecoder(serverResp.body).Decode(&tasks)
	return &tasks, err
}

func (cli *Client) ListRoles(ctx context.Context, query Queries) (*RoleList, error) {
	serverResp, err := cli.get(ctx, rolesPath, query.ToRawQuery(), nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	roles := RoleList{}
	err = json.NewDecoder(serverResp.body).Decode(&roles)
	return &roles, err
}

func (cli *Client) DescribeRole(ctx context.Context, name string) (*RoleList, error) {
	serverResp, err := cli.get(ctx, fmt.Sprintf("%s/%s", rolesPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	role := iamv1.GlobalRole{}
	err = json.NewDecoder(serverResp.body).Decode(&role)
	roles := RoleList{
		Items: []iamv1.GlobalRole{role},
	}
	return &roles, err
}

func (cli *Client) Version(ctx context.Context) (*apimachineryversion.Info, error) {
	serverResp, err := cli.get(ctx, versionPath, nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := &apimachineryversion.Info{}
	err = json.NewDecoder(serverResp.body).Decode(v)
	return v, err
}

func (cli *Client) CreateCluster(ctx context.Context, cluster *v1.Cluster) (*ClustersList, error) {
	return cli.CreateClusterWithPreflightWarnings(ctx, cluster, false, nil)
}

func (cli *Client) CreateClusterWithPreflightWarnings(
	ctx context.Context, cluster *v1.Cluster, acceptWarnings bool, confirmation *v1.PreflightConfirmation,
) (*ClustersList, error) {
	params := url.Values{}
	if acceptWarnings {
		params.Set(v1.AcceptPreflightWarningsParam, "true")
	}
	var header headers
	if confirmation != nil {
		if !v1.ValidPreflightConfirmation(confirmation.HeaderValue()) {
			return nil, fmt.Errorf("unsupported preflight confirmation; check server version")
		}
		header = headers{v1.PreflightConfirmationHeader: {confirmation.HeaderValue()}}
	}
	var created v1.Cluster
	if err := cli.postCluster(ctx, cluster, params, header, &created); err != nil {
		return nil, err
	}
	return &ClustersList{Items: []v1.Cluster{created}}, nil
}

func (cli *Client) PreflightCluster(ctx context.Context, cluster *v1.Cluster) (*v1.ClusterCreatePreview, error) {
	var preview v1.ClusterCreatePreview
	if err := cli.postCluster(ctx, cluster, url.Values{query.ParamDryRun: {"true"}}, nil, &preview); err != nil {
		return nil, err
	}
	return &preview, nil
}

func (cli *Client) postCluster(ctx context.Context, cluster *v1.Cluster, params url.Values, header headers, target any) error {
	clusterClient := *cli
	httpClient := *cli.HTTPClient()
	httpClient.Timeout = max(httpClient.Timeout, v1.ClusterPreflightTimeout+10*time.Second)
	clusterClient.client = &httpClient
	response, err := clusterClient.post(ctx, clustersPath, params, cluster, header)
	defer ensureReaderClosed(response)
	if err != nil {
		return err
	}
	return json.NewDecoder(response.body).Decode(target)
}

func (cli *Client) UpdateCluster(ctx context.Context, cluster *v1.Cluster) error {
	serverResp, err := cli.put(ctx, fmt.Sprintf("%s/%s", clustersPath, cluster.Name), nil, cluster, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return err
	}
	return nil
}

func (cli *Client) CreateUser(ctx context.Context, user *iamv1.User) (*UsersList, error) {
	serverResp, err := cli.post(ctx, usersPath, nil, user, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := iamv1.User{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	users := UsersList{
		Items: []iamv1.User{v},
	}
	return &users, err
}

func (cli *Client) AddOrRemoveNode(ctx context.Context, patchNode *clusteroperation.PatchNodes, clusterName string) (*ClustersList, error) {
	serverResp, err := cli.put(ctx, fmt.Sprintf("%s/%s/%s", clustersPath, clusterName, "nodes"), nil, patchNode, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := v1.Cluster{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	clusters := ClustersList{
		Items: []v1.Cluster{v},
	}
	return &clusters, err
}

// ConvertClusterNodes flips existing cluster nodes between the master and
// worker roles via the standalone conversion entry (2.2-04).
func (cli *Client) ConvertClusterNodes(ctx context.Context, clusterName string, pcn *clusteroperation.PatchConvertNodes) (*ClustersList, error) {
	serverResp, err := cli.put(ctx, fmt.Sprintf("%s/%s/%s", clustersPath, clusterName, "nodes/convert"), nil, pcn, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := v1.Cluster{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	clusters := ClustersList{
		Items: []v1.Cluster{v},
	}
	return &clusters, err
}

func (cli *Client) CreateRole(ctx context.Context, role *iamv1.GlobalRole) (*RoleList, error) {
	serverResp, err := cli.post(ctx, rolesPath, nil, role, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := iamv1.GlobalRole{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	roles := RoleList{
		Items: []iamv1.GlobalRole{v},
	}
	return &roles, err
}

func (cli *Client) DeleteUser(ctx context.Context, name string) error {
	serverResp, err := cli.delete(ctx, fmt.Sprintf("%s/%s", usersPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return err
	}
	return nil
}

func (cli *Client) DeleteRole(ctx context.Context, name string) error {
	serverResp, err := cli.delete(ctx, fmt.Sprintf("%s/%s", rolesPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return err
	}
	return nil
}

// DeleteCluster Delete Cluster with name
// Deprecated. Use DeleteClusterWithQuery instead
func (cli *Client) DeleteCluster(ctx context.Context, name string) error {
	serverResp, err := cli.delete(ctx, fmt.Sprintf("%s/%s", clustersPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return err
	}
	return nil
}

// DeleteClusterWithQuery Delete Cluster with name and custom query parameter
func (cli *Client) DeleteClusterWithQuery(ctx context.Context, name string, queryString url.Values) error {
	serverResp, err := cli.delete(ctx, fmt.Sprintf("%s/%s", clustersPath, name), queryString, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return err
	}
	return nil
}

func (cli *Client) GetPlatformSetting(ctx context.Context) (*v1.DockerRegistry, error) {
	serverResp, err := cli.get(ctx, platformPath, nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := v1.DockerRegistry{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	return &v, err
}

func (cli *Client) GetPublicKey(ctx context.Context) (*v1.WebTerminal, error) {
	serverResp, err := cli.get(ctx, publicKeyPath, nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := v1.WebTerminal{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	return &v, err
}

func (cli *Client) GetComponentMeta(ctx context.Context, query url.Values) (*ComponentMeta, error) {
	serverResp, err := cli.get(ctx, componentMetaPath, query, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := ComponentMeta{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	return &v, err
}

func (cli *Client) GetDeliveryPolicy(ctx context.Context) (*deliveryapis.SupportPolicy, error) {
	serverResp, err := cli.get(ctx, deliveryPolicyPath, nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	policy := &deliveryapis.SupportPolicy{}
	err = json.NewDecoder(serverResp.body).Decode(policy)
	return policy, err
}

func (cli *Client) UpdateDeliveryPolicy(ctx context.Context, policy *deliveryapis.SupportPolicy) (*deliveryapis.SupportPolicy, error) {
	serverResp, err := cli.put(ctx, deliveryPolicyPath, nil, policy, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	updated := &deliveryapis.SupportPolicy{}
	err = json.NewDecoder(serverResp.body).Decode(updated)
	return updated, err
}

func (cli *Client) InstallOrUninstallComponent(
	ctx context.Context,
	cluName string,
	component *corev1.PatchComponents,
) (*ClustersList, error) {
	url := fmt.Sprintf(componentPath, cluName)
	resp, err := cli.patch(ctx, url, nil, component, nil)
	defer ensureReaderClosed(resp)
	if err != nil {
		return nil, err
	}
	clu := v1.Cluster{}
	err = json.NewDecoder(resp.body).Decode(&clu)
	clusters := &ClustersList{
		Items: []v1.Cluster{clu},
	}
	return clusters, err
}

func (cli *Client) UpdateCert(ctx context.Context, cluName string) (*ClustersList, error) {
	u := fmt.Sprintf(clustersCertPath, cluName)
	resp, err := cli.post(ctx, u, nil, nil, nil)
	defer ensureReaderClosed(resp)
	if err != nil {
		return nil, err
	}
	clu := v1.Cluster{}
	err = json.NewDecoder(resp.body).Decode(&clu)
	clusters := &ClustersList{
		Items: []v1.Cluster{clu},
	}
	return clusters, err
}

func (cli *Client) ListBackupsWithCluster(ctx context.Context, clusterName string) (*BackupList, error) {
	serverResp, err := cli.get(ctx, fmt.Sprintf("%s/%s/backups", clustersPath, clusterName), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	backups := BackupList{}
	err = json.NewDecoder(serverResp.body).Decode(&backups)
	return &backups, err
}

func (cli *Client) DescribeBackup(ctx context.Context, backupName string) (*BackupList, error) {
	resp, err := cli.get(ctx, fmt.Sprintf("%s/%s", backupPath, backupName), nil, nil)
	defer ensureReaderClosed(resp)
	if err != nil {
		return nil, err
	}
	bp := v1.Backup{}
	err = json.NewDecoder(resp.body).Decode(&bp)
	backups := BackupList{
		Items: []v1.Backup{bp},
	}
	return &backups, err
}

func (cli *Client) CreateBackup(ctx context.Context, cluName string, backup *v1.Backup) (*BackupList, error) {
	resp, err := cli.post(ctx, fmt.Sprintf("%s/%s/backups", clustersPath, cluName), nil, backup, nil)
	defer ensureReaderClosed(resp)
	if err != nil {
		return nil, err
	}
	bp := v1.Backup{}
	err = json.NewDecoder(resp.body).Decode(&bp)
	backups := BackupList{
		Items: []v1.Backup{bp},
	}
	return &backups, err
}

func (cli *Client) DeleteBackup(ctx context.Context, cluName, backupName string) error {
	resp, err := cli.delete(ctx, fmt.Sprintf("%s/%s/%s/%s", clustersPath, cluName, "backups", backupName), nil, nil)
	defer ensureReaderClosed(resp)
	return err
}

func (cli *Client) CreateBackupPoint(ctx context.Context, point *v1.BackupPoint) (*BackupPointList, error) {
	resp, err := cli.post(ctx, backupPonitPath, nil, point, nil)
	defer ensureReaderClosed(resp)
	if err != nil {
		return nil, err
	}
	bp := v1.BackupPoint{}
	err = json.NewDecoder(resp.body).Decode(&bp)
	backupPonits := BackupPointList{
		Items: []v1.BackupPoint{bp},
	}
	return &backupPonits, err
}

func (cli *Client) DeleteBackupPoint(ctx context.Context, name string) error {
	resp, err := cli.delete(ctx, fmt.Sprintf("%s/%s", backupPonitPath, name), nil, nil)
	defer ensureReaderClosed(resp)
	return err
}

func (cli *Client) CreateRecovery(ctx context.Context, cluName string, recovery *v1.Recovery) (*v1.Recovery, error) {
	resp, err := cli.post(ctx, fmt.Sprintf("%s/%s/%s", clustersPath, cluName, "recovery"), nil, recovery, nil)
	defer ensureReaderClosed(resp)
	if err != nil {
		return nil, err
	}
	r := &v1.Recovery{}
	err = json.NewDecoder(resp.body).Decode(r)
	return r, err
}

func (cli *Client) UpgradeCluster(ctx context.Context, cluName string, upgradeCluster *corev1.ClusterUpgrade) error {
	_, err := cli.SubmitClusterUpgrade(ctx, cluName, upgradeCluster)
	return err
}

// SubmitClusterUpgrade returns the stable operation name, including on an ambiguous admission response.
func (cli *Client) SubmitClusterUpgrade(ctx context.Context, cluName string, upgradeCluster *corev1.ClusterUpgrade) (string, error) {
	resp, err := cli.post(ctx, fmt.Sprintf("%s/%s/%s", clustersPath, cluName, "upgrade"), nil, upgradeCluster, nil)
	defer ensureReaderClosed(resp)
	return resp.header.Get("X-Operation-Name"), err
}

// UpgradeClusterExtension re-installs the k8s-extension package on a running
// cluster via the standalone extension entry (2.6-11).
func (cli *Client) UpgradeClusterExtension(ctx context.Context, cluName string) error {
	resp, err := cli.post(ctx, fmt.Sprintf("%s/%s/%s", clustersPath, cluName, "extension"), nil, nil, nil)
	defer ensureReaderClosed(resp)
	return err
}

func (cli *Client) ListConfigMaps(ctx context.Context, query Queries) (*ConfigMapList, error) {
	serverResp, err := cli.get(ctx, configmapPath, query.ToRawQuery(), nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	cms := ConfigMapList{}
	err = json.NewDecoder(serverResp.body).Decode(&cms)
	return &cms, err
}

func (cli *Client) DescribeConfigMap(ctx context.Context, name string) (*ConfigMapList, error) {
	serverResp, err := cli.get(ctx, fmt.Sprintf("%s/%s", configmapPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	cm := v1.ConfigMap{}
	err = json.NewDecoder(serverResp.body).Decode(&cm)
	cms := ConfigMapList{
		Items: []v1.ConfigMap{cm},
	}
	return &cms, err
}

func (cli *Client) CreateConfigMap(ctx context.Context, cm *v1.ConfigMap) (*ConfigMapList, error) {
	serverResp, err := cli.post(ctx, configmapPath, nil, cm, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := v1.ConfigMap{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	cms := ConfigMapList{
		Items: []v1.ConfigMap{v},
	}
	return &cms, err
}

func (cli *Client) DeleteConfigMap(ctx context.Context, name string) error {
	serverResp, err := cli.delete(ctx, fmt.Sprintf("%s/%s", configmapPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return err
	}
	return nil
}

func (cli *Client) UpdateConfigMap(ctx context.Context, cm *v1.ConfigMap) (*ConfigMapList, error) {
	serverResp, err := cli.put(ctx, fmt.Sprintf("%s/%s", configmapPath, cm.Name), nil, cm, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := v1.ConfigMap{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	cms := ConfigMapList{
		Items: []v1.ConfigMap{v},
	}
	return &cms, err
}

func (cli *Client) CreateTemplate(ctx context.Context, template *v1.Template) (*TemplateList, error) {
	serverResp, err := cli.post(ctx, templatePath, nil, template, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := v1.Template{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	list := TemplateList{
		Items: []v1.Template{v},
	}
	return &list, err
}

func (cli *Client) DeleteTemplate(ctx context.Context, name string) error {
	serverResp, err := cli.delete(ctx, fmt.Sprintf("%s/%s", templatePath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	return err
}

func (cli *Client) UpdateTemplate(ctx context.Context, template *v1.Template) (*TemplateList, error) {
	serverResp, err := cli.put(ctx, fmt.Sprintf("%s/%s", templatePath, template.Name), nil, template, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := v1.Template{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	list := TemplateList{
		Items: []v1.Template{v},
	}
	return &list, err
}

func (cli *Client) ListTemplate(ctx context.Context, query Queries) (*TemplateList, error) {
	serverResp, err := cli.get(ctx, templatePath, query.ToRawQuery(), nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	list := TemplateList{}
	err = json.NewDecoder(serverResp.body).Decode(&list)
	return &list, err
}

func (cli *Client) DescribeTemplate(ctx context.Context, name string) (*TemplateList, error) {
	serverResp, err := cli.get(ctx, fmt.Sprintf("%s/%s", templatePath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := v1.Template{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	list := TemplateList{
		Items: []v1.Template{v},
	}
	return &list, err
}

// StreamList issues a list request and returns the raw response body for
// streaming consumption; callers pass watch=true via the query to receive a
// WatchEvent stream. The caller owns the returned body and must close it.
func (cli *Client) StreamList(ctx context.Context, path string, query Queries) (io.ReadCloser, error) {
	serverResp, err := cli.get(ctx, path, query.ToRawQuery(), nil)
	if err != nil {
		ensureReaderClosed(serverResp)
		if serverResp.statusCode == http.StatusGone {
			return nil, &apierror.StatusError{Code: http.StatusGone, Message: err.Error()}
		}
		return nil, err
	}
	return serverResp.body, nil
}

func (cli *Client) CreateRegistry(ctx context.Context, registry *v1.Registry) (*v1.RegistryList, error) {
	serverResp, err := cli.post(ctx, registryPath, nil, registry, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	v := v1.Registry{}
	err = json.NewDecoder(serverResp.body).Decode(&v)
	registries := v1.RegistryList{
		Items: []v1.Registry{v},
	}
	return &registries, err
}

func (cli *Client) DeleteRegistry(ctx context.Context, name string) error {
	serverResp, err := cli.delete(ctx, fmt.Sprintf("%s/%s", registryPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return err
	}
	return nil
}

func (cli *Client) DescribeRegistries(ctx context.Context, name string) (*v1.RegistryList, error) {
	serverResp, err := cli.get(ctx, fmt.Sprintf(describeRegistryPath, name), nil, nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	registries := v1.RegistryList{}
	registry := v1.Registry{}
	err = json.NewDecoder(serverResp.body).Decode(&registry)
	registries.Items = append(registries.Items, registry)
	return &registries, err
}

func (cli *Client) ListRegistries(ctx context.Context, query Queries) (*v1.RegistryList, error) {
	serverResp, err := cli.get(ctx, registryPath, query.ToRawQuery(), nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	registries := v1.RegistryList{}
	err = json.NewDecoder(serverResp.body).Decode(&registries)
	return &registries, err
}

func (cli *Client) ListRegion(ctx context.Context, query Queries) (*v1.RegionList, error) {
	serverResp, err := cli.get(ctx, regionPath, query.ToRawQuery(), nil)
	defer ensureReaderClosed(serverResp)
	if err != nil {
		return nil, err
	}
	regions := v1.RegionList{}
	err = json.NewDecoder(serverResp.body).Decode(&regions)
	return &regions, err
}

// GetStepNodeLog fetches the log for a specific operation/step/node with byte offset.
func (cli *Client) GetOperationTaskLog(ctx context.Context, taskName string, offset int64) (*oplog.LogContentResponse, error) {
	v := url.Values{}
	v.Set("offset", fmt.Sprintf("%d", offset))
	serverResp, err := cli.get(ctx, fmt.Sprintf("%s/%s/logs", operationTaskPath, url.PathEscape(taskName)), v, nil)
	if err != nil {
		return nil, err
	}
	defer ensureReaderClosed(serverResp)
	var taskLog oplog.LogContentResponse
	if err := json.NewDecoder(serverResp.body).Decode(&taskLog); err != nil {
		return nil, err
	}
	return &taskLog, nil
}

// RetryOperation retries an eligible terminal operation using CAS preconditions.
func (cli *Client) RetryOperation(ctx context.Context, op *operationsv1alpha1.Operation) (*operationsv1alpha1.Operation, error) {
	return cli.controlOperation(ctx, op, "retry")
}

// CancelOperation requests cancellation without interrupting an already running Task.
func (cli *Client) CancelOperation(ctx context.Context, op *operationsv1alpha1.Operation) (*operationsv1alpha1.Operation, error) {
	return cli.controlOperation(ctx, op, "cancel")
}

func (cli *Client) controlOperation(
	ctx context.Context,
	op *operationsv1alpha1.Operation,
	action string,
) (*operationsv1alpha1.Operation, error) {
	request := &operationsv1alpha1.OperationControlRequest{UID: op.UID, ResourceVersion: op.ResourceVersion}
	serverResp, err := cli.post(ctx, fmt.Sprintf("%s/%s/%s", operationPath, op.Name, action), nil, request, nil)
	if err != nil {
		return nil, err
	}
	defer ensureReaderClosed(serverResp)
	updated := &operationsv1alpha1.Operation{}
	err = json.NewDecoder(serverResp.body).Decode(updated)
	return updated, err
}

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

package v1

import (
	"net/http"

	"github.com/kubeclipper/kubeclipper/pkg/authorization/authorizer"

	"github.com/kubeclipper/kubeclipper/pkg/clusteroperation"

	"github.com/kubeclipper/kubeclipper/pkg/authentication/auth"
	"github.com/kubeclipper/kubeclipper/pkg/models/core"
	"github.com/kubeclipper/kubeclipper/pkg/simple/generic"

	"github.com/kubeclipper/kubeclipper/pkg/server/runtime"

	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"

	"github.com/kubeclipper/kubeclipper/pkg/models/platform"

	"github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/models/lease"

	"github.com/emicklei/go-restful"
	restfulspec "github.com/emicklei/go-restful-openapi"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/kubeclipper/kubeclipper/pkg/models"
	operationv2 "github.com/kubeclipper/kubeclipper/pkg/models/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	agentclient "github.com/kubeclipper/kubeclipper/pkg/simple/client/agent"
)

var GroupVersion = schema.GroupVersion{Group: corev1.GroupName, Version: "v1"}

const (
	CoreClusterTag = "Core-Cluster"
	CoreNodeTag    = "Core-Node"
	CoreRegionTag  = "Core-Region"
)

/*
this is how set up web service route only
in that case cli tool can simply call it to get api route by pass in a nil parameter
*/
func SetupWebService(h *handler) *restful.WebService {
	webservice := runtime.NewWebService(GroupVersion)

	webservice.Route(webservice.GET("/clusters").
		To(h.ListClusters).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("List clusters.").
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterWatch, "watch request").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterTimeoutSeconds, "watch timeout seconds").
			DataType("integer").
			DefaultValue("60").
			Required(false)).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}))

	webservice.Route(webservice.GET("/clusters/{name}/terminal").
		To(h.SSHToPod).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("kubectl web terminal").
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(ParameterToken, "auth token").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.GET("/clusters/{name}/namespace/{namespace}/pods/{pod}/exec").
		To(h.ExecPod).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("exec pod container command").
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Param(webservice.PathParameter("namespace", "cluster namespace").
			Required(true).
			DataType("string")).
		Param(webservice.PathParameter("pod", "pod name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter("container", "container name,can be ignored when there is only one container").
			Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter("command", "by default, a terminal is opened using shell command").
			Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(ParameterToken, "auth token").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.POST("/clusters").
		To(h.CreateClusters).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Create clusters.").
		Reads(corev1.Cluster{}).
		Param(webservice.QueryParameter("timeout", "operation timeout in seconds (60–86400, default 5400)").
			Required(false).DataType("integer")).
		Param(webservice.QueryParameter(query.ParamDryRun, "preview OCI artifacts and node preflight without creating the cluster").
			Required(false).DataType("boolean")).
		Param(webservice.QueryParameter(corev1.AcceptPreflightWarningsParam, "accept cluster preflight warnings").
			Required(false).DataType("boolean")).
		Param(webservice.HeaderParameter(corev1.PreflightConfirmationHeader, "v1:<planDigest>:<warningDigest> from dryRun; required to accept warnings").Required(false).DataType("string")).
		Returns(http.StatusBadRequest, "Invalid cluster request, timeout or confirmation header", nil).
		Returns(http.StatusConflict, "PreflightChanged", clusterPreflightRejection{}).
		Returns(http.StatusUnprocessableEntity, "Preflight failed, unverified or not acknowledged", clusterPreflightRejection{}).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.ClusterCreatePreview{}))

	webservice.Route(webservice.PUT("/clusters/{name}").
		To(h.UpdateClusters).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Update clusters.").
		Reads(corev1.Cluster{}).
		Param(webservice.PathParameter("name", "cluster name")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run update clusters").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.DELETE("/clusters/{name}").
		To(h.DeleteCluster).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Delete clusters.").
		Param(webservice.PathParameter("name", "cluster name")).
		Param(webservice.QueryParameter(query.ParameterForce, "force delete cluster, will ignore operation error").
			Required(false).DataType("boolean").DefaultValue("false")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run delete clusters").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.GET("/clusters/{name}").
		To(h.DescribeCluster).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Describe cluster.").
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Cluster{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.POST("/clusters/{name}/certification").
		To(h.UpdateClusterCertification).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Update certification of cluster.").
		Reads(corev1.Cluster{}).
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter("timeout", "operation timeout in seconds").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Cluster{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.GET("/clusters/{name}/kubeconfig").
		To(h.GetKubeConfig).
		Produces("text/plain", restful.MIME_JSON).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Get kubeconfig file").
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter("proxy", "use kubeClipper proxy").
			Required(false).DataType("boolean").DefaultValue("false")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), "").
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.PUT("/clusters/{name}/nodes").
		To(h.AddOrRemoveNodes).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Add or remove cluster node.").
		Reads(clusteroperation.PatchNodes{}).
		Param(webservice.QueryParameter("timeout", "operation timeout in seconds (60–86400, default 5400)").
			Required(false).DataType("integer")).
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Returns(http.StatusBadRequest, "Invalid node change request or operation timeout", nil).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Cluster{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.PUT("/clusters/{name}/nodes/convert").
		To(h.ConvertNodes).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Convert cluster nodes between master and worker roles.").
		Reads(clusteroperation.PatchConvertNodes{}).
		Param(webservice.QueryParameter("timeout", "operation timeout in seconds (60–86400, default 5400)").
			Required(false).DataType("integer")).
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Returns(http.StatusBadRequest, "Invalid node change request or operation timeout", nil).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Cluster{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.GET("/clusters/{name}/backups").
		To(h.ListBackupsWithCluster).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("List backups.").
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.POST("/clusters/{name}/backups").
		To(h.CreateBackup).
		Param(webservice.HeaderParameter("Idempotency-Key", "Stable request ID; reuse for retries with identical parameters").Required(false)).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Create backups.").
		Reads(corev1.Backup{}).
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run create clusters").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Backup{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.DELETE("/clusters/{cluster}/backups/{backup}").
		To(h.DeleteBackup).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Delete backups.").
		Param(webservice.PathParameter("cluster", "cluster name")).
		Param(webservice.PathParameter("backup", "backup name")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run create clusters").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.PUT("/clusters/{cluster}/backups/{backup}").
		To(h.UpdateBackup).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Update backups.").
		Param(webservice.PathParameter("cluster", "cluster name")).
		Param(webservice.PathParameter("backup", "backup name")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Backup{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.POST("/clusters/{cluster}/recovery").
		To(h.CreateRecovery).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("create recovery.").
		Reads(corev1.Recovery{}).
		Param(webservice.PathParameter("cluster", "cluster name")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Recovery{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.PATCH("/clusters/{cluster}/plugins").
		To(h.InstallOrUninstallPlugins).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Install or uninstall plugins").
		Reads(PatchComponents{}).
		Param(webservice.PathParameter("cluster", "cluster name")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Cluster{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.POST("/clusters/{name}/extension").
		To(h.UpgradeClusterExtension).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Re-install the k8s-extension package on a running cluster (standalone entry, 2.6-11)").
		Param(webservice.PathParameter(query.ParameterName, "cluster name")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Operation{}).
		Returns(http.StatusBadRequest, http.StatusText(http.StatusBadRequest), errors.HTTPError{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.POST("/nodes").
		To(h.CreateNode).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreNodeTag}).
		Doc("Register a node.").
		Reads(corev1.Node{}).
		Returns(http.StatusCreated, http.StatusText(http.StatusCreated), corev1.Node{}))

	webservice.Route(webservice.GET("/nodes").
		To(h.ListNodes).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreNodeTag}).
		Doc("List nodes.").
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterWatch, "watch request").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterTimeoutSeconds, "watch timeout seconds").
			DataType("integer").
			DefaultValue("60").
			Required(false)).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}))

	webservice.Route(webservice.GET("/regions").
		To(h.ListRegions).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreRegionTag}).
		Doc("List regions.").
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterWatch, "watch request").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterTimeoutSeconds, "watch timeout seconds").
			DataType("integer").
			DefaultValue("60").
			Required(false)).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}))

	webservice.Route(webservice.GET("/regions/{name}").
		To(h.DescribeRegion).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreRegionTag}).
		Doc("Describe region.").
		Param(webservice.PathParameter(query.ParameterName, "region name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Region{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.GET("/nodes/{name}").
		To(h.DescribeNode).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreNodeTag}).
		Doc("Describe nodes.").
		Param(webservice.PathParameter(query.ParameterName, "node name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Node{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.PUT("/nodes/{name}/status").
		To(h.UpdateNodeStatus).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreNodeTag}).
		Doc("Update node status.").
		Param(webservice.PathParameter(query.ParameterName, "node name")).
		Reads(corev1.Node{}).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Node{}))

	webservice.Route(webservice.PATCH("/nodes/{name}/disable").
		To(h.DisableNode).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreNodeTag}).
		Doc("Disable nodes.").
		Param(webservice.PathParameter(query.ParameterName, "node name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Node{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.PATCH("/nodes/{name}/enable").
		To(h.EnableNode).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreNodeTag}).
		Doc("Enable nodes.").
		Param(webservice.PathParameter(query.ParameterName, "node name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Node{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.DELETE("/nodes/{name}").
		To(h.DeleteNode).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreNodeTag}).
		Doc("Delete node.").
		Param(webservice.PathParameter(query.ParameterName, "node name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.POST("/clusters/{name}/upgrade").
		To(h.UpgradeCluster).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("upgrade cluster.").
		Reads(ClusterUpgrade{}).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run upgrade cluster.").
			Required(false).DataType("boolean")).
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.PATCH("/clusters/{name}/status").
		To(h.ResetClusterStatus).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("reset cluster status.").
		Param(webservice.QueryParameter("cancelUpgrade", "Cancel the named unpublished upgrade reservation.").Required(false).DataType("string")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run upgrade cluster.").
			Required(false).DataType("boolean")).
		Param(webservice.PathParameter(query.ParameterName, "cluster name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.GET("/servers").To(h.servers).Doc("Registered KC servers"))
	webservice.Route(webservice.GET("/serverendpoints").To(h.discoverServerEndpoints).Doc("Agent API discovery"))
	webservice.Route(webservice.POST("/servers").To(h.changeServer).Doc("Register or update a KC server"))
	webservice.Route(webservice.GET("/leases").
		To(h.ListLeases).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreRegionTag}).
		Doc("List leases.").
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterWatch, "watch request").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterTimeoutSeconds, "watch timeout seconds").
			DataType("integer").
			DefaultValue("60").
			Required(false)).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}))

	webservice.Route(webservice.POST("/leases").
		To(h.CreateLease).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreRegionTag}).
		Doc("Create a lease.").
		Reads(coordinationv1.Lease{}).
		Returns(http.StatusCreated, http.StatusText(http.StatusCreated), coordinationv1.Lease{}))

	webservice.Route(webservice.GET("/leases/{name}").
		To(h.DescribeLease).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreRegionTag}).
		Doc("Describe a lease.").
		Param(webservice.PathParameter(query.ParameterName, "lease name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter("namespace", "lease namespace").
			Required(false).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), coordinationv1.Lease{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.PUT("/leases/{name}").
		To(h.UpdateLease).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreRegionTag}).
		Doc("Update a lease.").
		Reads(coordinationv1.Lease{}).
		Param(webservice.PathParameter(query.ParameterName, "lease name").Required(true).DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), coordinationv1.Lease{}))

	webservice.Route(webservice.GET("/backups").
		To(h.ListBackups).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreRegionTag}).
		Doc("List backups.").
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterWatch, "watch request").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterTimeoutSeconds, "watch timeout seconds").
			DataType("integer").
			DefaultValue("60").
			Required(false)).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}))

	webservice.Route(webservice.GET("/backups/{name}").
		To(h.DescribeBackup).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreRegionTag}).
		Doc("Describe backup.").
		Param(webservice.PathParameter(query.ParameterName, "backup name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Backup{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.GET("/nodes/{name}/terminal").
		To(h.SSHToNode).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreRegionTag}).
		Doc("connector node with ssh protocol").
		Param(webservice.PathParameter(query.ParameterName, "node name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(ParameterToken, "auth token").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(ParameterMsg, "user name, password, port").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(ParameterCols, "terminal cols").
			Required(false).
			DefaultValue("150").
			DataType("integer")).
		Param(webservice.QueryParameter(ParameterRows, "terminal rows").
			Required(false).
			DefaultValue("35").
			DataType("integer")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil).
		Returns(http.StatusExpectationFailed, http.StatusText(http.StatusExpectationFailed), errors.HTTPError{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), errors.HTTPError{}))

	if h != nil && h.dnsEnabled {
		webservice.Route(webservice.GET("/domains").
			To(h.ListDomains).
			Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
			Doc("List domains.").
			Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
				Required(false).
				DataFormat("limit=%d,page=%d").
				DefaultValue("limit=10,page=1")).
			Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
				Required(false).
				DataFormat("labelSelector=%s=%s")).
			Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
				Required(false).
				DataFormat("fieldSelector=%s=%s")).
			Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
				DataType("boolean")).
			Param(webservice.QueryParameter(query.ParameterWatch, "watch request").Required(false).
				DataType("boolean")).
			Param(webservice.QueryParameter(query.ParameterTimeoutSeconds, "watch timeout seconds").
				DataType("integer").
				DefaultValue("60").
				Required(false)).
			Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}))

		webservice.Route(webservice.GET("/domains/{name}").
			To(h.GetDomain).
			Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
			Doc("Describe domain.").
			Param(webservice.PathParameter(query.ParameterName, "domain").
				Required(true).
				DataType("string")).
			Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Domain{}).
			Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

		webservice.Route(webservice.POST("/domains").To(h.CreateDomains).Doc("Create a DNS domain.").
			Reads(dnsDomainCreate{}).Returns(http.StatusCreated, http.StatusText(http.StatusCreated), corev1.Domain{}))
		webservice.Route(webservice.PUT("/domains/{name}").To(h.UpdateDomain).Doc("Update DNS domain settings.").
			Reads(dnsDomainUpdate{}).Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Domain{}))
		webservice.Route(webservice.DELETE("/domains/{name}").To(h.DeleteDomain).Doc("Schedule DNS domain removal.").
			Returns(http.StatusAccepted, http.StatusText(http.StatusAccepted), nil))

		webservice.Route(webservice.POST("/domains/{name}/cleanup").To(h.ConfirmDNSCleanup).Doc("Confirm cleanup of an unavailable DNS target.").
			Reads(dnsCleanupConfirmation{}).Returns(http.StatusNoContent, http.StatusText(http.StatusNoContent), nil))

		webservice.Route(webservice.GET("/domains/{name}/records").To(h.ListRecords).Doc("List DNS records.").
			Returns(http.StatusOK, http.StatusText(http.StatusOK), dnsRecordList{}))
		webservice.Route(webservice.GET("/domains/{name}/records/{subdomain}").To(h.GetRecord).Doc("Get a DNS record.").
			Returns(http.StatusOK, http.StatusText(http.StatusOK), dnsRecordResult{}))
		webservice.Route(webservice.POST("/domains/{name}/records").To(h.CreateRecords).Doc("Create a DNS record.").
			Reads(dnsRecordCreate{}).Returns(http.StatusCreated, http.StatusText(http.StatusCreated), dnsRecordResult{}))
		webservice.Route(webservice.PUT("/domains/{name}/records/{subdomain}").To(h.UpdateRecord).Doc("Update a DNS record.").
			Reads(dnsRecordUpdate{}).Returns(http.StatusOK, http.StatusText(http.StatusOK), dnsRecordResult{}))
		webservice.Route(webservice.DELETE("/domains/{name}/records/{subdomain}").To(h.DeleteRecord).Doc("Delete a DNS record.").
			Returns(http.StatusNoContent, http.StatusText(http.StatusNoContent), nil))

	}

	webservice.Route(webservice.GET("/templates").
		To(h.ListTemplates).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("List templates.").
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.GET("/templates/{name}").
		To(h.DescribeTemplate).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Describe template.").
		Param(webservice.PathParameter(query.ParameterName, "name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Template{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.POST("/templates").
		To(h.CreateTemplate).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Create template.").
		Reads(corev1.Template{}).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Template{}).
		Returns(http.StatusBadRequest, http.StatusText(http.StatusBadRequest), errors.HTTPError{}).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.HEAD("/templates").
		To(h.CheckTemplateExists).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("check templates exists.").
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), nil))

	webservice.Route(webservice.PUT("/templates/{name}").
		To(h.UpdateTemplate).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Update template.").
		Reads(corev1.Template{}).
		Param(webservice.PathParameter(query.ParameterName, "name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Template{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.DELETE("/templates/{name}").
		To(h.DeleteTemplate).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Delete template.").
		Param(webservice.PathParameter(query.ParameterName, "name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.GET("/backuppoints").
		Doc("List of backup point").
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		To(h.ListBackupPoints).
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterFuzzySearch, "fuzzy search conditions").
			DataFormat("foo~bar,bar~baz").
			Required(false)).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.GET("/backuppoints/{name}").
		Doc("Get a backup point by name").
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Param(webservice.PathParameter(query.ParameterName, "backup point name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		To(h.DescribeBackupPoint).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.BackupPoint{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), errors.HTTPError{}).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.POST("/backuppoints").
		Doc("Create a backup point").
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		To(h.CreateBackupPoint).
		Reads(corev1.BackupPoint{}).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.BackupPoint{}).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.PUT("/backuppoints/{name}").
		To(h.UpdateBackupPoint).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Update backup point.").
		Param(webservice.PathParameter("name", "backup point name")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.BackupPoint{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.DELETE("/backuppoints/{name}").
		To(h.DeleteBackupPoint).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Delete a backup point.").
		Param(webservice.PathParameter(query.ParameterName, "backup point").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.GET("/cronbackups").
		Doc("List of cronbackup.").
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		To(h.ListCronBackups).
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterFuzzySearch, "fuzzy search conditions").
			DataFormat("foo~bar,bar~baz").
			Required(false)).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.GET("/cronbackups/{name}").
		Doc("Get a cronbackup by name.").
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Param(webservice.PathParameter(query.ParameterName, "cronbackup name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		To(h.DescribeCronBackup).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.CronBackup{}).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.POST("/cronbackups").
		Doc("Create a cronbackup.").
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		To(h.CreateCronBackup).
		Reads(corev1.CronBackup{}).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.CronBackup{}).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.PUT("/cronbackups/{name}").
		To(h.UpdateCronBackup).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Update cronbackup.").
		Param(webservice.PathParameter(query.ParameterName, "cronbackup name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.CronBackup{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.DELETE("/cronbackups/{name}").
		To(h.DeleteCronBackup).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Delete a cronbackup.").
		Param(webservice.PathParameter(query.ParameterName, "cronbackup name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.PATCH("/cronbackups/{name}/enable").
		To(h.EnableCronBackup).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("enable a cronbackup.").
		Param(webservice.PathParameter(query.ParameterName, "cronbackup name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.PATCH("/cronbackups/{name}/disable").
		To(h.DisableCronBackup).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("disable a cronbackup.").
		Param(webservice.PathParameter(query.ParameterName, "cronbackup name").
			Required(true).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil).
		Returns(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), errors.HTTPError{}))

	webservice.Route(webservice.GET("/cronbackups/{name}/backups").
		To(h.ListBackupsWithCronBackup).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("List backups created by cronBackup.").
		Param(webservice.PathParameter(query.ParameterName, "cronBackup name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.GET("/configmaps").
		To(h.ListConfigMaps).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("List configmaps.").
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterWatch, "watch request").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterTimeoutSeconds, "watch timeout seconds").
			DataType("integer").
			DefaultValue("60").
			Required(false)).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}))

	webservice.Route(webservice.POST("/configmaps").
		To(h.CreateConfigMap).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Create configmap.").
		Reads(corev1.ConfigMap{}).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run create configmap").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.ConfigMap{}))

	webservice.Route(webservice.PUT("/configmaps/{name}").
		To(h.UpdateConfigMap).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Update configmaps.").
		Reads(corev1.ConfigMap{}).
		Param(webservice.PathParameter("name", "configmap name")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run update configmaps").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.DELETE("/configmaps/{name}").
		To(h.DeleteConfigMap).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Delete configmaps.").
		Param(webservice.PathParameter("name", "configmap name")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run delete configmaps").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.GET("/configmaps/{name}").
		To(h.DescribeConfigMap).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Describe configmaps.").
		Param(webservice.PathParameter(query.ParameterName, "configmaps name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.ConfigMap{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.GET("/cloudproviders").
		To(h.ListCloudProviders).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("List cloudProviders.").
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFuzzySearch, "fuzzy search conditions").
			DataFormat("foo~bar,bar~baz").
			Required(false)).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterWatch, "watch request").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterTimeoutSeconds, "watch timeout seconds").
			DataType("integer").
			DefaultValue("60").
			Required(false)).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}))

	webservice.Route(webservice.POST("/cloudproviders/precheck").
		To(h.PreCheckCloudProvider).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Check cloudProvider params is ok").
		Reads(corev1.CloudProvider{}).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run Check cloudProvider params").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.POST("/cloudproviders").
		To(h.CreateCloudProvider).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Create cloudProvider.").
		Reads(corev1.CloudProvider{}).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run create cloudProvider").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.CloudProvider{}))

	webservice.Route(webservice.PUT("/cloudproviders/{name}").
		To(h.UpdateCloudProvider).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Update cloudProvider.").
		Reads(corev1.CloudProvider{}).
		Param(webservice.PathParameter("name", "cloudProvider name")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run update cloudProvider").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.POST("/cloudproviders/{name}/sync").
		To(h.SyncCloudProvider).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Sync cloudProvider.").
		Reads(corev1.CloudProvider{}).
		Param(webservice.PathParameter("name", "cloudProvider name")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run sync cloudProvider").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.DELETE("/cloudproviders/{name}").
		To(h.DeleteCloudProvider).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Delete cloudProvider.").
		Param(webservice.PathParameter("name", "cloudProvider name")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run delete cloudProvider").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.GET("/cloudproviders/{name}").
		To(h.DescribeCloudProvider).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Describe cloudProvider.").
		Param(webservice.PathParameter(query.ParameterName, "cloudProvider name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.CloudProvider{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	webservice.Route(webservice.GET("/registries").
		To(h.ListRegistry).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("List Registries.").
		Param(webservice.QueryParameter(query.PagingParam, "paging query, e.g. limit=100,page=1").
			Required(false).
			DataFormat("limit=%d,page=%d").
			DefaultValue("limit=10,page=1")).
		Param(webservice.QueryParameter(query.ParameterLabelSelector, "resource filter by metadata label").
			Required(false).
			DataFormat("labelSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParameterFieldSelector, "resource filter by field").
			Required(false).
			DataFormat("fieldSelector=%s=%s")).
		Param(webservice.QueryParameter(query.ParamReverse, "resource sort reverse or not").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterWatch, "watch request").Required(false).
			DataType("boolean")).
		Param(webservice.QueryParameter(query.ParameterTimeoutSeconds, "watch timeout seconds").
			DataType("integer").
			DefaultValue("60").
			Required(false)).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), models.PageableResponse{}))

	webservice.Route(webservice.POST("/registries").
		To(h.CreateRegistry).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Create registry.").
		Reads(corev1.Registry{}).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run create registry").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Registry{}))

	webservice.Route(webservice.PUT("/registries/{name}").
		To(h.UpdateRegistry).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Update registry.").
		Reads(corev1.Registry{}).
		Param(webservice.PathParameter("name", "registry name")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run update registry").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.DELETE("/registries/{name}").
		To(h.DeleteRegistry).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Delete registry.").
		Param(webservice.PathParameter("name", "registry name")).
		Param(webservice.QueryParameter(query.ParamDryRun, "dry run delete registry").
			Required(false).DataType("boolean")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), nil))

	webservice.Route(webservice.GET("/registry/{name}").
		To(h.DescribeRegistry).
		Metadata(restfulspec.KeyOpenAPITags, []string{CoreClusterTag}).
		Doc("Describe registry.").
		Param(webservice.PathParameter(query.ParameterName, "registry name").
			Required(true).
			DataType("string")).
		Param(webservice.QueryParameter(query.ParameterResourceVersion, "resource version to query").
			Required(false).
			DataType("string")).
		Returns(http.StatusOK, http.StatusText(http.StatusOK), corev1.Registry{}).
		Returns(http.StatusNotFound, http.StatusText(http.StatusNotFound), nil))

	return webservice
}

func AddToContainer(c *restful.Container, clusterOperator cluster.Operator,
	operationV2Store operationv2.Store, platformOperator platform.Operator, leaseOperator lease.Operator,
	coreOperator core.Operator, tokenOperator auth.TokenManagementInterface,
	conf *generic.ServerRunOptions, authz authorizer.Authorizer, dnsEnabled bool) error {
	h := newHandler(conf, clusterOperator, leaseOperator, operationV2Store, platformOperator, coreOperator, tokenOperator)
	var err error
	h.preflightClient, err = agentclient.NewClient(conf.CACertFile, conf.TLSCertFile, conf.TLSPrivateKey, corev1.ClusterPreflightTimeout)
	if err != nil {
		return err
	}
	h.authz = authz
	h.dnsEnabled = dnsEnabled
	webservice := SetupWebService(h)
	c.Add(webservice)
	return nil
}

// ClusterConfirmationCORS advertises the POST headers to the front proxy.
// Origin authorization remains with the proxy; never reflect arbitrary origins.
func ClusterConfirmationCORS(req *restful.Request, resp *restful.Response, chain *restful.FilterChain) {
	if req.Request.Method == http.MethodOptions && req.Request.URL.Path == runtime.APIRootPath+"/"+GroupVersion.String()+"/clusters" && req.HeaderParameter("Access-Control-Request-Method") == http.MethodPost {
		resp.AddHeader("Access-Control-Allow-Headers", "Authorization, Content-Type, "+corev1.PreflightConfirmationHeader)
		resp.AddHeader("Access-Control-Allow-Methods", http.MethodPost)
		resp.WriteHeader(http.StatusNoContent)
		return
	}
	chain.ProcessFilter(req, resp)
}

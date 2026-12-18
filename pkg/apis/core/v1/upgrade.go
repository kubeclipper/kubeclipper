package v1

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/emicklei/go-restful"
	"github.com/google/uuid"
	apimachineryErrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/kubeclipper/kubeclipper/pkg/component"
	deliveryapis "github.com/kubeclipper/kubeclipper/pkg/delivery/apis"
	builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/validation"
	"github.com/kubeclipper/kubeclipper/pkg/server/restplus"
)

func (h *handler) UpgradeCluster(request *restful.Request, response *restful.Response) {
	name := request.PathParameter(query.ParameterName)
	body := &ClusterUpgrade{}
	decoder := json.NewDecoder(request.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(body); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	clu, err := h.clusterOperator.GetClusterEx(request.Request.Context(), name, "")
	if err != nil {
		if apimachineryErrors.IsNotFound(err) {
			restplus.HandleNotFound(response, request, err)
			return
		}
		restplus.HandleInternalError(response, request, err)
		return
	}
	if err := validation.ValidateKubernetesUpgradeVersion(clu.Name, clu.KubernetesVersion, body.Version); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}

	singleNode := len(clu.Masters) == 1 && len(clu.Workers) == 0
	if singleNode != body.SingleNodeMaintenance {
		restplus.HandleBadRequest(response, request, fmt.Errorf("single-node upgrades require singleNodeMaintenance=true, which allows downtime and Pod deletion bypassing all affected PDBs; this option is only valid for a single-node cluster"))
		return
	}
	dryRun := query.GetBoolValueWithDefault(request, query.ParamDryRun, false)
	ctx := request.Request.Context()
	timeout := v1.DefaultOperationTimeoutSecs
	if raw := request.QueryParameter("timeout"); raw != "" {
		timeout = raw
	}
	if err = validateOperationTimeout(timeout); err != nil {
		restplus.HandleBadRequest(response, request, err)
		return
	}
	seconds, _ := strconv.ParseInt(timeout, 10, 64)
	timeout = strconv.FormatInt(seconds, 10)
	active := clu.Status.Upgrade
	if clu.UID == "" || clu.ResourceVersion == "" || !clu.DeletionTimestamp.IsZero() || len(clu.PendingOperations) > 0 ||
		(active == nil && clu.Status.Phase != v1.ClusterRunning) || (active != nil && (clu.Status.Phase != v1.ClusterUpgrading || active.TargetVersion != body.Version || active.Timeout != timeout || active.SingleNodeMaintenance != body.SingleNodeMaintenance)) {
		restplus.HandleConflict(response, request, fmt.Errorf("cluster %s is not available for this upgrade", name))
		return
	}
	if active == nil {
		list, listErr := h.operationV2Store.ListOperations(ctx, clu.UID, "")
		if listErr != nil {
			restplus.HandleInternalError(response, request, listErr)
			return
		}
		for _, op := range list.Items {
			if !op.Status.Phase.IsTerminal() || op.Spec.RetryGeneration != op.Status.ObservedRetryGeneration {
				restplus.HandleConflict(response, request, fmt.Errorf("operation %s is active", op.Name))
				return
			}
		}
	}
	snapshot := clu.DeepCopy()
	inputs, err := builder.ReadUpgradeInputs(ctx, snapshot, h.clusterOperator)
	if err != nil {
		restplus.HandleConflict(response, request, err)
		return
	}
	u := active
	if u == nil {
		inputs.Metadata.KubeVersion = body.Version
		planCtx, resolveErr := h.withResolvedArtifactPlan(ctx, inputs.Metadata, snapshot, v1.ActionUpgrade)
		if resolveErr != nil {
			restplus.HandleBadRequest(response, request, resolveErr)
			return
		}
		target, encodeErr := deliveryapis.EncodeResolvedArtifactPlan(component.GetResolvedArtifactPlan(planCtx).(*deliveryapis.ResolvedArtifactPlan))
		if encodeErr != nil {
			restplus.HandleInternalError(response, request, encodeErr)
			return
		}
		u = &v1.UpgradeStatus{OperationName: uuid.New().String(), SourceVersion: clu.KubernetesVersion, TargetVersion: body.Version, TargetPlan: target, Format: builder.UpgradeFormat, Timeout: timeout, Sponsor: buildOperationSponsor(h.genericConfig), SingleNodeMaintenance: body.SingleNodeMaintenance, Stage: "Reserved"}
	}
	if _, err = inputs.Build(ctx, snapshot, u); err != nil {
		if active != nil {
			restplus.HandleConflict(response, request, err)
		} else {
			restplus.HandleBadRequest(response, request, err)
		}
		return
	}
	if dryRun {
		response.WriteHeader(http.StatusOK)
		return
	}
	if active == nil {
		winner, reserveErr := builder.ReserveUpgrade(ctx, h.clusterOperator, clu, inputs, u)
		if reserveErr != nil {
			if apimachineryErrors.IsConflict(reserveErr) {
				restplus.HandleConflict(response, request, reserveErr)
				return
			}
			response.AddHeader("X-Operation-Name", u.OperationName)
			_ = response.WriteErrorString(http.StatusServiceUnavailable, reserveErr.Error())
			return
		}
		u = winner
	}
	response.AddHeader("X-Operation-Name", u.OperationName)
	response.WriteHeader(http.StatusOK)
}

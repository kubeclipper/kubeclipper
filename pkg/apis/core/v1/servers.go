package v1

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/emicklei/go-restful"
	coordination "k8s.io/api/coordination/v1"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"

	registry "github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/server/restplus"
)

func writeServerResponse(resp *restful.Response, value any) {
	if err := resp.WriteEntity(value); err != nil {
		klog.Warningf("Cannot write server response: %v", err)
	}
}
func allowLease(ctx context.Context, ns, name string) bool {
	if ns == membership.Namespace {
		return false
	}
	u, ok := apirequest.UserFrom(ctx)
	if ok && strings.HasPrefix(u.GetName(), "system:kc-agent:") {
		return ns == "node-lease" && name != "" && u.GetName() == "system:kc-agent:"+name
	}
	return true
}

func (h *handler) serverMembers(req *restful.Request) ([]membership.Server, error) {
	ctx := apirequest.WithNamespace(req.Request.Context(), membership.Namespace)
	q := query.New()
	q.Limit = 0
	q.ResourceVersion = ""
	leases, err := h.leaseOperator.ListLeases(ctx, q)
	if err != nil {
		return nil, err
	}
	return membership.Members(leases.Items, time.Now())
}

func (h *handler) discoverServerEndpoints(req *restful.Request, resp *restful.Response) {
	items, err := h.serverMembers(req)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	writeServerResponse(resp, membership.Discover(items))
}

func (h *handler) servers(req *restful.Request, resp *restful.Response) {
	items, err := h.serverMembers(req)
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	list := membership.List{Items: items}
	if cfg, e := registry.LoadServer(); e == nil {
		list.PackageRegistry = cfg.Registry
	}
	writeServerResponse(resp, list)
}

// Only the administrative API may register, drain or retire an installation.
// Heartbeats use the internal storage operator and never call this route.
func (h *handler) changeServer(req *restful.Request, resp *restful.Response) {
	ctx := req.Request.Context()
	var input membership.Server
	if err := req.ReadEntity(&input); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}
	if err := input.Validate(); err != nil {
		restplus.HandleBadRequest(resp, req, err)
		return
	}
	var result *coordination.Lease
	var err error
	if input.UID == "" {
		if input.Phase == membership.Draining {
			restplus.HandleBadRequest(resp, req, fmt.Errorf("cannot register a draining server"))
			return
		}
		obj, leaseErr := input.Lease()
		if leaseErr != nil {
			restplus.HandleBadRequest(resp, req, leaseErr)
			return
		}
		result, err = h.leaseOperator.CreateLease(ctx, obj)
	} else {
		old, e := h.leaseOperator.GetLeaseWithNamespace(ctx, input.ID, membership.Namespace)
		if e != nil {
			restplus.HandleInternalError(resp, req, e)
			return
		}
		current, e := membership.Decode(old, time.Now())
		if e != nil || !current.SameInstallation(&input) {
			restplus.HandleConflict(resp, req, fmt.Errorf("server binding changed"))
			return
		}
		const retireRequested = "true"
		if req.QueryParameter("retire") == retireRequested {
			h.retireServer(req, resp, old, &current)
			return
		}
		if !h.canTransition(req, &current, input.Phase) {
			restplus.HandleConflict(resp, req, fmt.Errorf("invalid server transition or no other ready server"))
			return
		}
		current.Phase = input.Phase
		record, leaseErr := current.Lease()
		if leaseErr != nil {
			restplus.HandleBadRequest(resp, req, leaseErr)
			return
		}
		next := old.DeepCopy()
		next.Annotations[membership.Record] = record.Annotations[membership.Record]
		result, err = h.leaseOperator.UpdateLease(ctx, next)
	}
	if err != nil {
		restplus.HandleConflict(resp, req, err)
		return
	}
	item, err := membership.Decode(result, time.Now())
	if err != nil {
		restplus.HandleInternalError(resp, req, err)
		return
	}
	writeServerResponse(resp, item)
}

func (h *handler) retireServer(req *restful.Request, resp *restful.Response, old *coordination.Lease, current *membership.Server) {
	ctx := req.Request.Context()
	if current.Phase != membership.Draining {
		restplus.HandleConflict(resp, req, fmt.Errorf("server must be draining"))
		return
	}
	op, ok := h.leaseOperator.(interface {
		DeleteBound(context.Context, *coordination.Lease) error
	})
	if !ok {
		restplus.HandleInternalError(resp, req, fmt.Errorf("delete unsupported"))
		return
	}
	if e := op.DeleteBound(ctx, old); e != nil {
		restplus.HandleConflict(resp, req, e)
		return
	}
	writeServerResponse(resp, current)
}

func (h *handler) canTransition(req *restful.Request, current *membership.Server, phase string) bool {
	if phase == membership.Active {
		return current.Phase == membership.Joining
	}
	if phase != membership.Draining || current.Phase != membership.Active {
		return false
	}
	items, err := h.serverMembers(req)
	return err == nil && slices.ContainsFunc(items, func(s membership.Server) bool {
		return s.ID != current.ID && s.Phase == membership.Active && s.Ready
	})
}

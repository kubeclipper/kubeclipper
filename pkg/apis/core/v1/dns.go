package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/emicklei/go-restful"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/kubeclipper/kubeclipper/pkg/authorization/authorizer"
	"github.com/kubeclipper/kubeclipper/pkg/controller/dnscontroller"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/validation"
	apirequest "github.com/kubeclipper/kubeclipper/pkg/server/request"
	"github.com/kubeclipper/kubeclipper/pkg/server/restplus"
)

type dnsDomainCreate struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type dnsDomainUpdate struct {
	Description string   `json:"description"`
	ClusterUIDs []string `json:"clusterUIDs"`
}

type dnsRecordUpdate struct {
	Addresses []corev1.ParseRecord `json:"addresses"`
}

type dnsRecordCreate struct {
	Host string `json:"host"`
	dnsRecordUpdate
}

type dnsRecordResult struct {
	Host            string               `json:"host"`
	Addresses       []corev1.ParseRecord `json:"addresses"`
	CreateTime      metav1.Time          `json:"createTime"`
	ResourceVersion string               `json:"resourceVersion,omitempty"`
}

type dnsRecordList struct {
	Items           []dnsRecordResult `json:"items"`
	ResourceVersion string            `json:"resourceVersion"`
}

func decodeDNSRequest(req *restful.Request, dest interface{}) error {
	decoder := json.NewDecoder(http.MaxBytesReader(nil, req.Request.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return apierrors.NewBadRequest(err.Error())
	}
	if err := decoder.Decode(new(interface{})); err != io.EOF {
		return apierrors.NewBadRequest("expected a single JSON object")
	}
	return nil
}

var dnsResource = corev1.Resource("domains")

func dnsError(resp *restful.Response, req *restful.Request, err error) {
	switch {
	case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
		restplus.HandleConflict(resp, req, err)
	case apierrors.IsNotFound(err):
		restplus.HandleNotFound(resp, req, err)
	case apierrors.IsForbidden(err):
		restplus.HandleForbidden(resp, req, err)
	case apierrors.IsBadRequest(err), apierrors.IsInvalid(err):
		restplus.HandleBadRequest(resp, req, err)
	default:
		restplus.HandleInternalError(resp, req, errors.New("DNS storage operation failed"))
	}
}

func dnsWriteVersion(req *restful.Request) (string, error) {
	version := req.QueryParameter("resourceVersion")
	number, err := strconv.ParseUint(version, 10, 64)
	if err != nil || number == 0 || strconv.FormatUint(number, 10) != version {
		return "", apierrors.NewBadRequest("a valid resourceVersion is required")
	}
	return version, nil
}

func (h *handler) dnsDomain(req *restful.Request, write bool) (*corev1.Domain, error) {
	ctx := req.Request.Context()
	name, err := validation.DNSName(req.PathParameter("name"))
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}
	var version string
	if write {
		version, err = dnsWriteVersion(req)
		if err != nil {
			return nil, err
		}
	}
	domain, err := h.clusterOperator.GetDomain(ctx, name)
	if err != nil {
		return nil, err
	}
	if write && (domain.ResourceVersion != version || domain.Spec.DeleteRequested || !domain.DeletionTimestamp.IsZero()) {
		return nil, apierrors.NewConflict(dnsResource, name, errors.New("domain changed or is being deleted"))
	}
	return domain, nil
}

func (h *handler) GetDomain(req *restful.Request, resp *restful.Response) {
	domain, err := h.dnsDomain(req, false)
	if err != nil {
		dnsError(resp, req, err)
		return
	}
	_ = resp.WriteEntity(h.visibleDNSDomain(req.Request.Context(), domain))
}

func (h *handler) CreateDomains(req *restful.Request, resp *restful.Response) {
	var input dnsDomainCreate
	if err := decodeDNSRequest(req, &input); err != nil {
		dnsError(resp, req, err)
		return
	}
	name, err := validation.DNSName(input.Name)
	if err == nil {
		err = validation.CheckDNSReservedName(name, "cluster.local")
	}
	if err != nil {
		dnsError(resp, req, apierrors.NewBadRequest(err.Error()))
		return
	}
	domain, err := h.clusterOperator.CreateDomain(req.Request.Context(), &corev1.Domain{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.DomainSpec{Description: input.Description},
	})
	if err != nil {
		dnsError(resp, req, err)
		return
	}
	_ = resp.WriteHeaderAndEntity(http.StatusCreated, domain)
}

func (h *handler) authorizeDNSCluster(ctx context.Context, name string) error {
	info, ok := apirequest.UserFrom(ctx)
	if ok && h.authz != nil {
		decision, _, err := h.authz.Authorize(ctx, &authorizer.AttributesRecord{
			User: info, Verb: "get", APIGroup: corev1.GroupName, APIVersion: "v1",
			Resource: "clusters", Name: name, ResourceRequest: true,
		})
		if err != nil {
			return err
		}
		if decision == authorizer.DecisionAllow {
			return nil
		}
	}
	return apierrors.NewForbidden(corev1.Resource("clusters"), name, errors.New("DNS changes require access to all affected clusters"))
}

// dnsTargetNames includes current selections even when a status entry is absent.
func (h *handler) dnsTargetNames(ctx context.Context, domain *corev1.Domain) (map[string]string, error) {
	names := make(map[string]string, len(domain.Status.SyncTargets))
	for _, target := range domain.Status.SyncTargets {
		names[target.ClusterUID] = target.ClusterName
	}
	if !slices.ContainsFunc(domain.Spec.ClusterUIDs, func(uid string) bool { return names[uid] == "" }) {
		return names, nil
	}
	clusters, err := h.clusterOperator.ListClusters(ctx, &query.Query{})
	if err != nil {
		return nil, err
	}
	for _, cluster := range clusters.Items {
		uid := string(cluster.UID)
		if names[uid] == "" && slices.Contains(domain.Spec.ClusterUIDs, uid) {
			names[uid] = cluster.Name
		}
	}
	return names, nil
}

func (h *handler) authorizeDNSTargets(ctx context.Context, domain *corev1.Domain, uids []string) error {
	if len(uids) == 0 {
		return nil
	}
	names, err := h.dnsTargetNames(ctx, domain)
	if err != nil {
		return err
	}
	for _, uid := range uids {
		if name := names[uid]; name == "" || h.authorizeDNSCluster(ctx, name) != nil {
			return apierrors.NewForbidden(dnsResource, domain.Name, errors.New("DNS changes require access to all affected clusters"))
		}
	}
	return nil
}

func (h *handler) visibleDNSDomain(ctx context.Context, domain *corev1.Domain) *corev1.Domain {
	result := domain.DeepCopy()
	names, _ := h.dnsTargetNames(ctx, domain)
	visible := make(map[string]bool, len(names))
	for uid, name := range names {
		visible[uid] = name != "" && h.authorizeDNSCluster(ctx, name) == nil
	}
	result.Spec.ClusterUIDs = slices.DeleteFunc(result.Spec.ClusterUIDs, func(uid string) bool { return !visible[uid] })
	result.Status.SyncTargets = slices.DeleteFunc(result.Status.SyncTargets, func(target corev1.DNSTarget) bool {
		return !visible[target.ClusterUID]
	})
	for i := range result.Status.SyncTargets {
		target := &result.Status.SyncTargets[i]
		target.ConfigMapUID, target.WriteRevision, target.WriteDigest = "", "", ""
		target.ReceiptRevision, target.ReceiptDigest = "", ""
	}
	result.Status.TargetsRestricted = len(result.Spec.ClusterUIDs) != len(domain.Spec.ClusterUIDs) ||
		len(result.Status.SyncTargets) != len(domain.Status.SyncTargets)
	for _, uid := range result.Spec.ClusterUIDs {
		if !slices.ContainsFunc(result.Status.SyncTargets, func(target corev1.DNSTarget) bool { return target.ClusterUID == uid }) {
			result.Status.SyncTargets = append(result.Status.SyncTargets, corev1.DNSTarget{
				ClusterUID: uid, ClusterName: names[uid], Phase: "Pending",
			})
		}
	}
	return result
}

func (h *handler) UpdateDomain(req *restful.Request, resp *restful.Response) {
	ctx := req.Request.Context()
	var input dnsDomainUpdate
	if err := decodeDNSRequest(req, &input); err != nil {
		dnsError(resp, req, err)
		return
	}
	if input.ClusterUIDs == nil || len(input.ClusterUIDs) > 64 {
		dnsError(resp, req, apierrors.NewBadRequest("clusterUIDs must be an array with at most 64 entries"))
		return
	}
	domain, err := h.dnsDomain(req, true)
	if err == nil {
		err = h.updateDNSBindings(ctx, domain, input.ClusterUIDs)
	}
	if err == nil {
		domain.Spec.Description = input.Description
		domain, err = h.clusterOperator.UpdateDomain(ctx, domain)
	}
	if err != nil {
		dnsError(resp, req, err)
		return
	}
	_ = resp.WriteEntity(h.visibleDNSDomain(ctx, domain))
}

func (h *handler) updateDNSBindings(ctx context.Context, domain *corev1.Domain, uids []string) error {
	want := make(map[string]bool, len(uids))
	for _, uid := range uids {
		if uid == "" || want[uid] {
			return apierrors.NewBadRequest("clusterUIDs contains an empty or duplicate entry")
		}
		want[uid] = true
	}
	if err := h.authorizeDNSTargets(ctx, domain, domain.Spec.ClusterUIDs); err != nil {
		return err
	}
	var affected []string
	for _, uid := range domain.Spec.ClusterUIDs {
		if !want[uid] {
			affected = append(affected, uid)
		}
	}
	added := make(map[string]bool)
	for _, uid := range uids {
		if !slices.Contains(domain.Spec.ClusterUIDs, uid) {
			added[uid] = true
			affected = append(affected, uid)
		}
	}
	if len(affected) == 0 {
		return nil
	}
	if len(added) > 0 {
		clusters, err := h.clusterOperator.ListClusters(ctx, &query.Query{})
		if err != nil {
			return err
		}
		for _, cluster := range clusters.Items {
			uid := string(cluster.UID)
			if !added[uid] {
				continue
			}
			if err := h.authorizeDNSCluster(ctx, cluster.Name); err != nil {
				return err
			}
			if cluster.Status.Phase != corev1.ClusterRunning || !cluster.DeletionTimestamp.IsZero() || len(cluster.Masters) == 0 || cluster.Labels[common.LabelClusterProviderName] != "" {
				return apierrors.NewBadRequest("target cluster must be a running managed cluster")
			}
			if err := validation.CheckDNSReservedName(domain.Name, strings.ToLower(strings.TrimSuffix(cluster.Networking.DNSDomain, "."))); err != nil {
				return apierrors.NewBadRequest(err.Error())
			}
			if !slices.ContainsFunc(domain.Status.SyncTargets, func(target corev1.DNSTarget) bool { return target.ClusterUID == uid }) {
				domain.Status.SyncTargets = append(domain.Status.SyncTargets, corev1.DNSTarget{ClusterUID: uid, ClusterName: cluster.Name})
			}
			delete(added, uid)
		}
		if len(added) != 0 {
			return apierrors.NewBadRequest("target cluster was not found")
		}
	}
	for i := range domain.Status.SyncTargets {
		target := &domain.Status.SyncTargets[i]
		target.Removing = !want[target.ClusterUID]
	}
	domain.Spec.ClusterUIDs = slices.Clone(uids)
	if !slices.Contains(domain.Finalizers, corev1.DNSFinalizer) {
		domain.Finalizers = append(domain.Finalizers, corev1.DNSFinalizer)
	}
	domain.AdvanceDNSIntent(affected)
	return nil
}

func (h *handler) DeleteDomain(req *restful.Request, resp *restful.Response) {
	ctx := req.Request.Context()
	domain, err := h.dnsDomain(req, true)
	if err == nil {
		affected := slices.Clone(domain.Spec.ClusterUIDs)
		for _, target := range domain.Status.SyncTargets {
			if target.Removing {
				affected = append(affected, target.ClusterUID)
			}
		}
		err = h.authorizeDNSTargets(ctx, domain, affected)
	}
	if err == nil {
		domain.Spec.DeleteRequested = true
		for i := range domain.Status.SyncTargets {
			domain.Status.SyncTargets[i].Removing = true
		}
		domain.AdvanceDNSIntent(domain.Spec.ClusterUIDs)
		domain.Spec.ClusterUIDs = nil
		domain, err = h.clusterOperator.UpdateDomain(ctx, domain)
	}
	if err != nil {
		dnsError(resp, req, err)
		return
	}
	// The controller resumes this preconditioned delete if the API process exits.
	err = h.clusterOperator.DeleteDomain(ctx, domain)
	if err != nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
		dnsError(resp, req, err)
		return
	}
	resp.WriteHeader(http.StatusAccepted)
}

func (h *handler) ListRecords(req *restful.Request, resp *restful.Response) {
	domain, err := h.dnsDomain(req, false)
	if err != nil {
		dnsError(resp, req, err)
		return
	}
	result := dnsRecordList{Items: make([]dnsRecordResult, 0, len(domain.Spec.Records)), ResourceVersion: domain.ResourceVersion}
	for _, record := range domain.Spec.Records {
		result.Items = append(result.Items, dnsRecordValue(record, domain.ResourceVersion))
	}
	slices.SortFunc(result.Items, func(a, b dnsRecordResult) int { return strings.Compare(a.Host, b.Host) })
	_ = resp.WriteEntity(result)
}

func dnsRecordValue(record corev1.Record, version string) dnsRecordResult {
	return dnsRecordResult{Host: record.RR, Addresses: record.ParseRecord, CreateTime: record.CreateTime, ResourceVersion: version}
}

func (h *handler) GetRecord(req *restful.Request, resp *restful.Response) {
	domain, err := h.dnsDomain(req, false)
	if err != nil {
		dnsError(resp, req, err)
		return
	}
	host, _, err := validation.DNSRecordHost(domain.Name, req.PathParameter("subdomain"))
	if err != nil {
		dnsError(resp, req, apierrors.NewBadRequest(err.Error()))
		return
	}
	record, ok := domain.Spec.Records[host]
	if !ok {
		dnsError(resp, req, dnsRecordNotFound(host))
		return
	}
	_ = resp.WriteEntity(dnsRecordValue(record, domain.ResourceVersion))
}

func dnsRecordNotFound(host string) error {
	return apierrors.NewNotFound(schema.GroupResource{Group: corev1.GroupName, Resource: "records"}, host)
}

func (h *handler) CreateRecords(req *restful.Request, resp *restful.Response) {
	var input dnsRecordCreate
	if err := decodeDNSRequest(req, &input); err != nil {
		dnsError(resp, req, err)
		return
	}
	h.writeDNSRecord(req, resp, input.Host, input.Addresses, http.StatusCreated)
}

func (h *handler) UpdateRecord(req *restful.Request, resp *restful.Response) {
	var input dnsRecordUpdate
	if err := decodeDNSRequest(req, &input); err != nil {
		dnsError(resp, req, err)
		return
	}
	h.writeDNSRecord(req, resp, req.PathParameter("subdomain"), input.Addresses, http.StatusOK)
}

func (h *handler) DeleteRecord(req *restful.Request, resp *restful.Response) {
	h.writeDNSRecord(req, resp, req.PathParameter("subdomain"), nil, http.StatusNoContent)
}

func (h *handler) writeDNSRecord(req *restful.Request, resp *restful.Response, rawHost string, addresses []corev1.ParseRecord, status int) {
	ctx := req.Request.Context()
	domain, err := h.dnsDomain(req, true)
	if err == nil {
		err = h.authorizeDNSTargets(ctx, domain, domain.Spec.ClusterUIDs)
	}
	if err != nil {
		dnsError(resp, req, err)
		return
	}
	host, _, err := validation.DNSRecordHost(domain.Name, rawHost)
	if err != nil {
		dnsError(resp, req, apierrors.NewBadRequest(err.Error()))
		return
	}
	record, exists := domain.Spec.Records[host]
	if status == http.StatusCreated && exists {
		dnsError(resp, req, apierrors.NewConflict(dnsResource, domain.Name, fmt.Errorf("record %q already exists", host)))
		return
	}
	if status != http.StatusCreated && !exists {
		dnsError(resp, req, dnsRecordNotFound(host))
		return
	}
	if status == http.StatusNoContent {
		delete(domain.Spec.Records, host)
	} else {
		if len(addresses) > 32 || (!exists && len(domain.Spec.Records) >= 512) {
			dnsError(resp, req, apierrors.NewBadRequest("DNS address or record limit exceeded"))
			return
		}
		normalized, err := validation.DNSAddresses(addresses)
		if err != nil {
			dnsError(resp, req, apierrors.NewBadRequest(err.Error()))
			return
		}
		if exists && slices.Equal(normalized, record.ParseRecord) {
			_ = resp.WriteEntity(dnsRecordValue(record, domain.ResourceVersion))
			return
		}
		if !exists {
			record = corev1.Record{Domain: domain.Name, RR: host, CreateTime: metav1.Now()}
		}
		record.ParseRecord = normalized
		if domain.Spec.Records == nil {
			domain.Spec.Records = make(map[string]corev1.Record)
		}
		domain.Spec.Records[host] = record
	}
	domain.Status.Count = int64(len(domain.Spec.Records))
	domain.AdvanceDNSIntent(domain.Spec.ClusterUIDs)
	updated, err := h.clusterOperator.UpdateDomain(ctx, domain)
	if err != nil {
		dnsError(resp, req, err)
		return
	}
	if status == http.StatusNoContent {
		resp.WriteHeader(status)
		return
	}
	_ = resp.WriteHeaderAndEntity(status, dnsRecordValue(updated.Spec.Records[host], updated.ResourceVersion))
}

type dnsCleanupConfirmation struct {
	ClusterUID   string `json:"clusterUID"`
	NamespaceUID string `json:"namespaceUID"`
	Confirmation string `json:"confirmation"`
	Evidence     string `json:"evidence"`
}

// The domains/cleanup subresource is separate from DNS role templates. Only
// platform administrators and explicitly delegated roles can close obligations.
func (h *handler) ConfirmDNSCleanup(req *restful.Request, resp *restful.Response) {
	ctx := req.Request.Context()
	var input dnsCleanupConfirmation
	if err := decodeDNSRequest(req, &input); err != nil {
		dnsError(resp, req, err)
		return
	}
	if (input.Confirmation != "clusterDestroyed" && input.Confirmation != "configurationRemoved") ||
		strings.TrimSpace(input.Evidence) == "" || len(input.Evidence) > 512 ||
		input.ClusterUID == "" || input.NamespaceUID == "" {
		dnsError(resp, req, apierrors.NewBadRequest("the original cluster identity and cleanup evidence are required"))
		return
	}
	domain, err := h.dnsDomain(req, false)
	if err != nil {
		dnsError(resp, req, err)
		return
	}
	version, err := dnsWriteVersion(req)
	if err != nil {
		dnsError(resp, req, err)
		return
	}
	if version != domain.ResourceVersion {
		dnsError(resp, req, apierrors.NewConflict(dnsResource, domain.Name, errors.New("domain changed")))
		return
	}
	index := slices.IndexFunc(domain.Status.SyncTargets, func(target corev1.DNSTarget) bool {
		return target.ClusterUID == input.ClusterUID && target.NamespaceUID == input.NamespaceUID &&
			target.Removing && target.Phase == "RemovalFailed"
	})
	if index < 0 {
		dnsError(resp, req, apierrors.NewBadRequest("no failed cleanup matches the original cluster identity"))
		return
	}
	if input.Confirmation == "configurationRemoved" {
		if err := dnscontroller.ConfirmConfigurationRemoval(ctx, h.clusterOperator, domain, domain.Status.SyncTargets[index]); err != nil {
			if !apierrors.IsConflict(err) {
				err = apierrors.NewConflict(dnsResource, domain.Name, errors.New("DNS configuration removal could not be confirmed on the original cluster"))
			}
			dnsError(resp, req, err)
			return
		}
		resp.WriteHeader(http.StatusNoContent)
		return
	}
	// Record this closure using the existing server audit trail, with the
	// original identity in the request payload.
	domain.Status.SyncTargets = slices.Delete(domain.Status.SyncTargets, index, index+1)
	if _, err := h.clusterOperator.UpdateDomain(ctx, domain); err != nil {
		dnsError(resp, req, err)
		return
	}
	resp.WriteHeader(http.StatusNoContent)
}

package dnscontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kubeclipper/kubeclipper/pkg/client/informers"
	listerv1 "github.com/kubeclipper/kubeclipper/pkg/client/lister/core/v1"
	ctrl "github.com/kubeclipper/kubeclipper/pkg/controller-runtime"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/client"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/controller"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/event"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/handler"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/manager"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/predicate"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/source"
	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
)

const (
	dnsNamespace = "kube-system"
	scanInterval = 2 * time.Minute
)

type DNSReconciler struct {
	DomainLister  listerv1.DomainLister
	DomainReader  cluster.DNSReader
	DomainWriter  cluster.DNSWriter
	ClusterReader cluster.ClusterReader
}

func (r *DNSReconciler) SetupWithManager(mgr manager.Manager, cache informers.InformerCache) error {
	c, err := controller.NewUnmanaged("dns", controller.Options{
		MaxConcurrentReconciles: 4,
		Reconciler:              r,
		Log:                     mgr.GetLogger().WithName("dns-controller"),
		RecoverPanic:            true,
	})
	if err != nil {
		return err
	}
	intentChanged := predicate.Funcs{UpdateFunc: func(evt event.UpdateEvent) bool {
		old, current := evt.ObjectOld.(*v1.Domain), evt.ObjectNew.(*v1.Domain)
		return old.Spec.Intent != current.Spec.Intent || old.Spec.DeleteRequested != current.Spec.DeleteRequested
	}}
	if err = c.Watch(source.NewKindWithCache(&v1.Domain{}, cache), handler.EnqueueRequestsFromMapFunc(domainRequests), intentChanged); err != nil {
		return err
	}
	if err = c.Watch(source.NewKindWithCache(&v1.Cluster{}, cache), handler.EnqueueRequestsFromMapFunc(r.clusterRequests)); err != nil {
		return err
	}
	mgr.AddRunnable(c)
	return nil
}

func domainRequests(object client.Object) []ctrl.Request {
	domain := object.(*v1.Domain)
	requests := make([]ctrl.Request, 0, len(domain.Status.SyncTargets)+1)
	for _, target := range domain.Status.SyncTargets {
		requests = append(requests, targetRequest(target))
	}
	if domain.Spec.DeleteRequested {
		requests = append(requests, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "domain", Name: domain.Name}})
	}
	return requests
}

func targetRequest(target v1.DNSTarget) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: target.ClusterUID}}
}

func (r *DNSReconciler) clusterRequests(object client.Object) []ctrl.Request {
	domains, err := r.DomainLister.List(labels.Everything())
	if err != nil {
		return nil
	}
	for _, domain := range domains {
		for _, target := range domain.Status.SyncTargets {
			if target.ClusterUID == string(object.GetUID()) {
				return []ctrl.Request{targetRequest(target)}
			}
		}
	}
	return nil
}

type contribution struct {
	domain *v1.Domain
	index  int
}

func (c contribution) target() v1.DNSTarget {
	target := c.domain.Status.SyncTargets[c.index]
	target.Removing = !slices.Contains(c.domain.Spec.ClusterUIDs, target.ClusterUID)
	return target
}

func (r *DNSReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if req.Namespace == "domain" {
		domain, err := r.DomainReader.GetDomain(ctx, req.Name)
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		return r.finalizeDomain(ctx, domain)
	}
	// Use the informer only to schedule by UID. Configuration is built from
	// a consistent storage snapshot read after the target ConfigMap.
	first, err := r.contributions(ctx, req.Name)
	if err != nil || len(first) == 0 {
		return ctrl.Result{}, err
	}
	err = r.syncTarget(ctx, first[0].target(), first, "")
	return ctrl.Result{RequeueAfter: scanInterval}, err
}

func (r *DNSReconciler) contributions(ctx context.Context, uid string) ([]contribution, error) {
	list, err := r.DomainReader.ListDomains(ctx, &query.Query{})
	if err != nil {
		return nil, err
	}
	var result []contribution
	for i := range list.Items {
		domain := &list.Items[i]
		for j, target := range domain.Status.SyncTargets {
			if uid == target.ClusterUID {
				result = append(result, contribution{domain: domain, index: j})
			}
		}
	}
	slices.SortFunc(result, func(a, b contribution) int { return strings.Compare(string(a.domain.UID), string(b.domain.UID)) })
	return result, nil
}

func (r *DNSReconciler) finalizeDomain(ctx context.Context, domain *v1.Domain) (ctrl.Result, error) {
	if !domain.Spec.DeleteRequested {
		return ctrl.Result{}, nil
	}
	if len(domain.Status.SyncTargets) != 0 {
		if domain.DeletionTimestamp.IsZero() {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, r.DomainWriter.DeleteDomain(ctx, domain)
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	if slices.Contains(domain.Finalizers, v1.DNSFinalizer) {
		domain.Finalizers = slices.DeleteFunc(domain.Finalizers, func(value string) bool { return value == v1.DNSFinalizer })
		updated, err := r.DomainWriter.UpdateDomain(ctx, domain)
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		domain = updated
	}
	if domain.DeletionTimestamp.IsZero() {
		err := r.DomainWriter.DeleteDomain(ctx, domain)
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

type syncFailure struct {
	reason  string
	message string
}

func (e syncFailure) Error() string { return e.message }

func (r *DNSReconciler) syncTarget(ctx context.Context, target v1.DNSTarget, initial []contribution, onlyRemoval types.UID) error {
	selected := func(item contribution) bool {
		return onlyRemoval == "" || (item.domain.UID == onlyRemoval && item.target().Removing)
	}
	fail := func(items []contribution, failure syncFailure) error {
		return r.failTarget(ctx, slices.DeleteFunc(slices.Clone(items), func(item contribution) bool { return !selected(item) }), failure)
	}
	// No side effect can have occurred without a persisted remote namespace UID.
	// Keep this optimization disabled for targets that ever acquired an identity.
	for _, item := range initial {
		if selected(item) && item.target().Removing && item.target().NamespaceUID == "" {
			if err := r.recordResult(ctx, item, nil, nil); err != nil {
				return err
			}
		}
	}
	initial = slices.DeleteFunc(initial, func(item contribution) bool {
		t := item.target()
		return selected(item) && t.Removing && t.NamespaceUID == ""
	})
	if len(initial) == 0 {
		return nil
	}
	current, err := r.ClusterReader.GetCluster(ctx, target.ClusterName)
	if apierrors.IsNotFound(err) || (err == nil && string(current.UID) != target.ClusterUID) {
		return fail(initial, syncFailure{"TargetUnavailable", "The original cluster is no longer managed. Cleanup still requires confirmation."})
	}
	if err != nil {
		return err
	}
	config, err := clientcmd.RESTConfigFromKubeConfig(current.KubeConfig)
	if err != nil {
		return fail(initial, syncFailure{"TargetUnavailable", "The managed cluster connection is unavailable."})
	}
	config.Timeout = 8 * time.Second
	kube, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fail(initial, syncFailure{"TargetUnavailable", "The managed cluster connection could not be initialized."})
	}
	core := kube.CoreV1()
	ns, err := core.Namespaces().Get(ctx, dnsNamespace, metav1.GetOptions{})
	if err != nil || ns.UID == "" {
		return fail(initial, syncFailure{"TargetUnavailable", "Could not verify the target cluster identity."})
	}
	cms := core.ConfigMaps(dnsNamespace)
	cm, err := cms.Get(ctx, "coredns", metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fail(initial, syncFailure{"TargetUnavailable", "Could not read the CoreDNS ConfigMap."})
	}
	missing := apierrors.IsNotFound(err)
	items, err := r.contributions(ctx, target.ClusterUID)
	if err != nil || len(items) == 0 {
		return err
	}
	if onlyRemoval != "" && !slices.ContainsFunc(items, selected) {
		return fmt.Errorf("DNS cleanup intent changed")
	}
	for _, item := range items {
		t := item.target()
		if t.NamespaceUID != "" && t.NamespaceUID != string(ns.UID) {
			return fail(items, syncFailure{"IdentityMismatch", "The Kubernetes identity differs from the persisted target."})
		}
	}
	if missing {
		failure := syncFailure{"TargetUnavailable", "The CoreDNS ConfigMap does not exist."}
		var failures []error
		for _, item := range items {
			if !selected(item) {
				continue
			}
			if item.target().Removing {
				failures = append(failures, r.recordResult(ctx, item, nil, nil))
			} else {
				failures = append(failures, r.recordResult(ctx, item, &failure, nil), failure)
			}
		}
		return errors.Join(failures...)
	}
	base, exists := cm.Data["Corefile"]
	if !exists || strings.TrimSpace(base) == "" || cm.UID == "" || cm.ResourceVersion == "" {
		return fail(items, syncFailure{"UnsupportedLayout", "The CoreDNS ConfigMap does not contain a Corefile."})
	}
	begin, end, err := managedDNSBounds(base)
	if err != nil {
		return fail(items, syncFailure{"OwnershipConflict", "The boundaries of the managed DNS fragment could not be verified."})
	}
	owner := cm.Annotations[ownerKey]
	digest := cm.Annotations[digestKey]
	oldRevision := cm.Annotations[revisionKey]
	actualDigest := ""
	if begin >= 0 {
		actualDigest = corefileDigest(base[begin:end])
	}
	knownReceipt, knownWrite, knownIdentity := false, false, false
	for _, item := range items {
		t := item.target()
		if t.ConfigMapUID == string(cm.UID) {
			knownIdentity = knownIdentity || (oldRevision != "" && (t.ReceiptRevision == oldRevision || t.WriteRevision == oldRevision))
			knownReceipt = knownReceipt || (oldRevision != "" && t.ReceiptRevision == oldRevision && t.ReceiptDigest == digest)
			knownWrite = knownWrite || (oldRevision != "" && t.WriteRevision == oldRevision && t.WriteDigest == digest && digest == actualDigest)
		}
	}
	if (owner != "" && (owner != target.ClusterUID || !knownIdentity)) ||
		(owner == "" && (begin >= 0 || digest != "") && !knownReceipt) {
		return fail(items, syncFailure{"OwnershipConflict", "The CoreDNS ConfigMap contains rules whose DNS writer cannot be verified."})
	}
	// An old ConfigMap is gone when this name has a different UID. A
	// replacement carrying owned rules needs explicit reconciliation first.
	var removed []contribution
	for _, item := range items {
		t := item.target()
		if selected(item) && t.Removing && t.ConfigMapUID != "" && t.ConfigMapUID != string(cm.UID) {
			if begin >= 0 || owner != "" {
				return fail(items, syncFailure{"OwnershipConflict", "A replacement CoreDNS ConfigMap still has managed DNS ownership."})
			}
			removed = append(removed, item)
		}
	}
	for _, item := range removed {
		if err := r.recordResult(ctx, item, nil, nil); err != nil {
			return err
		}
	}
	items = slices.DeleteFunc(items, func(item contribution) bool {
		t := item.target()
		return selected(item) && t.Removing && t.ConfigMapUID != "" && t.ConfigMapUID != string(cm.UID)
	})
	if len(items) == 0 || (onlyRemoval != "" && !slices.ContainsFunc(items, selected)) {
		return nil
	}

	desired, revision := targetIntent(items)
	var next, nextDigest string
	var mergeErr error
	if onlyRemoval == "" {
		next, nextDigest, mergeErr = mergeManagedDNS(base, desired)
	}
	var normalFailure *syncFailure
	if mergeErr != nil {
		normalFailure = &syncFailure{"UnsupportedLayout", "The Corefile layout or an existing DNS zone conflicts with managed records."}
		if strings.Contains(mergeErr.Error(), "limit") {
			normalFailure = &syncFailure{"RuleLimit", "The generated DNS rules exceed the supported size."}
		} else if strings.Contains(mergeErr.Error(), "multiple DNS records") {
			normalFailure = &syncFailure{"RecordConflict", "More than one domain claims the same DNS name and record type."}
		}
	} else if onlyRemoval == "" && len(desired) != 0 {
		normalFailure = checkDNSWorkload(ctx, kube, desired)
	}
	if onlyRemoval == "" && normalFailure == nil && !configMapFits(cm, next) {
		normalFailure = &syncFailure{"RuleLimit", "The updated CoreDNS ConfigMap exceeds the supported size."}
	}
	if normalFailure != nil || onlyRemoval != "" {
		var removing []string
		for _, item := range items {
			if selected(item) && item.target().Removing {
				removing = append(removing, string(item.domain.UID))
			}
		}
		if len(removing) == 0 {
			return fail(items, *normalFailure)
		}
		if begin >= 0 && !knownReceipt && !knownWrite {
			return fail(items, syncFailure{"OwnershipConflict", "Could not confirm the previously applied DNS rules before removing part of them."})
		}
		next, nextDigest, err = pruneManagedDNS(base, digest, removing)
		if err != nil {
			return fail(items, syncFailure{"OwnershipConflict", "Could not confirm the ownership of the rules to remove."})
		}
		revision = corefileDigest("cleanup\n" + string(onlyRemoval) + "\n" + revision + "\n" + nextDigest)
	}

	// Keep the writer until successful cleanup is recorded in platform
	// storage. On a subsequent reconcile an already released writer can
	// complete the remaining cleanup without acquiring it again.
	release := len(desired) == 0 && nextDigest == "" && (onlyRemoval == "" || len(items) == 1)
	nextOwner := target.ClusterUID
	if owner == "" && begin < 0 && nextDigest == "" && (onlyRemoval != "" || len(desired) == 0) {
		nextOwner = ""
	}
	if len(desired) != 0 && normalFailure == nil && onlyRemoval == "" && next == base && nextDigest == digest &&
		nextOwner == owner && knownIdentity && !slices.ContainsFunc(items, func(item contribution) bool {
		t := item.target()
		return t.Removing || t.AppliedRevision != t.DesiredRevision || t.ConfigMapUID != string(cm.UID)
	}) {
		// Closing a cleanup item drops it from the aggregate intent. Keep the
		// confirmed marker if no remaining contribution requires another write.
		revision = oldRevision
	}
	change := next != base || nextDigest != digest || nextOwner != owner || revision != oldRevision
	if nextOwner == "" && owner == "" && next == base && nextDigest == digest {
		change = false
		revision = oldRevision
	}
	if change {
		if cm.Immutable != nil && *cm.Immutable {
			return fail(items, syncFailure{"UnsupportedLayout", "The CoreDNS ConfigMap is immutable."})
		}
		for _, item := range items {
			t := &item.domain.Status.SyncTargets[item.index]
			if t.NamespaceUID == string(ns.UID) && t.ConfigMapUID == string(cm.UID) && t.WriteRevision == revision && t.WriteDigest == nextDigest {
				continue
			}
			if t.ConfigMapUID == string(cm.UID) && t.WriteRevision == oldRevision && t.WriteDigest == digest && knownWrite {
				t.ReceiptRevision, t.ReceiptDigest = oldRevision, digest
			}
			if t.ConfigMapUID != string(cm.UID) {
				t.ReceiptRevision, t.ReceiptDigest = "", ""
			}
			t.NamespaceUID, t.ConfigMapUID, t.WriteRevision, t.WriteDigest = string(ns.UID), string(cm.UID), revision, nextDigest
			if _, err := r.DomainWriter.UpdateDomain(ctx, item.domain); err != nil {
				return err
			}
		}
		fresh, err := r.contributions(ctx, target.ClusterUID)
		if err != nil {
			return err
		}
		_, beforeRevision := targetIntent(items)
		_, currentRevision := targetIntent(fresh)
		if beforeRevision != currentRevision {
			return fmt.Errorf("DNS target intent changed during write preparation")
		}
		items = fresh
		cm, err = patchDNSConfig(ctx, cms, cm, next, nextDigest, revision, nextOwner)
		if err != nil {
			return fail(items, syncFailure{"WriteUnconfirmed", "The CoreDNS update could not be confirmed and will be retried."})
		}
	}

	receipt := &dnsReceipt{string(cm.UID), revision, nextDigest}
	if release && nextOwner != "" {
		for _, item := range items {
			t := &item.domain.Status.SyncTargets[item.index]
			if t.ReceiptRevision == revision && t.ReceiptDigest == nextDigest {
				continue
			}
			t.ReceiptRevision, t.ReceiptDigest = revision, nextDigest
			if _, err := r.DomainWriter.UpdateDomain(ctx, item.domain); err != nil {
				return err
			}
		}
		fresh, err := r.contributions(ctx, target.ClusterUID)
		if err != nil {
			return err
		}
		_, beforeRevision := targetIntent(items)
		_, currentRevision := targetIntent(fresh)
		if beforeRevision != currentRevision {
			return fmt.Errorf("DNS target intent changed during cleanup")
		}
		items = fresh
		if _, err := patchDNSConfig(ctx, cms, cm, next, nextDigest, revision, ""); err != nil {
			return fail(items, syncFailure{"WriteUnconfirmed", "DNS rules were withdrawn but the writer could not be released."})
		}
	}

	var failures []error
	for _, item := range items {
		if !selected(item) {
			continue
		}
		result := normalFailure
		if item.target().Removing {
			result = nil
		}
		failures = append(failures, r.recordResult(ctx, item, result, receipt))
	}
	if normalFailure != nil {
		failures = append(failures, normalFailure)
	}
	return errors.Join(failures...)
}

func configMapFits(cm *corev1.ConfigMap, corefile string) bool {
	size := len(corefile)
	for key, data := range cm.Data {
		if key != "Corefile" {
			size += len(data)
		}
	}
	for _, data := range cm.BinaryData {
		size += len(data)
	}
	return size <= 1<<20
}

type dnsReceipt struct {
	configMapUID string
	revision     string
	digest       string
}

func patchDNSConfig(ctx context.Context, cms coreclient.ConfigMapInterface, cm *corev1.ConfigMap, corefile, digest, revision, owner string) (*corev1.ConfigMap, error) {
	annotations := make(map[string]interface{}, 3)
	for key, value := range map[string]string{digestKey: digest, revisionKey: revision, ownerKey: owner} {
		if value == "" {
			annotations[key] = nil
		} else {
			annotations[key] = value
		}
	}
	patch := map[string]interface{}{
		"metadata": map[string]interface{}{"uid": cm.UID, "resourceVersion": cm.ResourceVersion, "annotations": annotations},
	}
	if corefile != cm.Data["Corefile"] {
		patch["data"] = map[string]string{"Corefile": corefile}
	}
	payload, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	actual, err := cms.Patch(ctx, cm.Name, types.MergePatchType, payload, metav1.PatchOptions{})
	if err != nil {
		// A transport or server failure may be returned after a commit.
		if apierrors.IsConflict(err) || apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
			return nil, err
		}
		actual, err = cms.Get(ctx, cm.Name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
	}
	if actual.UID != cm.UID || actual.ResourceVersion == "" || actual.Annotations[ownerKey] != owner ||
		actual.Annotations[revisionKey] != revision || actual.Annotations[digestKey] != digest ||
		actual.Data["Corefile"] != corefile {
		return nil, fmt.Errorf("CoreDNS response did not match the requested configuration")
	}
	return actual, nil
}

func targetIntent(items []contribution) ([]*v1.Domain, string) {
	var desired []*v1.Domain
	var revision strings.Builder
	for _, item := range items {
		target := item.target()
		fmt.Fprintf(&revision, "%s:%d:%t\n", item.domain.UID, target.DesiredRevision, target.Removing)
		if !target.Removing {
			desired = append(desired, item.domain)
		}
	}
	return desired, corefileDigest(revision.String())
}

func (r *DNSReconciler) failTarget(ctx context.Context, items []contribution, failure syncFailure) error {
	errs := []error{failure}
	for _, item := range items {
		errs = append(errs, r.recordResult(ctx, item, &failure, nil))
	}
	return errors.Join(errs...)
}

func (r *DNSReconciler) recordResult(ctx context.Context, item contribution, failure *syncFailure, receipt *dnsReceipt) error {
	snapshot := item.target()
	domain, err := r.DomainReader.GetDomain(ctx, item.domain.Name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if domain.UID != item.domain.UID {
		return nil
	}
	index := slices.IndexFunc(domain.Status.SyncTargets, func(target v1.DNSTarget) bool {
		return target.ClusterUID == snapshot.ClusterUID && target.NamespaceUID == snapshot.NamespaceUID &&
			target.ConfigMapUID == snapshot.ConfigMapUID &&
			target.DesiredRevision == snapshot.DesiredRevision && target.Removing == snapshot.Removing
	})
	if index < 0 {
		return nil
	}
	if failure == nil && snapshot.Removing {
		domain.Status.SyncTargets = slices.Delete(domain.Status.SyncTargets, index, index+1)
	} else {
		target := &domain.Status.SyncTargets[index]
		before := *target
		if receipt != nil && receipt.configMapUID == target.ConfigMapUID {
			target.ReceiptRevision, target.ReceiptDigest = receipt.revision, receipt.digest
		}
		if failure != nil {
			target.Phase = "Failed"
			if snapshot.Removing {
				target.Phase = "RemovalFailed"
			}
			target.Reason, target.Message = failure.reason, failure.message
		} else {
			target.Phase = "Applied"
			target.AppliedRevision = target.DesiredRevision
			target.Reason, target.Message = "", ""
		}
		if reflect.DeepEqual(before, *target) {
			return nil
		}
		target.LastAttemptAt = metav1.Now()
	}
	_, err = r.DomainWriter.UpdateDomain(ctx, domain)
	return err
}

func dnsServicePorts(service *corev1.Service) bool {
	for _, protocol := range []corev1.Protocol{corev1.ProtocolUDP, corev1.ProtocolTCP} {
		if !slices.ContainsFunc(service.Spec.Ports, func(port corev1.ServicePort) bool {
			return port.Port == 53 && port.Protocol == protocol
		}) {
			return false
		}
	}
	return true
}

func dnsContainerTargets(service *corev1.Service, container corev1.Container) bool {
	for _, port := range service.Spec.Ports {
		if port.Port != 53 {
			continue
		}
		if port.TargetPort.StrVal != "" {
			if !slices.ContainsFunc(container.Ports, func(p corev1.ContainerPort) bool {
				return p.Name == port.TargetPort.StrVal && p.ContainerPort == 53 && p.Protocol == port.Protocol
			}) {
				return false
			}
		} else if port.TargetPort.IntVal != 0 && port.TargetPort.IntVal != 53 {
			return false
		}
	}
	return true
}

func checkDNSWorkload(ctx context.Context, kube kubernetes.Interface, desired []*v1.Domain) *syncFailure {
	bad := &syncFailure{"UnsupportedLayout", "CoreDNS must be a Deployment using the live coredns ConfigMap at /etc/coredns/Corefile and the kube-dns Service."}
	service, err := kube.CoreV1().Services(dnsNamespace).Get(ctx, "kube-dns", metav1.GetOptions{})
	if err != nil {
		return &syncFailure{"TargetUnavailable", "Could not read the kube-dns Service."}
	}
	deploy, err := kube.AppsV1().Deployments(dnsNamespace).Get(ctx, "coredns", metav1.GetOptions{})
	if err != nil {
		return &syncFailure{"TargetUnavailable", "Could not read the CoreDNS Deployment."}
	}
	if len(service.Spec.Selector) == 0 || !labels.SelectorFromSet(service.Spec.Selector).Matches(labels.Set(deploy.Spec.Template.Labels)) ||
		!dnsServicePorts(service) {
		return bad
	}
	pod := deploy.Spec.Template.Spec
	for _, volume := range pod.Volumes {
		source := volume.ConfigMap
		if source == nil || source.Name != "coredns" || (len(source.Items) != 0 &&
			!slices.ContainsFunc(source.Items, func(item corev1.KeyToPath) bool { return item.Key == "Corefile" && item.Path == "Corefile" })) {
			continue
		}
		for _, container := range pod.Containers {
			if container.Name == "coredns" && slices.Equal(container.Args, []string{"-conf", "/etc/coredns/Corefile"}) &&
				slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool {
					return mount.Name == volume.Name && mount.MountPath == "/etc/coredns" && mount.SubPath == "" && mount.SubPathExpr == ""
				}) {
				if !dnsContainerTargets(service, container) {
					return bad
				}
				return checkNodeLocalDNS(ctx, kube, service, container, desired)
			}
		}
	}
	return bad
}

// ConfirmConfigurationRemoval withdraws one failed contribution through its
// original Kubernetes identity, leaving other domain intents for the controller.
func ConfirmConfigurationRemoval(ctx context.Context, store cluster.Operator, domain *v1.Domain, target v1.DNSTarget) error {
	reconciler := DNSReconciler{DomainReader: store, DomainWriter: store, ClusterReader: store}
	items, err := reconciler.contributions(ctx, target.ClusterUID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(items, func(item contribution) bool {
		return item.domain.UID == domain.UID && item.domain.ResourceVersion == domain.ResourceVersion && item.target().Removing
	}) {
		return apierrors.NewConflict(v1.Resource("domains"), domain.Name, errors.New("DNS cleanup intent changed"))
	}
	return reconciler.syncTarget(ctx, target, items, domain.UID)
}

// ForgetDestroyedTarget is called by the successful uninstall operation for
// the exact Cluster UID. Force deletion never calls it.
func ForgetDestroyedTarget(ctx context.Context, store cluster.Operator, uid string) error {
	r := DNSReconciler{DomainReader: store, DomainWriter: store}
	items, err := r.contributions(ctx, uid)
	if err != nil {
		return err
	}
	for _, item := range items {
		domain := item.domain
		domain.Status.SyncTargets = slices.Delete(domain.Status.SyncTargets, item.index, item.index+1)
		if slices.Contains(domain.Spec.ClusterUIDs, uid) {
			domain.Spec.ClusterUIDs = slices.DeleteFunc(domain.Spec.ClusterUIDs, func(value string) bool { return value == uid })
			domain.AdvanceDNSIntent(nil)
		}
		if _, err := store.UpdateDomain(ctx, domain); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

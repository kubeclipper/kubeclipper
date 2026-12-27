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

package clustercontroller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kubeclipper/kubeclipper/pkg/client/informers"
	listerv1 "github.com/kubeclipper/kubeclipper/pkg/client/lister/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/clustermanage"
	"github.com/kubeclipper/kubeclipper/pkg/clustermanage/kubeadm"
	"github.com/kubeclipper/kubeclipper/pkg/clusteroperation"
	"github.com/kubeclipper/kubeclipper/pkg/component"
	"github.com/kubeclipper/kubeclipper/pkg/component/utils"
	ctrl "github.com/kubeclipper/kubeclipper/pkg/controller-runtime"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/client"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/controller"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/handler"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/manager"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/reconcile"
	"github.com/kubeclipper/kubeclipper/pkg/controller-runtime/source"
	opcontroller "github.com/kubeclipper/kubeclipper/pkg/controller/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/logger"
	"github.com/kubeclipper/kubeclipper/pkg/models/cluster"
	operationv2store "github.com/kubeclipper/kubeclipper/pkg/models/operationv2"
	operationv2builder "github.com/kubeclipper/kubeclipper/pkg/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	v1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/cri"
	k8s "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1/k8s"
	operationsv1alpha1 "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/utils/strutil"
)

type ClusterReconciler struct {
	mgr                 manager.Manager
	ClusterLister       listerv1.ClusterLister
	ClusterWriter       cluster.ClusterWriter
	ClusterOperator     cluster.Operator
	RegistryLister      listerv1.RegistryLister
	NodeLister          listerv1.NodeLister
	NodeWriter          cluster.NodeWriter
	OperationStore      operationv2store.Store
	CronBackupWriter    cluster.CronBackupWriter
	CloudProviderLister listerv1.CloudProviderLister
}

const (
	kubeConfigSyncOperationTimeoutSecs = "120"
	kubeConfigAuthCheckTimeout         = 5 * time.Second
)

func (r *ClusterReconciler) SetupWithManager(mgr manager.Manager, cache informers.InformerCache) error {
	c, err := controller.NewUnmanaged("cluster", controller.Options{
		MaxConcurrentReconciles: 2,
		Reconciler:              r,
		Log:                     mgr.GetLogger().WithName("cluster-controller"),
		RecoverPanic:            true,
	})
	if err != nil {
		return err
	}
	if err = c.Watch(source.NewKindWithCache(&v1.Cluster{}, cache), &handler.EnqueueRequestForObject{}); err != nil {
		return err
	}
	if err = c.Watch(source.NewKindWithCache(&v1.Node{}, cache),
		handler.EnqueueRequestsFromMapFunc(r.findObjectsForCluster)); err != nil {
		return err
	}

	if err = c.Watch(source.NewKindWithCache(&v1.Registry{}, cache),
		handler.EnqueueRequestsFromMapFunc(r.findRegistryCluster)); err != nil {
		return err
	}
	if watchErr := c.Watch(
		source.NewKindWithCache(&operationsv1alpha1.Operation{}, cache),
		handler.EnqueueRequestsFromMapFunc(findOperationCluster),
	); watchErr != nil {
		return watchErr
	}

	r.mgr = mgr
	mgr.AddRunnable(c)
	return nil
}

func (r *ClusterReconciler) findObjectsForCluster(objNode client.Object) []reconcile.Request {
	// node deleted,ignore event
	if !objNode.GetDeletionTimestamp().IsZero() {
		return []reconcile.Request{}
	}

	node, err := r.NodeLister.Get(objNode.GetName())
	if err != nil {
		return []reconcile.Request{}
	}
	fip := node.Annotations[common.AnnotationMetadataFloatIP]
	role := node.Labels[common.LabelNodeRole]
	// if master node has fip, maybe we need update the cluster's kubeconfig.
	if fip != "" && role == string(common.NodeRoleMaster) {
		clusterName := node.Labels[common.LabelClusterName]
		return []reconcile.Request{
			{NamespacedName: types.NamespacedName{
				Name: clusterName,
			}},
		}
	}
	return []reconcile.Request{}
}

func (r *ClusterReconciler) findRegistryCluster(obj client.Object) []reconcile.Request {
	reg, ok := obj.(*v1.Registry)
	if !ok {
		return nil
	}
	clusters, err := r.ClusterLister.List(labels.Everything())
	if err != nil {
		return nil
	}
	var res []reconcile.Request
	for _, cluster := range clusters {
		for _, cReg := range cluster.ContainerRuntime.Registries {
			ref := cReg.RegistryRef
			if ref != nil && *ref == reg.Name {
				res = append(res, reconcile.Request{
					NamespacedName: types.NamespacedName{
						Namespace: cluster.Namespace,
						Name:      cluster.Name,
					},
				})
				break
			}
		}
	}
	return res
}

func findOperationCluster(obj client.Object) []reconcile.Request {
	op, ok := obj.(*operationsv1alpha1.Operation)
	if !ok || op.Spec.TargetRef.Kind != "Cluster" || op.Spec.TargetRef.Name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: op.Spec.TargetRef.Name}}}
}

func (r *ClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logger.FromContext(ctx)

	clu, err := r.ClusterLister.Get(req.Name)
	if err != nil {
		// cluster not found, possibly been deleted
		// need to do the cleanup
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		log.Error("Failed to get cluster", zap.Error(err))
		return ctrl.Result{}, err
	}

	clu = clu.DeepCopy()
	if clu.ObjectMeta.DeletionTimestamp.IsZero() {
		if !sets.NewString(clu.ObjectMeta.Finalizers...).Has(v1.ClusterFinalizer) {
			clu.ObjectMeta.Finalizers = append(clu.ObjectMeta.Finalizers, v1.ClusterFinalizer)
			if clu, err = r.ClusterWriter.UpdateCluster(context.TODO(), clu); err != nil {
				return ctrl.Result{}, err
			}
		}
	} else {
		go func() {
			r.mgr.RemoveClusterClientSet(clu.Name)
		}()
		// The object is being deleted
		if sets.NewString(clu.ObjectMeta.Finalizers...).Has(v1.ClusterFinalizer) {
			if err = r.finalizeCluster(ctx, clu); err != nil {
				log.Error("Failed to finalize cluster deletion", zap.Error(err))
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}
	if clu.Status.Upgrade != nil {
		return r.reconcileUpgrade(ctx, clu)
	}
	if clu.Annotations[operationv2builder.ComponentPlanAnnotation] != "" {
		current, readErr := r.ClusterOperator.GetClusterEx(ctx, clu.Name, "")
		if readErr != nil {
			return ctrl.Result{}, readErr
		}
		if current.UID == clu.UID && current.Annotations[operationv2builder.ComponentPlanAnnotation] != "" {
			publishErr := operationv2builder.PublishComponentPlan(ctx, current, r.OperationStore)
			if recordErr := operationv2builder.RecordComponentPublication(ctx, r.ClusterOperator, current, publishErr); recordErr != nil {
				return ctrl.Result{}, fmt.Errorf("record component publication result: %w", recordErr)
			}
			if publishErr != nil {
				return ctrl.Result{}, publishErr
			}
		}
	}
	if err = r.updateClusterNode(ctx, clu); err != nil {
		return ctrl.Result{}, err
	}

	// update cri will restart cri,may make cluster unhealthy
	// so we need run this before syncClusterClient.
	if err = r.updateCRIRegistries(ctx, clu); err != nil {
		log.Error("update CRI registry failed", zap.Error(err))
		return ctrl.Result{}, err
	}
	if err = r.syncClusterClient(ctx, log, clu); err != nil {
		return ctrl.Result{}, nil
	}
	if err = r.processPendingOperations(ctx, log, clu); err != nil {
		log.Error("process pending operation error", zap.Error(err))
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, nil
}

func (r *ClusterReconciler) finalizeCluster(ctx context.Context, clu *v1.Cluster) error {
	if r.OperationStore == nil {
		return fmt.Errorf("operation store is required to finalize cluster deletion")
	}
	// Release node occupation first: the labels are what block re-creating a
	// cluster on the same nodes, and none of the cleanups below may keep them
	// held when a failure path (install failed, uninstall impossible) led to
	// the deletion.
	if err := r.releaseClusterNodes(ctx, clu.Name); err != nil {
		return fmt.Errorf("release cluster nodes: %w", err)
	}
	cronBackupQuery := &query.Query{
		FieldSelector: fmt.Sprintf("spec.clusterName=%s", clu.Name),
	}
	if err := r.CronBackupWriter.DeleteCronBackupCollection(ctx, cronBackupQuery); err != nil {
		return fmt.Errorf("delete cronBackup: %w", err)
	}
	// Once the cluster object is gone orphan operation history rows are
	// harmless, while a single stuck non-terminal operation would wedge
	// finalization forever. Log and continue instead of retrying endlessly.
	if err := r.OperationStore.CleanupByTargetUID(ctx, clu.UID); err != nil {
		logger.FromContext(ctx).Error("cleanup cluster operation history failed",
			zap.String("cluster", clu.Name), zap.String("cluster_uid", string(clu.UID)), zap.Error(err))
	}
	finalizers := sets.NewString(clu.Finalizers...)
	finalizers.Delete(v1.ClusterFinalizer)
	clu.Finalizers = finalizers.List()
	if _, err := r.ClusterWriter.UpdateCluster(ctx, clu); err != nil {
		return err
	}
	return nil
}

// releaseClusterNodes clears the cluster-ownership labels from every node
// still labeled with this cluster. Listing by label instead of iterating the
// cluster member lists keeps working when members were mutated or partially
// persisted by the failure that led to the deletion.
func (r *ClusterReconciler) releaseClusterNodes(ctx context.Context, clusterName string) error {
	req, err := labels.NewRequirement(common.LabelClusterName, selection.Equals, []string{clusterName})
	if err != nil {
		return err
	}
	nodes, err := r.NodeLister.List(labels.NewSelector().Add(*req))
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if _, ok := node.Labels[common.LabelClusterName]; !ok {
			continue
		}
		node = node.DeepCopy()
		delete(node.Labels, common.LabelClusterName)
		delete(node.Labels, common.LabelNodeRole)
		if _, err := r.NodeWriter.UpdateNode(ctx, node); err != nil && !errors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (r *ClusterReconciler) updateClusterNode(ctx context.Context, c *v1.Cluster) error {
	for _, item := range c.Workers {
		if err := r.updateNodeRoleLabel(ctx, c.Name, item.ID, common.NodeRoleWorker); err != nil && !errors.IsNotFound(err) {
			return err
		}
	}
	for _, item := range c.Masters {
		if err := r.updateNodeRoleLabel(ctx, c.Name, item.ID, common.NodeRoleMaster); err != nil && !errors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (r *ClusterReconciler) updateNodeRoleLabel(ctx context.Context, clusterName, nodeName string, role common.NodeRole) error {
	node, err := r.NodeLister.Get(nodeName)
	if err != nil {
		return err
	}
	owner := node.Labels[common.LabelClusterName]
	_, hasRole := node.Labels[common.LabelNodeRole]
	if owner != clusterName && (owner != "" || hasRole) {
		return fmt.Errorf("node %q ownership is %q, expected %q", nodeName, owner, clusterName)
	}
	if hasRole {
		// NodeReconciler syncs role changes for nodes already in this cluster.
		return nil
	}
	node = node.DeepCopy()
	if node.Labels == nil {
		node.Labels = make(map[string]string)
	}
	node.Labels[common.LabelNodeRole] = string(role)
	node.Labels[common.LabelClusterName] = clusterName

	if _, err = r.NodeWriter.UpdateNode(ctx, node); err != nil {
		return err
	}
	return nil
}

func (r *ClusterReconciler) syncClusterClient(ctx context.Context, log logger.Logging, c *v1.Cluster) error {
	switch c.Status.Phase {
	case v1.ClusterInstalling, v1.ClusterInstallFailed:
		return nil
	case v1.ClusterTerminating, v1.ClusterTerminateFailed:
		// Deleting clusters must not gate on kubeconfig sync. A canceled or
		// partially created cluster has no kubeconfig; requiring the sync
		// operation here leaves it Pending behind the cluster execution lock
		// and permanently wedges cluster deletion.
		return nil
	}
	var (
		kubeconfig string
		err        error
	)

	provider, ok := c.Labels[common.LabelClusterProviderName]
	if ok && provider != kubeadm.ProviderKubeadm {
		kubeconfig, err = r.getKubeconfigFromProvider(c)
		if err != nil {
			log.Error("create cluster client config from provider failed", zap.String("cluster", c.Name), zap.Error(err))
			return err
		}
	} else {
		// get kubeconfig from kc
		kubeconfig, err = r.getKubeConfig(ctx, c)
		if err != nil {
			log.Error("create cluster client config failed", zap.String("cluster", c.Name), zap.Error(err))
			return err
		}
	}

	// needn't update
	if kubeconfig == "" {
		return nil
	}

	c.KubeConfig = []byte(kubeconfig)
	_, err = r.ClusterWriter.UpdateCluster(ctx, c)
	if err != nil {
		log.Error("update kube config failed", zap.String("cluster", c.Name), zap.Error(err))
		return err
	}
	clientConfig, err := clientcmd.NewClientConfigFromBytes([]byte(kubeconfig))
	if err != nil {
		log.Error("create cluster client config failed", zap.String("cluster", c.Name), zap.Error(err))
		return err
	}
	clientcfg, err := clientConfig.ClientConfig()
	if err != nil {
		log.Error("get cluster kubeconfig client failed",
			zap.String("cluster", c.Name), zap.Error(err))
		return err
	}
	clientset, err := kubernetes.NewForConfig(clientcfg)
	if err != nil {
		log.Error("create cluster clientset failed", zap.String("cluster", c.Name), zap.Error(err))
		return err
	}
	r.mgr.AddClusterClientSet(c.Name, client.NewKubernetesClient(clientcfg, clientset))
	return nil
}

func (r *ClusterReconciler) getKubeconfigFromProvider(c *v1.Cluster) (string, error) {
	// clientset has been init
	if _, exist := r.mgr.GetClusterClientSet(c.Name); exist {
		return "", nil
	}

	// get kubeconfig from provider
	providerName := c.Labels[common.LabelClusterProviderName]
	provider, err := r.CloudProviderLister.Get(providerName)
	if err != nil {
		return "", err
	}

	cp, err := clustermanage.GetProvider(clustermanage.Operator{}, *provider)
	if err != nil {
		return "", err
	}
	kubeconfig, err := cp.GetKubeConfig(context.TODO(), c.Name)
	if err != nil {
		return "", err
	}
	return kubeconfig, nil

}

// TODO: need redesign
// clientset need local lb
func (r *ClusterReconciler) getKubeConfig(ctx context.Context, c *v1.Cluster) (string, error) {
	log := logger.FromContext(ctx)
	if len(c.Masters) == 0 {
		return "", fmt.Errorf("cluster %q has no master node", c.Name)
	}

	node, err := r.NodeLister.Get(c.Masters[0].ID)
	if err != nil {
		log.Error("get master node error",
			zap.String("node", c.Masters[0].ID), zap.String("cluster", c.Name), zap.Error(err))
		return "", err
	}
	// there is 2 ip maybe used in kubeconfig,sort by priority: floatIP > defaultIP
	floatIP := node.Annotations[common.AnnotationMetadataFloatIP]
	apiServer := node.Status.NodeIpv4DefaultIP + ":6443"
	if floatIP != "" {
		apiServer = floatIP + ":6443"
	}
	// kubeconfig already used same ip, do nothing.
	// else we need use current ip to generate a new kubeconfig.
	if _, exist := r.mgr.GetClusterClientSet(c.Name); exist && c.KubeConfig != nil && strings.Contains(string(c.KubeConfig), apiServer) {
		log.Debug("clientset has been init")
		return "", nil
	}

	if len(c.KubeConfig) != 0 {
		valid, validationErr := kubeConfigCredentialValid(ctx, c.KubeConfig)
		if validationErr != nil {
			return "", validationErr
		}
		if valid {
			return string(c.KubeConfig), nil
		}
	}

	operationName := kubeConfigSyncOperationName(c.UID, c.KubeConfig)
	op, err := r.OperationStore.GetOperation(ctx, operationName, "")
	if errors.IsNotFound(err) {
		if createErr := r.createKubeConfigSyncOperation(ctx, c, operationName); createErr != nil {
			return "", createErr
		}
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get kubeconfig sync operation: %w", err)
	}
	if op.Status.Phase != operationsv1alpha1.OperationSucceeded {
		return "", fmt.Errorf("kubeconfig sync operation %q finished with phase %q", operationName, op.Status.Phase)
	}
	tasks, err := r.OperationStore.ListTasksByOperationUID(ctx, op.UID, "")
	if err != nil {
		return "", fmt.Errorf("list kubeconfig sync tasks: %w", err)
	}
	token, err := kubeConfigTokenFromTasks(tasks.Items)
	if err != nil {
		return "", err
	}
	return getKubeConfig(c.Name, fmt.Sprintf("https://%s", apiServer), "kc-server", token), nil
}

func kubeConfigSyncOperationName(clusterUID types.UID, kubeconfig []byte) string {
	if len(kubeconfig) == 0 {
		return fmt.Sprintf("sync-kubeconfig-%s", clusterUID)
	}
	sum := sha256.Sum256(kubeconfig)
	return fmt.Sprintf("sync-kubeconfig-%s-%x", clusterUID, sum[:6])
}

func kubeConfigCredentialValid(ctx context.Context, kubeconfig []byte) (bool, error) {
	clientConfig, err := clientcmd.NewClientConfigFromBytes(kubeconfig)
	if err != nil {
		// A malformed stored kubeconfig cannot authenticate and should be replaced.
		return false, nil
	}
	config, err := clientConfig.ClientConfig()
	if err != nil {
		return false, nil
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return false, nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, kubeConfigAuthCheckTimeout)
	defer cancel()
	if _, err = clientset.CoreV1().Pods("kube-system").List(checkCtx, metav1.ListOptions{Limit: 1}); err == nil {
		return true, nil
	}
	if errors.IsUnauthorized(err) {
		return false, nil
	}
	return false, fmt.Errorf("check stored kubeconfig: %w", err)
}

func (r *ClusterReconciler) createKubeConfigSyncOperation(ctx context.Context, c *v1.Cluster, name string) error {
	plan := &v1.Operation{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				common.LabelClusterName:     c.Name,
				common.LabelOperationAction: v1.OperationSyncKubeConfig,
				common.LabelTimeoutSeconds:  kubeConfigSyncOperationTimeoutSecs,
			},
		},
		Steps: []v1.Step{k8s.ClusterAccessStep([]v1.StepNode{{ID: c.Masters[0].ID}})},
	}
	_, err := operationv2builder.CreateFromCore(ctx, r.OperationStore, r.ClusterOperator, c, plan)
	if errors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func kubeConfigTokenFromTasks(tasks []operationsv1alpha1.OperationTask) (string, error) {
	for index := range tasks {
		task := &tasks[index]
		if task.Spec.StepID != k8s.ClusterAccessStepID || task.Status.Phase != operationsv1alpha1.TaskSucceeded || task.Status.Result == nil {
			continue
		}
		token := strings.TrimSpace(task.Status.Result.Outputs["response"])
		if token != "" {
			return token, nil
		}
	}
	return "", fmt.Errorf("kubeconfig sync operation completed without a service account token")
}

func (r *ClusterReconciler) updateCRIRegistries(ctx context.Context, c *v1.Cluster) error {
	if !c.DeletionTimestamp.IsZero() || (c.Status.Phase != v1.ClusterRunning && c.Status.Phase != v1.ClusterInstalling) {
		return nil
	}
	desired := c.DeepCopy()
	registries, err := utils.ReconcileClusterCRIRegistries(ctx, desired, r.ClusterOperator)
	if err != nil {
		return err
	}
	c.ResolvedImageRegistry = desired.ResolvedImageRegistry
	if c.Status.Phase == v1.ClusterInstalling && !utils.RegistriesEqual(c.Status.Registries, registries) {
		desired.Status.Registries = registries
		return r.saveRegistryState(ctx, c, desired)
	}
	if c.Status.RegistryOperation == "" && utils.RegistriesEqual(c.Status.Registries, registries) {
		if len(desired.ContainerRuntime.Registries) == len(c.ContainerRuntime.Registries) {
			return nil
		}
		return r.saveRegistryState(ctx, c, desired)
	}

	target, err := utils.RegistryTargetHash(registries)
	if err != nil {
		return err
	}

	if c.Status.RegistryOperation != "" {
		op, err := r.registryOperation(ctx, c)
		if err != nil {
			return err
		}
		if op != nil && (!op.Status.Phase.IsTerminal() || op.Spec.RetryGeneration > op.Status.ObservedRetryGeneration) {
			return nil
		}
		if target == c.Status.RegistryTargetHash {
			if op == nil {
				return r.startRegistryUpdate(ctx, c, registries, target)
			}
			// Keep the applied state and references intact for an explicit retry.
			if op.Status.Phase != operationsv1alpha1.OperationSucceeded {
				return r.recoverRegistryUpdate(ctx, c, op, registries)
			}
			desired.Status.Registries = registries
			desired.Status.RegistryOperation = ""
			desired.Status.RegistryTargetHash = ""

			return r.saveRegistryState(ctx, c, desired)
		}
	}
	return r.startRegistryUpdate(ctx, c, registries, target)
}

// Only the latest operation can be retried through the API. Once superseded,
// replan against current nodes after the queue drains. Respect cancellation.
func (r *ClusterReconciler) recoverRegistryUpdate(ctx context.Context, c *v1.Cluster,
	failed *operationsv1alpha1.Operation, registries []v1.RegistrySpec) error {
	if failed.Status.Phase == operationsv1alpha1.OperationCancelled {
		return nil
	}
	history, err := r.OperationStore.ListOperations(ctx, c.UID, "")
	if err != nil {
		return err
	}
	if opcontroller.IsLatestOperation(failed, history.Items) {
		return nil
	}
	for i := range history.Items {
		op := &history.Items[i]
		if !op.Status.Phase.IsTerminal() || op.Spec.RetryGeneration > op.Status.ObservedRetryGeneration {
			return nil
		}
	}
	return r.startRegistryUpdate(ctx, c, registries, c.Status.RegistryTargetHash)
}

func (r *ClusterReconciler) registryOperation(ctx context.Context, c *v1.Cluster) (*operationsv1alpha1.Operation, error) {
	id := c.Status.RegistryOperation
	op, err := r.OperationStore.GetOperation(ctx, id, "")
	if errors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ref := op.Spec.TargetRef
	if ref.Kind != "Cluster" || ref.Name != c.Name || ref.UID != c.UID || (op.Spec.Action != v1.OperationInstallComponents && op.Spec.Action != v1.OperationUninstallComponents) {
		return nil, fmt.Errorf("unexpected registry operation %s for cluster %s", id, c.Name)
	}
	return op, nil
}

func (r *ClusterReconciler) saveRegistryState(ctx context.Context, c, next *v1.Cluster) error {
	saved, err := r.ClusterWriter.UpdateCluster(ctx, next)
	if err != nil {
		return fmt.Errorf("update registry state: %w", err)
	}
	saved.ResolvedImageRegistry = next.ResolvedImageRegistry
	*c = *saved
	return nil
}

func (r *ClusterReconciler) startRegistryUpdate(ctx context.Context, c *v1.Cluster, registries []v1.RegistrySpec, target string) error {
	// Only one in-flight CRI-registry operation per cluster: if the
	// previous one cannot finish (agent gone, node stale), creating
	// another on every reconcile would pile up operations until the
	// status update finally succeeds. Skip and let the active one run.
	if active, err := r.hasActiveCRIRegistryOperation(ctx, c.UID); err != nil {
		return fmt.Errorf("list active CRI registry operations:%w", err)
	} else if active {
		logger.Infof("【cluster-controller】 updateCRIRegistries skip: cluster %s already has an active CRI registry operation", c.Name)
		return nil
	}

	clusterSelector, err := labels.NewRequirement(common.LabelClusterName, selection.Equals, []string{c.Name})
	if err != nil {
		return fmt.Errorf("new cluster node selector requirement:%w", err)
	}
	nodes, err := r.NodeLister.List(labels.NewSelector().Add(*clusterSelector))
	if err != nil {
		return fmt.Errorf("list cluster nodes: %w", err)
	}

	step, err := criRegistryUpdateStep(c, registries, nodes)
	if err != nil {
		return fmt.Errorf("criRegistryUpdateOperation:%w", err)
	}
	plan := &v1.Operation{ObjectMeta: metav1.ObjectMeta{Name: uuid.New().String(), Labels: map[string]string{
		common.LabelClusterName: c.Name, common.LabelOperationAction: v1.OperationInstallComponents,
	}}, Steps: []v1.Step{*step}}
	// Compete for the same Cluster resourceVersion as upgrade admission.
	op, buildErr := operationv2builder.FromCoreOperation(ctx, plan, c, r.ClusterOperator)
	if buildErr != nil {
		return buildErr
	}
	// Publish the plan atomically with its ID. Only mark these registries
	// applied once the matching operation has succeeded.
	pending := c.DeepCopy()
	if err = operationv2builder.AttachComponentPlan(pending, op); err != nil {
		return err
	}
	pending.Status.RegistryOperation = op.Name
	pending.Status.RegistryTargetHash = target
	return r.saveRegistryState(ctx, c, pending)
}

// hasActiveCRIRegistryOperation reports whether the cluster still has a
// non-terminal operation targeting it, in which case a new CRI-registry
// update must not be enqueued.
func (r *ClusterReconciler) hasActiveCRIRegistryOperation(ctx context.Context, targetUID types.UID) (bool, error) {
	ops, err := r.OperationStore.ListOperations(ctx, targetUID, "")
	if err != nil {
		return false, err
	}
	for index := range ops.Items {
		if !ops.Items[index].Status.Phase.IsTerminal() || ops.Items[index].Spec.RetryGeneration > ops.Items[index].Status.ObservedRetryGeneration {
			return true, nil
		}
	}
	return false, nil
}

func CRIRegistryUpdateStep(cluster *v1.Cluster, registries []v1.RegistrySpec, nodes []*v1.Node) (*v1.Step, error) {
	return criRegistryUpdateStep(cluster, registries, nodes)
}

func criRegistryUpdateStep(cluster *v1.Cluster, registries []v1.RegistrySpec, nodes []*v1.Node) (*v1.Step, error) {
	var (
		step     component.StepRunnable
		identity string
	)
	allNodes := utils.BuildStepNode(nodes)

	switch cluster.ContainerRuntime.Type {
	case v1.CRIContainerd:
		identity = cri.ManagedRegistryConfigureIdentity
		containerRunable := &cri.ContainerdRunnable{}
		// parse metadata from cluster
		meta := utils.NewMetadata(cluster)
		ctx := component.WithExtraMetadata(context.TODO(), *meta)
		err := containerRunable.InitStep(ctx, cluster, allNodes, registries)
		if err != nil {
			return nil, fmt.Errorf("init container runbale failed:%w", err)
		}
		containerRunable.ManagedRegistryHosts = make(map[string]bool)
		for _, reg := range cluster.Status.Registries {
			containerRunable.ManagedRegistryHosts[reg.Host] = true
		}
		step = &cri.ContainerdRegistryConfigure{
			Registries: cri.ToContainerdRegistryConfig(registries),
			// TODO: get from config
			ConfigDir:          cri.ContainerdDefaultRegistryConfigDir,
			ContainerdRunnable: containerRunable,
		}
	default:
		return nil, fmt.Errorf("unknown CRI type:%s", cluster.ContainerRuntime.Type)
	}
	stepData, err := json.Marshal(step)
	if err != nil {
		return nil, fmt.Errorf("step marshal:%w", err)
	}
	return &v1.Step{
		ID:     strutil.GetUUID(),
		Name:   "update-cri-registry-config",
		Nodes:  allNodes,
		Action: v1.ActionInstall,
		Timeout: metav1.Duration{
			Duration: time.Second * 30,
		},
		Commands: []v1.Command{
			{
				Type:          v1.CommandCustom,
				Identity:      identity,
				CustomCommand: stepData,
			},
		},
	}, nil
}

var kubeconfigFormat = `
apiVersion: v1
clusters:
- cluster:
    insecure-skip-tls-verify: true
    server: %s
  name: %s
contexts:
- context:
    cluster: %s
    user: %s
  name: %s-%s
current-context: %s-%s
kind: Config
preferences: {}
users:
- name: %s
  user:
    token: %s`

func getKubeConfig(clusterName string, address string, user string, token string) string {
	return fmt.Sprintf(kubeconfigFormat, address, clusterName, clusterName, user, user, clusterName, user, clusterName, user, token)
}

func (r *ClusterReconciler) processPendingOperations(ctx context.Context, log logger.Logging, c *v1.Cluster) error {
	log.Debug("process pending operations")

	// all pending operations are processed
	clean := true

	for _, pendingOperation := range c.PendingOperations {
		log.Debugf("pending operation info is %+v, extraData is %+v", pendingOperation, string(pendingOperation.ExtraData))
		// the operation has been processed ?
		op, err := r.OperationStore.GetOperation(ctx, pendingOperation.OperationID, "")
		// ignore IsNotFound error
		if err != nil && !errors.IsNotFound(err) {
			// if an error occurs, the deletion operation will not be performed
			clean = false
			continue
		}
		// if no, the operation will be created
		if errors.IsNotFound(err) {
			clean = false

			// get cluster information about the specified resource version when the operation is performed
			clu, err := r.ClusterOperator.GetClusterEx(ctx, c.Name, pendingOperation.ClusterResourceVersion)
			if err != nil {
				log.Error(fmt.Sprintf("get resource-version-%s cluster info failed", pendingOperation.ClusterResourceVersion),
					zap.String("cluster", c.Name), zap.String("operation-id", pendingOperation.OperationID), zap.Error(err))
				continue
			}

			// restore and assemble the cluster metadata, passing it through
			extraMeta, err := r.assembleClusterExtraMetadata(ctx, clu)
			if err != nil {
				log.Error(
					"get cluster extra metadata failed",
					zap.String("cluster", c.Name),
					zap.String("operation-id", pendingOperation.OperationID),
					zap.Error(err),
				)
				continue
			}

			// pass-through operationID
			extraMeta.OperationID = pendingOperation.OperationID

			// build the operation structure based on the type of operation
			newOperation, err := clusteroperation.BuildOperationAdapter(clu, pendingOperation, extraMeta, nil, r.ClusterOperator)
			if err != nil {
				log.Error(
					"create operation struct failed",
					zap.String("cluster", c.Name),
					zap.String("operation-id", pendingOperation.OperationID),
					zap.Error(err),
				)
				continue
			}

			log.Debugf(
				"create operation struct successful",
				zap.String("cluster", c.Name),
				zap.String("operation-id", pendingOperation.OperationID),
			)
			_, err = operationv2builder.CreateFromCore(ctx, r.OperationStore, r.ClusterOperator, clu, newOperation)
			if err != nil {
				log.Error(
					"create operation failed",
					zap.String("cluster", c.Name),
					zap.String("operation-id", pendingOperation.OperationID),
					zap.Error(err),
				)
				continue
			}
		} else if op.Status.Phase == operationsv1alpha1.OperationPending || op.Status.Phase == operationsv1alpha1.OperationRunning {
			clean = false
		}
	}

	if clean && len(c.PendingOperations) > 0 {
		log.Debugf("clean pending operation in %s cluster", c.Name)
		// clean pending operations
		c.PendingOperations = nil
		if _, err := r.ClusterWriter.UpdateCluster(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

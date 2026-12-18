/*
 *
 *  * Copyright 2024 KubeClipper Authors.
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

package cluster

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/kubeclipper/kubeclipper/pkg/clusteroperation"

	"github.com/onsi/ginkgo"
	"github.com/onsi/gomega"

	apiv1 "github.com/kubeclipper/kubeclipper/pkg/apis/core/v1"
	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/query"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
	"github.com/kubeclipper/kubeclipper/test/framework"
	"github.com/kubeclipper/kubeclipper/test/framework/cluster"
)

var _ = SIGDescribe("[Serial]", func() {
	f := framework.NewDefaultFramework("cluster")
	var baseCluster *corev1.Cluster
	var clusterName, backupName, backupPoint string
	var cleanupRegistries func()

	ginkgo.BeforeEach(func() {
		baseCluster = initCluster()
		clusterName, backupName, backupPoint = "", "", ""
		cleanupRegistries = nil
	})
	ginkgo.AfterEach(func() {
		if cleanupRegistries != nil {
			defer cleanupRegistries()
		}
		var cleanupErrors []error
		if backupName != "" {
			ginkgo.By("delete backup before deleting its cluster")
			err := f.Client.DeleteBackup(context.TODO(), clusterName, backupName)
			if apierror.IsNotFound(err) {
				err = nil
			} else if err == nil {
				err = cluster.WaitForBackupNotFound(f.Client, clusterName, backupName, f.Timeouts.CommonTimeout)
			}
			if err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("delete backup %q from cluster %q: %w", backupName, clusterName, err))
			}
		}
		if err := deleteTestCluster(f, clusterName); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		if backupPoint != "" {
			ginkgo.By("delete backup point")
			if err := f.Client.DeleteBackupPoint(context.TODO(), backupPoint); err != nil && !apierror.IsNotFound(err) {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("delete backup point %q: %w", backupPoint, err))
			}
		}
		framework.ExpectNoError(errors.Join(cleanupErrors...), "cleaning up cluster test resources")
	})

	ginkgo.It("[Slow] [AIO] should create a aio minimal kubernetes cluster", func() {
		clusterName = "e2e-aio"
		nodes := beforeEachCheckNodeEnough(f, 1)
		InitClusterWithSetter(baseCluster, []Setter{SetClusterName(clusterName), SetClusterNodes([]string{nodes[0]}, nil)})
		ginkgo.By("create aio cluster")
		beforeEachCreateCluster(f, baseCluster)()
	})

	ginkgo.It("[Slow] [HA] should create 3 master kubernetes cluster", func() {
		clusterName = "e2e-ha-3m"
		nodes := beforeEachCheckNodeEnough(f, 3)
		InitClusterWithSetter(baseCluster, []Setter{SetClusterName(clusterName), SetClusterNodes(nodes, nil)})
		ginkgo.By("create aio cluster")
		beforeEachCreateCluster(f, baseCluster)()
	})
	// other test case for 1 master 1 worker or 1 master 2 worker

	ginkgo.It("[Slow] [AIO] [Backup] [Recovery] should create backup and recovery from it", func() {
		bp := "e2e-bp"
		backup := "e2e-backup"
		clusterName = "e2e-aio-bk"

		nodes := beforeEachCheckNodeEnough(f, 1)

		ginkgo.By(" create backup point ")
		_, err := f.Client.CreateBackupPoint(context.TODO(), initBackUpPoint(bp))
		framework.ExpectNoError(err)
		backupPoint = bp

		InitClusterWithSetter(baseCluster, []Setter{SetClusterName(clusterName),
			SetClusterNodes([]string{nodes[0]}, nil),
			SetClusterBackupPoint(bp)})

		ginkgo.By("create aio cluster")
		beforeEachCreateCluster(f, baseCluster)()

		ginkgo.By(" get cluster node for backup ")
		nodeLists, err := f.Client.DescribeNode(context.TODO(), nodes[0])
		framework.ExpectNoError(err)

		ginkgo.By(" create backup ")
		created, err := f.Client.CreateBackup(context.TODO(), clusterName, initBackup(&nodeLists.Items[0], backup, bp))
		framework.ExpectNoError(err)
		gomega.Expect(created.Items).To(gomega.HaveLen(1))
		backup = created.Items[0].Name
		gomega.Expect(backup).NotTo(gomega.BeEmpty())
		backupName = backup

		ginkgo.By(" check if the backup was available ")
		err = cluster.WaitForBackupAvailable(f.Client, clusterName, backup, f.Timeouts.CommonTimeout)
		framework.ExpectNoError(err)

		ginkgo.By(" create recovery ")
		_, err = f.Client.CreateRecovery(context.TODO(), clusterName, initRecovery(backup))
		framework.ExpectNoError(err)
		ginkgo.By(" check recovery successful")
		err = cluster.WaitForRecovery(f.Client, clusterName, f.Timeouts.CommonTimeout)
		framework.ExpectNoError(err)

		ginkgo.By(" delete backup first ")
		err = f.Client.DeleteBackup(context.TODO(), clusterName, backup)
		framework.ExpectNoError(err)
		ginkgo.By("waiting for backup to be deleted")
		err = cluster.WaitForBackupNotFound(f.Client, clusterName, backup, f.Timeouts.CommonTimeout)
		framework.ExpectNoError(err)
		backupName = ""
	})

	ginkgo.It("[Fast] [AIO] [Template] should create addon template", func() {
		addonList, err := initAddonList()
		framework.ExpectNoError(err)
		for _, addon := range addonList {
			temp := initAddonTemplate(addon.name, addon.labels, addon.data)
			ginkgo.By(fmt.Sprintf("Create %s addon-template", addon.name))
			list, err := f.Client.CreateTemplate(context.TODO(), temp)
			framework.ExpectNoError(err)
			actName := list.Items[0].Name

			ginkgo.By(fmt.Sprintf("Describe %s addon-template", addon.name))
			_, err = f.Client.DescribeTemplate(context.TODO(), actName)
			framework.ExpectNoError(err)

			ginkgo.By(fmt.Sprintf("Update %s addon-template", addon.name))
			t := &list.Items[0]
			err = editReplace(t)
			framework.ExpectNoError(err)
			_, err = f.Client.UpdateTemplate(context.TODO(), t)
			framework.ExpectNoError(err)

			ginkgo.By(fmt.Sprintf("List addon-template %s", addon.name))
			q := query.New()
			q.Limit = -1
			q.LabelSelector = fmt.Sprintf("%s=%s,%s=%s,%s=v1", common.LabelCategory, addon.category, common.LabelComponentName, addon.component, common.LabelComponentVersion)
			list, err = f.Client.ListTemplate(context.TODO(), kc.Queries(*q))
			framework.ExpectNoError(err)

			framework.ExpectNotEqual(list.TotalCount, 0, "template query result is empty")

			ginkgo.By(fmt.Sprintf("Delete addon-template %s", addon.name))
			err = f.Client.DeleteTemplate(context.TODO(), actName)
			framework.ExpectNoError(err)
		}
	})

	ginkgo.It("[Fast] [AIO] [Template] should create template", func() {
		templateName := "e2e-cluster-template"
		displayName := "e2e-cluster-template"
		cluster := baseCluster.DeepCopy()
		ctx := context.TODO()

		temp, err := initClusterTemplate(cluster, templateName, templateName)
		framework.ExpectNoError(err)

		ginkgo.By("Create cluster-template from cluster")
		_, err = f.Client.CreateTemplate(ctx, temp)
		framework.ExpectNoError(err)

		ginkgo.By(fmt.Sprintf("Describe cluster-template %s", displayName))
		list, err := f.Client.DescribeTemplate(ctx, displayName)
		framework.ExpectNoError(err)

		ginkgo.By(fmt.Sprintf("Update cluster-template %s", displayName))
		t := &list.Items[0]
		cluster.Description = "update cluster template"
		t.Config.Object = cluster
		_, err = f.Client.UpdateTemplate(ctx, t)
		framework.ExpectNoError(err)

		ginkgo.By(fmt.Sprintf("List cluster-template %s", displayName))
		q := query.New()
		q.LabelSelector = fmt.Sprintf("%s=kubernetes,%s=kubernetes,%s=v1", common.LabelCategory, common.LabelComponentName, common.LabelComponentVersion)
		list, err = f.Client.ListTemplate(ctx, kc.Queries(*q))
		framework.ExpectNoError(err)

		framework.ExpectNotEqual(list.TotalCount, 0, "template query result should not be empty")

		ginkgo.By(fmt.Sprintf("Delete cluster-template %s", displayName))
		err = f.Client.DeleteTemplate(ctx, templateName)
		framework.ExpectNoError(err)
	})

	ginkgo.It("[Fast] [AIO] [Registry] should create registry", func() {
		ctx := context.TODO()

		owned := make(map[string]bool)
		cleanupRegistries = func() { deleteRegistries(ctx, f, owned) }

		before, err := f.Client.ListRegistries(ctx, kc.Queries{})
		framework.ExpectNoError(err)
		registries := initRegistries()

		for _, reg := range registries {
			ginkgo.By(fmt.Sprintf("Create %s registry", reg.Name))

			_, err := f.Client.CreateRegistry(ctx, reg)
			framework.ExpectNoError(err)
			owned[reg.Name] = true
		}

		ginkgo.By("Check whether registries is created successfully")
		created, err := f.Client.ListRegistries(ctx, kc.Queries{})
		framework.ExpectNoError(err)
		framework.ExpectEqual(len(created.Items), len(before.Items)+len(registries), fmt.Sprintf("%d registries have not been created", len(registries)))

		for _, reg := range registries {
			ginkgo.By(fmt.Sprintf("Delete %s registry", reg.Name))

			err := f.Client.DeleteRegistry(ctx, reg.Name)
			framework.ExpectNoError(err)
			delete(owned, reg.Name)
		}

		ginkgo.By("Check whether registries is deleted successfully")
		deleted, err := f.Client.ListRegistries(ctx, kc.Queries{})
		framework.ExpectNoError(err)
		framework.ExpectEqual(len(deleted.Items), len(before.Items), fmt.Sprintf("%d registries have not been deleted", len(registries)))
	})

	ginkgo.It("[Slow] [AIO] [Registry] [Containerd] should add registry after cluster running", func() {
		ctx := context.TODO()
		clusterName = "e2e-aio-containerd"
		clu := baseCluster.DeepCopy()
		nodes := beforeEachCheckNodeEnough(f, 1)

		owned := make(map[string]bool)
		cleanupRegistries = func() { deleteRegistries(ctx, f, owned) }

		registries := initRegistries()

		var registryHosts []string
		var criRegistries []corev1.CRIRegistry
		for _, reg := range registries {
			ginkgo.By(fmt.Sprintf("Create %s registry", reg.Name))

			_, err := f.Client.CreateRegistry(ctx, reg)
			framework.ExpectNoError(err)
			owned[reg.Name] = true

			registryHosts = append(registryHosts, reg.Host)
			criRegistries = append(criRegistries, corev1.CRIRegistry{
				RegistryRef: &reg.Name,
			})
		}

		InitClusterWithSetter(clu, []Setter{SetClusterName(clusterName),
			SetClusterNodes([]string{nodes[0]}, nil)})
		ginkgo.By("create aio cluster with containerd")
		beforeEachCreateCluster(f, clu)()

		clus, err := f.Client.DescribeCluster(ctx, clusterName)
		framework.ExpectNoError(err)

		clu = &clus.Items[0]
		originalRegistries := clu.Status.Registries

		clu.ContainerRuntime.Registries = criRegistries

		ginkgo.By("update registries to the cluster")
		err = f.Client.UpdateCluster(context.TODO(), clu)
		framework.ExpectNoError(err)

		ginkgo.By("check add registries successful")
		err = cluster.WaitForCriRegistry(f.Client, clu.Name, f.Timeouts.CommonTimeout, registryHosts)
		framework.ExpectNoError(err)

		ginkgo.By("delete registries")
		for _, reg := range registries {
			framework.ExpectNoError(f.Client.DeleteRegistry(ctx, reg.Name))
			delete(owned, reg.Name)
		}

		ginkgo.By("check whether the cluster registries is automatically removed after registries are deleted")
		err = cluster.WaitForClusterCondition(f.Client, clu.Name, "delete cluster registries successful", f.Timeouts.CommonTimeout, func(clu *corev1.Cluster) (bool, error) {
			return len(clu.ContainerRuntime.Registries) == 0 && reflect.DeepEqual(clu.Status.Registries, originalRegistries), nil
		}, true)
		framework.ExpectNoError(err)
	})

	ginkgo.It("[Slow] [AIO] [Certs] should renew cluster certs", func() {
		clusterName = "e2e-aio-certs"
		nodes := beforeEachCheckNodeEnough(f, 1)
		InitClusterWithSetter(baseCluster, []Setter{SetClusterName(clusterName), SetClusterNodes([]string{nodes[0]}, nil)})
		ginkgo.By("create aio cluster")
		beforeEachCreateCluster(f, baseCluster)()

		ctx := context.Background()
		clusters, err := f.Client.DescribeCluster(ctx, clusterName)
		framework.ExpectNoError(err)
		gomega.Expect(clusters.Items).To(gomega.HaveLen(1))
		kube, config := ociKubernetesClient(ctx, f.Client, clusterName, f.Timeouts.CommonTimeout)
		renewOCICertificate(ctx, f.Client, config, &clusters.Items[0])
		version, err := kube.Discovery().ServerVersion()
		framework.ExpectNoError(err)
		gomega.Expect(version.GitVersion).To(gomega.Equal(clusters.Items[0].KubernetesVersion))
	})

	// NFS install and uninstall are covered by the OCI-NFS lifecycle spec.

	ginkgo.It("[Slow] [HA] [Node] should Add/Remove worker node in aio cluster", func() {
		clusterName = "e2e-aio-node"
		nodes := beforeEachCheckNodeEnough(f, 2)
		InitClusterWithSetter(baseCluster, []Setter{SetClusterName(clusterName), SetClusterNodes([]string{nodes[0]}, nil)})
		ginkgo.By("create aio cluster")
		beforeEachCreateCluster(f, baseCluster)()

		ginkgo.By("add worker node")
		_, err := f.Client.AddOrRemoveNode(context.TODO(), initPatchNode(clusteroperation.NodesOperationAdd, nodes[1]), clusterName)
		framework.ExpectNoError(err)

		ginkgo.By("check cluster status is running")
		err = cluster.WaitForClusterRunning(f.Client, clusterName, f.Timeouts.ClusterInstallShort)
		framework.ExpectNoError(err)

		ginkgo.By("remove worker node")
		_, err = f.Client.AddOrRemoveNode(context.TODO(), initPatchNode(clusteroperation.NodesOperationRemove, nodes[1]), clusterName)
		framework.ExpectNoError(err)

		ginkgo.By("check cluster status is running")
		err = cluster.WaitForClusterRunning(f.Client, clusterName, f.Timeouts.ClusterInstallShort)
		framework.ExpectNoError(err)

		ginkgo.By("check node is removed")
		clus, err := f.Client.DescribeCluster(context.TODO(), clusterName)
		framework.ExpectNoError(err)
		framework.ExpectEqual(len(clus.Items[0].Workers), 0, "cluster must not have worker node")
	})

	ginkgo.It("[Slow] [AIO] [Upgrade] [Online] should upgrade cluster version", func() {
		clu := baseCluster.DeepCopy()
		meta, err := f.Client.GetComponentMeta(context.TODO(), nil)
		framework.ExpectNoError(err)
		version, newVersion, err := supportedUpgradeVersions(meta)
		if errors.Is(err, errNoSupportedUpgradePair) {
			ginkgo.Skip(err.Error())
		}
		framework.ExpectNoError(err)
		clusterName = "e2e-aio-upgrade-online"

		nodes := beforeEachCheckNodeEnough(f, 1)
		InitClusterWithSetter(clu, []Setter{SetClusterName(clusterName),
			SetClusterNodes([]string{nodes[0]}, nil),
			SetClusterVersion(version)})
		ginkgo.By("create aio cluster")
		beforeEachCreateCluster(f, clu)()

		ginkgo.By("upgrade cluster")
		err = f.Client.UpgradeCluster(context.TODO(), clusterName, initSingleNodeUpgrade(newVersion))
		framework.ExpectNoError(err)

		ginkgo.By("wait cluster upgrade")
		err = cluster.WaitForUpgrade(f.Client, clusterName, f.Timeouts.ClusterInstall)
		framework.ExpectNoError(err)
	})

	ginkgo.It("[Slow] [AIO] [Upgrade] should upgrade cluster version", func() {
		clu := baseCluster.DeepCopy()
		meta, err := f.Client.GetComponentMeta(context.TODO(), nil)
		framework.ExpectNoError(err)
		version, newVersion, err := supportedUpgradeVersions(meta)
		if errors.Is(err, errNoSupportedUpgradePair) {
			ginkgo.Skip(err.Error())
		}
		framework.ExpectNoError(err)
		clusterName = "e2e-aio-upgrade-registry"

		nodes := beforeEachCheckNodeEnough(f, 1)
		InitClusterWithSetter(clu, []Setter{SetClusterName(clusterName),
			SetClusterNodes([]string{nodes[0]}, nil),
			SetClusterVersion(version)})
		ginkgo.By("create aio cluster")
		beforeEachCreateCluster(f, clu)()

		ginkgo.By("upgrade cluster")
		err = f.Client.UpgradeCluster(context.TODO(), clusterName, initSingleNodeUpgrade(newVersion))
		framework.ExpectNoError(err)

		ginkgo.By("wait cluster upgrade")
		err = cluster.WaitForUpgrade(f.Client, clusterName, f.Timeouts.ClusterInstall)
		framework.ExpectNoError(err)
	})

})

func initPatchNode(operation clusteroperation.NodesPatchOperation, node string) *clusteroperation.PatchNodes {
	return &clusteroperation.PatchNodes{
		Operation: operation,
		Role:      common.NodeRoleWorker,
		Nodes: corev1.WorkerNodeList{
			{
				ID: node,
			},
		},
	}
}

func initSingleNodeUpgrade(version string) *apiv1.ClusterUpgrade {
	return &apiv1.ClusterUpgrade{
		Version:               version,
		SingleNodeMaintenance: true,
	}
}

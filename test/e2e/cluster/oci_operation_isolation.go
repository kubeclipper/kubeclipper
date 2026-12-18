package cluster

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	apierror "github.com/kubeclipper/kubeclipper/pkg/errors"
	"github.com/kubeclipper/kubeclipper/pkg/scheme/common"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

func checkOCIClusterOperationIsolation(ctx context.Context, client *kc.Client, clusters []corev1.Cluster, agents []corev1.Node,
	k8s *kubernetes.Clientset, config *rest.Config, probe ociWorkload) {
	a, b := &clusters[0], &clusters[1]
	aHost, bHost := os.Getenv("KC_E2E_EXTENSION_A_SSH"), os.Getenv("KC_E2E_EXTENSION_B_SSH")
	Expect(runOCIHostCommand(ctx, bHost, "hostname")).To(Equal(agents[1].Status.NodeInfo.Hostname))
	dir := runOCIHostCommand(ctx, bHost, "sudo -n mktemp -d /var/tmp/kc-oci-lock-backup.XXXXXXXX")
	Expect(dir).To(MatchRegexp("^/var/tmp/kc-oci-lock-backup\\.[A-Za-z0-9]+$"))
	point := initBackUpPoint(b.Name + "-locks")
	point.FsConfig.BackupRootDir = dir
	defer cleanupOCIIsolationBackupPoint(client, bHost, b.Name, point.Name, dir)
	_, err := client.CreateBackupPoint(ctx, point)
	Expect(err).NotTo(HaveOccurred())
	list, err := client.DescribeCluster(ctx, b.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(list.Items).To(HaveLen(1))
	current := list.Items[0]
	SetClusterBackupPoint(point.Name)(&current)
	Expect(client.UpdateCluster(ctx, &current)).To(Succeed())

	ginkgo.By("[5-08] Holding the first extension Task on cluster A and rejecting a competing request")
	resume := pauseOCISyncAgent(ctx, aHost, agents[0])
	defer resume()
	Expect(runOCICommand(ctx, "cluster", "extension", "--cluster-name", a.Name)).To(ContainSubstring("extension upgrade submitted"))
	selector := kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(a.UID)}
	var active operations.Operation
	Eventually(func() error {
		list, err := client.ListOperations(ctx, selector)
		if err != nil {
			return err
		}
		for _, op := range list.Items {
			if op.Spec.Action == corev1.OperationUpgradeExtension && op.Status.Phase == operations.OperationRunning {
				active = op
				return nil
			}
		}
		return fmt.Errorf("waiting for cluster A's extension Operation to acquire its lock")
	}, 12*time.Second, 300*time.Millisecond).Should(Succeed())
	waitForOCIPendingTask(ctx, client, active)
	err = client.UpgradeClusterExtension(ctx, a.Name)
	Expect(apierror.CodeForError(err)).To(Equal(int32(http.StatusBadRequest)))
	Expect(err.Error()).To(ContainSubstring("the extension can only be upgraded on a running cluster"))

	ginkgo.By("[5-08] Writing in cluster B and finishing a real FS snapshot before cluster A releases its lock")
	markers := k8s.CoreV1().ConfigMaps(probe.namespace)
	marker, err := markers.Get(ctx, "marker", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	marker.Data["value"] = "while-a-is-running"
	_, err = markers.Update(ctx, marker, metav1.UpdateOptions{})
	Expect(err).NotTo(HaveOccurred())
	read, err := markers.Get(ctx, marker.Name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(read.Data).To(HaveKeyWithValue("value", "while-a-is-running"))
	backups, err := client.CreateBackup(ctx, b.Name, initBackup(&agents[1], "while-a-is-running", point.Name))
	Expect(err).NotTo(HaveOccurred())
	Expect(backups.Items).To(HaveLen(1))
	backup := backups.Items[0]
	backupOperation := backup.Labels[common.LabelOperationName]
	Expect(backupOperation).NotTo(BeEmpty())
	done := waitForOCIOperation(ctx, client, b.UID, corev1.OperationBackupCluster, backupOperation, 35*time.Second)
	stillActive, err := client.DescribeOperation(ctx, active.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(stillActive.Status.Phase).To(Equal(operations.OperationRunning))
	Expect(active.Status.StartedAt).NotTo(BeNil())
	Expect(done.Status.StartedAt).NotTo(BeNil())
	Expect(done.Status.FinishedAt).NotTo(BeNil())
	Expect(done.Status.StartedAt.Time.Before(active.Status.StartedAt.Time)).To(BeFalse())
	resume()
	unlocked := waitForOCIOperation(ctx, client, a.UID, corev1.OperationUpgradeExtension, active.Name, time.Minute)
	Expect(unlocked.Status.FinishedAt).NotTo(BeNil())
	Expect(done.Status.FinishedAt.Time.Before(unlocked.Status.FinishedAt.Time)).To(BeTrue())

	listA, err := client.ListOperations(ctx, selector)
	Expect(err).NotTo(HaveOccurred())
	var extensions []string
	for _, op := range listA.Items {
		if op.Spec.Action == corev1.OperationUpgradeExtension {
			extensions = append(extensions, string(op.UID))
		}
	}
	Expect(extensions).To(Equal([]string{string(active.UID)}), "the conflicting request must not have created a second Operation")
	Eventually(func() corev1.ClusterBackupStatus {
		result, err := client.DescribeBackup(ctx, backup.Name)
		if err != nil || len(result.Items) != 1 {
			return ""
		}
		backup = result.Items[0]
		return backup.Status.ClusterBackupStatus
	}, time.Minute, time.Second).Should(Equal(corev1.ClusterBackupAvailable))
	Expect(backup.Status.FileName).To(Equal(backup.Name))
	Expect(backup.Status.FileName).To(MatchRegexp("^[a-z0-9][a-z0-9-]*$"))
	snapshot := path.Join(dir, backup.Status.FileName)
	checksum := strings.Fields(runOCIHostCommand(ctx, bHost, "sudo -n test -s "+snapshot+" && sudo -n md5sum "+snapshot))
	Expect(checksum).To(HaveLen(2))
	Expect(checksum[0]).To(Equal(backup.Status.BackupFileMD5))
	probe.check(ctx, k8s, config, "while-a-is-running")
	fmt.Fprintf(ginkgo.GinkgoWriter, "heldOperationUID=%s independentBackupOperationUID=%s snapshotChecksum=%s\n", active.UID, done.UID, checksum[0])
}

func cleanupOCIIsolationBackupPoint(client *kc.Client, host, clusterName, pointName, dir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	err := wait.PollImmediateUntilWithContext(ctx, time.Second, func(ctx context.Context) (bool, error) {
		list, err := client.ListBackupsWithCluster(ctx, clusterName)
		if err != nil {
			return false, err
		}
		for _, backup := range list.Items {
			if backup.BackupPointName != pointName {
				continue
			}
			switch backup.Status.ClusterBackupStatus {
			case corev1.ClusterBackupCreating, corev1.ClusterBackupDeleting:
				return false, nil
			}
			return false, client.DeleteBackup(ctx, clusterName, backup.Name)
		}
		return true, nil
	})
	Expect(err).NotTo(HaveOccurred(), "remove the test snapshot before deleting the comparison cluster")
	list, err := client.DescribeCluster(ctx, clusterName)
	Expect(err).NotTo(HaveOccurred())
	Expect(list.Items).To(HaveLen(1))
	current := list.Items[0]
	if current.Labels[common.LabelBackupPoint] == pointName {
		delete(current.Labels, common.LabelBackupPoint)
		Expect(client.UpdateCluster(ctx, &current)).To(Succeed())
	}
	if err := client.DeleteBackupPoint(ctx, pointName); !apierror.IsNotFound(err) {
		Expect(err).NotTo(HaveOccurred())
	}
	runOCIHostCommand(ctx, host, "sudo -n rmdir "+dir)
}

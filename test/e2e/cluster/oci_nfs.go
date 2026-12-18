package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	kubev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/yaml"

	agentoperation "github.com/kubeclipper/kubeclipper/pkg/agent/operationv2"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/registry"
	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
	corev1 "github.com/kubeclipper/kubeclipper/pkg/scheme/core/v1"
	operations "github.com/kubeclipper/kubeclipper/pkg/scheme/operations/v1alpha1"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

const ociNFSDriver = "nfs.csi.k8s.io"

func checkOCINFS(ctx context.Context, client *kc.Client, kube *kubernetes.Clientset, config *rest.Config,
	target *corev1.Cluster, nodes map[string]corev1.Node, probe ociWorkload, _ func(func())) {
	master := nodes[target.Masters[0].ID].Status.NodeInfo.Hostname
	worker := nodes[target.Workers[0].ID].Status.NodeInfo.Hostname
	mountHosts := strings.Fields(os.Getenv("KC_E2E_NFS_NODE_SSH"))
	for i, host := range []string{master, worker} {
		output, err := ociNFSSSH(ctx, mountHosts[i], "hostname")
		Expect(err).NotTo(HaveOccurred(), "%s", output)
		Expect(strings.TrimSpace(output)).To(Equal(host))
	}
	export := path.Join(os.Getenv("KC_E2E_NFS_EXPORT_ROOT"), target.Name)
	backend := os.Getenv("KC_E2E_NFS_EXPORT_SSH")
	output, err := ociNFSSSH(ctx, backend, "sudo -n mkdir -m 0777 -- "+export)
	Expect(err).NotTo(HaveOccurred(), "%s", output)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		output, err := ociNFSSSH(cleanup, backend, "sudo -n rm -r -- "+export)
		Expect(err).NotTo(HaveOccurred(), "%s", output)
	}()

	scName := target.Name + "-nfs"
	addon := corev1.Addon{Name: "nfs-csi", Version: "v1"}
	settings, err := json.Marshal(map[string]string{
		"serverAddr": os.Getenv("KC_E2E_NFS_EXPORT_SERVER"), "sharedPath": export,
		"scName": scName, "reclaimPolicy": "Delete",
	})
	Expect(err).NotTo(HaveOccurred())
	addon.Config.Raw = settings
	classes := kube.StorageV1().StorageClasses()

	ginkgo.By("[4-20] Making Kubernetes reject only the test StorageClass during the first install")
	release := denyOCINFSCreation(ctx, kube, config, scName)
	defer release()
	status, installName, response := patchOCINFS(ctx, client, target.Name, addon, false)
	Expect(status).To(Equal(http.StatusOK), "%s", response)
	Expect(installName).NotTo(BeEmpty())
	failed := waitForOCIOperationTerminal(ctx, client, target.UID, corev1.OperationInstallComponents, installName, 4*time.Minute)
	Expect(failed.Status.Phase).To(Equal(operations.OperationFailed))
	Expect(failed.Status.Reason).To(Equal(operations.OperationReasonStepFailed))
	tasks, err := client.ListOperationTasks(ctx, string(failed.UID))
	Expect(err).NotTo(HaveOccurred())
	failedStep := ""
	for _, task := range tasks.Items {
		if task.Status.Phase != operations.TaskFailed {
			continue
		}
		var command agentoperation.CommandStepPayload
		Expect(json.Unmarshal(task.Spec.Payload.Raw, &command)).To(Succeed())
		Expect(command.Step.Name).To(Equal("deployNFSProvisioner"))
		log, err := client.GetOperationTaskLog(ctx, task.Name, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(log.Content).To(ContainSubstring("OCI E2E NFS StorageClass admission fault"))
		failedStep = task.Spec.StepID
	}
	Expect(failedStep).NotTo(BeEmpty())
	_, err = classes.Get(ctx, scName, metav1.GetOptions{})
	Expect(apierrors.IsNotFound(err)).To(BeTrue())

	ginkgo.By("[4-20] Removing the admission fault and retrying the original plugin Operation")
	release()
	Eventually(func() bool {
		_, err := classes.Create(ctx, ociNFSStorageClass(scName), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err == nil
	}, 45*time.Second, time.Second).Should(BeTrue())
	Expect(runOCICommand(ctx, "operation", "retry", installName)).To(ContainSubstring("retry requested"))
	generation := failed.Spec.RetryGeneration + 1
	Eventually(func() (int64, error) {
		current, err := client.DescribeOperation(ctx, installName)
		if err != nil {
			return 0, err
		}
		return current.Status.ObservedRetryGeneration, nil
	}, time.Minute, time.Second).Should(Equal(generation))
	install := waitForOCIOperation(ctx, client, target.UID, corev1.OperationInstallComponents, installName, 10*time.Minute)
	Expect(install.UID).To(Equal(failed.UID))
	expectSameOCIOperationPlan(install, failed)
	tasks, err = client.ListOperationTasks(ctx, string(install.UID))
	Expect(err).NotTo(HaveOccurred())
	Expect(slices.ContainsFunc(tasks.Items, func(task operations.OperationTask) bool {
		return task.Spec.StepID == failedStep && task.Spec.RetryGeneration == generation && task.Status.Phase == operations.TaskSucceeded
	})).To(BeTrue(), "retry must complete the failed install step")

	ginkgo.By("[4-01] Verifying the installed driver, locked runtime images and duplicate-install rejection")
	sc, err := classes.Get(ctx, scName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(sc.Provisioner).To(Equal(ociNFSDriver))
	Expect(sc.Parameters).To(HaveKeyWithValue("share", export))
	Expect(sc.ReclaimPolicy).NotTo(BeNil())
	Expect(*sc.ReclaimPolicy).To(Equal(kubev1.PersistentVolumeReclaimDelete))
	checkOCINFSImages(ctx, kube, []string{master, worker})
	status, duplicate, response := patchOCINFS(ctx, client, target.Name, addon, false)
	Expect(status).To(Equal(http.StatusBadRequest), "%s", response)
	Expect(duplicate).To(BeEmpty())
	Expect(response).To(ContainSubstring("has been installed"))
	after, err := classes.Get(ctx, scName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(after.UID).To(Equal(sc.UID))
	list, err := client.ListOperations(ctx, kc.OperationListOptions{FieldSelector: "spec.targetRef.uid=" + string(target.UID)})
	Expect(err).NotTo(HaveOccurred())
	for _, item := range list.Items {
		if item.Spec.Action == corev1.OperationInstallComponents {
			Expect(item.UID).To(Equal(install.UID))
		}
	}

	ginkgo.By("[4-01] Writing and reading two independent markers from different Kubernetes nodes")
	claims := kube.CoreV1().PersistentVolumeClaims(probe.namespace)
	const claimName = "nfs-rwx"
	_, err = claims.Create(ctx, &kubev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName},
		Spec: kubev1.PersistentVolumeClaimSpec{
			StorageClassName: &scName,
			AccessModes:      []kubev1.PersistentVolumeAccessMode{kubev1.ReadWriteMany},
			Resources:        kubev1.ResourceRequirements{Requests: kubev1.ResourceList{kubev1.ResourceStorage: resource.MustParse("1Mi")}},
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	var volumeName string
	Eventually(func() error {
		claim, err := claims.Get(ctx, claimName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if claim.Status.Phase != kubev1.ClaimBound || claim.Spec.VolumeName == "" {
			return fmt.Errorf("NFS PVC phase is %s", claim.Status.Phase)
		}
		Expect(claim.Status.AccessModes).To(ContainElement(kubev1.ReadWriteMany))
		volumeName = claim.Spec.VolumeName
		return nil
	}, 4*time.Minute, 2*time.Second).Should(Succeed())
	pv, err := kube.CoreV1().PersistentVolumes().Get(ctx, volumeName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	Expect(pv.Spec.CSI).NotTo(BeNil())
	Expect(pv.Spec.CSI.Driver).To(Equal(ociNFSDriver))
	Expect(pv.Spec.PersistentVolumeReclaimPolicy).To(Equal(kubev1.PersistentVolumeReclaimDelete))

	pods := kube.CoreV1().Pods(probe.namespace)
	nfs := ociWorkload{namespace: probe.namespace, hosts: map[string]string{"nfs-master": master, "nfs-worker": worker}}
	for name, host := range nfs.hosts {
		_, err := pods.Create(ctx, &kubev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"probe": name}},
			Spec: kubev1.PodSpec{
				NodeSelector: map[string]string{kubev1.LabelHostname: host},
				Tolerations:  []kubev1.Toleration{{Operator: kubev1.TolerationOpExists, Effect: kubev1.TaintEffectNoSchedule}},
				Containers: []kubev1.Container{{
					Name: "probe", Image: os.Getenv("KC_E2E_PROBE_IMAGE"),
					Command:      []string{"sleep", "3600"},
					VolumeMounts: []kubev1.VolumeMount{{Name: "share", MountPath: "/share"}},
				}},
				Volumes: []kubev1.Volume{{Name: "share", VolumeSource: kubev1.VolumeSource{
					PersistentVolumeClaim: &kubev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName},
				}}},
			},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}
	fromMaster := nfs.readyPod(ctx, kube, "nfs-master")
	fromWorker := nfs.readyPod(ctx, kube, "nfs-worker")
	for i, pod := range []kubev1.Pod{fromMaster, fromWorker} {
		output, err := ociNFSSSH(ctx, mountHosts[i], "cat /proc/self/mountinfo")
		Expect(err).NotTo(HaveOccurred(), "%s", output)
		Expect(output).To(ContainSubstring(string(pod.UID) + "/volumes/kubernetes.io~csi/" + volumeName + "/mount"))
	}
	masterMarker, workerMarker := target.Name+"-master", target.Name+"-worker"
	execOCINFSPod(ctx, kube, config, fromMaster, []string{"sh", "-c", "printf %s \"$1\" > /share/master", "sh", masterMarker})
	execOCINFSPod(ctx, kube, config, fromWorker, []string{"sh", "-c", "printf %s \"$1\" > /share/worker", "sh", workerMarker})
	Expect(execOCINFSPod(ctx, kube, config, fromMaster, []string{"cat", "/share/worker"})).To(Equal(workerMarker))
	Expect(execOCINFSPod(ctx, kube, config, fromWorker, []string{"cat", "/share/master"})).To(Equal(masterMarker))
	output, err = ociNFSSSH(ctx, backend, "sudo -n find "+export+" -mindepth 2 -name master -type f -exec cat {} '+'")
	Expect(err).NotTo(HaveOccurred(), "%s", output)
	Expect(output).To(Equal(masterMarker))

	ginkgo.By("[4-01] Reclaiming the NFS volume and uninstalling the original custom configuration with an empty config")
	for name := range nfs.hosts {
		Expect(pods.Delete(ctx, name, metav1.DeleteOptions{})).To(Succeed())
	}
	Eventually(func() bool {
		for name := range nfs.hosts {
			if _, err := pods.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				return false
			}
		}
		return true
	}, 3*time.Minute, 2*time.Second).Should(BeTrue(), "both NFS clients must stop using the volume")
	Expect(claims.Delete(ctx, claimName, metav1.DeleteOptions{})).To(Succeed())
	Eventually(func() bool {
		_, err := kube.CoreV1().PersistentVolumes().Get(ctx, volumeName, metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	}, 4*time.Minute, 2*time.Second).Should(BeTrue(), "the dynamically provisioned PV must be reclaimed")
	Eventually(func() (string, error) {
		return ociNFSSSH(ctx, backend, "sudo -n find "+export+" -mindepth 1 -maxdepth 1 -print")
	}, time.Minute, 2*time.Second).Should(BeEmpty(), "the export must no longer contain the PV or health-check directories")
	addon.Config.Raw = []byte("{}")
	status, uninstallName, response := patchOCINFS(ctx, client, target.Name, addon, true)
	Expect(status).To(Equal(http.StatusOK), "%s", response)
	Expect(uninstallName).NotTo(BeEmpty())
	waitForOCIOperation(ctx, client, target.UID, corev1.OperationUninstallComponents, uninstallName, 4*time.Minute)
	current, err := client.DescribeCluster(ctx, target.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(current.Items).To(HaveLen(1))
	Expect(slices.ContainsFunc(current.Items[0].Addons, func(installed corev1.Addon) bool { return installed.Name == addon.Name })).To(BeFalse())
	_, err = classes.Get(ctx, scName, metav1.GetOptions{})
	Expect(apierrors.IsNotFound(err)).To(BeTrue())
	_, err = kube.StorageV1().CSIDrivers().Get(ctx, ociNFSDriver, metav1.GetOptions{})
	Expect(apierrors.IsNotFound(err)).To(BeTrue())
	_, err = kube.AppsV1().DaemonSets("kube-system").Get(ctx, "csi-nfs-node", metav1.GetOptions{})
	Expect(apierrors.IsNotFound(err)).To(BeTrue())
	_, err = kube.AppsV1().Deployments("kube-system").Get(ctx, "csi-nfs-controller", metav1.GetOptions{})
	Expect(apierrors.IsNotFound(err)).To(BeTrue())
	Eventually(func() error {
		csiPods, err := kube.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{LabelSelector: "app in (csi-nfs-node,csi-nfs-controller)"})
		if err != nil {
			return err
		}
		if len(csiPods.Items) != 0 {
			return fmt.Errorf("%d NFS CSI Pods remain", len(csiPods.Items))
		}
		for _, host := range mountHosts {
			mounts, err := ociNFSSSH(ctx, host, "cat /proc/self/mountinfo")
			if err != nil {
				return err
			}
			if strings.Contains(mounts, volumeName) || strings.Contains(mounts, export) {
				return fmt.Errorf("NFS test volume remains mounted on %s", host)
			}
		}
		return nil
	}, 3*time.Minute, 2*time.Second).Should(Succeed())
}

func ociNFSSSH(ctx context.Context, destination, command string) (string, error) {
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	output, err := exec.CommandContext(check, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "--", destination, command).CombinedOutput()
	return string(output), err
}

func execOCINFSPod(ctx context.Context, kube *kubernetes.Clientset, config *rest.Config, pod kubev1.Pod, args []string) string {
	req := kube.CoreV1().RESTClient().Post().Namespace(pod.Namespace).Resource("pods").Name(pod.Name).SubResource("exec").
		VersionedParams(&kubev1.PodExecOptions{Container: "probe", Command: args, Stdout: true, Stderr: true}, scheme.ParameterCodec)
	command, err := remotecommand.NewSPDYExecutor(config, http.MethodPost, req.URL())
	Expect(err).NotTo(HaveOccurred())
	check, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	Expect(command.StreamWithContext(check, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr})).To(Succeed(), "%s", stderr.String())
	return stdout.String()
}

func patchOCINFS(ctx context.Context, client *kc.Client, cluster string, addon corev1.Addon, uninstall bool) (int, string, string) {
	payload, err := json.Marshal(struct {
		Uninstall bool           `json:"uninstall"`
		Addons    []corev1.Addon `json:"addons"`
	}{uninstall, []corev1.Addon{addon}})
	Expect(err).NotTo(HaveOccurred())
	endpoint := client.Scheme() + "://" + client.Host() + "/api/core.kubeclipper.io/v1/clusters/" + cluster + "/plugins"
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(payload))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+client.Token())
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.HTTPClient().Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	Expect(err).NotTo(HaveOccurred())
	if resp.StatusCode == http.StatusOK {
		return resp.StatusCode, resp.Header.Get("X-Operation-Name"), ""
	}
	return resp.StatusCode, resp.Header.Get("X-Operation-Name"), string(body)
}

func ociNFSStorageClass(sc string) *storagev1.StorageClass {
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: sc}, Provisioner: ociNFSDriver}
}

func denyOCINFSCreation(ctx context.Context, kube *kubernetes.Clientset, config *rest.Config, sc string) func() {
	// The repository client predates the stable policy API supported by the test cluster.
	api, err := dynamic.NewForConfig(config)
	Expect(err).NotTo(HaveOccurred())
	const group = "admissionregistration.k8s.io"
	policies := api.Resource(schema.GroupVersionResource{Group: group, Version: "v1", Resource: "validatingadmissionpolicies"})
	bindings := api.Resource(schema.GroupVersionResource{Group: group, Version: "v1", Resource: "validatingadmissionpolicybindings"})
	const fault = "OCI E2E NFS StorageClass admission fault"
	_, err = policies.Create(ctx, &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": group + "/v1",
		"kind":       "ValidatingAdmissionPolicy",
		"metadata":   map[string]interface{}{"name": sc},
		"spec": map[string]interface{}{
			"failurePolicy": "Fail",
			"matchConstraints": map[string]interface{}{
				"resourceRules": []interface{}{map[string]interface{}{
					"resourceNames": []interface{}{sc},
					"operations":    []interface{}{"CREATE"},
					"apiGroups":     []interface{}{"storage.k8s.io"},
					"apiVersions":   []interface{}{"v1"},
					"resources":     []interface{}{"storageclasses"},
				}},
			},
			"validations": []interface{}{map[string]interface{}{"expression": "false", "message": fault}},
		},
	}}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	_, err = bindings.Create(ctx, &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": group + "/v1",
		"kind":       "ValidatingAdmissionPolicyBinding",
		"metadata":   map[string]interface{}{"name": sc},
		"spec": map[string]interface{}{
			"policyName": sc, "validationActions": []interface{}{"Deny"},
		},
	}}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	Eventually(func() error {
		_, err := kube.StorageV1().StorageClasses().Create(ctx, ociNFSStorageClass(sc), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}, 45*time.Second, time.Second).Should(MatchError(ContainSubstring(fault)))
	return func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err := bindings.Delete(cleanup, sc, metav1.DeleteOptions{})
		Expect(err == nil || apierrors.IsNotFound(err)).To(BeTrue(), "%v", err)
		err = policies.Delete(cleanup, sc, metav1.DeleteOptions{})
		Expect(err == nil || apierrors.IsNotFound(err)).To(BeTrue(), "%v", err)
	}
}

func checkOCINFSImages(ctx context.Context, kube *kubernetes.Clientset, hosts []string) {
	data, err := os.ReadFile(os.Getenv("KC_E2E_NFS_RELEASE_MANIFEST"))
	Expect(err).NotTo(HaveOccurred())
	var manifest releasemanifest.Manifest
	Expect(yaml.Unmarshal(data, &manifest)).To(Succeed())
	Expect(manifest.Kind).To(Equal("ReleaseManifest"))
	locked := make(map[string]map[string]string)
	for _, artifact := range manifest.Artifacts {
		if artifact.Type != releasemanifest.ArtifactTypeRuntime || artifact.Component.Name != "nfs" {
			continue
		}
		upstream, tag, ok := strings.Cut(artifact.Upstream, ":")
		Expect(ok).To(BeTrue(), "expected a tagged upstream image")
		mirror, err := registry.RuntimeImageRepository(upstream, os.Getenv("KC_E2E_NFS_IMAGE_MIRROR"))
		Expect(err).NotTo(HaveOccurred())
		image := mirror + ":" + tag
		if locked[image] == nil {
			locked[image] = make(map[string]string)
		}
		Expect(artifact.Digest).To(MatchRegexp("^sha256:[a-f0-9]{64}$"), "expected a qualified runtime image")
		for _, platform := range artifact.Platforms {
			locked[image][platform] = artifact.Digest
		}
	}
	Expect(locked).NotTo(BeEmpty())
	platforms := make(map[string]string, len(hosts))
	for _, name := range hosts {
		host, err := kube.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		platforms[name] = host.Status.NodeInfo.OperatingSystem + "/" + host.Status.NodeInfo.Architecture
	}
	Eventually(func() error {
		pods, err := kube.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{LabelSelector: "app in (csi-nfs-node,csi-nfs-controller)"})
		if err != nil {
			return err
		}
		nodeDrivers := make(map[string]bool)
		controllerReady := false
		for _, pod := range pods.Items {
			if pod.DeletionTimestamp != nil {
				continue
			}
			ready := slices.ContainsFunc(pod.Status.Conditions, func(c kubev1.PodCondition) bool {
				return c.Type == kubev1.PodReady && c.Status == kubev1.ConditionTrue
			})
			if !ready || len(pod.Status.ContainerStatuses) != len(pod.Spec.Containers) {
				return fmt.Errorf("NFS CSI Pod %s is %s and not yet ready", pod.Name, pod.Status.Phase)
			}
			for _, status := range pod.Status.ContainerStatuses {
				platform := platforms[pod.Spec.NodeName]
				digest := locked[status.Image][platform]
				_, actual, qualified := strings.Cut(status.ImageID, "@")
				if !qualified || actual != digest {
					return fmt.Errorf("NFS CSI Pod %s container %s on %s: image %s has ID %s, expected digest %q", pod.Name, status.Name, platform, status.Image, status.ImageID, digest)
				}
			}
			switch pod.Labels["app"] {
			case "csi-nfs-node":
				nodeDrivers[pod.Spec.NodeName] = true
			case "csi-nfs-controller":
				controllerReady = true
			}
		}
		if len(nodeDrivers) != len(hosts) || !controllerReady {
			return fmt.Errorf("waiting for the NFS CSI controller and node drivers on both nodes")
		}
		return nil
	}, 4*time.Minute, 2*time.Second).Should(Succeed())
}

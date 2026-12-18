package populator_machinery

import (
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/session"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/settings"
)

const (
	annPrimeUID  = "forklift.konveyor.io/offload-prime-uid"
	annPVName    = "forklift.konveyor.io/offload-pv-name"
	annPVUID     = "forklift.konveyor.io/offload-pv-uid"
	annWorkerUID = "forklift.konveyor.io/offload-worker-uid"
	annRecovery  = "forklift.konveyor.io/offload-recovery"
)

// VSphereController reconciles only protected work on the installed cluster.
// Both clients issue live requests to the same API server.
type VSphereController struct {
	Client         kubernetes.Interface
	Sources        client.Client
	Paused         bool
	Sessions       *session.Manager
	MetricsClient  *http.Client
	Namespace      string
	LeaseNamespace string
	Image          string
	MaxInFlight    int
	Resources      *core.ResourceRequirements
	LeaseDuration  string
}

// Reconcile advances one protected disk identified by its work ConfigMap.
func (r VSphereController) Reconcile(ctx context.Context, name string) (err error) {
	if r.Namespace == "" {
		return liberr.New("missing protected offload namespace")
	}
	cm, err := r.Client.CoreV1().ConfigMaps(r.Namespace).Get(ctx, name, meta.GetOptions{})
	if err != nil {
		if k8serr.IsNotFound(err) {
			return nil
		}
		return liberr.Wrap(err)
	}
	record, err := work.Parse(cm)
	if err != nil || cm.DeletionTimestamp != nil {
		return
	}
	if r.Paused {
		return
	}
	target, err := r.getPendingTarget(ctx, &record)
	if err != nil {
		return
	}
	if cm.Annotations[annPVUID] != "" {
		return r.reconcileWorker(ctx, cm, &record)
	}
	err = offload.RequireReady(r.Sources)
	if err != nil {
		return
	}
	ns := r.LeaseNamespace
	if ns == r.Namespace || ns == record.Target.Namespace || ns == "default" || strings.HasPrefix(ns, "kube-") ||
		strings.HasPrefix(ns, "openshift-") || len(k8svalidation.IsDNS1123Label(ns)) != 0 {
		return liberr.New("offload requires a dedicated rescan Lease namespace")
	}
	pool, err := r.Client.CoreV1().Namespaces().Get(ctx, ns, meta.GetOptions{})
	if err != nil {
		return liberr.Wrap(err)
	}
	if pool.DeletionTimestamp != nil || pool.Labels["forklift.konveyor.io/rescan-for"] != r.Namespace {
		return liberr.New("offload rescan namespace does not match this installation")
	}
	sc, err := r.Client.StorageV1().StorageClasses().Get(ctx, record.StorageClass, meta.GetOptions{})
	if err != nil {
		return liberr.Wrap(err)
	}
	if sc.UID != record.StorageClassUID || sc.Provisioner != record.Driver || sc.DeletionTimestamp != nil {
		return liberr.New("offload storage class changed")
	}
	disk, err := r.Client.CoreV1().Secrets(r.Namespace).Get(ctx, work.SecretName(record.TargetUID), meta.GetOptions{})
	if k8serr.IsNotFound(err) {
		return nil
	}
	if err != nil || disk.DeletionTimestamp != nil || !meta.IsControlledBy(disk, cm) {
		return liberr.New("missing protected disk credentials or invalid ownership")
	}
	resolver := VSphereVolumeResolver{Client: r.Client, StorageClass: sc, Vendor: api.StorageVendorProduct(record.Spec.StorageVendorProduct), Image: r.Image}
	node, ready, err := resolver.GetSelectedNode(ctx, target)
	if err != nil || !ready {
		return
	}
	throttled, err := r.throttled(ctx, runtimeHost(&record))
	if err != nil || throttled {
		return
	}
	claims := r.Client.CoreV1().PersistentVolumeClaims(r.Namespace)
	expected := buildVSpherePrime(cm, &record)
	if node != nil {
		expected.Annotations = map[string]string{annSelectedNode: node.Name}
	}
	prime, err := claims.Get(ctx, expected.Name, meta.GetOptions{})
	if k8serr.IsNotFound(err) {
		_, err = claims.Create(ctx, expected, meta.CreateOptions{})
		if err != nil {
			err = liberr.Wrap(err)
		}
		return
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	if !meta.IsControlledBy(prime, cm) || prime.DeletionTimestamp != nil || prime.Spec.DataSource != nil || prime.Spec.DataSourceRef != nil ||
		prime.Spec.Selector != nil || prime.Spec.VolumeAttributesClassName != nil || prime.Labels[labelTemplateNAA] != record.NAA ||
		ptr.Deref(prime.Spec.VolumeMode, "") != record.VolumeMode || len(prime.Spec.AccessModes) != 1 || prime.Spec.AccessModes[0] != record.AccessMode ||
		prime.Spec.Resources.Requests.Storage().Value() != record.Capacity {
		return liberr.New("protected prime does not match the registered work")
	}
	volume, err := resolver.EnsureBound(ctx, prime, node)
	if err != nil || volume == nil {
		return
	}
	pods := r.Client.CoreV1().Pods(r.Namespace)
	worker := r.buildWorker(cm, &record, prime, volume)
	if node != nil {
		worker.Spec.Affinity = selectedNodeAffinity(node.Name)
	}
	_, err = pods.Get(ctx, worker.Name, meta.GetOptions{})
	if err == nil {
		return liberr.New("unregistered pod at protected worker name")
	}
	if !k8serr.IsNotFound(err) {
		return liberr.Wrap(err)
	}

	if resolver.Vendor == api.StorageVendorProductFlashSystem {
		if r.Sessions == nil {
			return liberr.New("FlashSystem session manager unavailable")
		}
		name, err := r.Sessions.Ensure(ctx, cm, disk, nil, 0)
		if err != nil {
			return err
		}
		r.Sessions.Mount(&worker.Spec, name)
		// Pin the endpoint to the session, even if the Plan rotates disk
		// credentials before kubelet resolves the environment.
		container := &worker.Spec.Containers[0]
		for _, key := range []string{"STORAGE_HOSTNAME", "STORAGE_SKIP_SSL_VERIFICATION"} {
			value := strings.ReplaceAll(string(disk.Data[key]), "$", "$$")
			container.Env = append(container.Env, core.EnvVar{Name: key, Value: value})
		}
	}

	target, err = r.getPendingTarget(ctx, &record)
	if err != nil {
		return
	}
	if node != nil && target.Annotations[annSelectedNode] != node.Name {
		return liberr.New("target node changed before launch")
	}
	// Reserve the launch with an optimistic update before creating the pod.
	// A lost create response must never trigger a second array operation.
	if cm.Annotations == nil {
		cm.Annotations = map[string]string{}
	}
	cm.Annotations[annPrimeUID] = string(prime.UID)
	cm.Annotations[annPVName] = volume.PV.Name
	cm.Annotations[annPVUID] = string(volume.PV.UID)
	cm, err = r.Client.CoreV1().ConfigMaps(r.Namespace).Update(ctx, cm, meta.UpdateOptions{})
	if err != nil {
		return liberr.Wrap(err)
	}
	pod, err := pods.Create(ctx, worker, meta.CreateOptions{})
	if err != nil {
		return liberr.New("protected offload worker creation uncertain, recovery required")
	}
	return r.saveWorker(ctx, cm, pod)
}

func (r *VSphereController) reconcileWorker(ctx context.Context, cm *core.ConfigMap, record *work.Record) (err error) {
	pod, err := r.Client.CoreV1().Pods(r.Namespace).Get(ctx, "populate-"+string(record.TargetUID), meta.GetOptions{})
	if k8serr.IsNotFound(err) {
		return liberr.New("protected worker lost, recovery required")
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	uid := cm.Annotations[annWorkerUID]
	if !meta.IsControlledBy(pod, cm) || pod.UID == "" || uid != "" && uid != string(pod.UID) {
		return liberr.New("protected worker identity changed")
	}
	if uid == "" {
		return r.saveWorker(ctx, cm, pod)
	}
	if pod.DeletionTimestamp != nil || pod.Status.Phase == core.PodSucceeded || pod.Status.Phase == core.PodFailed {
		return
	}
	if record.Spec.StorageVendorProduct == string(api.StorageVendorProductFlashSystem) {
		return r.refreshSession(ctx, cm, record, pod, r.workerMetrics(ctx, pod))
	}
	return
}

func (r *VSphereController) refreshSession(ctx context.Context, cm *core.ConfigMap, record *work.Record, pod *core.Pod, body string) (err error) {
	if r.Sessions == nil {
		return liberr.New("FlashSystem session manager unavailable")
	}
	disk, err := r.Client.CoreV1().Secrets(r.Namespace).Get(ctx, work.SecretName(record.TargetUID), meta.GetOptions{})
	if err == nil {
		_, err = r.Sessions.Ensure(ctx, cm, disk, pod, r.Sessions.RejectedGeneration(body))
		if !r.Sessions.IdentityChanged(err) {
			return
		}
	} else if !k8serr.IsNotFound(err) {
		return liberr.New("unable to verify protected FlashSystem credentials")
	}
	cm.Annotations[annRecovery] = "SessionIdentityChanged"
	_, err = r.Client.CoreV1().ConfigMaps(r.Namespace).Update(ctx, cm, meta.UpdateOptions{})
	if err != nil {
		return liberr.Wrap(err)
	}
	err = r.Client.CoreV1().Pods(r.Namespace).Delete(ctx, pod.Name, meta.DeleteOptions{Preconditions: &meta.Preconditions{UID: &pod.UID}})
	if err != nil && !k8serr.IsNotFound(err) {
		return liberr.Wrap(err)
	}
	return liberr.New("FlashSystem credential identity changed, recovery required")
}

// Scrape only the registered worker. Metrics are advisory, never proof of success.
func (r *VSphereController) workerMetrics(ctx context.Context, pod *core.Pod) string {
	if r.MetricsClient == nil || pod.Status.Phase != core.PodRunning || net.ParseIP(pod.Status.PodIP) == nil {
		return ""
	}
	url := "https://" + net.JoinHostPort(pod.Status.PodIP, "8443") + "/metrics"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}
	response, err := r.MetricsClient.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return ""
	}
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || len(body) > limit {
		return ""
	}
	return string(body)
}

func (r *VSphereController) saveWorker(ctx context.Context, cm *core.ConfigMap, pod *core.Pod) (err error) {
	cm.Annotations[annWorkerUID] = string(pod.UID)
	_, err = r.Client.CoreV1().ConfigMaps(r.Namespace).Update(ctx, cm, meta.UpdateOptions{})
	if err != nil {
		err = liberr.Wrap(err)
	}
	return
}

func (r *VSphereController) throttled(ctx context.Context, host string) (throttled bool, err error) {
	if len(k8svalidation.IsValidLabelValue(host)) != 0 {
		return false, liberr.New("invalid registered offload host")
	}
	if r.MaxInFlight <= 0 {
		return
	}
	selector := labels.SelectorFromSet(labels.Set{labelSourceHost: host})
	pods, err := r.Client.CoreV1().Pods(r.Namespace).List(ctx, meta.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return false, liberr.Wrap(err)
	}
	active := 0
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.ServiceAccountName != VSphereWorkerServiceAccount || !strings.HasPrefix(pod.Name, "populate-") {
			continue
		}
		if pod.Status.Phase != core.PodFailed && pod.Status.Phase != core.PodSucceeded {
			active++
		}
	}
	return active >= r.MaxInFlight, nil
}

func runtimeHost(record *work.Record) string {
	if record.Spec.MigrationHost != "" {
		return record.Spec.MigrationHost
	}
	return record.SourceHost
}

func (r *VSphereController) buildWorker(cm *core.ConfigMap, record *work.Record, prime *core.PersistentVolumeClaim, volume *VSphereVolume) *core.Pod {
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: r.Namespace, Name: "populate-" + string(record.TargetUID), OwnerReferences: workOwner(cm),
			Labels: map[string]string{
				labelSourceHost: runtimeHost(record),
				"plan":          string(record.Plan.UID),
				"migration":     string(record.Migration.UID),
				"vmID":          record.Spec.VmId,
			},
		},
		Spec: makePopulatePodSpec(prime.Name, work.SecretName(record.TargetUID)),
	}
	pod.Spec.ServiceAccountName = VSphereWorkerServiceAccount
	block := record.VolumeMode == core.PersistentVolumeBlock
	pod.Spec.AutomountServiceAccountToken = ptr.To(block)
	pod.Spec.EnableServiceLinks = ptr.To(false)
	pod.Spec.PriorityClassName = record.Spec.PriorityClassName
	worker := &pod.Spec.Containers[0]
	worker.Image = r.Image
	if r.Resources != nil {
		worker.Resources = *r.Resources
	}
	worker.Args = []string{
		"--source-vm-id=" + record.Spec.VmId, "--source-vmdk=" + record.Spec.VmdkPath,
		"--cr-name=" + record.Target.Name, "--cr-namespace=" + record.Target.Namespace,
		"--owner-name=" + record.Target.Name, "--owner-uid=" + string(record.TargetUID),
		"--storage-vendor-product=" + record.Spec.StorageVendorProduct,
		"--pvc-size=" + strconv.FormatInt(record.Capacity, 10), volume.Argument,
	}
	if block {
		worker.Args = append(worker.Args, "--migration-host="+runtimeHost(record))
		worker.VolumeDevices = []core.VolumeDevice{{Name: populatorPodVolumeName, DevicePath: "/dev/block"}}
		worker.Env = append(worker.Env, core.EnvVar{Name: settings.HostLeaseNamespace, Value: r.LeaseNamespace})
		if r.LeaseDuration != "" {
			worker.Env = append(worker.Env, core.EnvVar{Name: settings.HostLeaseDurationSeconds, Value: r.LeaseDuration})
		}
	} else {
		worker.VolumeMounts = []core.VolumeMount{{Name: populatorPodVolumeName, MountPath: "/mnt/"}}
	}
	// Kubelet expands variable references even in exec-form arguments.
	for i, arg := range worker.Args {
		worker.Args[i] = strings.ReplaceAll(arg, "$", "$$")
	}
	return pod
}

func (r *VSphereController) getPendingTarget(ctx context.Context, record *work.Record) (target *core.PersistentVolumeClaim, err error) {
	target, err = r.getTarget(ctx, record)
	if err != nil {
		return
	}
	if target.Spec.VolumeName != "" || target.Status.Phase != "" && target.Status.Phase != core.ClaimPending {
		return nil, liberr.New("offload target must still be pending")
	}
	return
}

func (r *VSphereController) getTarget(ctx context.Context, record *work.Record) (target *core.PersistentVolumeClaim, err error) {
	target, err = r.Client.CoreV1().PersistentVolumeClaims(record.Target.Namespace).Get(ctx, record.Target.Name, meta.GetOptions{})
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	err = record.ValidatePVC(target)
	if err != nil {
		return
	}
	source := &api.VSphereXcopyVolumePopulator{}
	err = r.Sources.Get(ctx, record.Target, source)
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	err = record.ValidateDataSource(source)
	return
}

func buildVSpherePrime(cm *core.ConfigMap, record *work.Record) *core.PersistentVolumeClaim {
	prime := &core.PersistentVolumeClaim{
		ObjectMeta: meta.ObjectMeta{Namespace: cm.Namespace, Name: "prime-" + string(record.TargetUID), OwnerReferences: workOwner(cm)},
		Spec: core.PersistentVolumeClaimSpec{
			AccessModes:      []core.PersistentVolumeAccessMode{record.AccessMode},
			StorageClassName: &record.StorageClass, VolumeMode: &record.VolumeMode,
			Resources: core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: *resource.NewQuantity(record.Capacity, resource.BinarySI)}},
		},
	}
	if record.NAA != "" {
		prime.Labels = map[string]string{labelTemplateNAA: record.NAA}
	}
	return prime
}

func workOwner(cm *core.ConfigMap) []meta.OwnerReference {
	return []meta.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: cm.Name, UID: cm.UID, Controller: ptr.To(true)}}
}

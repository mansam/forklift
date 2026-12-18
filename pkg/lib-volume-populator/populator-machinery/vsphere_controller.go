package populator_machinery

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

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
	annReserved  = "forklift.konveyor.io/offload-reserved"
	workerGate   = "forklift.konveyor.io/offload-registration"
	annPrimeUID  = "forklift.konveyor.io/offload-prime-uid"
	annPVName    = work.AnnPVName
	annPVUID     = work.AnnPVUID
	annWorkerUID = "forklift.konveyor.io/offload-worker-uid"
	annRecovery  = "forklift.konveyor.io/offload-recovery"
)

// VSphereController reconciles only protected work on the installed cluster.
// Both clients issue live requests to the same API server.
type VSphereController struct {
	metrics        *metricsManager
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
	if strings.HasPrefix(cm.Name, work.DiskPrefix) {
		return r.retireAssociation(ctx, cm)
	}
	record, err := work.Parse(cm)
	if err != nil {
		return
	}
	if cm.Annotations == nil {
		cm.Annotations = map[string]string{}
	}
	if cm.Annotations[work.AnnResult] != "" {
		// A missing or unwritable public CR must never prevent cleanup.
		reportErr := r.report(ctx, cm, &record)
		cleanupErr := r.cleanupDisk(ctx, cm, &record)
		return errors.Join(reportErr, cleanupErr)
	}
	stop, _, err := r.ownerState(ctx, &record)
	if err != nil {
		return
	}
	if stop || cm.DeletionTimestamp != nil || cm.Annotations[work.AnnCancel] != "" {
		cm.Annotations[work.AnnResult] = work.Canceled
		return r.saveState(ctx, cm)
	}
	if cm.Annotations[work.AnnCopyResult] == work.Succeeded {
		return r.handoff(ctx, cm, &record)
	}
	target, err := r.getPendingTarget(ctx, &record)
	if errors.Is(err, errTargetChanged) {
		return r.recoverDisk(ctx, cm, "TargetChanged")
	}
	if err != nil {
		return
	}
	if cm.Annotations[annPVUID] != "" {
		return r.reconcileWorker(ctx, cm, &record)
	}
	if r.Paused {
		return
	}
	err = offload.RequireWorkerReady(ctx, r.Sources, r.Namespace, record.Target.Namespace, r.Image, r.LeaseNamespace)
	if err != nil {
		return
	}
	err = record.ValidateApproval(ctx, r.Sources)
	if err != nil {
		return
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
		err = record.ValidateApproval(ctx, r.Sources)
		if err != nil {
			return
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
	cm.Annotations[annReserved] = time.Now().UTC().Format(time.RFC3339)
	cm.Annotations[annPrimeUID] = string(prime.UID)
	cm.Annotations[annPVName] = volume.PV.Name
	cm.Annotations[annPVUID] = string(volume.PV.UID)
	cm, err = r.Client.CoreV1().ConfigMaps(r.Namespace).Update(ctx, cm, meta.UpdateOptions{})
	if err != nil {
		return liberr.Wrap(err)
	}
	pod, err := pods.Create(ctx, worker, meta.CreateOptions{})
	if k8serr.IsForbidden(err) || k8serr.IsInvalid(err) || k8serr.IsBadRequest(err) {
		cm.Annotations[work.AnnResult] = work.Failed
		err = r.saveState(ctx, cm)
		if err != nil {
			return
		}
		return liberr.New("protected worker creation rejected")
	}
	if err != nil {
		return liberr.New("protected offload worker creation uncertain, recovery required")
	}
	return r.saveWorker(ctx, cm, &record, pod)
}

func (r *VSphereController) reconcileWorker(ctx context.Context, cm *core.ConfigMap, record *work.Record) (err error) {
	pod, err := r.Client.CoreV1().Pods(r.Namespace).Get(ctx, work.WorkerName(record.TargetUID), meta.GetOptions{})
	if k8serr.IsNotFound(err) {
		// A different replica may still be waiting for the Create response.
		reserved, _ := time.Parse(time.RFC3339, cm.Annotations[annReserved])
		if cm.Annotations[annWorkerUID] == "" {
			if time.Since(reserved) < time.Minute {
				return nil
			}
			// Without a durable UID no replica could have released the gate.
			cm.Annotations[work.AnnResult] = work.Failed
			return r.saveState(ctx, cm)
		}
		return r.recoverDisk(ctx, cm, "WorkerLost")
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	uid := cm.Annotations[annWorkerUID]
	if !matchesWorker(cm, pod) {
		return r.recoverDisk(ctx, cm, "WorkerReplaced")
	}
	if uid == "" {
		return r.saveWorker(ctx, cm, record, pod)
	}
	if pod.Status.Phase == core.PodSucceeded || pod.Status.Phase == core.PodFailed {
		return r.recordCopy(ctx, cm, pod)
	}
	if pod.DeletionTimestamp != nil {
		return
	}
	if slices.Contains(pod.Spec.SchedulingGates, core.PodSchedulingGate{Name: workerGate}) {
		return r.releaseWorker(ctx, cm, record, pod)
	}
	if r.metrics != nil {
		r.metrics.operationStart(record.TargetUID)
	}
	body := r.workerMetrics(ctx, pod)
	if record.Spec.StorageVendorProduct == string(api.StorageVendorProductFlashSystem) {
		err = r.refreshSession(ctx, cm, record, pod, body)
		if err != nil {
			return
		}
	}
	return r.progress(ctx, cm, record, body)
}

func (r *VSphereController) refreshSession(ctx context.Context, cm *core.ConfigMap, record *work.Record, pod *core.Pod, body string) (err error) {
	if r.Sessions == nil {
		return liberr.New("FlashSystem session manager unavailable")
	}
	disk, err := r.Client.CoreV1().Secrets(r.Namespace).Get(ctx, work.SecretName(record.TargetUID), meta.GetOptions{})
	if err == nil {
		err = record.ValidateApproval(ctx, r.Sources)
		if errors.Is(err, offload.ErrUnavailable) {
			return
		}
		if err == nil {
			_, err = r.Sessions.Ensure(ctx, cm, disk, pod, r.Sessions.RejectedGeneration(body))
			if !r.Sessions.IdentityChanged(err) {
				return
			}
		}
	} else if !k8serr.IsNotFound(err) {
		return liberr.New("unable to verify protected FlashSystem credentials")
	}
	cm.Annotations[work.AnnResult] = work.Recovery
	cm.Annotations[annRecovery] = "SessionIdentityChanged"
	_, err = r.Client.CoreV1().ConfigMaps(r.Namespace).Update(ctx, cm, meta.UpdateOptions{})
	if err != nil {
		return liberr.Wrap(err)
	}
	err = r.Client.CoreV1().Pods(r.Namespace).Delete(ctx, pod.Name, buildDeleteOptions(pod))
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

func (r *VSphereController) checkWork(ctx context.Context, cm *core.ConfigMap, record *work.Record) (err error) {
	stop, _, err := r.ownerState(ctx, record)
	if err != nil {
		return
	}
	if stop {
		return liberr.New("protected work canceled")
	}
	live, err := r.Client.CoreV1().ConfigMaps(r.Namespace).Get(ctx, cm.Name, meta.GetOptions{})
	if err != nil {
		return liberr.Wrap(err)
	}
	if live.UID != cm.UID || live.ResourceVersion != cm.ResourceVersion || live.DeletionTimestamp != nil || live.Annotations[work.AnnCancel] != "" || live.Annotations[work.AnnResult] != "" {
		return liberr.New("protected work changed")
	}
	return
}

func (r *VSphereController) saveWorker(ctx context.Context, cm *core.ConfigMap, record *work.Record, pod *core.Pod) (err error) {
	err = r.checkWork(ctx, cm, record)
	if err != nil {
		return
	}
	cm.Annotations[annWorkerUID] = string(pod.UID)
	cm, err = r.Client.CoreV1().ConfigMaps(r.Namespace).Update(ctx, cm, meta.UpdateOptions{})
	if err != nil {
		return liberr.Wrap(err)
	}
	return r.releaseWorker(ctx, cm, record, pod)
}

// A delayed Create cannot start a worker after cancellation or a controller crash.
func (r *VSphereController) releaseWorker(ctx context.Context, cm *core.ConfigMap, record *work.Record, pod *core.Pod) (err error) {
	if r.Paused {
		return
	}
	if pod.UID == "" || pod.DeletionTimestamp != nil || !meta.IsControlledBy(pod, cm) || string(pod.UID) != cm.Annotations[annWorkerUID] {
		return liberr.New("unregistered protected worker")
	}
	lease := record.RequiresLease()
	if pod.Spec.ServiceAccountName != VSphereWorkerServiceAccount || ptr.Deref(pod.Spec.AutomountServiceAccountToken, !lease) != lease ||
		len(pod.Spec.Containers) != 1 || len(pod.Spec.InitContainers) > 0 || pod.Spec.Containers[0].Image != r.Image ||
		record.CopyMethod() == "" || !slices.Contains(pod.Spec.Containers[0].Args, "--copy-method="+record.CopyMethod()) ||
		lease && !slices.Contains(pod.Spec.Containers[0].Env, core.EnvVar{Name: settings.HostLeaseNamespace, Value: r.LeaseNamespace}) {
		return liberr.New("protected worker does not match the configured identity, image or Lease namespace")
	}
	err = offload.RequireWorkerReady(ctx, r.Sources, r.Namespace, record.Target.Namespace, r.Image, r.LeaseNamespace)
	if err != nil {
		return
	}
	prime, err := r.getPrime(ctx, cm, record)
	if errors.Is(err, errPrimeChanged) || errors.Is(err, errPrimeMissing) {
		return r.recoverDisk(ctx, cm, "PrimeChanged")
	}
	if err != nil {
		return
	}
	if prime == nil || prime.DeletionTimestamp != nil || prime.Status.Phase != core.ClaimBound {
		return r.recoverDisk(ctx, cm, "PrimeChanged")
	}
	pv, err := r.Client.CoreV1().PersistentVolumes().Get(ctx, cm.Annotations[annPVName], meta.GetOptions{})
	if err != nil && !k8serr.IsNotFound(err) {
		return liberr.Wrap(err)
	}
	if pv == nil || pv.DeletionTimestamp != nil || string(pv.UID) != cm.Annotations[annPVUID] || pv.Status.Phase != core.VolumeBound || !matchesClaim(pv.Spec.ClaimRef, prime.Namespace, prime.Name, prime.UID) {
		return r.recoverDisk(ctx, cm, "VolumeChanged")
	}
	if record.Spec.StorageVendorProduct == string(api.StorageVendorProductFlashSystem) {
		err = r.refreshSession(ctx, cm, record, pod, "")
		if err != nil {
			return
		}
	}
	_, err = r.getPendingTarget(ctx, record)
	if err != nil {
		return
	}
	err = r.checkWork(ctx, cm, record)
	if err != nil {
		return
	}
	err = record.ValidateApproval(ctx, r.Sources)
	if err != nil {
		return
	}
	pod.Spec.SchedulingGates = slices.DeleteFunc(pod.Spec.SchedulingGates, func(g core.PodSchedulingGate) bool { return g.Name == workerGate })
	_, err = r.Client.CoreV1().Pods(r.Namespace).Update(ctx, pod, meta.UpdateOptions{})
	if err != nil {
		return liberr.New("could not release protected worker")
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
			Namespace: r.Namespace, Name: work.WorkerName(record.TargetUID), OwnerReferences: workOwner(cm),
			Labels: map[string]string{
				labelSourceHost: runtimeHost(record),
				"plan":          string(record.Plan.UID),
				"migration":     string(record.Migration.UID),
				"vmID":          record.Spec.VmId,
			},
		},
		Spec: makePopulatePodSpec(prime.Name, work.SecretName(record.TargetUID)),
	}
	pod.Spec.SchedulingGates = []core.PodSchedulingGate{{Name: workerGate}}
	pod.Spec.ServiceAccountName = VSphereWorkerServiceAccount
	block := record.VolumeMode == core.PersistentVolumeBlock
	pod.Spec.AutomountServiceAccountToken = ptr.To(record.RequiresLease())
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
		"--pvc-size=" + strconv.FormatInt(record.Capacity, 10), volume.Argument, "--copy-method=" + record.CopyMethod(),
	}
	if block {
		worker.VolumeDevices = []core.VolumeDevice{{Name: populatorPodVolumeName, DevicePath: "/dev/block"}}
	} else {
		worker.VolumeMounts = []core.VolumeMount{{Name: populatorPodVolumeName, MountPath: "/mnt/"}}
	}
	if record.RequiresLease() {
		worker.Args = append(worker.Args, "--migration-host="+runtimeHost(record))
		worker.Env = append(worker.Env, core.EnvVar{Name: settings.HostLeaseNamespace, Value: r.LeaseNamespace})
		if r.LeaseDuration != "" {
			worker.Env = append(worker.Env, core.EnvVar{Name: settings.HostLeaseDurationSeconds, Value: r.LeaseDuration})
		}
	}
	// Kubelet expands variable references even in exec-form arguments.
	for i, arg := range worker.Args {
		worker.Args[i] = strings.ReplaceAll(arg, "$", "$$")
	}
	return pod
}

var errTargetChanged = errors.New("offload target or source changed")

func (r *VSphereController) getPendingTarget(ctx context.Context, record *work.Record) (target *core.PersistentVolumeClaim, err error) {
	target, err = r.getTarget(ctx, record)
	if err != nil {
		return
	}
	if target.Spec.VolumeName != "" || target.Status.Phase != "" && target.Status.Phase != core.ClaimPending {
		return nil, errTargetChanged
	}
	return
}

func (r *VSphereController) getTarget(ctx context.Context, record *work.Record) (target *core.PersistentVolumeClaim, err error) {
	target, err = r.Client.CoreV1().PersistentVolumeClaims(record.Target.Namespace).Get(ctx, record.Target.Name, meta.GetOptions{})
	if k8serr.IsNotFound(err) {
		return nil, errTargetChanged
	}
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	if record.ValidatePVC(target) != nil {
		return nil, errTargetChanged
	}
	source := &api.VSphereXcopyVolumePopulator{}
	err = r.Sources.Get(ctx, record.Target, source)
	if k8serr.IsNotFound(err) {
		return nil, errTargetChanged
	}
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	if record.ValidateDataSource(source) != nil {
		return nil, errTargetChanged
	}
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

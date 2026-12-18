package populator_machinery

import (
	"context"
	"net/http"
	"os"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/session"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/settings"
)

func runVSphere(ctx context.Context, cfg *rest.Config, kube kubernetes.Interface, image, endpoint, path string, resources *core.ResourceRequirements, limit int) (err error) {
	types := runtime.NewScheme()
	err = scheme.AddToScheme(types)
	if err != nil {
		return liberr.Wrap(err)
	}
	err = api.SchemeBuilder.AddToScheme(types)
	if err != nil {
		return liberr.Wrap(err)
	}
	sources, err := client.New(cfg, client.Options{Scheme: types})
	if err != nil {
		return liberr.Wrap(err)
	}
	metrics := initMetrics()
	metrics.initCompletionMetrics()
	metrics.startListener(endpoint, path)
	defer metrics.stopListener()
	httpClient := buildHTTPClient()
	httpClient.Timeout = 3 * time.Second
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r := VSphereController{
		metrics: metrics, Sessions: session.New(kube, settings.ControllerNamespace()), MetricsClient: httpClient,
		Client: kube, Sources: sources, Namespace: settings.ControllerNamespace(),
		Image: image, Resources: resources, MaxInFlight: limit,
		LeaseNamespace: os.Getenv(settings.HostLeaseNamespace),
		LeaseDuration:  os.Getenv(settings.HostLeaseDurationSeconds),
		// Remain quiescent until release verification and cleanup are installed.
		Paused: true,
	}
	return r.Run(ctx)
}

// Run watches protected work, its workers and the storage objects they use.
// Resync also finds missing credentials, deleted targets and lost notifications.
func (r *VSphereController) Run(ctx context.Context) (err error) {
	if r.Namespace == "" {
		return liberr.New("missing protected offload namespace")
	}
	protected := informers.NewSharedInformerFactoryWithOptions(r.Client, 5*time.Second, informers.WithNamespace(r.Namespace))
	cluster := informers.NewSharedInformerFactory(r.Client, 0)
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer queue.ShutDown()
	enqueue := func(obj any) {
		name := r.workName(translateObject(obj))
		if strings.HasPrefix(name, work.Prefix) || strings.HasPrefix(name, work.DiskPrefix) {
			queue.Add(name)
		}
	}
	handlers := cache.ResourceEventHandlerFuncs{
		AddFunc: enqueue, DeleteFunc: enqueue,
		UpdateFunc: func(_, newObj any) { enqueue(newObj) },
	}
	var synced []cache.InformerSynced
	for _, informer := range []cache.SharedIndexInformer{
		protected.Core().V1().ConfigMaps().Informer(),
		protected.Core().V1().Pods().Informer(),
		cluster.Core().V1().PersistentVolumeClaims().Informer(),
		cluster.Core().V1().PersistentVolumes().Informer(),
	} {
		_, err = informer.AddEventHandler(handlers)
		if err != nil {
			return liberr.Wrap(err)
		}
		synced = append(synced, informer.HasSynced)
	}
	protected.Start(ctx.Done())
	cluster.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), synced...) {
		return ctx.Err()
	}
	if r.Sessions != nil {
		go wait.UntilWithContext(ctx, func(ctx context.Context) {
			err := r.Sessions.Sweep(ctx)
			if err != nil {
				klog.ErrorS(err, "Failed to reclaim unused offload sessions")
			}
		}, time.Minute)
	}
	stop := context.AfterFunc(ctx, queue.ShutDown)
	defer stop()
	for {
		name, shutdown := queue.Get()
		if shutdown {
			return nil
		}
		err = r.Reconcile(ctx, name)
		if err != nil {
			klog.ErrorS(err, "Failed to reconcile protected offload work", "work", name)
			queue.AddRateLimited(name)
		} else {
			queue.Forget(name)
		}
		queue.Done(name)
	}
}

// Events select a work key only. Reconcile always reads the live objects.
func (r *VSphereController) workName(obj meta.Object) string {
	switch o := obj.(type) {
	case *core.ConfigMap:
		return o.Name
	case *core.PersistentVolume:
		ref := o.Spec.ClaimRef
		if ref != nil && ref.Namespace == r.Namespace && strings.HasPrefix(ref.Name, "prime-") {
			return work.Name(types.UID(strings.TrimPrefix(ref.Name, "prime-")))
		}
	case *core.PersistentVolumeClaim:
		if ref := o.Spec.DataSourceRef; ref != nil && ref.Kind == api.VSphereXcopyVolumePopulatorKind {
			return work.Name(o.UID)
		}
	}
	if obj != nil && obj.GetNamespace() == r.Namespace {
		if owner := meta.GetControllerOf(obj); owner != nil && owner.Kind == "ConfigMap" {
			return owner.Name
		}
	}
	return ""
}

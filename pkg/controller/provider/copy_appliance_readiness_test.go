package provider

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vmware/govmomi/simulator"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	libcontainer "github.com/kubev2v/forklift/pkg/lib/inventory/container"
)

func TestProviderReadinessDoesNotDependOnTemplate(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Provider Readiness Suite")
}

var _ = DescribeTable("Provider reconciles independently of its copy appliance template",
	func(ctx SpecContext, phase api.CopyApplianceTemplatePhase) {
		withSyncSettings(GinkgoT())
		m := simulator.VPX()
		Expect(m.Create()).To(Succeed())
		DeferCleanup(m.Remove)
		m.Service.TLS = &tls.Config{}
		m.Service.HandleFunc("/rest/com/vmware/cis/session", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"session"}`)
		})
		server := m.Service.NewServer()
		DeferCleanup(server.Close)
		url := *server.URL
		url.User = nil
		password, _ := server.URL.User.Password()

		p := syncProvider()
		p.Spec.URL = url.String()
		p.Finalizers = []string{api.VSphereProviderFinalizer}
		p.Status.SecretResourceVersion = "1"
		p.Status.SetCondition(
			libcnd.Condition{Type: "CopyApplianceChecked", Status: libcnd.True, Category: libcnd.Advisory, Durable: true},
			libcnd.Condition{Type: "CopyApplianceCheckNotReady", Status: libcnd.True, Category: libcnd.Critical},
		)
		secret := &core.Secret{
			ObjectMeta: meta.ObjectMeta{Name: "creds", Namespace: p.Namespace, ResourceVersion: "1"},
			Data:       map[string][]byte{"user": []byte(server.URL.User.Username()), "password": []byte(password), "insecureSkipVerify": []byte("true")},
		}
		p.Spec.Secret = core.ObjectReference{Namespace: secret.Namespace, Name: secret.Name}
		scheme := templateScheme(GinkgoT())
		legacy := &api.CopyAppliance{ObjectMeta: meta.ObjectMeta{
			Name: "forklift-copy-check-abcde", Namespace: p.Namespace,
			Labels: map[string]string{api.LabelApp: api.AppForklift, api.LabelSubapp: api.SubappCheck, api.LabelProvider: string(p.UID)},
		}}
		Expect(controllerutil.SetControllerReference(p, legacy, scheme)).To(Succeed())
		migration := legacy.DeepCopy()
		migration.Name = "forklift-copy-migration"
		migration.Labels[api.LabelSubapp] = api.SubappAppliance
		migration.Labels[api.LabelMigration] = "migration-uid"
		b := fake.NewClientBuilder().WithScheme(scheme).WithObjects(p, secret, legacy, migration).
			WithStatusSubresource(p, &api.CopyApplianceTemplate{}).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if obj.GetName() == legacy.Name && phase == api.CopyApplianceTemplatePhasePending {
						return errors.New("legacy check deletion unavailable")
					}
					return cl.Delete(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*api.CopyApplianceTemplate); ok && phase == api.CopyApplianceTemplatePhaseFailed {
						return errors.New("template sync rejected")
					}
					return cl.Update(ctx, obj, opts...)
				},
			})
		if phase != "" {
			cat := syncTemplate()
			cat.UID = "cat-uid"
			cat.Status.Phase = phase
			cat.Status.Template.Moref = "vm-900"
			b.WithObjects(cat)
			probe := legacy.DeepCopy()
			probe.Name = "forklift-copy-check-cat-uid"
			probe.Labels[api.LabelCopyApplianceTemplateUID] = string(cat.UID)
			probe.OwnerReferences = nil
			Expect(controllerutil.SetControllerReference(cat, probe, scheme)).To(Succeed())
			b.WithObjects(probe)
		}
		cl := b.Build()
		c := libcontainer.New()
		Expect(c.Add(&readyInventory{provider: p.DeepCopy()})).To(Succeed())
		r := Reconciler{Reconciler: base.Reconciler{Client: cl, EventRecorder: record.NewFakeRecorder(30)}, catalog: &Catalog{}, container: c}
		key := client.ObjectKeyFromObject(p)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(cl.Get(ctx, key, p)).To(Succeed())
		Expect(p.Status.IsReady()).To(BeTrue())
		Expect(p.Status.HasBlockerCondition()).To(BeFalse())
		Expect(p.Status.HasAnyCondition("CopyApplianceChecked", "CopyApplianceCheckNotReady")).To(BeFalse())
		for _, name := range []string{p.Status.CopyApplianceSSHPublicSecret, p.Status.CopyApplianceSSHPrivateSecret} {
			Expect(cl.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: name}, &core.Secret{})).To(Succeed())
		}
		list := &api.CopyApplianceList{}
		Expect(cl.List(ctx, list)).To(Succeed())
		want := 1
		if phase != "" {
			want++
			Expect(cl.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: "forklift-copy-check-cat-uid"}, &api.CopyAppliance{})).To(Succeed())
		}
		if phase == api.CopyApplianceTemplatePhasePending {
			want++
		}
		Expect(list.Items).To(HaveLen(want))
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(migration), migration)).To(Succeed())
	},
	Entry("when no CAT exists", api.CopyApplianceTemplatePhase("")),
	Entry("when a CAT is pending", api.CopyApplianceTemplatePhasePending),
	Entry("when a CAT failed", api.CopyApplianceTemplatePhaseFailed),
	Entry("when a CAT succeeded", api.CopyApplianceTemplatePhaseSucceeded),
)

type readyInventory struct {
	libcontainer.Collector
	provider *api.Provider
}

func (r *readyInventory) Owner() meta.Object { return r.provider }
func (r *readyInventory) HasParity() bool    { return true }

func (r *readyInventory) Start() error {
	// NO-OP.
	return nil
}

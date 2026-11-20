package provider

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"testing"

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
	m := simulator.VPX()
	if err := m.Create(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Remove)
	m.Service.TLS = &tls.Config{}
	m.Service.HandleFunc("/rest/com/vmware/cis/session", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"session"}`)
	})
	server := m.Service.NewServer()
	t.Cleanup(server.Close)
	url := *server.URL
	url.User = nil
	password, _ := server.URL.User.Password()

	for _, phase := range []api.CopyApplianceTemplatePhase{"", api.CopyApplianceTemplatePhasePending, api.CopyApplianceTemplatePhaseFailed, api.CopyApplianceTemplatePhaseSucceeded} {
		name := string(phase)
		if name == "" {
			name = "absent"
		}
		t.Run(name, func(t *testing.T) {
			withSyncSettings(t)
			ctx := context.Background()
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
			scheme := templateScheme(t)
			legacy := &api.CopyAppliance{ObjectMeta: meta.ObjectMeta{
				Name: "forklift-copy-check-abcde", Namespace: p.Namespace,
				Labels: map[string]string{api.LabelApp: api.AppForklift, api.LabelSubapp: api.SubappCheck, api.LabelProvider: string(p.UID)},
			}}
			if err := controllerutil.SetControllerReference(p, legacy, scheme); err != nil {
				t.Fatal(err)
			}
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
				if err := controllerutil.SetControllerReference(cat, probe, scheme); err != nil {
					t.Fatal(err)
				}
				b.WithObjects(probe)
			}
			cl := b.Build()
			c := libcontainer.New()
			if err := c.Add(&readyInventory{provider: p.DeepCopy()}); err != nil {
				t.Fatal(err)
			}
			r := Reconciler{Reconciler: base.Reconciler{Client: cl, EventRecorder: record.NewFakeRecorder(30)}, catalog: &Catalog{}, container: c}
			key := client.ObjectKeyFromObject(p)
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			if err := cl.Get(ctx, key, p); err != nil {
				t.Fatal(err)
			}
			if !p.Status.IsReady() || p.Status.HasBlockerCondition() || p.Status.HasAnyCondition("CopyApplianceChecked", "CopyApplianceCheckNotReady") {
				t.Fatalf("expected ready Provider without legacy check conditions: %+v", p.Status.Conditions.List)
			}
			for _, name := range []string{p.Status.CopyApplianceSSHPublicSecret, p.Status.CopyApplianceSSHPrivateSecret} {
				if err := cl.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: name}, &core.Secret{}); err != nil {
					t.Fatalf("appliance prerequisite not created: %v", err)
				}
			}
			list := &api.CopyApplianceList{}
			if err := cl.List(ctx, list); err != nil {
				t.Fatal(err)
			}
			want := 1
			if phase != "" {
				want++
				if err := cl.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: "forklift-copy-check-cat-uid"}, &api.CopyAppliance{}); err != nil {
					t.Fatalf("CAT-owned check missing: %v", err)
				}
			}
			if phase == api.CopyApplianceTemplatePhasePending {
				want++
			}
			if len(list.Items) != want {
				t.Fatalf("found %d appliances, want %d: %+v", len(list.Items), want, list.Items)
			}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(migration), migration); err != nil {
				t.Fatalf("migration appliance missing: %v", err)
			}
		})
	}
}

type readyInventory struct {
	libcontainer.Collector
	provider *api.Provider
}

func (r *readyInventory) Owner() meta.Object { return r.provider }
func (r *readyInventory) Start() error       { return nil }
func (r *readyInventory) HasParity() bool    { return true }

package offload_test

import (
	"context"
	"encoding/json"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admission "k8s.io/api/admission/v1beta1"
	reg "k8s.io/api/admissionregistration/v1"
	apps "k8s.io/api/apps/v1"
	authn "k8s.io/api/authentication/v1"
	authz "k8s.io/api/authorization/v1"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/provider"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/testutil"
)

func TestAuthorization(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Offload authorization")
}

func metadata(ns, name string) meta.ObjectMeta {
	return meta.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(name + "-uid"), Generation: 1}
}

func update(resource, user string, obj, old client.Object) *admission.AdmissionReview {
	GinkgoHelper()
	req := &admission.AdmissionRequest{Operation: admission.Update, UserInfo: authn.UserInfo{Username: user}, Resource: meta.GroupVersionResource{Resource: resource}}
	var err error
	req.Object.Raw, err = json.Marshal(obj)
	Expect(err).NotTo(HaveOccurred())
	req.OldObject.Raw, err = json.Marshal(old)
	Expect(err).NotTo(HaveOccurred())
	return &admission.AdmissionReview{Request: req}
}

var _ = Describe("offload authorization", func() {
	var c client.Client
	var storage *api.StorageMap
	var source, destination *api.Provider
	var plan *api.Plan
	var network *api.NetworkMap
	var migration *api.Migration
	var denied, deniedUser string
	var exports, evaluationError bool
	var checks []string
	var scheme *runtime.Scheme
	BeforeEach(func() {
		GinkgoT().Setenv("POD_NAMESPACE", "protected")
		scheme = runtime.NewScheme()
		Expect(api.SchemeBuilder.AddToScheme(scheme)).To(Succeed())
		Expect(core.AddToScheme(scheme)).To(Succeed())
		Expect(authz.AddToScheme(scheme)).To(Succeed())
		Expect(reg.AddToScheme(scheme)).To(Succeed())
		Expect(apps.AddToScheme(scheme)).To(Succeed())
		source = &api.Provider{ObjectMeta: metadata("protected", "source"), Spec: api.ProviderSpec{Type: ptr.To(api.VSphere), Secret: core.ObjectReference{Namespace: "protected", Name: "vcenter"}}}
		destination = &api.Provider{ObjectMeta: metadata("protected", "host"), Spec: api.ProviderSpec{Type: ptr.To(api.OpenShift)}}
		storage = &api.StorageMap{ObjectMeta: metadata("maps", "shared")}
		storage.Spec.Provider = provider.Pair{Source: core.ObjectReference{Namespace: "protected", Name: "source"}, Destination: core.ObjectReference{Namespace: "protected", Name: "host"}}
		storage.Spec.Map = []api.StoragePair{{OffloadPlugin: &api.OffloadPlugin{CsiVolumeImport: &api.CsiVolumeImport{SecretRef: "array"}}}}
		network = &api.NetworkMap{ObjectMeta: metadata("maps", "net")}
		network.Spec.Provider = storage.Spec.Provider
		plan = &api.Plan{ObjectMeta: metadata("plans", "copy")}
		plan.Spec.Provider = storage.Spec.Provider
		plan.Spec.Map.Network = core.ObjectReference{Namespace: "maps", Name: "net"}
		plan.Spec.Map.Storage = core.ObjectReference{Namespace: "maps", Name: "shared"}
		plan.Spec.TargetNamespace = "target"
		migration = &api.Migration{ObjectMeta: metadata("plans", "start")}
		migration.Spec.Plan = core.ObjectReference{Namespace: "plans", Name: "copy"}
		checks = nil
		denied, deniedUser = "", ""
		exports = false
		evaluationError = false
		objs := append(testutil.Install("protected"), source, destination, network, &core.Secret{ObjectMeta: metadata("protected", "array")})
		c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if sar, ok := obj.(*authz.SubjectAccessReview); ok {
					a := sar.Spec.ResourceAttributes
					lookup := a.Verb + " " + a.Resource + " " + a.Namespace + "/" + a.Name
					checks = append(checks, lookup)
					if evaluationError {
						sar.Status.EvaluationError = "authorization backend unavailable"
					}
					sar.Status.Allowed = lookup != denied && (a.Resource != "secrets" || sar.Spec.User == "admin" || exports && sar.Spec.User != deniedUser)
					return nil
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	})
	It("admits a CSI map only when the editor can read both providers and the referenced Secret", func() {
		Expect(testutil.Approve(c, storage, "tenant")).To(HaveOccurred())
		Expect(testutil.Approve(c, storage, "admin")).To(Succeed())
	})

	DescribeTable("supports shared maps without array Secret read", func(actor string) {
		Expect(testutil.Approve(c, storage, "admin")).To(Succeed())
		checks = nil
		Expect(testutil.Approve(c, plan, actor)).To(Succeed())
		Expect(checks).To(ContainElements("get storagemaps maps/shared", "get networkmaps maps/net", "get providers protected/source", "get providers protected/host", "create virtualmachines target/"))
		checks = nil
		Expect(testutil.Approve(c, migration, actor)).To(Succeed())
		Expect(checks).To(ContainElements("get plans plans/copy", "get storagemaps maps/shared", "get networkmaps maps/net", "get providers protected/source", "get providers protected/host", "create virtualmachines target/"))
		Expect(checks).NotTo(ContainElement("get secrets protected/array"))
	}, Entry("user", "tenant"), Entry("tenant ServiceAccount", "system:serviceaccount:target:tenant"))

	It("fails closed when authorization returns an evaluation error", func() {
		evaluationError = true
		Expect(testutil.Approve(c, storage, "admin")).To(HaveOccurred())
	})
	It("does not approve a legacy map by status, metadata or a controller write", func() {
		ctrl := "system:serviceaccount:protected:forklift-controller"
		updated := storage.DeepCopy()
		updated.Status.ObservedGeneration = 1
		updated.Labels = map[string]string{"approved": "true"}
		a := offload.Admission{Client: c}
		req := update("storagemaps", ctrl, updated, storage)
		resp := a.Mutate(req)
		Expect(resp.Allowed).To(BeTrue())
		Expect(resp.Patch).To(BeEmpty())
		Expect(a.Admit(req).Allowed).To(BeTrue())
		Expect(checks).To(BeEmpty())
		Expect(testutil.Approve(c, storage, "admin")).To(Succeed())
		old := updated.DeepCopy()
		updated.Annotations = storage.Annotations
		Expect(a.Admit(update("storagemaps", ctrl, updated, old)).Allowed).To(BeFalse())
		updated.Spec.Map[0].Destination.StorageClass = "new"
		Expect(a.Mutate(update("storagemaps", ctrl, updated, old)).Allowed).To(BeFalse())
	})
	It("requires each Secret on a map edit and accepts authorized reapproval of a legacy map", func() {
		updated := storage.DeepCopy()
		updated.Spec.Provider.Source.UID = source.UID
		a := offload.Admission{Client: c}
		req := update("storagemaps", "admin", updated, storage)
		resp := a.Mutate(req)
		Expect(resp.Allowed).To(BeTrue())
		Expect(resp.Patch).NotTo(BeEmpty())
		updated.Spec.Map = append(updated.Spec.Map, api.StoragePair{OffloadPlugin: &api.OffloadPlugin{
			VSphereXcopyPluginConfig:   &api.VSphereXcopyPluginConfig{SecretRef: "block"},
			VSphereNfsCopyPluginConfig: &api.VSphereNfsCopyPluginConfig{SecretRef: "files"},
		}})
		Expect(c.Create(context.TODO(), &core.Secret{ObjectMeta: metadata("protected", "block")})).To(Succeed())
		req = update("storagemaps", "admin", updated, storage)
		Expect(a.Mutate(req).Allowed).To(BeFalse())
		Expect(c.Create(context.TODO(), &core.Secret{ObjectMeta: metadata("protected", "files")})).To(Succeed())
		denied = "get secrets protected/files"
		Expect(a.Mutate(req).Allowed).To(BeFalse())
		Expect(checks).To(ContainElements("get secrets protected/block", "get secrets protected/files", "get secrets protected/array"))
		denied = ""
		Expect(a.Mutate(req).Allowed).To(BeTrue())
		denied = "get providers protected/host"
		Expect(a.Admit(req).Allowed).To(BeFalse())
	})
	It("requires a supplied reauthorization UID to match the live reference", func() {
		storage.Spec.Provider.Source.UID = "stale"
		Expect(testutil.Approve(c, storage, "admin")).To(HaveOccurred())
		storage.Spec.Provider.Source.UID = source.UID
		Expect(testutil.Approve(c, storage, "admin")).To(Succeed())
		plan.Spec.Provider.Source.UID = source.UID
		Expect(testutil.Approve(c, plan, "tenant")).To(Succeed())
		migration.Spec.Plan.UID = "stale"
		Expect(testutil.Approve(c, migration, "tenant")).To(HaveOccurred())
		migration.Spec.Plan.UID = plan.UID
		Expect(testutil.Approve(c, migration, "tenant")).To(Succeed())
	})
	It("allows a conversion-only Plan without storage or network references", func() {
		plan.Spec.Type = api.MigrationOnlyConversion
		plan.Spec.Map.Network = core.ObjectReference{}
		plan.Spec.Map.Storage = core.ObjectReference{}
		Expect(testutil.Approve(c, plan, "tenant")).To(Succeed())
		Expect(testutil.Approve(c, migration, "tenant")).To(Succeed())
		Expect(plan.Annotations).To(BeEmpty())
	})
	It("rejects remote offload before any credential lookup", func() {
		remote := destination.DeepCopy()
		remote.Name = "remote"
		remote.ResourceVersion = ""
		remote.Spec.URL = "https://other.invalid"
		Expect(c.Create(context.TODO(), remote)).To(Succeed())
		storage.Spec.Provider.Destination.Name = remote.Name
		Expect(testutil.Approve(c, storage, "admin")).To(HaveOccurred())
		Expect(checks).NotTo(ContainElement("get secrets protected/array"))
	})
	It("rejects the protected target and substituted providers", func() {
		Expect(testutil.Approve(c, storage, "admin")).To(Succeed())
		plan.Spec.TargetNamespace = "protected"
		Expect(testutil.Approve(c, plan, "tenant")).To(HaveOccurred())
		plan.Spec.TargetNamespace = "target"
		replacement := source.DeepCopy()
		replacement.Name = "other"
		replacement.ResourceVersion = ""
		replacement.UID = "other"
		Expect(c.Create(context.TODO(), replacement)).To(Succeed())
		plan.Spec.Provider.Source.Name = replacement.Name
		Expect(testutil.Approve(c, plan, "tenant")).To(HaveOccurred())
	})
	DescribeTable("denies unauthorized Plan and Migration requests", func(access string) {
		Expect(testutil.Approve(c, storage, "admin")).To(Succeed())
		denied = access
		if denied != "get plans plans/copy" {
			Expect(testutil.Approve(c, plan, "tenant")).To(HaveOccurred())
		}
		denied = ""
		Expect(testutil.Approve(c, plan, "tenant")).To(Succeed())
		denied = access
		Expect(testutil.Approve(c, migration, "system:serviceaccount:target:migrator")).To(HaveOccurred())
	}, Entry("source provider", "get providers protected/source"), Entry("destination provider", "get providers protected/host"),
		Entry("storage map", "get storagemaps maps/shared"), Entry("network map", "get networkmaps maps/net"),
		Entry("target VM", "create virtualmachines target/"), Entry("Plan", "get plans plans/copy"))
	It("rejects staging in the protected Lease namespace even after user approval", func() {
		plan.Spec.TargetNamespace = "custom-locks"
		Expect(testutil.Approve(c, storage, "admin")).To(Succeed())
		Expect(testutil.Approve(c, plan, "tenant")).To(Succeed())
		plan.Provider.Source, plan.Provider.Destination = source, destination
		plan.Map.Storage, plan.Map.Network = storage, network
		Expect(offload.Validate(c, plan, nil)).To(HaveOccurred())
	})
	DescribeTable("requires a dedicated complete Host login even for an ESXi Provider", func(name string, complete, valid bool) {
		source.Spec.Settings = map[string]string{api.SDK: api.ESXI}
		host := &api.Host{ObjectMeta: metadata("protected", "esxi")}
		host.Spec.Secret = core.ObjectReference{Namespace: "protected", Name: name}
		host.Spec.Provider = storage.Spec.Provider.Source
		host.Spec.IpAddress = "192.0.2.2"
		login := &core.Secret{ObjectMeta: metadata("protected", name), Data: map[string][]byte{"user": []byte("test")}}
		if complete {
			login.Data["password"] = []byte("fixture")
		}
		err := offload.ValidateHostLogin(host, source, storage, login)
		if valid {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(err).To(HaveOccurred())
		}
	}, Entry("no Provider fallback", "login", false, false), Entry("array login", "array", true, false), Entry("Provider login", "vcenter", true, false), Entry("dedicated Host login", "login", true, true))
	Context("when a CSI-only migration is queued", func() {
		BeforeEach(func() {
			Expect(testutil.Approve(c, storage, "admin")).To(Succeed())
			Expect(testutil.Approve(c, plan, "tenant")).To(Succeed())
			Expect(testutil.Approve(c, migration, "system:serviceaccount:target:tenant")).To(Succeed())
			plan.Provider.Source = source
			plan.Provider.Destination = destination
			plan.Map.Storage = storage
			plan.Map.Network = network
			Expect(offload.Validate(c, plan, migration)).To(Succeed())
		})
		It("retries an unavailable release read without disclosing the transport error", func() {
			blocked := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return k8serr.NewServiceUnavailable("synthetic-private")
			}})
			err := offload.Validate(blocked, plan, migration)
			Expect(err).To(MatchError(offload.ErrUnavailable))
			Expect(err.Error()).NotTo(ContainSubstring("synthetic-private"))
		})
		It("pauses when the dedicated worker account is replaced", func() {
			old := &core.ServiceAccount{ObjectMeta: metadata("protected", "forklift-populator"), AutomountServiceAccountToken: ptr.To(false)}
			Expect(c.Delete(context.TODO(), old)).To(Succeed())
			Expect(c.Create(context.TODO(), old)).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
		})
		It("requires a verified release even for a queued CSI-only import", func() {
			old := &core.ConfigMap{ObjectMeta: metadata("protected", "forklift-offload-release"), Data: map[string]string{"enabled": "true"}}
			Expect(c.Delete(context.TODO(), old)).To(Succeed())
			Expect(c.Create(context.TODO(), old)).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
		})
		DescribeTable("blocks a mixed or unfinished rollout", func(name string, change func(*apps.Deployment)) {
			d := &apps.Deployment{}
			Expect(c.Get(context.TODO(), client.ObjectKey{Namespace: "protected", Name: name}, d)).To(Succeed())
			change(d)
			Expect(c.Update(context.TODO(), d)).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
		},
			Entry("Plan controller", "forklift-controller", func(d *apps.Deployment) { d.Spec.Template.Spec.Containers[0].Image = "fixture.invalid/old:v1" }),
			Entry("admission API", "forklift-api", func(d *apps.Deployment) { d.Generation++ }),
			Entry("worker", "forklift-populator-controller", func(d *apps.Deployment) { d.Spec.Template.Spec.Containers[0].Env[1].Value = "other-worker" }),
			Entry("populator rollout", "forklift-populator-controller", func(d *apps.Deployment) { d.Spec.Replicas = ptr.To(int32(2)) }),
		)
		DescribeTable("rejects an admission Service that no longer routes to the installed API", func(change func(*core.Service)) {
			svc := &core.Service{}
			Expect(c.Get(context.TODO(), client.ObjectKey{Namespace: "protected", Name: "forklift-api"}, svc)).To(Succeed())
			change(svc)
			Expect(c.Update(context.TODO(), svc)).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
		},
			Entry("only selects by app", func(svc *core.Service) { delete(svc.Spec.Selector, "service") }),
			Entry("different target port", func(svc *core.Service) { svc.Spec.Ports[0].TargetPort.IntVal = 9999 }),
		)
		It("requires the attested mutator on every readiness check", func() {
			cfg := &reg.MutatingWebhookConfiguration{}
			Expect(c.Get(context.TODO(), client.ObjectKey{Name: "forklift-api-offload"}, cfg)).To(Succeed())
			cfg.Webhooks[0].Rules[0].Resources = []string{"plans"}
			Expect(c.Update(context.TODO(), cfg)).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
			Expect(c.Delete(context.TODO(), cfg)).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
		})
		It("fails closed when admission is missing or weakened", func() {
			cfg := &reg.ValidatingWebhookConfiguration{}
			Expect(c.Get(context.TODO(), client.ObjectKey{Name: "forklift-api-offload"}, cfg)).To(Succeed())
			cfg.Webhooks[0].FailurePolicy = ptr.To(reg.Ignore)
			Expect(c.Update(context.TODO(), cfg)).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
			Expect(c.Delete(context.TODO(), cfg)).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
		})
		It("requires approval for changed credentials, execution inputs and unapproved work", func() {
			old := storage.DeepCopy()
			storage.Spec.Map[0].OffloadPlugin.CsiVolumeImport.SecretRef = "substitute"
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
			plan.Map.Storage = old
			updated := plan.DeepCopy()
			updated.Spec.TargetNamespace = "other"
			Expect(offload.Validate(c, updated, migration)).To(HaveOccurred())
			rejected := migration.DeepCopy()
			rejected.Annotations = nil
			Expect(offload.Validate(c, plan, rejected)).To(HaveOccurred())
			a := offload.Admission{Client: c}
			denied = "create virtualmachines other/"
			Expect(a.Mutate(update("plans", "tenant", updated, plan)).Allowed).To(BeFalse())
			denied = ""
			Expect(a.Admit(update("plans", "tenant", updated, plan)).Allowed).To(BeFalse())
		})
		It("does not allow a queued Migration to continue after Plan replacement", func() {
			Expect(c.Delete(context.TODO(), plan)).To(Succeed())
			plan.ResourceVersion = ""
			plan.UID = "new-plan"
			Expect(testutil.Approve(c, plan, "tenant")).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
		})
		It("keeps existing approvals in scope if the map no longer enables offload", func() {
			plan.Map.Storage.Spec.Map = nil
			Expect(offload.RequiresApproval(plan, migration)).To(BeTrue())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
		})
		It("checks the Plan author and Migration starter independently for credential delivery", func() {
			secret := client.ObjectKey{Namespace: "protected", Name: "vcenter"}
			Expect(offload.PermitExport(c, plan, migration, secret, "target")).To(HaveOccurred())
			exports = true
			deniedUser = "system:serviceaccount:target:tenant"
			Expect(offload.PermitExport(c, plan, migration, secret, "target")).To(HaveOccurred())
			Expect(offload.PermitExport(c, plan, nil, secret, "plans")).To(Succeed())
			deniedUser = ""
			denied = "create secrets target/"
			Expect(offload.PermitExport(c, plan, migration, secret, "target")).To(HaveOccurred())
			denied = ""
			Expect(offload.PermitExport(c, plan, migration, secret, "other")).To(HaveOccurred())
			Expect(offload.PermitExport(c, plan, migration, secret, "target")).To(Succeed())
			array := client.ObjectKey{Namespace: "protected", Name: "array"}
			Expect(offload.PermitExport(c, plan, migration, array, "target")).To(HaveOccurred())
		})
		It("permits admin replacement of the Secret, rejecting replacement of the map", func() {
			secret := &core.Secret{ObjectMeta: metadata("protected", "array")}
			Expect(c.Delete(context.TODO(), secret)).To(Succeed())
			secret.UID = "rotated"
			Expect(c.Create(context.TODO(), secret)).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(Succeed())
			Expect(c.Delete(context.TODO(), storage)).To(Succeed())
			next := storage.DeepCopy()
			next.UID = "replacement"
			next.ResourceVersion = ""
			Expect(testutil.Approve(c, next, "admin")).To(Succeed())
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
			plan.Map.Storage = next
			Expect(offload.Validate(c, plan, migration)).To(HaveOccurred())
		})
	})
})

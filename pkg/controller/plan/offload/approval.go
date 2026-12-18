package offload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	admission "k8s.io/api/admission/v1beta1"
	authn "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	cnv "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/provider"
	"github.com/kubev2v/forklift/pkg/forklift-api/webhooks/util"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/settings"
)

const annotation = "forklift.konveyor.io/offload-approval-v1"

type revision struct {
	UID        types.UID
	Generation int64
}

func version(obj client.Object) revision {
	return revision{UID: obj.GetUID(), Generation: obj.GetGeneration()}
}

// The validating webhook enforces the approval on every write. The digest
// identifies the authorized inputs and is not a signature or a bearer token.
type approval struct {
	Digest string
	User   authn.UserInfo
}

func (a *approval) encode() (s string, err error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return "", liberr.Wrap(err)
	}
	return string(raw), nil
}

func bind(spec any, refs ...client.Object) (a approval, err error) {
	var versions []revision
	for _, o := range refs {
		if o.GetUID() == "" || o.GetGeneration() == 0 || o.GetDeletionTimestamp() != nil {
			return a, liberr.New("offload reference has no active revision")
		}
		versions = append(versions, version(o))
	}
	raw, err := json.Marshal([]any{spec, versions})
	if err != nil {
		return a, liberr.Wrap(err)
	}
	hash := sha256.Sum256(raw)
	a.Digest = hex.EncodeToString(hash[:])
	return
}

// Enabled reports whether a map includes a vSphere offload operation.
func Enabled(m *api.StorageMap) bool {
	p := &api.Plan{}
	p.Map.Storage = m
	return p.IsUsingOffloadPlugin()
}

func key(ref core.ObjectReference) client.ObjectKey {
	return client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
}

type check struct {
	client.Client
	request *admission.AdmissionRequest
}

func (r *check) get(resource string, ref core.ObjectReference, obj client.Object) (err error) {
	k := key(ref)
	if k.Namespace == "" || k.Name == "" {
		return liberr.New("offload requires a namespaced reference")
	}
	gr := schema.GroupResource{Group: api.SchemeGroupVersion.Group, Resource: resource}
	if resource == "secrets" {
		gr = core.Resource("secrets")
	}
	err = util.PermitUser(r.request, r.Client, gr, k.Name, k.Namespace, util.Get)
	if err != nil {
		return
	}
	err = r.Get(context.TODO(), k, obj)
	if err != nil {
		return liberr.Wrap(err)
	}
	if ref.UID != "" && ref.UID != obj.GetUID() {
		return liberr.New("offload reference UID does not match the live object")
	}
	return
}

func credentials(m *api.StorageMap) (names []string) {
	for _, pair := range m.Spec.Map {
		p := pair.OffloadPlugin
		if p == nil {
			continue
		}
		if p.VSphereXcopyPluginConfig != nil {
			names = append(names, p.VSphereXcopyPluginConfig.SecretRef)
		}
		if p.VSphereNfsCopyPluginConfig != nil {
			names = append(names, p.VSphereNfsCopyPluginConfig.SecretRef)
		}
		if p.CsiVolumeImport != nil {
			names = append(names, p.CsiVolumeImport.SecretRef)
		}
	}
	return
}

func (r *check) authorizeStorageMap(m *api.StorageMap) (value string, err error) {
	if !Enabled(m) {
		return
	}
	if controller(r.request.UserInfo.Username) {
		return "", liberr.New("offload map authorization requires a map editor")
	}
	src, dst := &api.Provider{}, &api.Provider{}
	err = r.get("providers", m.Spec.Provider.Source, src)
	if err != nil {
		return
	}
	err = r.get("providers", m.Spec.Provider.Destination, dst)
	if err != nil {
		return
	}
	if src.Type() != api.VSphere || !dst.IsHost() {
		return "", liberr.New("vSphere offload requires a local destination")
	}
	secret, err := src.SecretKey()
	if err != nil {
		return
	}
	// Outside the protected namespace the map editor must be able to
	// authorize this Provider credential for its endpoint as well.
	if src.Namespace != settings.ControllerNamespace() {
		err = r.get("secrets", core.ObjectReference{Namespace: secret.Namespace, Name: secret.Name}, &core.Secret{})
		if err != nil {
			return
		}
	}
	for _, name := range credentials(m) {
		err = r.get("secrets", core.ObjectReference{Namespace: src.Namespace, Name: name}, &core.Secret{})
		if err != nil {
			return
		}
	}
	a, err := mapApproval(context.TODO(), r.Client, m, src, dst)
	if err != nil {
		return
	}
	return a.encode()
}

func mapApproval(ctx context.Context, c client.Reader, m *api.StorageMap, src, dst *api.Provider) (a approval, err error) {
	epoch, err := installation(ctx, c)
	if err != nil {
		return
	}
	return bind([]any{epoch, m.Namespace, m.Spec, src.Spec, dst.Spec}, src, dst)
}

func (r *check) authorizePlan(p *api.Plan, m *api.Migration) (value string, err error) {
	if p.Spec.Archived && m == nil {
		return
	}
	p.Provider.Source, p.Provider.Destination = &api.Provider{}, &api.Provider{}
	err = r.get("providers", p.Spec.Provider.Source, p.Provider.Source)
	if err != nil {
		return
	}
	err = r.get("providers", p.Spec.Provider.Destination, p.Provider.Destination)
	if err != nil {
		return
	}
	if p.Provider.Destination.IsHost() {
		if p.Spec.TargetNamespace == "" {
			return "", liberr.New("target namespace must be set")
		}
		err = util.PermitUser(r.request, r.Client, cnv.Resource("virtualmachines"), "", p.Spec.TargetNamespace, util.Create)
		if err != nil {
			return
		}
	}
	if p.Spec.Map.Network.Name != "" || p.Spec.Type != api.MigrationOnlyConversion {
		p.Map.Network = &api.NetworkMap{}
		err = r.get("networkmaps", p.Spec.Map.Network, p.Map.Network)
		if err != nil {
			return
		}
	}
	if p.Spec.Type == api.MigrationOnlyConversion {
		return
	}
	p.Map.Storage = &api.StorageMap{}
	err = r.get("storagemaps", p.Spec.Map.Storage, p.Map.Storage)
	if err != nil || !Enabled(p.Map.Storage) {
		return
	}
	if controller(r.request.UserInfo.Username) {
		return "", liberr.New("offload requires approval by a Plan author or Migration starter")
	}
	a, err := planApproval(context.TODO(), r.Client, p)
	if err != nil {
		return
	}
	if m != nil {
		_, err = verify(p, a)
		if err != nil {
			return
		}
		a, err = migrationApproval(p, m)
		if err != nil {
			return
		}
	}
	a.User = r.request.UserInfo
	a.User.Extra = nil
	return a.encode()
}

func planApproval(ctx context.Context, c client.Reader, p *api.Plan) (a approval, err error) {
	if p.Spec.Archived || p.Spec.TargetNamespace == "" || p.Spec.TargetNamespace == settings.ControllerNamespace() {
		return a, liberr.New("offload requires an active Plan targeting a tenant namespace")
	}
	if p.Provider.Source.Type() != api.VSphere || !p.Provider.Destination.IsHost() {
		return a, liberr.New("vSphere offload requires a local destination")
	}
	network, storage := p.Map.Network, p.Map.Storage
	for _, pair := range []provider.Pair{storage.Spec.Provider, network.Spec.Provider} {
		if key(pair.Source) != key(p.Spec.Provider.Source) || key(pair.Destination) != key(p.Spec.Provider.Destination) {
			return a, liberr.New("offload maps must reference the Plan's Provider pair")
		}
	}
	binding, err := mapApproval(ctx, c, storage, p.Provider.Source, p.Provider.Destination)
	if err != nil {
		return
	}
	want, err := binding.encode()
	if err != nil {
		return
	}
	if storage.Annotations[annotation] != want {
		return a, liberr.New("StorageMap requires offload reauthorization")
	}
	return bind([]any{p.Namespace, p.Spec, want}, storage, network)
}

func migrationApproval(p *api.Plan, m *api.Migration) (approval, error) {
	return bind([]any{m.Namespace, m.Spec, p.Annotations[annotation]}, p)
}

func verify(obj client.Object, want approval) (user authn.UserInfo, err error) {
	var got approval
	err = json.Unmarshal([]byte(obj.GetAnnotations()[annotation]), &got)
	if err != nil || got.Digest != want.Digest || got.User.Username == "" || got.User.Extra != nil || controller(got.User.Username) {
		return user, liberr.New("offload request requires reauthorization")
	}
	return got.User, nil
}

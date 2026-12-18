package offload

import (
	"context"
	"slices"

	admission "k8s.io/api/admission/v1beta1"
	authn "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/forklift-api/webhooks/util"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

// RequiresApproval keeps queued requests in scope after a map is replaced or
// edited to remove its offload configuration.
func RequiresApproval(p *api.Plan, m *api.Migration) bool {
	return p.IsUsingOffloadPlugin() || p.Annotations[annotation] != "" || m != nil && m.Annotations[annotation] != ""
}

// Validate checks live revisions before staging. A nil Migration is only for
// Plan validation before a migration has been selected.
func Validate(c client.Reader, p *api.Plan, m *api.Migration) (err error) {
	_, err = subjects(c, p, m)
	return
}

// LiveReader bypasses the controller cache for authorization and credential reads.
func LiveReader(c client.Reader) client.Reader {
	if r, ok := c.(interface{ GetAPIReader() client.Reader }); ok && r.GetAPIReader() != nil {
		return r.GetAPIReader()
	}
	return c
}

func current(c client.Reader, obj, live client.Object) (err error) {
	err = c.Get(context.TODO(), client.ObjectKeyFromObject(obj), live)
	if err != nil {
		return liberr.Wrap(err)
	}
	if obj.GetUID() == "" || obj.GetGeneration() == 0 || version(obj) != version(live) || live.GetDeletionTimestamp() != nil ||
		obj.GetAnnotations()[annotation] != live.GetAnnotations()[annotation] {
		return liberr.New("offload reference changed, resubmit the request")
	}
	return
}

func subjects(c client.Reader, p *api.Plan, m *api.Migration) (users []authn.UserInfo, err error) {
	if c == nil || p == nil || !Enabled(p.Map.Storage) || p.Map.Network == nil || p.Provider.Source == nil || p.Provider.Destination == nil {
		return nil, liberr.New("missing offload references")
	}
	c = LiveReader(c)
	_, err = checkRelease(c, p.Spec.TargetNamespace)
	if err != nil {
		return
	}
	live := &api.Plan{}
	err = current(c, p, live)
	if err != nil {
		return
	}
	// Inventory lookup can fill missing VM names and IDs during validation.
	// Use the persisted Plan spec when verifying the digest.
	if live.Spec.TargetNamespace != p.Spec.TargetNamespace || live.Spec.Provider != p.Spec.Provider || live.Spec.Map != p.Spec.Map {
		return nil, liberr.New("offload Plan references changed")
	}
	live.Provider.Source, live.Provider.Destination = &api.Provider{}, &api.Provider{}
	live.Map.Storage, live.Map.Network = &api.StorageMap{}, &api.NetworkMap{}
	for _, ref := range []struct {
		key       client.ObjectKey
		obj, live client.Object
	}{
		{key(p.Spec.Provider.Source), p.Provider.Source, live.Provider.Source},
		{key(p.Spec.Provider.Destination), p.Provider.Destination, live.Provider.Destination},
		{key(p.Spec.Map.Storage), p.Map.Storage, live.Map.Storage},
		{key(p.Spec.Map.Network), p.Map.Network, live.Map.Network},
	} {
		if client.ObjectKeyFromObject(ref.obj) != ref.key {
			return nil, liberr.New("offload reference does not match Plan")
		}
		err = current(c, ref.obj, ref.live)
		if err != nil {
			return
		}
	}
	if !equality.Semantic.DeepEqual(live.Map.Storage.Spec, p.Map.Storage.Spec) ||
		!equality.Semantic.DeepEqual(live.Provider.Source.Spec, p.Provider.Source.Spec) ||
		!equality.Semantic.DeepEqual(live.Provider.Destination.Spec, p.Provider.Destination.Spec) {
		return nil, liberr.New("offload inputs changed")
	}
	a, err := planApproval(c, live)
	if err != nil {
		return
	}
	author, err := verify(live, a)
	if err != nil {
		return
	}
	users = append(users, author)
	if m != nil {
		start := &api.Migration{}
		err = current(c, m, start)
		if err != nil {
			return
		}
		if !m.Match(p) || !start.Match(live) {
			return nil, liberr.New("offload Migration does not reference Plan")
		}
		a, err = migrationApproval(live, start)
		if err != nil {
			return
		}
		starter, startErr := verify(start, a)
		if startErr != nil {
			return nil, startErr
		}
		users = append(users, starter)
	}
	for _, name := range credentials(live.Map.Storage) {
		err = c.Get(context.TODO(), client.ObjectKey{Namespace: live.Provider.Source.Namespace, Name: name}, &core.Secret{})
		if err != nil {
			return nil, liberr.Wrap(err)
		}
	}
	return
}

// PermitExport requires explicit read and delivery permission for every
// authorizing subject. Map approval alone never grants credential export.
func PermitExport(c client.Client, p *api.Plan, m *api.Migration, key client.ObjectKey, namespace string) (err error) {
	if p == nil || key.Name == "" || key.Namespace == "" || namespace == "" || (namespace != p.Namespace && namespace != p.Spec.TargetNamespace) {
		return liberr.New("invalid offload credential delivery request")
	}
	users, err := subjects(c, p, m)
	if err != nil {
		return
	}
	if key.Namespace == p.Map.Storage.Spec.Provider.Source.Namespace && slices.Contains(credentials(p.Map.Storage), key.Name) {
		return liberr.New("offload array credentials cannot be exported")
	}
	for _, user := range users {
		req := &admission.AdmissionRequest{UserInfo: user}
		err = util.PermitUser(req, c, core.Resource("secrets"), key.Name, key.Namespace, util.Get)
		if err != nil {
			return
		}
		err = util.PermitUser(req, c, core.Resource("secrets"), "", namespace, util.Create)
		if err != nil {
			return
		}
	}
	return
}

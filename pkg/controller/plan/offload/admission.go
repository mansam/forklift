// Package offload checks authorization for vSphere storage offload.
package offload

import (
	"encoding/json"

	jsonpatch "github.com/evanphx/json-patch/v5"
	admission "k8s.io/api/admission/v1beta1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/forklift-api/webhooks/util"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/settings"
)

// Admission checks authenticated editors and stamps admitted offload references.
type Admission struct {
	Client client.Client
}

// Admit validates the final admission object, independently of mutation.
func (a *Admission) Admit(ar *admission.AdmissionReview) *admission.AdmissionResponse {
	r := ar.Request
	if r.Resource.Resource == api.VSphereXcopyVolumePopulatorResource {
		if err := admitDataSource(r); err != nil {
			return util.ToAdmissionResponseError(err)
		}
		return util.ToAdmissionResponseAllow()
	}
	obj, want, err := a.expected(r)
	if err != nil {
		return util.ToAdmissionResponseError(err)
	}
	if obj.GetAnnotations()[annotation] != want {
		return util.ToAdmissionResponseError(liberr.New("offload approval does not match the final request"))
	}
	return util.ToAdmissionResponseAllow()
}

func planController(user string) bool {
	ns := settings.ControllerNamespace()
	name := settings.Lookup("OFFLOAD_CONTROLLER_SERVICE_ACCOUNT", "forklift-controller")
	return ns != "" && name != "" && user == "system:serviceaccount:"+ns+":"+name
}

func populatorController(user string) bool {
	ns := settings.ControllerNamespace()
	return ns != "" && user == "system:serviceaccount:"+ns+":forklift-populator-controller"
}

func controller(user string) bool {
	return planController(user) || populatorController(user)
}

func admitDataSource(r *admission.AdmissionRequest) (err error) {
	if planController(r.UserInfo.Username) {
		return
	}
	if r.Operation == admission.Update {
		var old, current api.VSphereXcopyVolumePopulator
		err = json.Unmarshal(r.OldObject.Raw, &old)
		if err != nil {
			return liberr.Wrap(err)
		}
		err = json.Unmarshal(r.Object.Raw, &current)
		if err != nil {
			return liberr.Wrap(err)
		}
		if old.Spec == current.Spec {
			if old.Status != current.Status && !populatorController(r.UserInfo.Username) {
				return liberr.New("only the populator controller can report offload progress")
			}
			return
		}
	}
	return liberr.New("only the Plan controller can write vSphere offload execution fields")
}

// Mutate records only the authorized references and authenticated subject.
func (a *Admission) Mutate(ar *admission.AdmissionReview) *admission.AdmissionResponse {
	obj, want, err := a.expected(ar.Request)
	if err != nil {
		return util.ToAdmissionResponseError(err)
	}
	annotations := obj.GetAnnotations()
	if annotations[annotation] == want {
		return util.ToAdmissionResponseAllow()
	}
	if annotations == nil {
		annotations = make(map[string]string)
	}
	if want == "" {
		delete(annotations, annotation)
	} else {
		annotations[annotation] = want
	}
	patch, err := util.GeneratePatchPayload(util.PatchOperation{Op: "add", Path: "/metadata/annotations", Value: annotations})
	if err != nil {
		return util.ToAdmissionResponseError(err)
	}
	format := admission.PatchTypeJSONPatch
	return &admission.AdmissionResponse{Allowed: true, Patch: patch, PatchType: &format}
}

func (a *Admission) expected(r *admission.AdmissionRequest) (obj meta.Object, value string, err error) {
	if r.Operation == admission.Update {
		var old, current struct {
			meta.ObjectMeta `json:"metadata"`
			Spec            json.RawMessage `json:"spec"`
		}
		err = json.Unmarshal(r.OldObject.Raw, &old)
		if err != nil {
			return nil, "", liberr.Wrap(err)
		}
		err = json.Unmarshal(r.Object.Raw, &current)
		if err != nil {
			return nil, "", liberr.Wrap(err)
		}
		// A status or ownership update cannot add, replace or renew approval.
		if jsonpatch.Equal(old.Spec, current.Spec) {
			if old.Annotations[annotation] != current.Annotations[annotation] {
				return nil, "", liberr.New("offload approval cannot be edited")
			}
			return &current.ObjectMeta, old.Annotations[annotation], nil
		}
	}
	check := check{Client: a.Client, request: r}
	switch r.Resource.Resource {
	case "storagemaps":
		m := &api.StorageMap{}
		err = json.Unmarshal(r.Object.Raw, m)
		if err != nil {
			return nil, "", liberr.Wrap(err)
		}
		obj = m
		value, err = check.authorizeStorageMap(m)
	case "plans":
		p := &api.Plan{}
		err = json.Unmarshal(r.Object.Raw, p)
		if err != nil {
			return nil, "", liberr.Wrap(err)
		}
		obj = p
		value, err = check.authorizePlan(p, nil)
	case "migrations":
		m := &api.Migration{}
		err = json.Unmarshal(r.Object.Raw, m)
		if err != nil {
			return nil, "", liberr.Wrap(err)
		}
		obj = m
		p := &api.Plan{}
		err = check.get("plans", m.Spec.Plan, p)
		if err != nil {
			return
		}
		value, err = check.authorizePlan(p, m)
	default:
		err = liberr.New("unsupported offload resource")
	}
	return
}

// Package testutil submits synthetic objects through offload admission.
package testutil

import (
	"context"
	"encoding/json"

	jsonpatch "github.com/evanphx/json-patch/v5"
	admission "k8s.io/api/admission/v1beta1"
	authn "k8s.io/api/authentication/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

// Approve runs both admission stages and creates the supplied object.
func Approve(c client.Client, obj client.Object, username string) (err error) {
	var resource string
	switch obj.(type) {
	case *api.StorageMap:
		resource = "storagemaps"
	case *api.Plan:
		resource = "plans"
	case *api.Migration:
		resource = "migrations"
	default:
		return liberr.New("unsupported offload object")
	}
	req := &admission.AdmissionRequest{
		Operation: admission.Create,
		UserInfo:  authn.UserInfo{Username: username},
		Resource:  meta.GroupVersionResource{Group: api.SchemeGroupVersion.Group, Version: "v1beta1", Resource: resource},
	}
	req.Object.Raw, err = json.Marshal(obj)
	if err != nil {
		return liberr.Wrap(err)
	}
	a := offload.Admission{Client: c}
	ar := &admission.AdmissionReview{Request: req}
	resp := a.Mutate(ar)
	if !resp.Allowed {
		return liberr.New(resp.Result.Message)
	}
	if len(resp.Patch) != 0 {
		patch, patchErr := jsonpatch.DecodePatch(resp.Patch)
		if patchErr != nil {
			return liberr.Wrap(patchErr)
		}
		req.Object.Raw, err = patch.Apply(req.Object.Raw)
		if err != nil {
			return liberr.Wrap(err)
		}
		err = json.Unmarshal(req.Object.Raw, obj)
		if err != nil {
			return liberr.Wrap(err)
		}
	}
	resp = a.Admit(ar)
	if !resp.Allowed {
		return liberr.New(resp.Result.Message)
	}
	err = c.Create(context.TODO(), obj)
	if err != nil {
		err = liberr.Wrap(err)
	}
	return
}

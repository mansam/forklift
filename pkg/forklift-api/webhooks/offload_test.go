package webhooks_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admission "k8s.io/api/admission/v1beta1"
	authn "k8s.io/api/authentication/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/forklift-api/webhooks"
)

func TestOffload(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Offload admission")
}

func review(c client.Client, path, user, resource string, obj, old client.Object) *admission.AdmissionResponse {
	GinkgoHelper()
	req := &admission.AdmissionRequest{
		Operation: admission.Create,
		UserInfo:  authn.UserInfo{Username: user},
		Resource:  meta.GroupVersionResource{Group: api.SchemeGroupVersion.Group, Version: "v1beta1", Resource: resource},
	}
	var err error
	req.Object.Raw, err = json.Marshal(obj)
	Expect(err).NotTo(HaveOccurred())
	if old != nil {
		req.Operation = admission.Update
		req.OldObject.Raw, err = json.Marshal(old)
		Expect(err).NotTo(HaveOccurred())
	}
	body, err := json.Marshal(admission.AdmissionReview{Request: req})
	Expect(err).NotTo(HaveOccurred())
	httpReq := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux := http.NewServeMux()
	webhooks.RegisterValidatingWebhooks(mux, c)
	webhooks.RegisterMutatingWebhooks(mux, c)
	mux.ServeHTTP(w, httpReq)
	Expect(w.Code).To(Equal(http.StatusOK))
	var ar admission.AdmissionReview
	Expect(json.Unmarshal(w.Body.Bytes(), &ar)).To(Succeed())
	return ar.Response
}

var _ = Describe("vSphere data source", func() {
	BeforeEach(func() {
		GinkgoT().Setenv("POD_NAMESPACE", "protected")
	})
	DescribeTable("allows creation only by the configured controller", func(user string, allowed bool) {
		obj := &api.VSphereXcopyVolumePopulator{ObjectMeta: meta.ObjectMeta{Name: "disk", Namespace: "target"}}
		obj.Spec.SecretName = "approved"
		Expect(review(nil, "/offload-validate", user, api.VSphereXcopyVolumePopulatorResource, obj, nil).Allowed).To(Equal(allowed))
	}, Entry("user", "tenant", false),
		Entry("tenant service account", "system:serviceaccount:target:forklift-controller", false),
		Entry("plan controller", "system:serviceaccount:protected:forklift-controller", true),
	)

	It("keeps progress and metadata writable without granting execution-field updates", func() {
		old := &api.VSphereXcopyVolumePopulator{ObjectMeta: meta.ObjectMeta{Name: "disk", Namespace: "target"}}
		current := old.DeepCopy()
		current.Labels = map[string]string{"plan": "updated"}
		current.OwnerReferences = []meta.OwnerReference{{Name: "target-pvc"}}
		resource := api.VSphereXcopyVolumePopulatorResource
		writer := "system:serviceaccount:protected:forklift-populator-controller"
		Expect(review(nil, "/offload-validate", writer, resource, current, old).Allowed).To(BeTrue())
		current.Status.Progress = "30"
		Expect(review(nil, "/offload-validate", writer, resource, current, old).Allowed).To(BeTrue())
		Expect(review(nil, "/offload-validate", "tenant", resource, current, old).Allowed).To(BeFalse())
		current.Spec.SecretName = "replacement"
		Expect(review(nil, "/offload-validate", writer, resource, current, old).Allowed).To(BeFalse())
		Expect(review(nil, "/offload-validate", "system:serviceaccount:target:tenant", resource, current, old).Allowed).To(BeFalse())
		GinkgoT().Setenv("OFFLOAD_CONTROLLER_SERVICE_ACCOUNT", "custom-controller")
		Expect(review(nil, "/offload-validate", "system:serviceaccount:protected:custom-controller", resource, current, old).Allowed).To(BeTrue())
	})
})

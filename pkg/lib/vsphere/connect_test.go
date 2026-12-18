package vsphere_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/forklift/pkg/lib/vsphere"
)

var _ = It("follows same-origin SDK redirects and stops before a different origin", func() {
	var same, foreign atomic.Bool
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		foreign.Store(true)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer target.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			same.Store(true)
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
			return
		}
		http.Redirect(w, r, "/moved", http.StatusFound)
	}))
	defer origin.Close()
	_, err := vsphere.Connect(context.TODO(), origin.URL+"/sdk", "test", "example", "", true)
	Expect(err).To(HaveOccurred())
	Expect(same.Load()).To(BeTrue())
	Expect(foreign.Load()).To(BeFalse())
})

package main_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/ontap"
	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/powerflex"
	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/powerstore"
)

var _ = DescribeTable("Storage SDK redirects",
	func(connect func(string) error) {
		var authenticated, redirected atomic.Bool
		target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirected.Store(true)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer target.Close()

		origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if user, password, ok := r.BasicAuth(); ok && user == "test" && password == "example" {
				authenticated.Store(true)
			}
			w.Header().Set("Location", target.URL)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		defer origin.Close()

		err := connect(origin.URL)
		Expect(authenticated.Load()).To(BeTrue(), "the configured array should receive the login")
		Expect(redirected.Load()).To(BeFalse(), "the redirect target should receive no requests")
		Expect(err).To(HaveOccurred())
	},
	Entry("PowerStore refuses to follow the login redirect", func(endpoint string) (err error) {
		_, err = powerstore.NewPowerstoreClonner(endpoint, "test", "example", true)
		return
	}),
	Entry("PowerFlex refuses to follow the login redirect", func(endpoint string) (err error) {
		_, err = powerflex.NewPowerflexClonner(endpoint, "test", "example", true, "system")
		return
	}),
	Entry("ONTAP refuses to follow the SVM discovery redirect", func(endpoint string) (err error) {
		GinkgoT().Setenv("ONTAP_SVM", "")
		_, err = ontap.NewNetappClonner(strings.TrimPrefix(endpoint, "https://"), "test", "example")
		return
	}),
)

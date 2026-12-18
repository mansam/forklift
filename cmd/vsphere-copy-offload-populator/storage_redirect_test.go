package main_test

import (
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/ontap"
	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/powerflex"
	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/powerstore"
	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/vantara"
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
		_, err = ontap.NewNetappClonner(strings.TrimPrefix(endpoint, "https://"), "test", "example", true)
		return
	}),
)

var _ = DescribeTable("Storage certificate verification", func(vendor string, trusted, skip bool) {
	var authenticated atomic.Bool
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, ok := r.BasicAuth(); ok && user == "test" && password == "example" {
			authenticated.Store(true)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer origin.Close()
	endpoint := origin.Listener.Addr().String()
	ca := ""
	if trusted {
		ca = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw}))
	}
	GinkgoT().Setenv("STORAGE_CA_CERT", ca)
	switch vendor {
	case "Vantara":
		host, port, err := net.SplitHostPort(endpoint)
		Expect(err).NotTo(HaveOccurred())
		GinkgoT().Setenv("STORAGE_HOSTNAME", host)
		GinkgoT().Setenv("STORAGE_PORT", port)
		GinkgoT().Setenv("STORAGE_USERNAME", "test")
		GinkgoT().Setenv("STORAGE_PASSWORD", "example")
		_, err = vantara.NewVantaraClonner(host, "test", "example", skip)
		Expect(err).To(HaveOccurred())
	case "ONTAP":
		_, err := ontap.NewNetappClonner(endpoint, "test", "example", skip)
		Expect(err).To(HaveOccurred())
	}
	Expect(authenticated.Load()).To(Equal(trusted || skip))
},
	Entry("Vantara untrusted", "Vantara", false, false),
	Entry("Vantara trusted", "Vantara", true, false),
	Entry("Vantara explicit skip", "Vantara", false, true),
	Entry("ONTAP untrusted", "ONTAP", false, false),
	Entry("ONTAP trusted", "ONTAP", true, false),
	Entry("ONTAP explicit skip", "ONTAP", false, true),
)

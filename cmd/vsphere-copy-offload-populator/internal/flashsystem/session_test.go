package flashsystem

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	auth "github.com/kubev2v/forklift/pkg/storage/flashsystem"
)

func TestSessions(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "FlashSystem worker sessions")
}

var _ = Describe("projected session", func() {
	var (
		file       string
		reports    []int64
		projection *Projection
	)
	publish := func(data string) {
		Expect(os.WriteFile(file+".next", []byte(data), 0600)).To(Succeed())
		Expect(os.Rename(file+".next", file)).To(Succeed())
	}
	BeforeEach(func() {
		file = filepath.Join(GinkgoT().TempDir(), "session.json")
		publish(`{"generation":1,"token":"synthetic-before"}`)
		reports = nil
		projection = &Projection{Path: file, Timeout: time.Second, Report: func(n int64) { reports = append(reports, n) }}
	})
	DescribeTable("can recover on its very first request with no login credentials", func(alreadyProjected bool) {
		if !alreadyProjected {
			projection.Report = func(n int64) {
				reports = append(reports, n)
				if n != 0 {
					publish(`{"generation":2,"token":"synthetic-after"}`)
				}
			}
		}
		calls := 0
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			Expect(req.URL.Path).To(Equal("/rest/v1/lssystem"))
			Expect(req.Header.Get("X-Auth-Password")).To(BeEmpty())
			status, body := 200, `{"vdisk_protection_enabled":"no"}`
			if calls == 1 {
				Expect(req.Header.Get("X-Auth-Token")).To(Equal("synthetic-before"))
				if alreadyProjected {
					publish(`{"generation":2,"token":"synthetic-after"}`)
				}
				status, body = 403, "synthetic-body"
			} else {
				Expect(req.Header.Get("X-Auth-Token")).To(Equal("synthetic-after"))
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		api, err := NewFlashSystemAPIClient("array.example", false, projection)
		Expect(err).NotTo(HaveOccurred())
		api.httpClient.Transport = transport
		_, err = NewFlashSystemClonner(api)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal(2))
		if alreadyProjected {
			Expect(reports).To(BeEmpty())
		} else {
			Expect(reports).To(Equal([]int64{1, 0}))
		}
	}, Entry("already projected", true), Entry("updates after rejection", false))

	DescribeTable("does not leak request or response secrets or replay ambiguous writes", func(status int, expected int) {
		calls := 0
		projection.Timeout = 5 * time.Millisecond
		api, err := NewFlashSystemAPIClient("array.example", false, projection)
		Expect(err).NotTo(HaveOccurred())
		api.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if status == 0 {
				return nil, io.ErrUnexpectedEOF
			}
			if status == 401 {
				publish(`{"generation":2,"token":"synthetic-after"}`)
			}
			return &http.Response{StatusCode: status, Status: "synthetic-status", Body: io.NopCloser(strings.NewReader("synthetic-before"))}, nil
		})
		_, _, err = api.CreateFlashCopyMapping("source", "target", "mapping", 100)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("synthetic"))
		Expect(calls).To(Equal(expected))
		if status == 403 {
			Expect(reports).To(Equal([]int64{1, 0}))
		} else {
			Expect(reports).To(BeEmpty())
		}
	}, Entry("ambiguous transport failure", 0, 1), Entry("rate limit", 429, 1), Entry("two denials", 401, 2), Entry("projection timeout", 403, 1), Entry("malformed success", 200, 1))

})

var _ = Describe("standalone certification", func() {
	It("can log in explicitly without the controller or a projected session", func() {
		client, err := auth.New("array.example", false)
		Expect(err).NotTo(HaveOccurred())
		calls := 0
		client.HTTP.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			body := "{}"
			switch calls {
			case 1:
				Expect(req.URL.Path).To(Equal("/rest/v1/auth"))
				Expect(req.Header.Get("X-Auth-Password")).To(Equal("fixture-secret"))
				body = `{"token":"fixture-token"}`
			case 2:
				Expect(req.URL.Path).To(Equal("/rest/v1/lssystem"))
				Expect(req.Header.Get("X-Auth-Token")).To(Equal("fixture-token"))
				Expect(req.Header.Get("X-Auth-Password")).To(BeEmpty())
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		_, err = NewFlashSystemClonner(NewStandalone(client, "fixture-user", "fixture-secret"))
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal(2))
	})
})

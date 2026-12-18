package flashsystem_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/forklift/pkg/storage/flashsystem"
)

func TestFlashSystem(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "FlashSystem login")
}

type transport func(*http.Request) (*http.Response, error)

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) { return t(req) }

var _ = Describe("FlashSystem login", func() {
	DescribeTable("never includes authentication material from the array in errors", func(status int, body string) {
		c, err := flashsystem.New("array.example", false)
		Expect(err).NotTo(HaveOccurred())
		c.HTTP.Transport = transport(func(req *http.Request) (*http.Response, error) {
			Expect(req.URL.String()).To(Equal("https://array.example:7443/rest/v1/auth"))
			Expect(req.Header.Get("X-Auth-Password")).To(Equal("synthetic-password"))
			return &http.Response{StatusCode: status, Status: "synthetic-message", Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		token, err := c.Login(context.Background(), "synthetic-account", "synthetic-password")
		Expect(token).To(BeEmpty())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("synthetic"))
	},
		Entry("echoed password", 200, `{"token":"synthetic-password"}`),
		Entry("malformed", 200, `{"token":"synthetic-token"`), Entry("error response", 403, "synthetic-password"), Entry("invalid header value", 200, `{"token":"synthetic-token\n"}`))
})

var _ = Describe("limited and denied requests", func() {
	It("retries a rate-limited login then verifies the issued token with the same read as the worker", func() {
		c, err := flashsystem.New("https://array.example:7443", false)
		Expect(err).NotTo(HaveOccurred())
		calls := 0
		c.HTTP.Transport = transport(func(req *http.Request) (*http.Response, error) {
			calls++
			status, body := 200, `{"token":"synthetic-token"}`
			switch calls {
			case 1:
				status = 429
			case 2:
				Expect(req.URL.Path).To(Equal("/rest/v1/auth"))
			case 3, 4, 5:
				Expect(req.URL.Path).To(Equal("/rest/v1/lssystem"))
				Expect(req.Header.Get("X-Auth-Token")).To(Equal("synthetic-token"))
				Expect(req.Header.Get("X-Auth-Password")).To(BeEmpty())
				status = []int{200, 403, 429}[calls-3]
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		ctx := context.Background()
		token, err := c.Login(ctx, "user", "password")
		Expect(err).NotTo(HaveOccurred())
		Expect(token).To(Equal("synthetic-token"))
		Expect(c.Expired(ctx, token)).To(BeFalse())
		Expect(c.Expired(ctx, token)).To(BeTrue())
		expired, err := c.Expired(ctx, token)
		Expect(err).To(HaveOccurred())
		Expect(expired).To(BeFalse())
		Expect(calls).To(Equal(5))
	})
})

package populator_test

import (
	"encoding/base64"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/populator"
)

var _ = Describe("target volume", func() {
	It("requires an explicit destination before starting a copy", func() {
		_, err := populator.ParseTargetVolume("")
		Expect(err).To(MatchError(ContainSubstring("--target-volume")))
	})

	DescribeTable("provides the copy destination without a Kubernetes client", func(payload string, attributes map[string]string) {
		pv, err := populator.ParseTargetVolume(base64.StdEncoding.EncodeToString([]byte(payload)))
		Expect(err).NotTo(HaveOccurred())
		Expect(pv.Name).To(Equal("pv-a"))
		Expect(pv.VolumeHandle).To(Equal("disk-$(TOKEN)"))
		Expect(pv.VolumeAttributes).To(Equal(attributes))
	},
		Entry("block XCOPY", `{"name":"pv-a","volumeHandle":"disk-$(TOKEN)"}`, map[string]string(nil)),
		Entry("filesystem NFS", `{"name":"pv-a","volumeHandle":"disk-$(TOKEN)","volumeAttributes":{"backend":"pure_fa_file"}}`, map[string]string{"backend": "pure_fa_file"}),
	)

	DescribeTable("refuses incomplete destinations", func(payload string) {
		_, err := populator.ParseTargetVolume(base64.StdEncoding.EncodeToString([]byte(payload)))
		Expect(err).To(MatchError(ContainSubstring("--target-volume")))
	},
		Entry("malformed JSON", `{`),
		Entry("missing PV name", `{"volumeHandle":"disk-a"}`),
		Entry("missing handle", `{"name":"pv-a"}`),
		Entry("blank handle", `{"name":"pv-a","volumeHandle":" "}`),
	)
})

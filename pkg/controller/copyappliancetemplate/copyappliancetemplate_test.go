package copyappliancetemplate

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestCopyApplianceTemplate(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "CopyApplianceTemplate Suite")
}

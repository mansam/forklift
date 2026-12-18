package webhooks_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestOffload(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Offload admission")
}

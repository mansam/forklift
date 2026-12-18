package flashsystem_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestFlashSystem(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "FlashSystem login")
}

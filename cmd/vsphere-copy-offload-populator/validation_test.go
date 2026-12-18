package main

import (
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestValidateStorageAuthentication(t *testing.T) {
	testCases := []struct {
		name          string
		token         string
		username      string
		password      string
		expectError   bool
		errorContains string
		description   string
	}{
		{
			name:        "token only - should be valid",
			token:       "my-api-token",
			username:    "",
			password:    "",
			expectError: false,
			description: "Token-based authentication without username/password",
		},
		{
			name:        "username and password only - should be valid",
			token:       "",
			username:    "admin",
			password:    "secret",
			expectError: false,
			description: "Username/password authentication without token",
		},
		{
			name:        "both token and credentials - token takes precedence (valid)",
			token:       "my-api-token",
			username:    "admin",
			password:    "secret",
			expectError: false,
			description: "When both are provided, token is used",
		},
		{
			name:          "no credentials - should be invalid",
			token:         "",
			username:      "",
			password:      "",
			expectError:   true,
			errorContains: "either STORAGE_TOKEN or both STORAGE_USERNAME and STORAGE_PASSWORD must be provided",
			description:   "No authentication credentials provided",
		},
		{
			name:          "username without password - should be invalid",
			token:         "",
			username:      "admin",
			password:      "",
			expectError:   true,
			errorContains: "either STORAGE_TOKEN or both STORAGE_USERNAME and STORAGE_PASSWORD must be provided",
			description:   "Incomplete username/password credentials",
		},
		{
			name:          "password without username - should be invalid",
			token:         "",
			username:      "",
			password:      "secret",
			expectError:   true,
			errorContains: "either STORAGE_TOKEN or both STORAGE_USERNAME and STORAGE_PASSWORD must be provided",
			description:   "Incomplete username/password credentials",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStorageAuthentication(tc.token, tc.username, tc.password)

			if tc.expectError {
				if err == nil {
					t.Errorf("%s: expected error but got none", tc.description)
				} else if tc.errorContains != "" && !strings.Contains(err.Error(), tc.errorContains) {
					t.Errorf("%s: expected error to contain %q, but got %q",
						tc.description, tc.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("%s: unexpected error: %v", tc.description, err)
				}
			}
		})
	}
}

func TestTokenPrecedence(t *testing.T) {
	// Test that when both token and username/password are provided, validation succeeds
	// (because token takes precedence)
	err := validateStorageAuthentication("my-token", "user", "pass")
	if err != nil {
		t.Errorf("expected no error when both token and username/password are provided, got: %v", err)
	}
}

func TestEmptyToken(t *testing.T) {
	// Test that empty token falls back to username/password validation
	err := validateStorageAuthentication("", "user", "pass")
	if err != nil {
		t.Errorf("expected no error with empty token and valid username/password, got: %v", err)
	}

	// Empty token with missing credentials should fail
	err = validateStorageAuthentication("", "", "")
	if err == nil {
		t.Error("expected error with empty token and no username/password")
	}
}

func TestHelpHidesCredentials(t *testing.T) {
	if os.Getenv("OFFLOAD_TEST_HELP") == "true" {
		os.Args = []string{"worker", "-h"}
		flag.CommandLine = flag.NewFlagSet("worker", flag.ExitOnError)
		handleArgs()
		return
	}
}

var _ = It("hides credentials in worker help", func() {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelpHidesCredentials$")
	cmd.Env = append(os.Environ(), "OFFLOAD_TEST_HELP=true", "STORAGE_PASSWORD=synthetic-password", "GOVMOMI_PASSWORD=synthetic-password", "ESXI_HOST_PASSWORD=synthetic-password", "STORAGE_TOKEN=synthetic-token")
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred())
	Expect(string(out)).To(ContainSubstring("-storage-password"))
	Expect(string(out)).NotTo(ContainSubstring("synthetic-"))
})

func TestFlashSystemArgs(t *testing.T) {
	if mode := os.Getenv("OFFLOAD_TEST_FLASH"); mode != "" {
		os.Args = []string{"worker", "--target-volume=eyJuYW1lIjoicHYiLCJ2b2x1bWVIYW5kbGUiOiJpZCJ9", "--source-vm-id=vm", "--source-vmdk=disk", "--storage-vendor-product=flashsystem"}
		if mode == "cert" {
			os.Args = append(os.Args, "--standalone-flashsystem")
		}
		flag.CommandLine = flag.NewFlagSet("worker", flag.ExitOnError)
		handleArgs()
		return
	}
}

var _ = DescribeTable("FlashSystem credentials", func(mode string, valid bool) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestFlashSystemArgs$")
	cmd.Env = []string{"OFFLOAD_TEST_FLASH=" + mode, "GOVMOMI_HOSTNAME=example", "GOVMOMI_USERNAME=user", "GOVMOMI_PASSWORD=fixture", "STORAGE_HOSTNAME=array"}
	if mode != "managed" {
		cmd.Env = append(cmd.Env, "STORAGE_USERNAME=synthetic-account", "STORAGE_PASSWORD=synthetic-password")
	}
	data, err := cmd.CombinedOutput()
	Expect(err == nil).To(Equal(valid))
	Expect(string(data)).NotTo(ContainSubstring("synthetic-"))
},
	Entry("accepts managed sessions", "managed", true),
	Entry("rejects a password in managed mode", "unexpected-password", false),
	Entry("accepts a certification login", "cert", true),
)

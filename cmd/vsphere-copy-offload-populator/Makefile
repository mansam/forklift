# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

# The build version which relies on release engineering setting tags that starts with 'v' like v2.10.4
VERSION := $(shell git describe --always --tags --match 'v*' 2>/dev/null || echo "v0.0.0-dev")
SCRIPT_VERSION := $(shell sh vmkfstools-wrapper/vmkfstools_wrapper.sh --version --output simple)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

PATH := $(shell go env GOPATH)/bin:$(PATH)

include vmkfstools-wrapper/version.mk

.PHONY: all
all: build

.PHONY: fmt
fmt:
	go fmt ./...

.PHONY: vet
vet:
	go vet ./...

.PHONY: test
test: fmt vet
	go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

.PHONY: vendor
vendor:
	go mod vendor
	# Resolve module-relative paths from the Git root or a source archive.
	git apply --directory="$$(git rev-parse --show-prefix 2>/dev/null)" storage-redirect.patch

.PHONY: generate
generate:
	GOFLAGS="-mod=mod" go generate ./...

LDFLAGS := -w -s \
		   -X 'github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/version.Version=$(VERSION)' \
		   -X 'github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/version.VibVersion=$(VIB_VERSION)' \
		   -X 'github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/vmkfstools-wrapper.Version=$(SCRIPT_VERSION)'
.PHONY: build
build:
	$(eval SCRIPT_VERSION := $(shell sh vmkfstools-wrapper/vmkfstools_wrapper.sh --version --output simple))
	PATH="$(PATH)" \
	go build \
	    -ldflags="$(LDFLAGS)" \
	    -o bin/vsphere-copy-offload-populator \
	    vsphere-copy-offload-populator.go
	PATH="$(PATH)" \
	    go build \
	    -ldflags="-w -s" \
	    -o bin/vib-installer \
	    cmd/vib-installer.go

MOCKGEN := $(shell which mockgen 2>/dev/null)
install-mockgen:
	[ -z "$(MOCKGEN)" ] && go install go.uber.org/mock/mockgen@latest || true

# Only the certification launcher resolves and verifies a lab fixture PV.
test-copy-using-cli test-flashsystem test-flashsystem-rdm: retired-worker-example
test-copy-using-cli-%: retired-worker-example ;

.PHONY: retired-worker-example
retired-worker-example:
	@echo "Direct worker examples retired. Configure the isolated fixture in certificate-tool/README.md and run make -C certificate-tool test-xcopy." >&2
	@exit 1

.PHONY: vmkfstools-wrapper
vmkfstools-wrapper:
	$(MAKE) -C vmkfstools-wrapper build

# Image URL to use all building/pushing image targets
IMG ?= controller:latest

# Docker image name for the VitePress based local development setup
DOCS_IMAGE ?= kubermatic-labs/sonic-operator-docs
DOCS_PORT ?= 5173

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif


PROTO_DIR=./pkg/agent/proto

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen goimports ## Generate code containing DeepCopy, DeepCopyInto, DeepCopyObject, and ApplyConfiguration method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."
	$(CONTROLLER_GEN) applyconfiguration:headerFile="hack/boilerplate.go.txt" paths="./api/..."
	$(GOIMPORTS) -w .

.PHONY: fmt
fmt: goimports ## Run goimports against code.
	$(GOIMPORTS) -w .

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: check-gen
check-gen: generate manifests docs fmt ## Run code generation, manifests generation, documentation generation, helm plugin setup, and formatting checks.

.PHONY: test-only
test-only: setup-envtest ## Run tests without generating manifests or code.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test -timeout 30m $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# The integration-tagged tests run against a real Redis and, for the CRD schema
# tests, envtest. SONIC_TEST_REDIS_SERVER is the absolute path of a redis-server;
# without it every test starts a Redis container with Docker.
.PHONY: test-integration
test-integration: setup-envtest controller-gen ## Run the integration-tagged tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test -tags integration -timeout 30m ./internal/agent/...
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test -tags integration -timeout 30m -run '(Schema|APIRoundTrip)$$' ./internal/controller

.PHONY: test
test: manifests generate fmt vet setup-envtest test-only ## Run tests.

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= sonic-operator-test-e2e

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

# Virtual lab: the operator against the CLOS lab in test/emulation/clos (SONiC-VS
# on Clabernetes in kind), see test/vlab/README.md.
# Space-separated scenario names; empty runs all.
VLAB_SCENARIOS ?=
VLAB_LINT_FILES = test/vlab/*.sh test/vlab/scenarios/*.sh
# Workflows that pass actionlint. Add a workflow here once it is clean.
WORKFLOW_LINT_FILES = .github/workflows/vlab.yml .github/workflows/release.yml .github/workflows/publish-docker.yml .github/workflows/release-drafter.yml

.PHONY: vlab-up
vlab-up: ## Bring up the virtual lab (CLOS lab, agents, CRDs and the manager from this checkout).
	test/vlab/up.sh

.PHONY: vlab-test
vlab-test: ## Run virtual lab scenarios (VLAB_SCENARIOS selects them).
	test/vlab/run.sh $(VLAB_SCENARIOS)

.PHONY: vlab-collect
vlab-collect: ## Collect virtual lab logs and object state.
	test/vlab/collect.sh

.PHONY: vlab-down
vlab-down: ## Tear down the virtual lab.
	test/vlab/down.sh

.PHONY: vlab-lint
vlab-lint: ## Check the virtual lab scripts with bash -n and shellcheck, and WORKFLOW_LINT_FILES with actionlint, when installed.
	@for f in $(VLAB_LINT_FILES); do bash -n "$$f" || exit 1; done
	@if command -v shellcheck >/dev/null 2>&1; then shellcheck -x $(VLAB_LINT_FILES); else echo "shellcheck not installed, skipped"; fi
	@if command -v actionlint >/dev/null 2>&1; then actionlint $(WORKFLOW_LINT_FILES); else echo "actionlint not installed, skipped"; fi

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	$(GOLANGCI_LINT) config verify

.PHONY: add-license
add-license: addlicense ## Add license headers to all go files.
	find . -name '*.go' -exec $(ADDLICENSE) -f hack/license-header.txt {} +

.PHONY: check-license
check-license: addlicense ## Check that every file has a license header present.
	find . -name '*.go' -exec $(ADDLICENSE) -check -c 'IronCore authors' {} +

##@ Docs

.PHONY: startdocs
startdocs: ## Start the local VitePress based development environment.
	@# When users have `docker build` forwarded to buildx (via `docker buildx install`),
	@# the resulting image may remain only in the build cache unless `--load` is used.
	@# Prefer `buildx --load` when available to keep `$(CONTAINER_TOOL) run $(DOCS_IMAGE)` working.
	@if $(CONTAINER_TOOL) buildx version >/dev/null 2>&1; then \
		$(CONTAINER_TOOL) buildx build --load -t $(DOCS_IMAGE) -f docs/Dockerfile .; \
	else \
		$(CONTAINER_TOOL) build -t $(DOCS_IMAGE) -f docs/Dockerfile .; \
	fi
	$(CONTAINER_TOOL) run --rm -p $(DOCS_PORT):5173 -v "$(shell pwd)":/app $(DOCS_IMAGE)

.PHONY: cleandocs
cleandocs: ## Cleanup local docs Docker artifacts (image + dangling layers).
	-$(CONTAINER_TOOL) image rm --force $(DOCS_IMAGE)
	-$(CONTAINER_TOOL) image prune --force --filter "label=project=sonic_operator"

##@ proto
.PHONY: proto
proto: protoc-gen-go protoc-gen-go-grpc goimports
	@echo "Generating protobuf files..."
	protoc --plugin=protoc-gen-go=$(PROTOC_GEN_GO) --plugin=protoc-gen-go-grpc=$(PROTOC_GEN_GO_GRPC) --go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		$(PROTO_DIR)/switch_agent.proto $(PROTO_DIR)/artifact.proto
	protoc --plugin=protoc-gen-go=$(PROTOC_GEN_GO) --plugin=protoc-gen-go-grpc=$(PROTOC_GEN_GO_GRPC) --go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		internal/agent/hostproto/host.proto
	$(GOIMPORTS) -w $(PROTO_DIR) internal/agent/hostproto


##@ Build

# VERSION and COMMIT are stamped with -ldflags -X only into builds that have no
# git checkout to read them from (the container images). Builds from a checkout
# read both from the Go VCS build information instead, see internal/version.
VERSION ?= $(shell git describe --tags --match 'v*' --always --dirty 2>/dev/null)
COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null)

# Production release bytes are measured after stripping. Keep the source checkout
# clean/committed: Go's embedded VCS provenance is checked by the release tool.
# Never add -X to these ldflags: hack/host-artifact-release refuses link-time
# overrides. HOST_ARTIFACT_DIR must be ignored by git or outside the checkout,
# or the release tool's clean-source check fails.
.PHONY: host-artifact-binaries
# Set RELEASE_BUILD_TAGS=legacy_release to declare only the eight legacy
# capabilities, for releases that must stay readable by agents predating the
# imported MAC unit reader.
RELEASE_BUILD_TAGS ?=
HOST_ARTIFACT_DIR ?= bin/host-artifact-release
host-artifact-binaries: ## Build the four Linux amd64 host artifact binaries from a clean checkout.
	test -z "$$(git status --porcelain --untracked-files=normal)"
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -tags='$(RELEASE_BUILD_TAGS)' -ldflags='-s -w' -o $(HOST_ARTIFACT_DIR)/agent ./cmd/agent
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -tags='$(RELEASE_BUILD_TAGS)' -ldflags='-s -w' -o $(HOST_ARTIFACT_DIR)/supervisor ./cmd/artifact-supervisor
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -tags='$(RELEASE_BUILD_TAGS)' -ldflags='-s -w' -o $(HOST_ARTIFACT_DIR)/watchdog ./cmd/host-recovery
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -tags='$(RELEASE_BUILD_TAGS)' -ldflags='-s -w' -o $(HOST_ARTIFACT_DIR)/controller ./cmd

# The host-artifact-v1 release metadata for the binaries in HOST_ARTIFACT_DIR,
# written content-addressed to HOST_ARTIFACT_RELEASE_OUT. The candidate agent is
# also its own fallback, as in docs/site-artifacts.md.
HOST_ARTIFACT_RELEASE_OUT ?= config/agent/releases
.PHONY: host-artifact-release
host-artifact-release: host-artifact-binaries ## Build the host artifact binaries and generate their host-artifact-v1 release metadata.
	go run ./hack/host-artifact-release \
		--out $(HOST_ARTIFACT_RELEASE_OUT) \
		--agent $(HOST_ARTIFACT_DIR)/agent \
		--supervisor $(HOST_ARTIFACT_DIR)/supervisor \
		--watchdog $(HOST_ARTIFACT_DIR)/watchdog \
		--controller $(HOST_ARTIFACT_DIR)/controller \
		--fallbacks $(HOST_ARTIFACT_DIR)/agent

# Release builds of kubectl-sonic. RELEASE_DIR must be ignored by git or
# outside the checkout.
RELEASE_DIR ?= bin/release
KUBECTL_SONIC_PLATFORMS ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
.PHONY: release-kubectl-sonic
release-kubectl-sonic: ## Build kubectl-sonic for KUBECTL_SONIC_PLATFORMS into RELEASE_DIR from a clean checkout.
	test -z "$$(git status --porcelain --untracked-files=normal)"
	@for p in $(KUBECTL_SONIC_PLATFORMS); do \
		os="$${p%/*}"; arch="$${p#*/}"; \
		echo "kubectl-sonic $$os/$$arch"; \
		CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" go build -trimpath -buildvcs=true -ldflags='-s -w' \
			-o "$(RELEASE_DIR)/kubectl-sonic-$$os-$$arch" ./cmd/kubectl-sonic || exit 1; \
	done

.PHONY: docs
docs: crd-ref-docs ## Generate API reference documentation.
	$(CRD_REF_DOCS) --source-path=./api/v1alpha1 --config=./hack/api-reference/config.yaml --renderer=markdown --output-path=./docs/api-reference/api.md


.PHONY: build-agent
build-agent: fmt vet ## Build agent binary.
	go build -o bin/agent_server cmd/agent/main.go
	go build -o bin/agent_cli cmd/agent_cli/main.go
	go build -o bin/sonic-operator-host-recovery ./cmd/host-recovery

.PHONY: provisioning-server
provisioning-server: fmt vet ## Build provisioning-server binary.
	go build -o bin/provisioning-server cmd/provisioning-server/main.go

.PHONY: kubectl-sonic
kubectl-sonic: fmt vet ## Build the kubectl sonic plugin.
	go build -o bin/kubectl-sonic ./cmd/kubectl-sonic

.PHONY: build
build: manifests generate fmt vet build-agent provisioning-server kubectl-sonic ## Build manager binary.
	go build -o bin/manager ./cmd


.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build --target manager --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS are the platforms of the multi-platform manager image, the same as
# .github/workflows/publish-docker.yml builds. The Dockerfile cross-compiles on
# the build platform, so no emulation is needed for the Go build. This needs a
# buildx builder that can build multi-platform images (for example one created
# with `docker buildx create --use`) and push access to IMG.
PLATFORMS ?= linux/amd64,linux/arm64
.PHONY: docker-buildx
docker-buildx: ## Build and push the manager image for PLATFORMS with docker buildx.
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --target manager \
		--build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --tag ${IMG} .

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( $(KUSTOMIZE) build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | $(KUBECTL) apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( $(KUSTOMIZE) build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
GOIMPORTS ?= $(LOCALBIN)/goimports
ADDLICENSE ?= $(LOCALBIN)/addlicense
GEN_CRD_API_REFERENCE_DOCS ?= $(LOCALBIN)/gen-crd-api-reference-docs
CRD_REF_DOCS ?= $(LOCALBIN)/crd-ref-docs
PROTOC_GEN_GO ?= $(LOCALBIN)/protoc-gen-go
PROTOC_GEN_GO_GRPC ?= $(LOCALBIN)/protoc-gen-go-grpc

## Tool Versions
KUSTOMIZE_VERSION ?= v5.7.1
CONTROLLER_TOOLS_VERSION ?= v0.21.0
#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell go list -m -f "{{ .Version }}" sigs.k8s.io/controller-runtime | awk -F'[v.]' '{printf "release-%d.%d", $$2, $$3}')
#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell go list -m -f "{{ .Version }}" k8s.io/api | awk -F'[v.]' '{printf "1.%d", $$3}')
GOLANGCI_LINT_VERSION ?= v2.11.4
ADDLICENSE_VERSION ?= v1.1.1
GOIMPORTS_VERSION ?= v0.31.0
GEN_CRD_API_REFERENCE_DOCS_VERSION ?= v0.3.0
CRD_REF_DOCS_VERSION ?= v0.2.0
PROTOC_GEN_GO_VERSION ?= v1.36.12
PROTOC_GEN_GO_GRPC_VERSION ?= v1.6.1

.PHONY: protoc-gen-go protoc-gen-go-grpc
protoc-gen-go: $(PROTOC_GEN_GO)
protoc-gen-go-grpc: $(PROTOC_GEN_GO_GRPC)

$(PROTOC_GEN_GO): $(LOCALBIN)
	$(call go-install-tool,$(PROTOC_GEN_GO),google.golang.org/protobuf/cmd/protoc-gen-go,$(PROTOC_GEN_GO_VERSION))

$(PROTOC_GEN_GO_GRPC): $(LOCALBIN)
	$(call go-install-tool,$(PROTOC_GEN_GO_GRPC),google.golang.org/grpc/cmd/protoc-gen-go-grpc,$(PROTOC_GEN_GO_GRPC_VERSION))

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: addlicense
addlicense: $(ADDLICENSE) ## Download addlicense locally if necessary.
$(ADDLICENSE): $(LOCALBIN)
	$(call go-install-tool,$(ADDLICENSE),github.com/google/addlicense,$(ADDLICENSE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@$(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: goimports
goimports: $(GOIMPORTS) ## Download goimports locally if necessary.
$(GOIMPORTS): $(LOCALBIN)
	$(call go-install-tool,$(GOIMPORTS),golang.org/x/tools/cmd/goimports,$(GOIMPORTS_VERSION))

.PHONY: gen-crd-api-reference-docs
gen-crd-api-reference-docs: $(GEN_CRD_API_REFERENCE_DOCS) ## Download gen-crd-api-reference-docs locally if necessary.
$(GEN_CRD_API_REFERENCE_DOCS): $(LOCALBIN)
	$(call go-install-tool,$(GEN_CRD_API_REFERENCE_DOCS),github.com/ahmetb/gen-crd-api-reference-docs,$(GEN_CRD_API_REFERENCE_DOCS_VERSION))

.PHONY: crd-ref-docs
crd-ref-docs: $(CRD_REF_DOCS) ## Download crd-ref-docs locally if necessary.
$(CRD_REF_DOCS): $(LOCALBIN)
	$(call go-install-tool,$(CRD_REF_DOCS),github.com/elastic/crd-ref-docs,$(CRD_REF_DOCS_VERSION))


# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $$(realpath $(1)-$(3)) $(1)
endef

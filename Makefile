IMG ?= ghcr.io/containdk/talos-machineconfig-controller:dev

# Tools are installed into bin/tools at pinned versions, so a build never
# depends on what happens to be on the PATH.
LOCALBIN ?= $(CURDIR)/bin/tools

CONTROLLER_TOOLS_VERSION ?= v0.23.0
GOLANGCI_LINT_VERSION ?= v2.14.0
# setup-envtest has no release tags of its own; it follows the controller-runtime release branch.
SETUP_ENVTEST_VERSION ?= release-0.25
ENVTEST_K8S_VERSION ?= 1.37.0

# The version is part of each file name, so changing a version above installs it afresh.
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen-$(CONTROLLER_TOOLS_VERSION)
GOLANGCI_LINT ?= $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)
SETUP_ENVTEST ?= $(LOCALBIN)/setup-envtest-$(SETUP_ENVTEST_VERSION)

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help.
	@awk 'BEGIN {FS = ":.*##"; printf "Usage: make <target>\n"} /^[a-zA-Z0-9_-]+:.*?##/ {printf "  %-16s %s\n", $$1, $$2} /^##@/ {printf "\n%s\n", substr($$0, 5)}' $(MAKEFILE_LIST)

##@ Development

.PHONY: generate
generate: controller-gen ## Generate DeepCopy methods for the API types.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: manifests
manifests: controller-gen ## Generate the CRDs into config/crd/bases and the ClusterRole into config/rbac.
	$(CONTROLLER_GEN) rbac:roleName=talos-machineconfig-controller crd paths="./..." \
		output:crd:artifacts:config=config/crd/bases \
		output:rbac:artifacts:config=config/rbac

.PHONY: fmt
fmt: ## Run go fmt.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet.
	go vet ./...

.PHONY: lint
lint: golangci-lint ## Run golangci-lint.
	$(GOLANGCI_LINT) run ./...

.PHONY: test
test: setup-envtest ## Run all tests with the race detector against envtest.
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" \
		go test -race ./...

# E2E_PROVISIONER=qemu adds the reboot scenarios, and with E2E_CONTROL_PLANES=3
# the upgrades of a cluster with three control planes. QEMU networking needs
# root, so only the compiled test binary runs under sudo. See test/e2e/README.md.
E2E_PROVISIONER ?= docker
E2E_CONTROL_PLANES ?= 1
E2E_TIMEOUT ?= $(if $(filter 3,$(E2E_CONTROL_PLANES)),150m,60m)
# Some sudo implementations ignore -E, so the settings are passed by name.
E2E_SUDO := $(if $(filter qemu,$(E2E_PROVISIONER)),sudo,)
E2E_ENV = PATH="$$PATH" E2E_PROVISIONER=$(E2E_PROVISIONER) E2E_WORKDIR=$(E2E_WORKDIR) \
	E2E_KEEP=$(E2E_KEEP) E2E_CLUSTER_NAME=$(E2E_CLUSTER_NAME) E2E_SUBNET=$(E2E_SUBNET) \
	E2E_NAMESERVERS=$(E2E_NAMESERVERS) E2E_UPGRADE_TO=$(E2E_UPGRADE_TO) \
	E2E_UPGRADE_DIGEST=$(E2E_UPGRADE_DIGEST) E2E_CONTROL_PLANES=$(E2E_CONTROL_PLANES) \
	E2E_KUBERNETES_FROM=$(E2E_KUBERNETES_FROM) E2E_KUBERNETES_TO=$(E2E_KUBERNETES_TO) \
	E2E_PULL_THROUGH=$(E2E_PULL_THROUGH)

.PHONY: test-e2e
test-e2e: ## Run the end-to-end tests against a disposable Talos cluster.
	go test -c -tags e2e -o bin/e2e.test ./test/e2e
	cd test/e2e && $(E2E_SUDO) env $(E2E_ENV) ../../bin/e2e.test -test.v -test.count=1 -test.timeout=$(E2E_TIMEOUT)

# The Talos release the node ends on. The controller upgrades only to a release
# its library knows, so 1.15 builds the same source with the library of 1.15.
E2E_TALOS ?= 1.14
E2E_MACHINERY_1.15 = v1.15.0-rc.0
E2E_MACHINERY = $(E2E_MACHINERY_$(E2E_TALOS))
E2E_MODFILE = $(CURDIR)/bin/e2e/talos-$(E2E_TALOS).mod

.PHONY: test-e2e-standalone
test-e2e-standalone: ## Run oneshot against one Talos VM without Kubernetes. Needs QEMU, not root. E2E_TALOS=1.15 upgrades to 1.15.
ifneq ($(E2E_MACHINERY),)
	mkdir -p $(dir $(E2E_MODFILE))
	cp go.mod $(E2E_MODFILE)
	cp go.sum $(E2E_MODFILE:.mod=.sum)
	go mod edit -require=github.com/siderolabs/talos/pkg/machinery@$(E2E_MACHINERY) $(E2E_MODFILE)
	go mod tidy -modfile=$(E2E_MODFILE)
endif
	$(if $(E2E_MACHINERY),GOFLAGS=-modfile=$(E2E_MODFILE)) E2E_TALOS=$(E2E_TALOS) \
		go test -tags e2e -count=1 -v -timeout=30m ./test/e2e/standalone

.PHONY: test-e2e-clean
test-e2e-clean: ## Remove the clusters, VMs, containers and work directories e2e runs left behind. DRY_RUN=1 lists them.
	sudo env PATH="$$PATH" DRY_RUN=$(DRY_RUN) FORCE=$(FORCE) TMPDIR="$$TMPDIR" hack/e2e-clean.sh

##@ Build

.PHONY: build
build: ## Build bin/controller, bin/compose and bin/oneshot.
	go build -o bin/controller ./cmd/controller
	go build -o bin/compose ./cmd/compose
	go build -o bin/oneshot ./cmd/oneshot

.PHONY: docker-build
docker-build: ## Build the container image, tagged IMG.
	docker build -t $(IMG) .

.PHONY: clean
clean: ## Remove bin/, including the installed tools.
	rm -rf bin/

##@ Tools

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Install controller-gen into bin/tools.
$(CONTROLLER_GEN): | $(LOCALBIN)
	$(call go-install-tool,$@,sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Install golangci-lint into bin/tools.
$(GOLANGCI_LINT): | $(LOCALBIN)
	$(call go-install-tool,$@,github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: setup-envtest
setup-envtest: $(SETUP_ENVTEST) ## Install setup-envtest into bin/tools.
$(SETUP_ENVTEST): | $(LOCALBIN)
	$(call go-install-tool,$@,sigs.k8s.io/controller-runtime/tools/setup-envtest,$(SETUP_ENVTEST_VERSION))

$(LOCALBIN):
	mkdir -p $(LOCALBIN)

# go-install-tool installs package $(2) at version $(3) as the file $(1).
define go-install-tool
GOBIN=$(LOCALBIN) go install $(2)@$(3)
mv $(LOCALBIN)/$(notdir $(2)) $(1)
endef

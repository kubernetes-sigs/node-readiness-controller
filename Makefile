# Copyright The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

.DEFAULT_GOAL:=help

# Force using a specific toolchain version to avoid issues with local installations.
export GOTOOLCHAIN := go1.26.11

#
# Directories.
#
# Full directory of where the Makefile resides
ROOT_DIR:=$(shell dirname $(realpath $(firstword $(MAKEFILE_LIST))))
BIN_DIR := bin
TEST_DIR := test
TOOLS_DIR := hack/tools
TOOLS_BIN_DIR := $(abspath $(TOOLS_DIR)/$(BIN_DIR))
GO_INSTALL := ./scripts/go_install.sh
ARTIFACTS ?= .

export PATH := $(abspath $(TOOLS_BIN_DIR)):$(PATH)

#
# Binaries.
#
KUBECTL ?= kubectl

KIND_VER ?= v0.32.0
KIND_BIN := kind
KIND ?= $(abspath $(TOOLS_BIN_DIR)/$(KIND_BIN)-$(KIND_VER))
KIND_PKG := sigs.k8s.io/kind

KUSTOMIZE_VER := v5.7.0
KUSTOMIZE_BIN := kustomize
KUSTOMIZE := $(abspath $(TOOLS_BIN_DIR)/$(KUSTOMIZE_BIN)-$(KUSTOMIZE_VER))
KUSTOMIZE_PKG := sigs.k8s.io/kustomize/kustomize/v5

SETUP_ENVTEST_VER := release-0.22
SETUP_ENVTEST_BIN := setup-envtest
SETUP_ENVTEST := $(abspath $(TOOLS_BIN_DIR)/$(SETUP_ENVTEST_BIN)-$(SETUP_ENVTEST_VER))
SETUP_ENVTEST_PKG := sigs.k8s.io/controller-runtime/tools/setup-envtest
KUBEBUILDER_ENVTEST_KUBERNETES_VERSION ?= $(shell go list -m -f "{{ .Version }}" k8s.io/api | awk -F'[v.]' '{printf "1.%d", $$3}')

GOLANGCI_LINT_BIN := golangci-lint
GOLANGCI_LINT_VER ?= v2.12.1
GOLANGCI_LINT := $(abspath $(TOOLS_BIN_DIR)/$(GOLANGCI_LINT_BIN)-$(GOLANGCI_LINT_VER))
GOLANGCI_LINT_PKG := github.com/golangci/golangci-lint/v2/cmd/golangci-lint

GOLANGCI_LINT_KAL_BIN := golangci-lint-kube-api-linter
GOLANGCI_LINT_KAL_VER := $(shell cat ./hack/tools/.custom-gcl.yaml | grep version: | sed 's/version: //')
GOLANGCI_LINT_KAL := $(abspath $(TOOLS_BIN_DIR)/$(GOLANGCI_LINT_KAL_BIN))

CONTROLLER_GEN_VER := v0.19.0
CONTROLLER_GEN_BIN := controller-gen
CONTROLLER_GEN := $(abspath $(TOOLS_BIN_DIR)/$(CONTROLLER_GEN_BIN)-$(CONTROLLER_GEN_VER))
CONTROLLER_GEN_PKG := sigs.k8s.io/controller-tools/cmd/controller-gen

GOVULNCHECK_VER := v1.7.0
GOVULNCHECK_BIN := govulncheck
GOVULNCHECK := $(abspath $(TOOLS_BIN_DIR)/$(GOVULNCHECK_BIN)-$(GOVULNCHECK_VER))
GOVULNCHECK_PKG := golang.org/x/vuln/cmd/govulncheck
# Soft heap limit for govulncheck. The periodic prow job runs with a 4Gi
# memory limit and the scan peaks above that without it.
GOVULNCHECK_MEMLIMIT ?= 3GiB

# Image URL to use all building/pushing image targets
IMG_PREFIX ?= controller
IMG_TAG ?= latest

# OCI registry to publish the Helm chart to
HELM_IMAGE ?= registry.k8s.io/node-readiness-controller/charts
# Version metadata embedded into the binary via -ldflags.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo unknown)
GIT_COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -X sigs.k8s.io/node-readiness-controller/internal/info.version=$(VERSION) -X sigs.k8s.io/node-readiness-controller/internal/info.gitCommit=$(GIT_COMMIT)

# Kind cluster name for loading images
KIND_CLUSTER ?= nrr-test

# ENABLE_METRICS: If set to true, includes Prometheus Service and ServiceMonitor resources.
ENABLE_METRICS ?= false
# ENABLE_TLS: If set to true (and ENABLE_METRICS is true), configures metrics to use HTTPS with CertManager.
ENABLE_TLS ?= false
# ENABLE_WEBHOOK: If set to true, includes validating webhook. Requires ENABLE_TLS=true.
ENABLE_WEBHOOK ?= false

# Default value for ignore-not-found flag in undeploy target
ignore-not-found ?= true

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

## --------------------------------------
## General
## --------------------------------------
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

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

## --------------------------------------
## Generate / Manifests
## --------------------------------------

##@ generate

.PHONY: manifests
manifests: $(CONTROLLER_GEN) ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: $(CONTROLLER_GEN) ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate/boilerplate.go.txt" paths="./..."

## --------------------------------------
## Lint / Verify
## --------------------------------------

##@ lint and verify:

.PHONY: lint
lint: $(GOLANGCI_LINT) $(GOLANGCI_LINT_KAL) ## Run golangci-lint linter
	$(GOLANGCI_LINT) run -v $(GOLANGCI_LINT_EXTRA_ARGS)
	$(GOLANGCI_LINT_KAL) run -v --config $(ROOT_DIR)/.golangci-kal.yml $(GOLANGCI_LINT_EXTRA_ARGS)

.PHONY: lint-fix
lint-fix: $(GOLANGCI_LINT) ## Run golangci-lint linter and perform fixes
	GOLANGCI_LINT_EXTRA_ARGS=--fix $(MAKE) lint

.PHONY: lint-api
lint-api: $(GOLANGCI_LINT_KAL)
	$(GOLANGCI_LINT_KAL) run -v --config $(ROOT_DIR)/.golangci-kal.yml $(GOLANGCI_LINT_EXTRA_ARGS)

.PHONY: lint-api-fix
lint-api-fix: $(GOLANGCI_LINT_KAL)
	GOLANGCI_LINT_EXTRA_ARGS=--fix $(MAKE) lint-api

.PHONY: lint-config
lint-config: $(GOLANGCI_LINT) ## Verify golangci-lint linter configuration
	$(GOLANGCI_LINT) config verify

.PHONY: verify-govulncheck
verify-govulncheck: $(GOVULNCHECK) ## Run govulncheck verification
	GOMEMLIMIT=$(GOVULNCHECK_MEMLIMIT) $(GOVULNCHECK) -C $(ROOT_DIR) -show verbose ./...

.PHONY: verify
verify: ## Run all verification scripts.
	 ./hack/verify-all.sh

## --------------------------------------
## Build
## --------------------------------------

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -ldflags "$(LDFLAGS)" -o bin/manager cmd/main.go

.PHONY: build-daemon
build-daemon: fmt vet ## Build node-readiness-daemon binary.
	go build -ldflags "$(LDFLAGS)" -o bin/node-readiness-daemon ./cmd/node-readiness-daemon/

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64 or podman build --platform linux/arm64).
# However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build container image with Docker.
	DOCKER_BUILDKIT=1 docker build --build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) -t ${IMG_PREFIX}:${IMG_TAG} .

.PHONY: podman-build
podman-build: ## Build container image with Podman.
	podman build --build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) -t localhost/${IMG_PREFIX}:${IMG_TAG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG_PREFIX}:${IMG_TAG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG_PREFIX=myregistry/mypoperator IMG_TAG=0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via ${IMG_PREFIX}:${IMG_TAG} then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	- $(CONTAINER_TOOL) buildx create --name nrrcontroller-builder
	$(CONTAINER_TOOL) buildx use nrrcontroller-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --tag ${IMG_PREFIX}:${IMG_TAG} .
	- $(CONTAINER_TOOL) buildx rm nrrcontroller-builder

.PHONY: kind-load
kind-load: $(KIND) ## Load the built image into kind cluster
ifeq ($(CONTAINER_TOOL),podman)
	@echo "Loading Podman image into kind cluster: $(KIND_CLUSTER)"
	@echo "Saving image to temporary tar archive..."
	@$(CONTAINER_TOOL) save -o /tmp/controller-image.tar localhost/$(IMG_PREFIX):$(IMG_TAG)
	@echo "Loading tar archive into kind cluster..."
	@$(KIND) load image-archive /tmp/controller-image.tar --name $(KIND_CLUSTER)
	@echo "Cleaning up temporary tar archive..."
	@rm /tmp/controller-image.tar
	@echo "Image loaded successfully!"
else
	@echo "Loading Docker image into kind cluster: $(KIND_CLUSTER)"
	@$(KIND) load docker-image $(IMG_PREFIX):$(IMG_TAG) --name $(KIND_CLUSTER)
endif

.PHONY: docker-build-reporter
docker-build-reporter: ## Build reporter container image with Docker.
	DOCKER_BUILDKIT=1 docker build --build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) -f Dockerfile.reporter -t ${IMG_PREFIX}:${IMG_TAG} .

.PHONY: podman-build-reporter
podman-build-reporter: ## Build reporter container image with Podman.
	podman build --build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) -f Dockerfile.reporter -t ${IMG_PREFIX}:${IMG_TAG} .

.PHONY: docker-push-reporter
docker-push-reporter: ## Push docker image with the reporter.
	$(CONTAINER_TOOL) push ${IMG_PREFIX}:${IMG_TAG}

.PHONY: docker-buildx-reporter
docker-buildx-reporter: ## Build and push docker image for the reporter for cross-platform support
	- $(CONTAINER_TOOL) buildx create --name reporter-builder
	$(CONTAINER_TOOL) buildx use reporter-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --tag ${IMG_PREFIX}:${IMG_TAG} -f Dockerfile.reporter .
	- $(CONTAINER_TOOL) buildx rm reporter-builder

.PHONY: docker-build-daemon
docker-build-daemon: ## Build node-readiness-daemon container image with Docker.
	DOCKER_BUILDKIT=1 docker build --build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) -f Dockerfile.daemon -t ${IMG_PREFIX}:${IMG_TAG} .

.PHONY: podman-build-daemon
podman-build-daemon: ## Build node-readiness-daemon container image with Podman.
	podman build --build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) -f Dockerfile.daemon -t ${IMG_PREFIX}:${IMG_TAG} .

.PHONY: docker-push-daemon
docker-push-daemon: ## Push docker image with node-readiness-daemon.
	$(CONTAINER_TOOL) push ${IMG_PREFIX}:${IMG_TAG}

.PHONY: docker-buildx-daemon
docker-buildx-daemon: ## Build and push docker image for node-readiness-daemon for cross-platform support
	- $(CONTAINER_TOOL) buildx create --name daemon-builder
	$(CONTAINER_TOOL) buildx use daemon-builder
	status=0; \
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --tag ${IMG_PREFIX}:${IMG_TAG} -f Dockerfile.daemon . || status=$$?; \
	$(CONTAINER_TOOL) buildx rm daemon-builder || true; \
	exit $$status

.PHONY: build-installer
build-installer: build-manifests-temp ## Generate CRDs and deployment manifests for release.
	mkdir -p dist
	# Generate CRDs only
	$(KUSTOMIZE) build config/crd > dist/crds.yaml
	@echo "Generated dist/crds.yaml"
	# Generate standard installation (core controller only) manifest without CRDs
	cp $(BUILD_DIR)/manifests.yaml dist/install.yaml
	@echo "Generated dist/install.yaml with image ${IMG_PREFIX}:${IMG_TAG}"
	# Generate full installation (with features: Metrics, TLS, webhook) manifest
	$(MAKE) build-manifests-temp ENABLE_METRICS=true ENABLE_TLS=true ENABLE_WEBHOOK=true
	cp $(BUILD_DIR)/manifests.yaml dist/install-full.yaml
	@echo "Generated dist/install-full.yaml (Features: Metrics, TLS, Webhook - Requires cert-manager)"
	@echo "Check https://node-readiness-controller.sigs.k8s.io/user-guide/installation.html for installation instructions."

## --------------------------------------
## Deployment
## --------------------------------------

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

# Temporary directory for building manifests
BUILD_DIR := $(ROOT_DIR)/bin/build

# Build manifests in a temp directory to keep source config clean.
# Features are enabled by adding Kustomize Components.
.PHONY: build-manifests-temp
build-manifests-temp: manifests $(KUSTOMIZE)
	@mkdir -p $(BUILD_DIR)
	@rm -rf $(BUILD_DIR)/config
	@cp -r config $(BUILD_DIR)/
	@cd $(BUILD_DIR)/config/manager && $(KUSTOMIZE) edit set image controller=${IMG_PREFIX}:${IMG_TAG}
	@# TLS: Add certmanager component for certificates
	@if [ "$(ENABLE_TLS)" = "true" ]; then \
		cd $(BUILD_DIR)/config/default && $(KUSTOMIZE) edit add component ../certmanager; \
	fi
	@# Webhook: Requires TLS for certificates
	@if [ "$(ENABLE_WEBHOOK)" = "true" ]; then \
		if [ "$(ENABLE_TLS)" != "true" ]; then \
			echo "ERROR: ENABLE_WEBHOOK=true requires ENABLE_TLS=true"; exit 1; \
		fi; \
		cd $(BUILD_DIR)/config/default && $(KUSTOMIZE) edit add component ../webhook; \
	fi
	@# Metrics: Add prometheus, with TLS config if enabled
	@if [ "$(ENABLE_METRICS)" = "true" ]; then \
		cd $(BUILD_DIR)/config/default && $(KUSTOMIZE) edit add component ../prometheus; \
		if [ "$(ENABLE_TLS)" = "true" ]; then \
			cd $(BUILD_DIR)/config/default && $(KUSTOMIZE) edit add component ../prometheus/tls; \
		else \
			cd $(BUILD_DIR)/config/prometheus && $(KUSTOMIZE) edit add patch --path manager_prometheus_metrics.yaml --kind Deployment --name controller-manager; \
		fi; \
	fi
	@$(KUSTOMIZE) build $(BUILD_DIR)/config/default > $(BUILD_DIR)/manifests.yaml
	@rm -rf $(BUILD_DIR)/config


.PHONY: install
install: manifests $(KUSTOMIZE) ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( $(KUSTOMIZE) build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | $(KUBECTL) apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests $(KUSTOMIZE) ## Uninstall CRDs from the K8s cluster and wait for full deletion. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@set -euo pipefail; \
	out="$$( $(KUSTOMIZE) build config/crd 2>/dev/null || true )"; \
	if [ -z "$$out" ]; then echo "No CRDs to delete; skipping."; exit 0; fi; \
	echo "$$out" | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -; \
	echo "$$out" | $(KUBECTL) wait --for=delete --timeout=180s -f -

.PHONY: deploy
deploy: build-manifests-temp ## Deploy controller to the K8s cluster. Use ENABLE_METRICS=true and ENABLE_TLS=true to enable features.
	$(KUBECTL) apply -f $(BUILD_DIR)/manifests.yaml

.PHONY: undeploy
undeploy: build-manifests-temp ## Undeploy controller from the K8s cluster. Use ENABLE_METRICS=true and ENABLE_TLS=true if they were enabled during deploy.
	$(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f $(BUILD_DIR)/manifests.yaml

.PHONY: deploy-with-metrics
deploy-with-metrics: ENABLE_METRICS=true
deploy-with-metrics: deploy ## Deploy with metrics (HTTP).

.PHONY: undeploy-with-metrics
undeploy-with-metrics: ENABLE_METRICS=true
undeploy-with-metrics: undeploy ## Undeploy with metrics.

.PHONY: deploy-with-metrics-and-tls
deploy-with-metrics-and-tls: ENABLE_METRICS=true
deploy-with-metrics-and-tls: ENABLE_TLS=true
deploy-with-metrics-and-tls: deploy ## Deploy with metrics and TLS.

.PHONY: undeploy-with-metrics-and-tls
undeploy-with-metrics-and-tls: ENABLE_METRICS=true
undeploy-with-metrics-and-tls: ENABLE_TLS=true
undeploy-with-metrics-and-tls: undeploy ## Undeploy with metrics and TLS.

.PHONY: deploy-with-tls
deploy-with-tls: ENABLE_TLS=true
deploy-with-tls: deploy ## Deploy with TLS (cert-manager).

.PHONY: undeploy-with-tls
undeploy-with-tls: ENABLE_TLS=true
undeploy-with-tls: undeploy ## Undeploy with TLS.

.PHONY: deploy-with-webhook
deploy-with-webhook: ENABLE_TLS=true
deploy-with-webhook: ENABLE_WEBHOOK=true
deploy-with-webhook: deploy ## Deploy with webhook (includes TLS).

.PHONY: undeploy-with-webhook
undeploy-with-webhook: ENABLE_TLS=true
undeploy-with-webhook: ENABLE_WEBHOOK=true
undeploy-with-webhook: undeploy ## Undeploy with webhook.

# Deploy with all features: metrics, TLS, webhook.
.PHONY: deploy-full
deploy-full: ENABLE_METRICS=true
deploy-full: ENABLE_TLS=true
deploy-full: ENABLE_WEBHOOK=true
deploy-full: deploy ## Deploy with all features: metrics, TLS, webhook.

.PHONY: undeploy-full
undeploy-full: ENABLE_METRICS=true
undeploy-full: ENABLE_TLS=true
undeploy-full: ENABLE_WEBHOOK=true
undeploy-full: undeploy ## Undeploy with all features.

## --------------------------------------
## Testing
## --------------------------------------

##@ test:

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(KUBEBUILDER_ASSETS)" go test $$(go list ./... | grep -v /e2e) -coverprofile $(ARTIFACTS)/cover.out

.PHONY: test-e2e-kind
test-e2e-kind: $(KIND) manifests generate fmt vet ## Run e2e tests on a Kind cluster with artifact collection and log export.
	E2E_KIND_VERSION=$(E2E_KIND_VERSION) KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) \
	USE_EXISTING_CLUSTER=$(USE_EXISTING_CLUSTER) ARTIFACTS=$(ARTIFACTS) \
	./hack/e2e-test.sh

KUBEBUILDER_ASSETS ?= $(shell $(SETUP_ENVTEST) use --use-env -p path $(KUBEBUILDER_ENVTEST_KUBERNETES_VERSION))

.PHONY: setup-envtest
setup-envtest: $(SETUP_ENVTEST) ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(KUBEBUILDER_ENVTEST_KUBERNETES_VERSION)..."
	@echo KUBEBUILDER_ASSETS=$(KUBEBUILDER_ASSETS)

## --------------------------------------
## Scale Testing
## --------------------------------------

##@ scale:

.PHONY: test-scale
test-scale: manifests generate ## Run the scale performance tests. See test/scale/README.md for more information.
	go test -tags=scale -v ./test/scale/... -ginkgo.v -count=1

## --------------------------------------
## Hack / Tools
## --------------------------------------

##@ hack/tools:

.PHONY: $(KUSTOMIZE_BIN)
$(KUSTOMIZE_BIN): $(KUSTOMIZE) ## Build a local copy of kustomize.

.PHONY: $(CONTROLLER_GEN_BIN)
$(CONTROLLER_GEN_BIN): $(CONTROLLER_GEN) ## Build a local copy of controller-gen.

.PHONY: $(SETUP_ENVTEST_BIN)
$(SETUP_ENVTEST_BIN): $(SETUP_ENVTEST) ## Build a local copy of setup-envtest.

.PHONY: $(GOLANGCI_LINT_BIN)
$(GOLANGCI_LINT_BIN): $(GOLANGCI_LINT) ## Build a local copy of golangci-lint.

.PHONY: $(KIND_BIN)
$(KIND_BIN): $(KIND) ## Build a local copy of kind.

.PHONY: $(GOVULNCHECK_BIN)
$(GOVULNCHECK_BIN): $(GOVULNCHECK) ## Build a local copy of govulncheck.

$(KUSTOMIZE): # Build kustomize from tools folder.
	CGO_ENABLED=0 GOBIN=$(TOOLS_BIN_DIR) $(GO_INSTALL) $(KUSTOMIZE_PKG) $(KUSTOMIZE_BIN) $(KUSTOMIZE_VER)

$(CONTROLLER_GEN): # Build controller-gen from tools folder.
	GOBIN=$(TOOLS_BIN_DIR) $(GO_INSTALL) $(CONTROLLER_GEN_PKG) $(CONTROLLER_GEN_BIN) $(CONTROLLER_GEN_VER)

$(SETUP_ENVTEST): # Build setup-envtest from tools folder.
	GOBIN=$(TOOLS_BIN_DIR) $(GO_INSTALL) $(SETUP_ENVTEST_PKG) $(SETUP_ENVTEST_BIN) $(SETUP_ENVTEST_VER)

$(GOLANGCI_LINT): # Build golangci-lint from tools folder.
	GOBIN=$(TOOLS_BIN_DIR) $(GO_INSTALL) $(GOLANGCI_LINT_PKG) $(GOLANGCI_LINT_BIN) $(GOLANGCI_LINT_VER)

$(GOLANGCI_LINT_KAL): $(GOLANGCI_LINT) # Build golangci-lint-kal from custom configuration.
	cd $(TOOLS_DIR); $(GOLANGCI_LINT) custom

$(GOVULNCHECK): # Build govulncheck from tools folder.
	GOBIN=$(TOOLS_BIN_DIR) $(GO_INSTALL) $(GOVULNCHECK_PKG) $(GOVULNCHECK_BIN) $(GOVULNCHECK_VER)

$(KIND): # Build kind from tools folder.
	GOBIN=$(TOOLS_BIN_DIR) $(GO_INSTALL) $(KIND_PKG) $(KIND_BIN) $(KIND_VER)


## --------------------------------------
## Documentation
## --------------------------------------

##@ docs

MDBOOK_VERSION ?= 0.5.2
GO_VERSION ?= 1.26.11
MDBOOK_SCRIPT := $(ROOT_DIR)/docs/book/install-and-build-mdbook.sh


.PHONY: docs
docs: ## Build the mdBook locally using the same script Netlify uses.
	GO_VERSION=$(GO_VERSION) MDBOOK_VERSION=$(MDBOOK_VERSION) $(MDBOOK_SCRIPT)

.PHONY: docs-serve
docs-serve: ## Serve mdBook locally.
	GO_VERSION=$(GO_VERSION) MDBOOK_VERSION=$(MDBOOK_VERSION) $(MDBOOK_SCRIPT) serve docs/book --open

# generate CRD spec doc
.PHONY: crd-ref-docs
crd-ref-docs:
	crd-ref-docs \
		--source-path=${PWD}/api/v1alpha1/ \
		--config=crd-ref-docs.yaml \
		--renderer=markdown \
		--output-path=${PWD}/docs/book/src/reference/api-spec.md

# helm

HELM ?= go run helm.sh/helm/v3/cmd/helm@v3.15.1
# Defaults to the VERSION file so build-helm produces a correctly stamped chart
# outside the release pipeline. scripts/build-and-publish.sh overrides it from the
# image tag being published.
RELEASE_VERSION ?= $(shell cat $(ROOT_DIR)/VERSION)
CHART_VERSION ?= $(shell echo "$(RELEASE_VERSION)" | sed 's/^v//')

lint-chart:
	$(HELM) lint ./charts/node-readiness-controller

build-helm: ## Package Helm chart with dynamic version and appVersion
	mkdir -p ./bin/chart
	$(HELM) package ./charts/node-readiness-controller \
		--version "$(CHART_VERSION)" \
		--app-version "$(RELEASE_VERSION)" \
		--dependency-update \
		--destination ./bin/chart

publish-helm: ## Publish the packaged Helm chart to an OCI registry
	$(HELM) push ./bin/chart/node-readiness-controller-$(CHART_VERSION).tgz oci://$(HELM_IMAGE)

kind-multi-node:
	kind create cluster --name $(KIND_CLUSTER) --config ./config/testing/kind/kind-3node-config.yaml --wait 2m

ct-helm:
	./hack/verify-chart.sh

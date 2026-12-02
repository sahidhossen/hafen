# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# MOCK_IMG is the image for the mock model server used in tests.
MOCK_IMG ?= hafen-mock:dev
# ROUTER_IMG is the image for the shared OpenAI-compatible router.
ROUTER_IMG ?= hafen-router:dev
# LOADTEST_IMG is the image for the load tester the e2e tests run in cluster.
LOADTEST_IMG ?= hafen-loadtest:dev
# YEAR is the copyright year in generated file headers. It is fixed so
# regenerating code in a later year does not change existing files.
YEAR ?= 2026

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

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
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases
	@$(MAKE) --no-print-directory helm-sync

# HELM_RBAC_FILES are the roles in config/rbac whose rules the chart reads, so
# both installs grant the same permissions.
HELM_RBAC_FILES = role.yaml leader_election_role.yaml metrics_auth_role.yaml metrics_reader_role.yaml \
	router_role.yaml modeldeployment_admin_role.yaml modeldeployment_editor_role.yaml modeldeployment_viewer_role.yaml

.PHONY: helm-sync
helm-sync: ## Copy the CRDs and RBAC rules from config/ into charts/hafen. make manifests runs it.
	rm -f charts/hafen/crds/*.yaml charts/hafen/files/rbac/*.yaml
	mkdir -p charts/hafen/crds charts/hafen/files/rbac
	cp config/crd/bases/*.yaml charts/hafen/crds/
	cp $(addprefix config/rbac/,$(HELM_RBAC_FILES)) charts/hafen/files/rbac/

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test ./... -coverprofile cover.out

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: bench-lint
bench-lint: ## Check the benchmark scripts with shellcheck (set SHELLCHECK if it is not on PATH).
	"$(SHELLCHECK)" -x bench/gpu/*.sh bench/sim/*.sh

.PHONY: bench-sim
bench-sim: kind ## Run the simulated benchmark (Hafen vs a CPU HPA, mock runtime) on its own kind cluster, about 30 minutes.
	KIND="$(KIND)" KIND_NODE_IMAGE="$(KIND_NODE_IMAGE)" bench/sim/run.sh

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

.PHONY: docs-crd
docs-crd: crd-ref-docs ## Generate the CRD reference in docs/crd-reference.md.
	"$(CRD_REF_DOCS)" --source-path=./api --config=hack/crd-ref-docs.yaml --renderer=markdown --output-path=docs/crd-reference.md

.PHONY: tidy
tidy: ## Run go mod tidy.
	go mod tidy

.PHONY: verify
verify: manifests generate docs-crd fmt tidy ## Fail if generated code, manifests, formatting or go.mod are out of date.
	@if [ -n "$$(git status --porcelain)" ]; then git status --short; echo "Run 'make manifests generate docs-crd fmt tidy' and commit the result."; exit 1; fi

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager ./cmd/operator

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/operator

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-build-mock
docker-build-mock: ## Build docker image with the mock model server.
	$(CONTAINER_TOOL) build -f runtimes/mock/Dockerfile -t ${MOCK_IMG} .

.PHONY: docker-build-router
docker-build-router: ## Build docker image with the router.
	$(CONTAINER_TOOL) build -f cmd/router/Dockerfile -t ${ROUTER_IMG} .

.PHONY: docker-build-loadtest
docker-build-loadtest: ## Build docker image with the load tester.
	$(CONTAINER_TOOL) build -f cmd/loadtest/Dockerfile -t ${LOADTEST_IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name hafen-builder
	$(CONTAINER_TOOL) buildx use hafen-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm hafen-builder
	rm Dockerfile.cross

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	cd config/router && "$(KUSTOMIZE)" edit set image router=${ROUTER_IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

# DEPLOY_CONFIG is the kustomize directory make deploy applies, relative to
# the repository root. make e2e sets it to the e2e overlay.
DEPLOY_CONFIG ?= config/default

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster in ~/.kube/config. IMG must be pullable by the cluster; for kind use make dev.
	@# An overlay in bin/ sets the image, so deploying leaves config/ unchanged.
	mkdir -p bin/deploy
	printf 'resources:\n- ../../$(DEPLOY_CONFIG)\n' > bin/deploy/kustomization.yaml
	cd bin/deploy && "$(KUSTOMIZE)" edit set image controller=$(IMG) router=$(ROUTER_IMG)
	"$(KUSTOMIZE)" build bin/deploy | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Local cluster

KIND_CLUSTER ?= hafen
# KIND_NODE_IMAGE pins the Kubernetes version of the local cluster. The digest
# matches the image published with KIND_VERSION.
KIND_NODE_IMAGE ?= kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5

.PHONY: kind-up
kind-up: kind ## Create the kind cluster if it does not exist.
	@if "$(KIND)" get clusters | grep -qx "$(KIND_CLUSTER)"; then \
		echo "kind cluster $(KIND_CLUSTER) already exists"; \
		"$(KIND)" export kubeconfig --name "$(KIND_CLUSTER)"; \
	else \
		"$(KIND)" create cluster --name "$(KIND_CLUSTER)" --image "$(KIND_NODE_IMAGE)" --wait 120s; \
	fi

.PHONY: kind-down
kind-down: kind ## Delete the kind cluster.
	"$(KIND)" delete cluster --name "$(KIND_CLUSTER)"

# KIND_IMG is the operator image tag the kind targets build and load. It
# replaces IMG there, since a kind node would try to pull the default
# controller:latest from a registry.
KIND_IMG ?= hafen-operator:dev
kind-load dev: IMG = $(KIND_IMG)

.PHONY: kind-load
kind-load: kind docker-build docker-build-mock docker-build-router docker-build-loadtest ## Build the operator, mock, router and load tester images and load them into the kind cluster.
	"$(KIND)" load docker-image --name "$(KIND_CLUSTER)" "$(IMG)" "$(MOCK_IMG)" "$(ROUTER_IMG)" "$(LOADTEST_IMG)"

.PHONY: dev
dev: kind-up kind-load deploy ## Entry point for kind: create the cluster, build and load images, deploy the operator and router.
	"$(KUBECTL)" -n hafen-system rollout restart deployment/hafen-controller-manager
	"$(KUBECTL)" -n hafen-system rollout status deployment/hafen-controller-manager --timeout 120s
	"$(KUBECTL)" -n hafen-system rollout restart deployment/hafen-router
	"$(KUBECTL)" -n hafen-system rollout status deployment/hafen-router --timeout 120s

##@ End-to-end tests

# E2E_CLUSTER is the kind cluster make e2e creates and deletes. It is separate
# from the dev cluster so a test run never touches local work.
E2E_CLUSTER ?= hafen-e2e
# E2E_KUBECONFIG keeps the test cluster out of the user's kubeconfig.
E2E_KUBECONFIG ?= $(LOCALBIN)/e2e.kubeconfig
# E2E_KEEP keeps the cluster after make e2e, for debugging. Any non-empty value
# keeps it.
E2E_KEEP ?=

.PHONY: e2e
e2e: kind chainsaw kustomize ## Run the e2e tests on a fresh kind cluster, then delete it unless E2E_KEEP is set.
	@# One shell runs the whole flow so the trap deletes the cluster on
	@# failure, Ctrl-C and SIGTERM alike. The delete is retried once because
	@# the Docker daemon can fail to stop a node container on the first try.
	@cleanup() { \
		rc=$$?; \
		if [ -n "$(E2E_KEEP)" ]; then \
			echo "Kept kind cluster $(E2E_CLUSTER). Use it with: export KUBECONFIG=$(E2E_KUBECONFIG)"; \
		else \
			"$(KIND)" delete cluster --name "$(E2E_CLUSTER)" --kubeconfig "$(E2E_KUBECONFIG)" || \
				"$(KIND)" delete cluster --name "$(E2E_CLUSTER)" --kubeconfig "$(E2E_KUBECONFIG)"; \
		fi; \
		exit $$rc; \
	}; \
	trap cleanup EXIT; \
	trap 'exit 130' INT TERM; \
	"$(KIND)" delete cluster --name "$(E2E_CLUSTER)" --kubeconfig "$(E2E_KUBECONFIG)"; \
	KUBECONFIG="$(E2E_KUBECONFIG)" $(MAKE) --no-print-directory kind-up kind-load deploy e2e-run \
		KIND_CLUSTER="$(E2E_CLUSTER)" IMG="$(KIND_IMG)" DEPLOY_CONFIG=test/e2e/config

# E2E_CURL_IMAGE sends requests from inside the cluster in the e2e tests.
E2E_CURL_IMAGE ?= curlimages/curl:8.17.0@sha256:935d9100e9ba842cdb060de42472c7ca90cfe9a7c96e4dacb55e79e560b3ff40
# E2E_CURL_LOCAL_IMAGE is the name E2E_CURL_IMAGE is loaded under. The tests
# run it with imagePullPolicy Never, so nodes never pull it from Docker Hub.
E2E_CURL_LOCAL_IMAGE ?= hafen-e2e-curl:8.17.0

# E2E_MOCK_QUEUE_IMG is the queueing variant of MOCK_IMG the scaling tests run.
E2E_MOCK_QUEUE_IMG ?= hafen-mock-queue:dev
# E2E_MOCK_FAULTY_IMG is the variant of MOCK_IMG the canary tests run. It
# fails and slows down only the model revision v2-bad.
E2E_MOCK_FAULTY_IMG ?= hafen-mock-faulty:dev

.PHONY: e2e-load-images
e2e-load-images: kind ## Build and load the images the e2e tests use into the kind cluster.
	@# kind load cannot import a pulled multi-platform image, so build a
	@# single-platform copy of the pinned image under a local name.
	echo "FROM $(E2E_CURL_IMAGE)" | $(CONTAINER_TOOL) build -t "$(E2E_CURL_LOCAL_IMAGE)" -
	@# A ModelDeployment cannot set the mock's environment, so the scaling
	@# tests get a variant with the settings baked in: one request generates
	@# at a time and takes a second for 20 tokens, so extra requests queue.
	printf 'FROM %s\nENV MOCK_MAX_CONCURRENCY=1 MOCK_TOKENS_PER_SECOND=20\n' "$(MOCK_IMG)" | \
		$(CONTAINER_TOOL) build -t "$(E2E_MOCK_QUEUE_IMG)" -
	@# Stable and canary share the engine image, so the canary tests get a
	@# variant that fails half the requests and waits a second for the first
	@# token, but only when it serves revision v2-bad.
	printf 'FROM %s\nENV MOCK_FAULT_REVISION=v2-bad MOCK_ERROR_RATE=0.5 MOCK_TTFT=1s\n' "$(MOCK_IMG)" | \
		$(CONTAINER_TOOL) build -t "$(E2E_MOCK_FAULTY_IMG)" -
	"$(KIND)" load docker-image --name "$(KIND_CLUSTER)" "$(E2E_CURL_LOCAL_IMAGE)" "$(E2E_MOCK_QUEUE_IMG)" "$(E2E_MOCK_FAULTY_IMG)"

.PHONY: e2e-run
e2e-run: chainsaw e2e-load-images ## Run the e2e tests against the kind cluster KIND_CLUSTER in the current kubeconfig, with the operator deployed.
	"$(KUBECTL)" -n hafen-system rollout status deployment/hafen-controller-manager --timeout 120s
	CURL_IMAGE="$(E2E_CURL_LOCAL_IMAGE)" "$(CHAINSAW)" test --no-color --config test/e2e/.chainsaw.yaml test/e2e

# E2E_REAL_CLUSTER is the kind cluster make e2e-real creates and deletes.
E2E_REAL_CLUSTER ?= hafen-e2e-real
E2E_REAL_KUBECONFIG ?= $(LOCALBIN)/e2e-real.kubeconfig

.PHONY: e2e-real
e2e-real: kind chainsaw kustomize ## Run the real vLLM CPU and TEI tests in test/e2e-real on a fresh kind cluster. Local only; downloads images and models.
	@# Same flow as make e2e. config/default keeps the weight downloader on,
	@# so the test downloads the model for real.
	@cleanup() { \
		rc=$$?; \
		if [ -n "$(E2E_KEEP)" ]; then \
			echo "Kept kind cluster $(E2E_REAL_CLUSTER). Use it with: export KUBECONFIG=$(E2E_REAL_KUBECONFIG)"; \
		else \
			"$(KIND)" delete cluster --name "$(E2E_REAL_CLUSTER)" --kubeconfig "$(E2E_REAL_KUBECONFIG)" || \
				"$(KIND)" delete cluster --name "$(E2E_REAL_CLUSTER)" --kubeconfig "$(E2E_REAL_KUBECONFIG)"; \
		fi; \
		exit $$rc; \
	}; \
	trap cleanup EXIT; \
	trap 'exit 130' INT TERM; \
	"$(KIND)" delete cluster --name "$(E2E_REAL_CLUSTER)" --kubeconfig "$(E2E_REAL_KUBECONFIG)"; \
	KUBECONFIG="$(E2E_REAL_KUBECONFIG)" $(MAKE) --no-print-directory kind-up e2e-real-load deploy e2e-real-run \
		KIND_CLUSTER="$(E2E_REAL_CLUSTER)" IMG="$(KIND_IMG)" DEPLOY_CONFIG=config/default

.PHONY: e2e-real-load
e2e-real-load: kind docker-build docker-build-router ## Build and load the operator, router and curl images make e2e-real needs into the kind cluster.
	echo "FROM $(E2E_CURL_IMAGE)" | $(CONTAINER_TOOL) build -t "$(E2E_CURL_LOCAL_IMAGE)" -
	"$(KIND)" load docker-image --name "$(KIND_CLUSTER)" "$(IMG)" "$(ROUTER_IMG)" "$(E2E_CURL_LOCAL_IMAGE)"

.PHONY: e2e-real-run
e2e-real-run: chainsaw ## Run the tests in test/e2e-real against the kind cluster in the current kubeconfig, with the operator deployed.
	"$(KUBECTL)" -n hafen-system rollout status deployment/hafen-controller-manager --timeout 120s
	"$(KUBECTL)" -n hafen-system rollout status deployment/hafen-router --timeout 120s
	CURL_IMAGE="$(E2E_CURL_LOCAL_IMAGE)" "$(CHAINSAW)" test --no-color --config test/e2e-real/.chainsaw.yaml test/e2e-real

##@ Helm chart

# HELM_TEST_CLUSTER is the kind cluster make helm-test creates and deletes.
HELM_TEST_CLUSTER ?= hafen-helm
HELM_TEST_KUBECONFIG ?= $(LOCALBIN)/helm-test.kubeconfig
HELM_TEST_NAMESPACE ?= hafen-system
# HELM_TEST_MODEL_NAMESPACE holds the mock ModelDeployment, apart from the
# operator, to check the chart works across namespaces.
HELM_TEST_MODEL_NAMESPACE ?= hafen-helm-test

.PHONY: helm-lint
helm-lint: helm ## Lint the chart with the default values and the kind test values.
	"$(HELM)" lint --strict charts/hafen
	"$(HELM)" lint --strict charts/hafen -f test/helm/values-kind.yaml \
		--set serviceMonitor.enabled=true --set networkPolicy.enabled=true \
		--set grafana.dashboard.enabled=true --set grafana.dashboard.namespace=monitoring \
		--set grafana.dashboard.annotations.grafana_folder=Hafen
	@# Names, the router Service and its selector follow the release, so render
	@# a release that is not called hafen in another namespace too.
	"$(HELM)" template foo charts/hafen -n bar > /dev/null

.PHONY: helm-test
helm-test: kind helm helm-lint ## Install the chart on a fresh kind cluster with local images and check a mock model goes Ready, then delete the cluster unless E2E_KEEP is set.
	@# Same cleanup as make e2e: one shell, so the trap always deletes the cluster.
	@cleanup() { \
		rc=$$?; \
		if [ -n "$(E2E_KEEP)" ]; then \
			echo "Kept kind cluster $(HELM_TEST_CLUSTER). Use it with: export KUBECONFIG=$(HELM_TEST_KUBECONFIG)"; \
		else \
			"$(KIND)" delete cluster --name "$(HELM_TEST_CLUSTER)" --kubeconfig "$(HELM_TEST_KUBECONFIG)" || \
				"$(KIND)" delete cluster --name "$(HELM_TEST_CLUSTER)" --kubeconfig "$(HELM_TEST_KUBECONFIG)"; \
		fi; \
		exit $$rc; \
	}; \
	trap cleanup EXIT; \
	trap 'exit 130' INT TERM; \
	"$(KIND)" delete cluster --name "$(HELM_TEST_CLUSTER)" --kubeconfig "$(HELM_TEST_KUBECONFIG)"; \
	KUBECONFIG="$(HELM_TEST_KUBECONFIG)" $(MAKE) --no-print-directory kind-up helm-test-load helm-test-run \
		KIND_CLUSTER="$(HELM_TEST_CLUSTER)" IMG="$(KIND_IMG)"

.PHONY: helm-test-load
helm-test-load: kind docker-build docker-build-router docker-build-mock ## Build and load the images make helm-test needs into the kind cluster.
	echo "FROM $(E2E_CURL_IMAGE)" | $(CONTAINER_TOOL) build -t "$(E2E_CURL_LOCAL_IMAGE)" -
	"$(KIND)" load docker-image --name "$(KIND_CLUSTER)" "$(IMG)" "$(ROUTER_IMG)" "$(MOCK_IMG)" "$(E2E_CURL_LOCAL_IMAGE)"

# image-repo and image-tag split an image reference like hafen-router:dev.
image-repo = $(firstword $(subst :, ,$(1)))
image-tag = $(lastword $(subst :, ,$(1)))

.PHONY: helm-test-run
helm-test-run: helm ## Install the chart into the cluster in the current kubeconfig and check the mock sample goes Ready and answers through the router.
	"$(HELM)" upgrade --install hafen charts/hafen --namespace "$(HELM_TEST_NAMESPACE)" --create-namespace \
		-f test/helm/values-kind.yaml \
		--set operator.image.repository="$(call image-repo,$(IMG))" --set operator.image.tag="$(call image-tag,$(IMG))" \
		--set router.image.repository="$(call image-repo,$(ROUTER_IMG))" --set router.image.tag="$(call image-tag,$(ROUTER_IMG))" \
		--wait --timeout 3m
	"$(KUBECTL)" -n "$(HELM_TEST_NAMESPACE)" rollout status deployment/hafen-controller-manager --timeout 120s
	"$(KUBECTL)" -n "$(HELM_TEST_NAMESPACE)" rollout status deployment/hafen-router --timeout 120s
	"$(KUBECTL)" create namespace "$(HELM_TEST_MODEL_NAMESPACE)" --dry-run=client -o yaml | "$(KUBECTL)" apply -f -
	sed 's|image: hafen-mock:dev|image: $(MOCK_IMG)|' config/samples/serving_v1alpha1_modeldeployment_mock.yaml | \
		"$(KUBECTL)" -n "$(HELM_TEST_MODEL_NAMESPACE)" apply -f -
	"$(KUBECTL)" -n "$(HELM_TEST_MODEL_NAMESPACE)" wait modeldeployment/mock --for=condition=Ready --timeout 180s
	@# curl retries refused connections and 5xx answers, which cover the
	@# moment between the model turning Ready and the router seeing it.
	"$(KUBECTL)" -n "$(HELM_TEST_MODEL_NAMESPACE)" delete pod chat-completion --ignore-not-found
	"$(KUBECTL)" -n "$(HELM_TEST_MODEL_NAMESPACE)" run chat-completion --image="$(E2E_CURL_LOCAL_IMAGE)" \
		--image-pull-policy=Never --restart=Never --command -- \
		curl -sS --fail-with-body --max-time 30 --retry 10 --retry-connrefused --retry-all-errors \
		-H 'Content-Type: application/json' \
		-d '{"model":"mock","messages":[{"role":"user","content":"hello"}]}' \
		"http://hafen-router.$(HELM_TEST_NAMESPACE).svc/v1/chat/completions"
	"$(KUBECTL)" -n "$(HELM_TEST_MODEL_NAMESPACE)" wait pod/chat-completion \
		--for=jsonpath='{.status.phase}'=Succeeded --timeout 120s || { \
		"$(KUBECTL)" -n "$(HELM_TEST_MODEL_NAMESPACE)" logs chat-completion; exit 1; }
	"$(KUBECTL)" -n "$(HELM_TEST_MODEL_NAMESPACE)" logs chat-completion | grep -q '"choices"'
	"$(KUBECTL)" -n "$(HELM_TEST_MODEL_NAMESPACE)" delete modeldeployment mock --wait --timeout 120s
	"$(HELM)" uninstall hafen --namespace "$(HELM_TEST_NAMESPACE)" --wait --timeout 2m

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
CRD_REF_DOCS ?= $(LOCALBIN)/crd-ref-docs
CHAINSAW ?= $(LOCALBIN)/chainsaw
KIND ?= $(LOCALBIN)/kind
HELM ?= $(LOCALBIN)/helm
# SHELLCHECK comes from PATH; the GitHub Ubuntu runners ship it.
SHELLCHECK ?= shellcheck

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.22.0

#ENVTEST_VERSION is the controller-runtime version to use for setup-envtest, derived from go.mod
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v")

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.15.0
CRD_REF_DOCS_VERSION ?= v0.3.0
CHAINSAW_VERSION ?= v0.2.15
# KIND_VERSION must match the node image digest in KIND_NODE_IMAGE.
KIND_VERSION ?= v0.33.0
HELM_VERSION ?= v4.3.2
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: crd-ref-docs
crd-ref-docs: $(CRD_REF_DOCS) ## Download crd-ref-docs locally if necessary.
$(CRD_REF_DOCS): $(LOCALBIN)
	$(call go-install-tool,$(CRD_REF_DOCS),github.com/elastic/crd-ref-docs,$(CRD_REF_DOCS_VERSION))

.PHONY: kind
kind: $(KIND) ## Download kind locally if necessary.
$(KIND): $(LOCALBIN)
	$(call go-install-tool,$(KIND),sigs.k8s.io/kind,$(KIND_VERSION))

.PHONY: helm
helm: $(HELM) ## Download helm locally if necessary.
$(HELM): $(LOCALBIN)
	$(call go-install-tool,$(HELM),helm.sh/helm/v4/cmd/helm,$(HELM_VERSION))

.PHONY: chainsaw
chainsaw: $(CHAINSAW) ## Download chainsaw locally if necessary.
$(CHAINSAW): $(LOCALBIN)
	$(call go-install-tool,$(CHAINSAW),github.com/kyverno/chainsaw,$(CHAINSAW_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
	@test -f .custom-gcl.yml && { \
		echo "Building custom golangci-lint with plugins..." && \
		$(GOLANGCI_LINT) custom --destination $(LOCALBIN) --name golangci-lint-custom && \
		mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT); \
	} || true

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef

DOCS_VENV ?= $(LOCALBIN)/docs-venv

$(DOCS_VENV)/.installed: requirements-docs.txt
	python3 -m venv "$(DOCS_VENV)"
	"$(DOCS_VENV)/bin/pip" install --quiet -r requirements-docs.txt
	@touch "$@"

.PHONY: docs-serve
docs-serve: $(DOCS_VENV)/.installed ## Serve the documentation site at http://127.0.0.1:8000/hafen/.
	"$(DOCS_VENV)/bin/mkdocs" serve

.PHONY: docs-build
docs-build: $(DOCS_VENV)/.installed ## Build the documentation site into site/ and fail on any warning.
	"$(DOCS_VENV)/bin/mkdocs" build --strict

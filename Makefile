UNAME_S := $(shell uname -s)
UNAME_M := $(shell uname -m)
KUBECTL_ARCH := $(if $(filter arm64 aarch64,$(UNAME_M)),arm64,amd64)
NC := $(shell tput sgr0) # No Color
KUBECTL_VERSION ?= $(if $(K3DVersion),$(K3DVersion),v1.34.12)
ifeq ($(UNAME_S),Linux)
  COCKROACH_BIN ?= https://binaries.cockroachdb.com/cockroach-v26.2.1.linux-amd64.tgz
  HELM_BIN ?= https://get.helm.sh/helm-v4.2.3-linux-amd64.tar.gz
  K3D_BIN ?=  https://github.com/k3d-io/k3d/releases/download/v5.8.3/k3d-linux-amd64
  KIND_BIN ?= https://kind.sigs.k8s.io/dl/v0.29.0/kind-linux-amd64
  KUBECTL_BIN ?= https://dl.k8s.io/release/$(KUBECTL_VERSION)/bin/linux/$(KUBECTL_ARCH)/kubectl
  YQ_BIN ?= https://github.com/mikefarah/yq/releases/download/v4.31.2/yq_linux_amd64
  JQ_BIN ?= https://github.com/stedolan/jq/releases/download/jq-1.6/jq-linux64
  OPM_TAR ?= https://mirror.openshift.com/pub/openshift-v4/x86_64/clients/ocp/latest-4.8/opm-linux-4.8.57.tar.gz
  OPM_BIN ?= opm
  SUBCTL_BIN ?= https://github.com/submariner-io/releases/releases/download/$(SUBCTL_VERSION)/subctl-$(SUBCTL_VERSION)-linux-amd64.tar.xz
  OPERATOR_SDK_BIN ?= https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_linux_amd64
endif
ifeq ($(UNAME_S),Darwin)
  COCKROACH_BIN ?= https://binaries.cockroachdb.com/cockroach-v26.2.1.darwin-10.9-amd64.tgz
  HELM_BIN ?= https://get.helm.sh/helm-v4.2.3-darwin-amd64.tar.gz
  K3D_BIN ?=  https://github.com/k3d-io/k3d/releases/download/v5.8.3/k3d-darwin-arm64
  KIND_BIN ?= https://kind.sigs.k8s.io/dl/v0.29.0/kind-darwin-arm64
  KUBECTL_BIN ?= https://dl.k8s.io/release/$(KUBECTL_VERSION)/bin/darwin/$(KUBECTL_ARCH)/kubectl
  YQ_BIN ?= https://github.com/mikefarah/yq/releases/download/v4.31.2/yq_darwin_amd64
  JQ_BIN ?= https://github.com/stedolan/jq/releases/download/jq-1.6/jq-osx-amd64
  OPM_TAR ?= https://mirror.openshift.com/pub/openshift-v4/x86_64/clients/ocp/latest-4.8/opm-mac-4.8.57.tar.gz
  OPM_BIN ?= darwin-amd64-opm
  SUBCTL_BIN ?= https://github.com/submariner-io/releases/releases/download/$(SUBCTL_VERSION)/subctl-$(SUBCTL_VERSION)-darwin-arm64.tar.xz
  OPERATOR_SDK_BIN ?= https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_darwin_arm64
endif

K3D_CLUSTER ?= chart-testing
REGISTRY ?= gcr.io
REPOSITORY ?= cockroachlabs-helm-charts/cockroach-self-signer-cert
DOCKER_NETWORK_NAME ?= "k3d-${K3D_CLUSTER}"
LOCAL_REGISTRY ?= "localhost:5000"
MULTI_REGION_NODE_SIZE ?= 3
REGIONS ?= 3
SUBCTL_VERSION ?= v0.24.0
OPERATOR_SDK_VERSION ?= v1.42.3
E2E_SINGLE_REGION_TEST_TIMEOUT ?= 90m
E2E_MULTI_REGION_TEST_TIMEOUT ?= 90m
E2E_ADVANCED_SINGLE_REGION_TEST_TIMEOUT ?= 90m
E2E_ADVANCED_MULTI_REGION_TEST_TIMEOUT ?= 3h
E2E_OPENSHIFT_BUNDLE_MIGRATION_TEST_TIMEOUT ?= 3h

export BUNDLE_IMAGE ?= cockroach-operator-bundle
export HELM_OPERATOR_IMAGE ?= cockroach-helm-operator
export OPERATOR_IMAGE ?= cockroach-operator
export QUAY_DOCKER_REGISTRY ?= quay.io
export QUAY_PROJECT ?= cockroachdb
export VERSION ?= $(shell cat version.txt)


.DEFAULT_GOAL := all
all: build

BOLD = \033[1m
CLEAR = \033[0m
CYAN = \033[36m

help: ## Display this help
	@awk '\
		BEGIN {FS = ":.*##"; printf "Usage: make $(CYAN)<target>$(CLEAR)\n"} \
		/^[a-z0-9]+([\/]%)?([\/](%-)?[a-z\-0-9%]+)*:.*? ##/ { printf "  $(CYAN)%-15s$(CLEAR) %s\n", $$1, $$2 } \
		/^##@/ { printf "\n$(BOLD)%s$(CLEAR)\n", substr($$0, 5) }' \
		$(MAKEFILE_LIST)

##@ Build

.PHONY: build
build: build/chart build/self-signer ## build the helm chart and self-signer

generate: ## generate files from templates in build/templates
	@go run build/build.go generate

.PHONY: generate/operator-manifest
generate/operator-manifest: bin/helm ## render the kubectl-installable operator bundle
	@mkdir -p cockroachdb-operator/charts/operator/manifests
	@bin/helm template cockroachdb-operator cockroachdb-operator/charts/operator \
		--namespace cockroachdb \
		--set cloudRegion=local \
		--set selfSignedOperatorCerts=true \
		> cockroachdb-operator/charts/operator/manifests/cockroachdb-operator.yaml

build/chart: bin/helm ## build the legacy helm chart to build/artifacts
	@build/make.sh

build/v2-charts: bin/helm ## build operator + cockroachdb charts to build/artifacts/v2
	@build/make.sh v2

SELF_SIGNER_TAG = $(shell bin/yq '.tls.selfSigner.image.tag' ./cockroachdb-legacy/values.yaml)

build/self-signer: bin/yq ## build the self-signer image
	@docker build -f build/docker-image/self-signer-cert-utility/Dockerfile \
		--build-arg COCKROACH_VERSION=$(shell bin/yq '.appVersion' ./cockroachdb-legacy/Chart.yaml) \
		-t ${REGISTRY}/${REPOSITORY}:$(SELF_SIGNER_TAG) .

##@ Release

release: ## publish the legacy chart build artifacts to GCS
	@build/release.sh

release/v2: ## publish v2 charts to GCS and OCI registries
	@build/release.sh v2

build-and-push/self-signer: bin/yq ## push the self-signer image
	@docker buildx build --platform=linux/amd64,linux/arm64 -f build/docker-image/self-signer-cert-utility/Dockerfile \
		--build-arg COCKROACH_VERSION=$(shell bin/yq '.appVersion' ./cockroachdb-legacy/Chart.yaml) --push \
		-t ${REGISTRY}/${REPOSITORY}:$(SELF_SIGNER_TAG) .

##@ Dev
dev/clean: ## remove built artifacts
	@rm -r build/artifacts/

## Setup/teardown registries for easier local dev
dev/registries/up: bin/k3d
	@if [ "`docker ps -f name=registry.localhost -q`" = "" ]; then \
		echo "$(CYAN)Starting local Docker registry (for fast offline image push/pull)...$(NC)"; \
		./tests/k3d/registries.sh up $(DOCKER_NETWORK_NAME); \
	fi

dev/registries/down: bin/k3d
	@if [ "`docker ps -f name=registry.localhost -q`" != "" ]; then \
		echo "$(CYAN)Stopping local Docker registry (for fast offline image push/pull)...$(NC)"; \
		./tests/k3d/registries.sh down $(DOCKER_NETWORK_NAME); \
	fi

dev/registries/bounce: bin/k3d dev/registries/down dev/registries/up

dev/push/local: dev/registries/up
	@echo "$(CYAN)Pushing image to local registry...$(NC)"
	@docker build --platform=linux/amd64 -f build/docker-image/self-signer-cert-utility/Dockerfile \
          	--build-arg COCKROACH_VERSION=$(shell bin/yq '.appVersion' ./cockroachdb-legacy/Chart.yaml) \
          	-t ${LOCAL_REGISTRY}/${REPOSITORY}:$(shell bin/yq '.tls.selfSigner.image.tag' ./cockroachdb-legacy/values.yaml) .
	@docker push "${LOCAL_REGISTRY}/${REPOSITORY}:$(shell bin/yq '.tls.selfSigner.image.tag' ./cockroachdb-legacy/values.yaml)"

##@ Test
test/cluster/bounce: bin/k3d test/cluster/down test/cluster/up ## restart a local k3d cluster for testing

test/cluster/up: bin/k3d test/cluster/up/1

test/cluster/up/%: bin/k3d bin/kubectl
	@bin/k3d cluster list | grep $(K3D_CLUSTER) || PATH="$(PWD)/bin:${PATH}" ./tests/k3d/dev-cluster.sh up --name "$(K3D_CLUSTER)" --nodes $*


test/cluster/down: bin/k3d
	./tests/k3d/dev-cluster.sh down --name "$(K3D_CLUSTER)"

test/e2e/%: PKG=$*
test/e2e/%: bin/cockroach bin/kubectl bin/helm build/self-signer test/cluster/up ## run e2e tests for package (e.g. install or rotate)
	@PATH="$(PWD)/bin:${PATH}" go test -timeout 30m -v ./tests/e2e/${PKG}/... || EXIT_CODE=$$?; \
	$(MAKE) test/cluster/down; \
	exit $${EXIT_CODE:-0}

ifeq ($(PROVIDER),openshift)
MULTI_REGION_PROVIDER_DEPS := bin/subctl
# operator-sdk installs the operator from its OLM bundle instead of the Helm chart.
ifneq ($(OPENSHIFT_OPERATOR_BUNDLE_IMAGE),)
OPERATOR_BUNDLE_DEPS := bin/operator-sdk
endif
endif

test/e2e/multi-region: bin/cockroach bin/kubectl bin/helm  build/self-signer bin/k3d bin/kind $(MULTI_REGION_PROVIDER_DEPS)
	@PATH="$(PWD)/bin:${PATH}" go test -timeout $(E2E_MULTI_REGION_TEST_TIMEOUT) -v -test.run TestOperatorInMultiRegion ./tests/e2e/operator/multiRegion/... || (echo "Multi region tests failed with exit code $$?" && exit 1)

test/e2e/single-region: bin/cockroach bin/kubectl bin/helm build/self-signer bin/k3d bin/kind
	@PATH="$(PWD)/bin:${PATH}" go test -timeout $(E2E_SINGLE_REGION_TEST_TIMEOUT) -v -test.run TestOperatorInSingleRegion ./tests/e2e/operator/singleRegion/... || (echo "Single region tests failed with exit code $$?" && exit 1)

test/e2e/chart-compatibility: bin/cockroach bin/kubectl bin/helm build/self-signer bin/k3d bin/kind
	@PATH="$(PWD)/bin:${PATH}" go test -timeout 60m -v -test.run TestChartCompatibilityUpgrade ./tests/e2e/operator/compatibility/... || (echo "Chart compatibility tests failed with exit code $$?" && exit 1)

test/e2e/migrate: bin/cockroach bin/kubectl bin/helm bin/migration-helper build/self-signer test/cluster/up/3
	@PATH="$(PWD)/bin:${PATH}" go test -timeout 120m -v ./tests/e2e/migrate/... || EXIT_CODE=$$?; \
	$(MAKE) test/cluster/down; \
	exit $${EXIT_CODE:-0}

test/e2e/controller-migrate: bin/cockroach bin/kubectl bin/helm bin/migration-helper build/self-signer test/cluster/up/3
	@PATH="$(PWD)/bin:${PATH}" go test -timeout 120m -v -test.run "$${CONTROLLER_MIGRATION_TEST_RUN:-^TestAutoMigration$$}" ./tests/e2e/migrate/... || EXIT_CODE=$$?; \
	$(MAKE) test/cluster/down; \
	exit $${EXIT_CODE:-0}

test/e2e/manual-migrate: bin/cockroach bin/kubectl bin/helm bin/migration-helper build/self-signer test/cluster/up/3
	@PATH="$(PWD)/bin:${PATH}" go test -timeout 90m -v -test.run 'Test(HelmChartToOperatorMigration|PublicOperatorToCockroachDbOperator)$$' ./tests/e2e/migrate/... || EXIT_CODE=$$?; \
	$(MAKE) test/cluster/down; \
	exit $${EXIT_CODE:-0}

# Creates an OpenShift cluster unless OPENSHIFT_REUSE_CONTEXTS or OPENSHIFT_REUSE_KUBECONFIG is set.
# Set OPENSHIFT_OPERATOR_BUNDLE_IMAGE, or OPENSHIFT_OPERATOR_FROM_OPERATORHUB=true for the published bundle.
test/e2e/openshift-bundle-migrate: bin/cockroach bin/kubectl bin/helm bin/operator-sdk ## migrate the legacy operator and chart to the OpenShift operator bundle
	@PATH="$(PWD)/bin:${PATH}" PROVIDER=openshift go test -timeout $(E2E_OPENSHIFT_BUNDLE_MIGRATION_TEST_TIMEOUT) -v -test.run "$${OPENSHIFT_BUNDLE_MIGRATION_TEST_RUN:-^TestOpenShiftBundleMigration$$}" ./tests/e2e/migrate/...

test/single-cluster/up: bin/k3d bin/kubectl
	 PATH="$(PWD)/bin:${PATH}" ./tests/k3d/dev-multi-cluster.sh up --name "$(K3D_CLUSTER)" --nodes $(MULTI_REGION_NODE_SIZE) --clusters 1 $(if $(version),--version "$(version)")

test/multi-cluster/down: bin/k3d
	 ./tests/k3d/dev-multi-cluster.sh down

test/nightly-e2e/advanced/single-region: bin/cockroach bin/kubectl bin/helm build/self-signer bin/kind $(OPERATOR_BUNDLE_DEPS)
	@PATH="$(PWD)/bin:${PATH}" PROVIDER=$${PROVIDER:-kind} TEST_ADVANCED_FEATURES=true go test -timeout $(E2E_ADVANCED_SINGLE_REGION_TEST_TIMEOUT) -v -test.run TestOperatorInSingleRegion ./tests/e2e/operator/singleRegion/... || (echo "Advanced single-region tests failed with exit code $$?" && exit 1)

test/nightly-e2e/advanced/multi-region: bin/cockroach bin/kubectl bin/helm build/self-signer bin/kind $(MULTI_REGION_PROVIDER_DEPS) $(OPERATOR_BUNDLE_DEPS)
	@PATH="$(PWD)/bin:${PATH}" PROVIDER=$${PROVIDER:-kind} TEST_ADVANCED_FEATURES=true go test -timeout $(E2E_ADVANCED_MULTI_REGION_TEST_TIMEOUT) -v -test.run TestOperatorInMultiRegion ./tests/e2e/operator/multiRegion/... || (echo "Advanced multi-region tests failed with exit code $$?" && exit 1)


validate/rename: bin/helm bin/yq bin/k3d bin/kubectl ## validate the chart-folder rename end-to-end
	@./scripts/validate-rename.sh

validate/rename/quick: bin/helm bin/yq ## validate rename without the k3d smoke deploy
	@./scripts/validate-rename.sh --skip-k3d

test/lint: bin/helm ## lint the helm chart
	@build/lint.sh && \
	bin/helm lint cockroachdb-legacy && \
	bin/helm lint cockroachdb-operator/charts/cockroachdb && \
	bin/helm lint cockroachdb-operator/charts/operator

test/template: bin/cockroach bin/helm ## Run template tests
	@PATH="$(PWD)/bin:${PATH}" go test -v ./tests/template/...

test/units: bin/cockroach ## Run unit tests
	@PATH="$(PWD)/bin:${PATH}" go test -v ./pkg/... ./build/... ./cmd/self-signer/... ./tests/e2e/operator/infra ./scripts/cleanup/... ./tests/testutil/...
	@PATH="$(PWD)/bin:${PATH}" go test -v -run '^TestMigrationReplacementReady$$' ./tests/e2e/migrate

##@ Binaries
bin: bin/cockroach bin/helm bin/k3d bin/kubectl bin/yq ## install all binaries

.PHONY: bin/migration-helper
bin/migration-helper:
	go build -o $(PWD)/bin/migration-helper cmd/migrate/main.go

bin/cockroach: ## install cockroach
	@mkdir -p bin
	@curl -L $(COCKROACH_BIN) | tar -xzf - -C bin/ --strip-components 1
	@rm -rf bin/lib

bin/helm: ## install helm
	@mkdir -p bin
	@curl -L $(HELM_BIN) | tar -xzf - -C bin/ --strip-components 1
	@rm -f bin/README.md bin/LICENSE

bin/k3d: ## install k3d
	@mkdir -p bin
	@curl -Lo bin/k3d $(K3D_BIN)
	@chmod +x bin/k3d

bin/kubectl: ## install kubectl
	@mkdir -p bin
	@curl -Lo bin/kubectl $(KUBECTL_BIN)
	@chmod +x bin/kubectl

bin/subctl: ## install subctl
	@mkdir -p bin
	@curl -L $(SUBCTL_BIN) | tar -xJf - -C bin/ --strip-components 1 subctl-$(SUBCTL_VERSION)/subctl
	@chmod +x bin/subctl

bin/operator-sdk: ## install operator-sdk
	@mkdir -p bin
	@curl -fLo bin/operator-sdk $(OPERATOR_SDK_BIN)
	@chmod +x bin/operator-sdk

bin/kind: ## install kind
	@mkdir -p bin
	@curl -Lo bin/kind $(KIND_BIN)
	@chmod +x bin/kind

bin/yq: ## install yq
	@mkdir -p bin
	@curl -Lo bin/yq $(YQ_BIN)
	@chmod +x bin/yq

bin/jq: ## install jq
	@mkdir -p bin
	@curl -Lo bin/jq $(JQ_BIN)
	@chmod +x bin/jq

bin/opm: ## install opm
	@mkdir -p bin
	@curl -Lo bin/opm.tar.gz $(OPM_TAR)
	@tar xvf bin/opm.tar.gz
	@mv $(OPM_BIN) bin/opm
	@chmod +x bin/opm

build-and-release-olm-operator: bin/yq bin/jq bin/opm
	./build/olm_builder.sh

prepare_bundle: bin/yq bin/jq
	./build/olm_builder.sh "update_olm_operator"

build-and-push-operator-image:
	docker buildx build --platform=linux/amd64,linux/arm64 \
		-t $(QUAY_DOCKER_REGISTRY)/$(QUAY_PROJECT)/$(HELM_OPERATOR_IMAGE):$(VERSION) --push -f build/docker-image/operator/Dockerfile .

build-and-push-bundle-image:
	docker buildx build --platform=linux/amd64,linux/arm64 \
		-t $(QUAY_DOCKER_REGISTRY)/$(QUAY_PROJECT)/$(BUNDLE_IMAGE):$(VERSION) --push -f build/docker-image/olm-catalog/bundle.Dockerfile ./

bump/cockroachdb/%: ## bump cockroachdb chart for new CRDB version
	@bazel build //build
	$$(bazel info bazel-bin)/build/build_/build bump --chart cockroachdb $*
	@helm dependency update ./cockroachdb-operator
	@rm -rf ./cockroachdb-operator/charts/*.tgz

bump/operator/%: ## bump operator chart version
	@bazel build //build
	$$(bazel info bazel-bin)/build/build_/build bump --chart operator $*
	@$(MAKE) generate/operator-manifest
	@helm dependency update ./cockroachdb-operator
	@rm -rf ./cockroachdb-operator/charts/*.tgz

bump/%: ## bump CRDB version (cockroachdb + legacy charts)
	@bazel build //build
	$$(bazel info bazel-bin)/build/build_/build bump $*
	@helm dependency update ./cockroachdb-operator
	@rm -rf ./cockroachdb-operator/charts/*.tgz

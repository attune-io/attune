# attune Makefile

# Image
IMG ?= ghcr.io/attune-io/attune:latest

# Tool versions
KUBEBUILDER_VERSION ?= 4.14.0
CONTROLLER_TOOLS_VERSION ?= v0.17.0
GOLANGCI_LINT_VERSION ?= v2.14.0
CHAINSAW_VERSION ?= v0.2.15
KUSTOMIZE_VERSION ?= v5.6.0
HELM_DOCS_VERSION ?= v1.14.2
GOTESTSUM_VERSION ?= v1.13.0
SETUP_ENVTEST_VERSION ?= v0.24.1
ENVTEST_K8S_VERSION ?= 1.35.0
GOVULNCHECK_VERSION ?= v1.7.0
YAMLLINT_VERSION ?= 1.37.1
K3D_VERSION ?= v5.8.3
GITLEAKS_VERSION ?= 8.30.1
CERT_MANAGER_VERSION ?= v1.21.1
PROMETHEUS_CHART_VERSION ?= 27.22.0
PROMETHEUS_IMAGE ?= quay.io/prometheus/prometheus:v3.4.1
KO_VERSION ?= v0.18.0
HELM_UNITTEST_VERSION ?= v0.7.2

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif
# go env prints C:\... on Windows. A recipe treats \ as an escape, so
# mv looks for C:Users... Forward slashes work for bash and the tools.
GOBIN := $(subst \,/,$(GOBIN))
# go install writes tool.exe on Windows and tool on Linux.
GOEXE := $(shell go env GOEXE)

SHELL = /usr/bin/env bash -Eeuo pipefail
.SHELLFLAGS = -c

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo none)
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X main.version=$(VERSION) \
	-X main.commit=$(COMMIT) \
	-X main.date=$(BUILD_DATE)

.DEFAULT_GOAL := help

##@ General

.PHONY: help
help: ## Display this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

.PHONY: verify-boilerplate
verify-boilerplate: ## Check license headers on all Go files
	@missing=$$(find . -name '*.go' -not -path './vendor/*' -not -name 'zz_generated.*' \
	  -exec sh -c 'head -5 "$$1" | grep -q "^Copyright" || echo "$$1"' _ {} \;); \
	if [ -n "$$missing" ]; then echo "Missing license header:" && echo "$$missing" && exit 1; fi

GOVULNCHECK = $(LOCALBIN)/govulncheck-$(GOVULNCHECK_VERSION)$(GOEXE)
.PHONY: govulncheck
govulncheck: ## Run govulncheck for known vulnerabilities
	@test -s $(GOVULNCHECK) || { \
		go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) && \
		mv $(LOCALBIN)/govulncheck$(GOEXE) $(GOVULNCHECK); \
	}
	$(GOVULNCHECK) ./...

.PHONY: tidy-check
tidy-check: ## Verify go.mod/go.sum are tidy
	go mod tidy
	@git diff --quiet --exit-code go.mod go.sum || \
		(echo "::error::go.mod/go.sum are not tidy. Run 'go mod tidy' and commit." && exit 1)

.PHONY: verify-doc-defaults
verify-doc-defaults: ## Verify critical defaults are consistent across docs and code
	@bash hack/verify-doc-defaults.sh

.PHONY: verify-helm-rbac
verify-helm-rbac: ## Verify Helm chart ClusterRole matches kustomize RBAC
	@bash hack/verify-helm-rbac.sh

.PHONY: verify-dashboard-metrics
verify-dashboard-metrics: ## Verify Helm dashboards stay synced with standalone Grafana JSON (overview + fleet)
	@bash hack/verify-dashboard-metrics.sh

.PHONY: verify-doc-tool-versions
verify-doc-tool-versions: ## Verify supported tool version references stay consistent in docs
	@bash hack/verify-doc-tool-versions.sh

.PHONY: verify-go-version-sync
verify-go-version-sync: ## Verify go.mod go directive matches Dockerfile golang image tag
	@bash hack/verify-go-version-sync.sh

.PHONY: verify-prometheusrule-metrics
verify-prometheusrule-metrics: ## Verify PrometheusRule alert expressions use real operator metrics
	@bash hack/verify-prometheusrule-metrics.sh

.PHONY: verify-helm-schema-fields
verify-helm-schema-fields: ## Verify Helm values.schema.json field names match CRD field names
	@bash hack/verify-helm-schema-fields.sh

.PHONY: verify-helm-image-tag
verify-helm-image-tag: ## Verify Helm default image tag is Chart.appVersion (bare SemVer)
	@bash hack/verify-helm-image-tag.sh

.PHONY: verify-release-artifacts
verify-release-artifacts: kustomize ## Verify tracked dist/install.yaml and dist/crds.yaml exist and match current sources
	@repo_root=$$(pwd); \
	tmp_dir=$$(mktemp -d); \
	trap 'rm -rf "$$tmp_dir"' EXIT; \
	cp -R "$$repo_root"/config "$$tmp_dir"/; \
	cd "$$tmp_dir"/config/manager && $(KUSTOMIZE) edit set image controller=$(IMG) >/dev/null; \
	$(KUSTOMIZE) build "$$tmp_dir"/config/default > "$$tmp_dir"/install.yaml; \
	cat "$$repo_root"/charts/attune/crds/*.yaml > "$$tmp_dir"/crds.yaml; \
	bash "$$repo_root"/hack/verify-doc-defaults.sh "$$tmp_dir"/crds.yaml; \
	if [ ! -f "$$repo_root"/dist/install.yaml ]; then \
		echo ""; \
		echo "ERROR: dist/install.yaml is missing. Refresh it with: make build-installer IMG=$(IMG)" >&2; \
		exit 1; \
	fi; \
	if ! diff -u "$$repo_root"/dist/install.yaml "$$tmp_dir"/install.yaml; then \
		echo ""; \
		echo "ERROR: dist/install.yaml is stale. Refresh it with: make build-installer IMG=$(IMG)" >&2; \
		exit 1; \
	fi; \
	if [ ! -f "$$repo_root"/dist/crds.yaml ]; then \
		echo ""; \
		echo "ERROR: dist/crds.yaml is missing. Refresh it with: make build-crds" >&2; \
		exit 1; \
	fi; \
	if ! diff -u "$$repo_root"/dist/crds.yaml "$$tmp_dir"/crds.yaml; then \
		echo ""; \
		echo "ERROR: dist/crds.yaml is stale. Refresh it with: make build-crds" >&2; \
		exit 1; \
	fi; \
	echo "OK: release artifacts generate cleanly."

.PHONY: ci-runner-status
ci-runner-status: ## Show queued/in-progress CI runs
	@repo_slug=$$(git config --get remote.origin.url | sed -E 's#(git@github.com:|https://github.com/)##; s#\.git$$##'); \
	echo "Repo: $$repo_slug"; \
	echo; \
	echo "== Repo queued/in-progress runs =="; \
	active_runs=$$(gh run list --repo "$$repo_slug" --limit 10 --json databaseId,status,displayTitle,url --jq '.[] | select(.status == "queued" or .status == "in_progress") | "\(.databaseId)\t\(.status)\t\(.displayTitle)\t\(.url)"'); \
	if [ -n "$$active_runs" ]; then \
		while IFS=$$'\t' read -r id status title url; do \
			printf '%-12s  %-11s  %-45s  %s\n' "$$id" "$$status" "$$title" "$$url"; \
		done <<< "$$active_runs"; \
	else \
		echo "none"; \
	fi

.PHONY: verify-crd-upgrade-safety
verify-crd-upgrade-safety: ## Compare CRDs with origin/main for OLM upgrade safety
	bash hack/verify-crd-upgrade-safety.sh

.PHONY: check-test-sleeps
check-test-sleeps: ## Fail if a Go test calls time.Sleep
	bash hack/check-test-sleeps.sh

.PHONY: verify-quick
verify-quick: check-test-sleeps lint yaml-lint lint-chainsaw test python-test helm-lint helm-docs-check helm-unittest verify-boilerplate tidy-check verify-doc-defaults verify-helm-rbac verify-dashboard-metrics verify-doc-tool-versions verify-go-version-sync verify-prometheusrule-metrics verify-helm-schema-fields verify-helm-image-tag verify-release-artifacts verify-crd-upgrade-safety ## Fast pre-commit checks (no integration tests or govulncheck)

.PHONY: verify
verify: verify-quick test-integration govulncheck ## Lint, tests, Helm, govulncheck, and generated-file freshness
	@$(MAKE) manifests generate
	@git diff --quiet --exit-code config/crd/ charts/attune/crds/ api/v1alpha1/zz_generated.deepcopy.go config/rbac/ || \
		(echo "::error::Generated files are stale. Run 'make manifests generate' and commit." && exit 1)

.PHONY: clean
clean: ## Remove build artifacts
	rm -rf bin/ dist/ coverage.out

.PHONY: docs-build
docs-build: ## Build documentation site (requires python3 -m pip install mkdocs-material)
	mkdocs build --strict

.PHONY: docs-serve
docs-serve: ## Serve documentation site locally (requires python3 -m pip install mkdocs-material)
	mkdocs serve

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate CRD manifests, RBAC, and webhook configs
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd:allowDangerousTypes=true webhook paths="./..." output:crd:artifacts:config=config/crd/bases output:rbac:artifacts:config=config/rbac
	cp config/crd/bases/*.yaml charts/attune/crds/

.PHONY: generate
generate: controller-gen ## Generate deepcopy methods
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt
	go fmt ./...

.PHONY: vet
vet: ## Run go vet
	go vet ./...

.PHONY: lint
lint: golangci-lint ## Run golangci-lint
	$(GOLANGCI_LINT) run --timeout 5m

.PHONY: yaml-lint
yaml-lint: ## Lint YAML files (mirrors CI)
	@command -v yamllint >/dev/null 2>&1 || python3 -c "import yamllint" 2>/dev/null || { echo "Installing yamllint $(YAMLLINT_VERSION)..."; python3 -m pip install --user --break-system-packages "yamllint==$(YAMLLINT_VERSION)" 2>/dev/null || python3 -m pip install --user "yamllint==$(YAMLLINT_VERSION)"; }
	@if command -v yamllint >/dev/null 2>&1; then \
		yamllint -c .yamllint.yaml \
			config/ charts/attune/Chart.yaml charts/attune/values.yaml charts/attune/ci/ test/e2e/; \
	else \
		python3 -m yamllint -c .yamllint.yaml \
			config/ charts/attune/Chart.yaml charts/attune/values.yaml charts/attune/ci/ test/e2e/; \
	fi

.PHONY: lint-chainsaw
lint-chainsaw: chainsaw ## Fast validation of Chainsaw test definitions (no cluster required)
	@for f in test/e2e/*/chainsaw-test.yaml; do \
		$(CHAINSAW) lint test -f "$$f" || exit 1; \
	done
	@bash hack/verify-chainsaw-scripts.sh

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint with auto-fix
	$(GOLANGCI_LINT) run --fix --timeout 5m

##@ Testing

.PHONY: test
test: manifests generate gotestsum ## Run unit tests
	$(GOTESTSUM) --format pkgname \
		--packages="./api/... ./cmd/... ./internal/... ./pkg/..." \
		-- -race -timeout=10m \
		-coverpkg=./internal/... \
		-coverprofile=coverage.out \
		-covermode=atomic
	@echo ""
	@go tool cover -func=coverage.out | grep total:
	@COVERAGE=$$(go tool cover -func=coverage.out | grep total: | awk '{print $$3}' | tr -d '%'); \
	if (( $$(echo "$$COVERAGE < 80" | bc -l) )); then \
		echo "ERROR: Coverage $${COVERAGE}% is below 80% threshold" >&2; \
		exit 1; \
	fi

.PHONY: test-integration
test-integration: manifests generate setup-envtest gotestsum ## Run integration tests
	KUBEBUILDER_ASSETS="$(shell $(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" \
		$(GOTESTSUM) --format pkgname \
		--rerun-fails --rerun-fails-max-failures=3 \
		--packages="./test/integration/..." \
		-- -race -count=1 -timeout=15m -tags=integration

.PHONY: test-e2e
test-e2e: chainsaw ## Run Chainsaw E2E tests (requires a pre-provisioned k3d or Kind cluster)
	$(CHAINSAW) test test/e2e/ --config .chainsaw.yaml

.PHONY: test-e2e-go
test-e2e-go: ## Run Go E2E tests (requires a pre-provisioned k3d/Kind cluster with operator + Prometheus)
	bash hack/wait-cluster-quiet.sh
	# -parallel=2 keeps 500m test pods inside one k3d node (nightly #921).
	go test -tags=e2e ./test/e2e-go/... -race -count=1 -parallel=2 -timeout=30m -v

.PHONY: test-e2e-smoke
test-e2e-smoke: chainsaw ## Run a minimal E2E smoke suite (requires a pre-provisioned k3d/Kind cluster with operator + Prometheus)
	$(CHAINSAW) test test/e2e/oneshot-resize --config .chainsaw.yaml
	go test -tags=e2e ./test/e2e-go/... -run '^TestE2E_OneShotMode_ResizesOnePod$$' -race -count=1 -timeout=10m -v

.PHONY: test-fuzz
test-fuzz: ## Run fuzz tests (coverage-guided; FUZZTIME=30s default, deadline-flake retry)
	./scripts/run-fuzz.sh

.PHONY: python-test
python-test: ## Run helper script tests (fossa-filter, run-fuzz classifier, go-version sync, test sleep ban, helm image tag, fleet reports, nightly issue body and lifecycle, k3d image import, k3d-delete, cadvisor wait, v1.32 resize verify, nightly matrix, CI triggers, apply-release-notes, dependabot rebase)
	python3 scripts/test_fossa_filter.py -v
	bash scripts/test_run_fuzz.sh
	bash scripts/test_verify_go_version_sync.sh
	bash scripts/test_check_test_sleeps.sh
	bash scripts/test_verify_helm_image_tag.sh
	bash scripts/test_release_please_chart_image.sh
	bash scripts/test_republish_chart_images.sh
	bash scripts/test_release_image_tags.sh
	bash scripts/test_e2e_install_cert_manager.sh
	bash scripts/test_e2e_download_cert_manager.sh
	bash scripts/test_e2e_pull_prometheus_chart.sh
	bash scripts/test_e2e_prometheus_tag.sh
	bash scripts/test_e2e_wait_cadvisor.sh
	bash scripts/test_wait_cluster_quiet.sh
	bash scripts/test_e2e_verify_resize_subresource.sh
	bash scripts/test_e2e_nightly_matrix.sh
	bash scripts/test_k3d_delete.sh
	bash scripts/test_k3d_image_import.sh
	bash scripts/test_e2e_command_bounds.sh
	bash scripts/test_collect_fleet_reports.sh
	bash scripts/test_nightly_failure_issue_body.sh
	python3 scripts/test_nightly_failure_issue.py
	bash scripts/test_verify_chainsaw_scripts.sh
	bash scripts/test_ci_build_once.sh
	bash scripts/test_crd_upgrade_ci_base.sh
	bash scripts/test_artifact_hub_reindex.sh
	bash scripts/test_verify_crd_upgrade_safety.sh
	bash scripts/test_demo_wait.sh
	bash scripts/test_auto_approve_triggers.sh
	python3 scripts/test_olm_image_digest.py
	bash scripts/test_rebase_outdated_dependabot.sh
	python3 scripts/test_apply_release_notes.py

.PHONY: test-bench
test-bench: ## Run benchmark tests
	go test ./internal/... -bench=. -benchmem -run=^$$ -timeout=5m

.PHONY: test-local
test-local: test test-integration ## Run unit + integration + Chainsaw E2E + Go E2E with an auto-provisioned k3d cluster
	@cluster_name=attune-test; \
	trap 'bash hack/k3d-delete.sh "$$cluster_name" 2>/dev/null || true' EXIT; \
	bash hack/k3d-delete.sh "$$cluster_name" 2>/dev/null || true; \
	k3d cluster create "$$cluster_name" \
		--image rancher/k3s:$(K3S_VERSION) \
		--k3s-arg "--disable=traefik,servicelb@server:*" \
		--wait --timeout 120s; \
	$(MAKE) ko-build-local IMG=attune:test; \
	bash hack/k3d-image-import.sh "$$cluster_name" /tmp/attune.tar; \
	$(MAKE) _deploy-stack IMG=attune:test; \
	$(MAKE) test-e2e; \
	$(MAKE) test-e2e-go

.PHONY: test-local-smoke
test-local-smoke: ## Provision k3d, deploy the operator stack, run the minimal E2E smoke suite, and clean up
	@cluster_name=krsmoke; \
	trap 'bash hack/k3d-delete.sh "$$cluster_name" 2>/dev/null || true' EXIT; \
	bash hack/k3d-delete.sh "$$cluster_name" 2>/dev/null || true; \
	k3d cluster create "$$cluster_name" \
		--image rancher/k3s:$(K3S_VERSION) \
		--k3s-arg "--disable=traefik,servicelb@server:*" \
		--wait --timeout 120s; \
	$(MAKE) ko-build-local IMG=attune:test; \
	bash hack/k3d-image-import.sh "$$cluster_name" /tmp/attune.tar; \
	$(MAKE) _deploy-stack IMG=attune:test; \
	$(MAKE) test-e2e-smoke

.PHONY: test-all
test-all: test test-integration test-e2e test-e2e-go ## Run all tests (E2E requires a pre-provisioned cluster with operator + Prometheus; see CONTRIBUTING.md)

##@ Build

.PHONY: build
build: manifests generate ## Build operator binary
	go build -trimpath -ldflags="$(LDFLAGS)" -o bin/manager ./cmd/manager/

.PHONY: build-plugin
build-plugin: ## Build kubectl-attune plugin
	go build -trimpath -ldflags="$(LDFLAGS)" -o bin/kubectl-attune ./cmd/kubectl-attune/

.PHONY: run
run: manifests generate ## Run operator locally against the configured cluster
	go run ./cmd/manager/

.PHONY: ko-build-local
ko-build-local: ko ## Build operator image as OCI tarball via ko (no Docker daemon needed)
	VERSION=$(VERSION) COMMIT=$(shell git rev-parse --short HEAD 2>/dev/null || echo none) \
		DATE=$(shell date -u +%Y-%m-%dT%H:%M:%SZ) \
		KO_DOCKER_REPO=$(firstword $(subst :, ,$(IMG))) $(KO) build ./cmd/manager/ \
		--bare --tags=$(lastword $(subst :, ,$(IMG))) \
		--platform=linux/$(shell go env GOARCH) \
		--tarball=/tmp/attune.tar --push=false
	@echo "Image tarball: /tmp/attune.tar ($(IMG))"

.PHONY: docker-build
docker-build: ## Build container image via Docker (alternative to ko-build-local)
	DOCKER_BUILDKIT=1 docker build \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--build-arg DATE=$(BUILD_DATE) \
		-t $(IMG) .

.PHONY: docker-push
docker-push: ## Push container image
	docker push $(IMG)

PLATFORMS ?= linux/amd64,linux/arm64

.PHONY: docker-buildx
docker-buildx: ## Build and push multi-arch container image
	docker buildx build --platform $(PLATFORMS) --push \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--build-arg DATE=$(BUILD_DATE) \
		-t $(IMG) .

##@ Deployment

.PHONY: install
install: manifests ## Install CRDs into the cluster
	kubectl apply -f config/crd/bases/

.PHONY: uninstall
uninstall: ## Uninstall CRDs from the cluster
	kubectl delete -f config/crd/bases/ --ignore-not-found

.PHONY: deploy
deploy: manifests kustomize ## Deploy operator to the cluster
	cd config/manager && $(KUSTOMIZE) edit set image controller=$(IMG)
	kubectl create namespace attune-system --dry-run=client -o yaml | kubectl apply -f -
	kubectl apply -k config/default/

.PHONY: undeploy
undeploy: ## Undeploy operator from the cluster
	kubectl delete -k config/default/ --ignore-not-found

##@ Local Development

# k3d settings (lightweight, fast startup)
K3D_CLUSTER_NAME ?= attune
K3S_VERSION ?= v1.37.3-k3s1

# Kind settings (upstream K8s, production-accurate)
KIND_CLUSTER_NAME ?= attune
KIND_NODE_IMAGE ?= kindest/node:v1.37.0

.PHONY: k3d-create
k3d-create: ## Create a k3d cluster for local dev (fast, uses k3s)
	k3d cluster create $(K3D_CLUSTER_NAME) \
		--image rancher/k3s:$(K3S_VERSION) \
		--k3s-arg "--disable=traefik,servicelb@server:*" \
		--wait --timeout 120s

.PHONY: k3d-delete
k3d-delete: ## Delete the k3d cluster
	bash hack/k3d-delete.sh $(K3D_CLUSTER_NAME)

# Internal: install cert-manager, Prometheus, and operator (called after image load)
.PHONY: _deploy-stack
_deploy-stack:
	@echo "Installing cert-manager..."
	kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/$(CERT_MANAGER_VERSION)/cert-manager.yaml
	kubectl wait --for=condition=Available deployment/cert-manager-webhook -n cert-manager --timeout=120s
	@echo "Installing Prometheus..."
	helm repo add prometheus-community https://prometheus-community.github.io/helm-charts 2>/dev/null || true
	helm repo update
	helm install prometheus prometheus-community/prometheus \
		--version $(PROMETHEUS_CHART_VERSION) \
		--namespace monitoring --create-namespace \
		--set server.image.repository=$(firstword $(subst :, ,$(PROMETHEUS_IMAGE))) \
		--set server.image.tag=$(lastword $(subst :, ,$(PROMETHEUS_IMAGE))) \
		--set server.persistentVolume.enabled=false \
		--set alertmanager.enabled=false \
		--set prometheus-pushgateway.enabled=false \
		--set server.global.scrape_interval=15s \
		--wait --timeout 5m
	@echo "Waiting for cAdvisor metrics..."
	bash hack/e2e-wait-cadvisor.sh
	@echo "Installing operator via Helm..."
	helm install attune ./charts/attune \
		--namespace attune-system --create-namespace \
		--set image.repository=$(firstword $(subst :, ,$(IMG))) \
		--set image.tag=$(lastword $(subst :, ,$(IMG))) \
		--set image.pullPolicy=Never \
		--set webhooks.enabled=true \
		--set initialSizing.enabled=true \
		--set metrics.enabled=true \
		--set leaderElection.enabled=false \
		--set maxConcurrentReconciles=4 \
		--set logging.level=1 \
		--set resources.limits.memory=512Mi \
		--set resources.requests.memory=256Mi \
		--set fleetReport.enabled=true \
		--set fleetReport.interval=30s \
		--set fleetReport.clusterId=e2e \
		--wait --timeout 3m

.PHONY: k3d-deploy
k3d-deploy: ko-build-local ## Build via ko, load, and deploy to k3d (with Prometheus + cert-manager)
	bash hack/k3d-image-import.sh $(K3D_CLUSTER_NAME) /tmp/attune.tar
	@$(MAKE) _deploy-stack

.PHONY: kind-create
kind-create: ## Create a Kind cluster for local dev (upstream K8s)
	kind create cluster --name $(KIND_CLUSTER_NAME) --image $(KIND_NODE_IMAGE) --wait 120s

.PHONY: kind-delete
kind-delete: ## Delete the Kind cluster
	kind delete cluster --name $(KIND_CLUSTER_NAME)

.PHONY: kind-deploy
kind-deploy: ko-build-local ## Build via ko, load, and deploy to Kind (with Prometheus + cert-manager)
	bash hack/bounded-run.sh 300 -- kind load image-archive /tmp/attune.tar --name $(KIND_CLUSTER_NAME)
	@$(MAKE) _deploy-stack

##@ Release

.PHONY: build-installer
build-installer: manifests kustomize ## Generate install manifest for release
	mkdir -p dist
	cd config/manager && $(KUSTOMIZE) edit set image controller=$(IMG)
	$(KUSTOMIZE) build config/default > dist/install.yaml

.PHONY: build-crds
build-crds: manifests ## Generate standalone CRDs bundle for manual upgrades
	mkdir -p dist
	cat charts/attune/crds/*.yaml > dist/crds.yaml

.PHONY: generate-olm-bundle
generate-olm-bundle: manifests ## Generate OLM bundle for OperatorHub submission
	@VERSION=$${VERSION:-$(shell git describe --tags --abbrev=0 | sed "s/^v//")} && \
	if [ -z "$${IMAGE_DIGEST:-}" ]; then \
		echo "Resolving image digest for ghcr.io/attune-io/attune:v$$VERSION..." && \
		IMAGE_DIGEST=$$(docker manifest inspect -v "ghcr.io/attune-io/attune:v$$VERSION" 2>/dev/null \
			| python3 hack/olm_image_digest.py) && \
		if [ -z "$$IMAGE_DIGEST" ] || [ "$$IMAGE_DIGEST" = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" ]; then \
			echo "ERROR: Could not resolve image digest. Set IMAGE_DIGEST manually." >&2; exit 1; \
		fi; \
	else \
		IMAGE_DIGEST=$${IMAGE_DIGEST}; \
	fi && \
	DATE=$$(date -u +%Y-%m-%dT00:00:00Z) && \
	BUNDLE_DIR=dist/olm-bundle/$$VERSION && \
	echo "Generating OLM bundle for version $$VERSION (digest: $$IMAGE_DIGEST)..." && \
	mkdir -p "$$BUNDLE_DIR/manifests" "$$BUNDLE_DIR/metadata" && \
	ICON_B64=$$(base64 < docs/logo.svg | tr -d '\n') && \
	sed "s/__VERSION__/$$VERSION/g; s/__DATE__/$$DATE/g; s/__ICON_BASE64__/$$ICON_B64/g; s|__IMAGE_DIGEST__|$$IMAGE_DIGEST|g" \
		config/olm/template/manifests/attune.clusterserviceversion.yaml \
		> "$$BUNDLE_DIR/manifests/attune.clusterserviceversion.yaml" && \
	go run ./hack/sync-olm-rbac \
		-role config/rbac/role.yaml \
		-csv "$$BUNDLE_DIR/manifests/attune.clusterserviceversion.yaml" && \
	cp config/olm/template/metadata/annotations.yaml "$$BUNDLE_DIR/metadata/" && \
	cp config/crd/bases/attune.io_attunepolicies.yaml "$$BUNDLE_DIR/manifests/" && \
	cp config/crd/bases/attune.io_attunedefaults.yaml "$$BUNDLE_DIR/manifests/" && \
	cp config/crd/bases/attune.io_attunenamespacedefaults.yaml "$$BUNDLE_DIR/manifests/" && \
	echo "OLM bundle generated at $$BUNDLE_DIR"

.PHONY: sync-olm-rbac
sync-olm-rbac: ## Copy config/rbac/role.yaml into the OLM CSV template
	go run ./hack/sync-olm-rbac \
		-role config/rbac/role.yaml \
		-csv config/olm/template/manifests/attune.clusterserviceversion.yaml

##@ Tools

# Version-aware tool installs: embed version in binary filename so a version
# bump in the Makefile automatically triggers a fresh install.
LOCALBIN ?= $(GOBIN)

CONTROLLER_GEN = $(LOCALBIN)/controller-gen-$(CONTROLLER_TOOLS_VERSION)$(GOEXE)
.PHONY: controller-gen
controller-gen: ## Install controller-gen
	@test -s $(CONTROLLER_GEN) || { \
		go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION) && \
		mv $(LOCALBIN)/controller-gen$(GOEXE) $(CONTROLLER_GEN); \
	}

GOTESTSUM = $(LOCALBIN)/gotestsum-$(GOTESTSUM_VERSION)$(GOEXE)
.PHONY: gotestsum
gotestsum: ## Install gotestsum
	@test -s $(GOTESTSUM) || { \
		go install gotest.tools/gotestsum@$(GOTESTSUM_VERSION) && \
		mv $(LOCALBIN)/gotestsum$(GOEXE) $(GOTESTSUM); \
	}

SETUP_ENVTEST = $(LOCALBIN)/setup-envtest-$(SETUP_ENVTEST_VERSION)$(GOEXE)
.PHONY: setup-envtest
setup-envtest: ## Install setup-envtest
	@test -s $(SETUP_ENVTEST) || { \
		go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION) && \
		mv $(LOCALBIN)/setup-envtest$(GOEXE) $(SETUP_ENVTEST); \
	}

GOLANGCI_LINT = $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)$(GOEXE)
.PHONY: golangci-lint
golangci-lint: ## Install golangci-lint
	@test -s $(GOLANGCI_LINT) || { \
		go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) && \
		mv $(LOCALBIN)/golangci-lint$(GOEXE) $(GOLANGCI_LINT); \
	}

KO = $(LOCALBIN)/ko-$(KO_VERSION)$(GOEXE)
.PHONY: ko
ko: ## Install ko (Docker-daemon-free image builder for Go)
	@test -s $(KO) || { \
		go install github.com/google/ko@$(KO_VERSION) && \
		mv $(LOCALBIN)/ko$(GOEXE) $(KO); \
	}

KUSTOMIZE = $(LOCALBIN)/kustomize-$(KUSTOMIZE_VERSION)$(GOEXE)
.PHONY: kustomize
kustomize: ## Install kustomize
	@test -s $(KUSTOMIZE) || { \
		go install sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION) && \
		mv $(LOCALBIN)/kustomize$(GOEXE) $(KUSTOMIZE); \
	}

CHAINSAW = $(LOCALBIN)/chainsaw-$(CHAINSAW_VERSION)$(GOEXE)
.PHONY: chainsaw
chainsaw: ## Install chainsaw
	@test -s $(CHAINSAW) || { \
		go install github.com/kyverno/chainsaw@$(CHAINSAW_VERSION) && \
		mv $(LOCALBIN)/chainsaw$(GOEXE) $(CHAINSAW); \
	}

HELM_DOCS = $(LOCALBIN)/helm-docs-$(HELM_DOCS_VERSION)$(GOEXE)
.PHONY: helm-docs
helm-docs: ## Install helm-docs
	@test -s $(HELM_DOCS) || { \
		go install github.com/norwoodj/helm-docs/cmd/helm-docs@$(HELM_DOCS_VERSION) && \
		mv $(LOCALBIN)/helm-docs$(GOEXE) $(HELM_DOCS); \
	}

.PHONY: helm-lint
helm-lint: ## Lint Helm chart and validate templates (mirrors CI helm-lint job)
	helm lint charts/attune --kube-version v1.32.0
	@for f in charts/attune/ci/*.yaml; do \
		echo "--- Template validation with $$f ---"; \
		helm template attune charts/attune -f "$$f" \
			--kube-version v1.32.0 \
			--api-versions cert-manager.io/v1 > /dev/null; \
	done

.PHONY: helm-docs-gen
helm-docs-gen: helm-docs ## Generate Helm chart README from values.yaml
	$(HELM_DOCS) --chart-search-root charts/

.PHONY: helm-docs-check
helm-docs-check: helm-docs-gen ## Verify Helm docs are up to date
	@git diff --quiet --exit-code charts/attune/README.md || \
		(echo "::error::Helm README is stale. Run 'make helm-docs-gen' and commit." && exit 1)

.PHONY: helm-unittest
helm-unittest: ## Run Helm chart unit tests
	@ASSET_VERSION="$(HELM_UNITTEST_VERSION)"; \
	ASSET_VERSION="$${ASSET_VERSION#v}"; \
	case "$$(uname -s)" in \
	  Linux)  HU_OS=linux ;; \
	  Darwin) HU_OS=macos ;; \
	  *) echo "unsupported OS: $$(uname -s)" >&2; exit 1 ;; \
	esac; \
	case "$$(uname -m)" in \
	  x86_64) HU_ARCH=amd64 ;; \
	  aarch64|arm64) HU_ARCH=arm64 ;; \
	  *) echo "unsupported arch: $$(uname -m)" >&2; exit 1 ;; \
	esac; \
	PLUGINS_ROOT="$$(helm env HELM_PLUGINS)"; \
	rm -rf "$$PLUGINS_ROOT/helm-unittest.git"; \
	HAVE=""; \
	if [ -f "$$PLUGINS_ROOT/unittest/plugin.yaml" ]; then \
	  HAVE=$$(awk -F'"' '/^version:/{print $$2; exit}' "$$PLUGINS_ROOT/unittest/plugin.yaml"); \
	fi; \
	if [ "$$HAVE" != "$$ASSET_VERSION" ]; then \
	  echo "Installing helm-unittest $(HELM_UNITTEST_VERSION) ($$HU_OS/$$HU_ARCH)"; \
	  rm -rf "$$PLUGINS_ROOT/unittest"; \
	  mkdir -p "$$PLUGINS_ROOT/unittest"; \
	  curl -fsSL "https://github.com/helm-unittest/helm-unittest/releases/download/$(HELM_UNITTEST_VERSION)/helm-unittest-$${HU_OS}-$${HU_ARCH}-$${ASSET_VERSION}.tgz" \
	    | tar xz -C "$$PLUGINS_ROOT/unittest"; \
	fi
	helm unittest charts/attune

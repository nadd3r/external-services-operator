IMG ?= ghcr.io/example/external-services-operator:0.6.0
PLATFORMS ?= linux/amd64,linux/arm64
CONTROLLER_GEN_VERSION ?= v0.23.0
CONTROLLER_GEN ?= $(shell go env GOPATH)/bin/controller-gen
CHART ?= ../charts/external-services
TRIVY ?= trivy
PROMTOOL ?= promtool
# Severities that fail trivy-image. Set TRIVY_IMAGE_FLAGS= to also report
# vulnerabilities that have no fixed version yet.
TRIVY_SEVERITY ?= HIGH,CRITICAL
TRIVY_IMAGE_FLAGS ?= --ignore-unfixed

.PHONY: all help controller-gen generate manifests fmt vet test test-integration \
	clusterrole test-alerts build run docker-build docker-buildx docker-push \
	trivy-image trivy-config sbom helm-lint

all: generate manifests test build

help: ## List targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

controller-gen: ## Install controller-gen
	test -x $(CONTROLLER_GEN) || go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)

generate: controller-gen ## Regenerate DeepCopy methods
	$(CONTROLLER_GEN) object paths=./api/...

manifests: controller-gen ## Regenerate the CRD and copy it into the Helm chart
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:artifacts:config=config/crd
	./hack/sync-crd.sh

fmt: ## go fmt
	go fmt ./...

vet: ## go vet
	go vet ./...

test: fmt vet ## Unit tests
	go test ./... -coverprofile cover.out

# Runs test/integration against a real kube-apiserver, etcd and
# kube-controller-manager (the Job and CronJob controllers).
#   KUBEBUILDER_ASSETS   directory with kube-apiserver, etcd, kube-controller-manager
#   GATEWAY_API_CRDS     optional: Gateway API CRD manifest (enables the HTTPRoute test)
#   OPERATOR_CLUSTERROLE optional: rendered chart ClusterRole (enables the RBAC test);
#                        run "make clusterrole" to create bin/clusterrole.yaml
test-integration: ## Integration tests (see comment above for env vars)
	go test -tags integration -count=1 -timeout 15m ./test/integration/...

clusterrole: ## Render the chart's ClusterRole for the RBAC integration test
	mkdir -p bin
	helm template es $(CHART) --show-only templates/rbac.yaml | awk 'BEGIN{RS="---"} /kind: ClusterRole\n/' > bin/clusterrole.yaml

test-alerts: ## Unit-test the chart's PrometheusRule alerts with promtool
	mkdir -p bin
	helm template es $(CHART) -n platform --set metrics.prometheusRule.enabled=true \
		--show-only templates/prometheusrule.yaml | awk '/^spec:/{f=1;next} f{sub(/^  /,""); print}' > bin/alert-rules.yaml
	$(PROMTOOL) check rules bin/alert-rules.yaml
	cd test/alerts && $(PROMTOOL) test rules alerts_test.yaml

build: ## Build the operator binary into bin/manager
	CGO_ENABLED=0 go build -o bin/manager ./cmd

run: ## Run against the current kubeconfig (set OPERATOR_IMAGE for probe pods)
	OPERATOR_IMAGE=$(IMG) go run ./cmd --leader-elect=false

docker-build: ## Build the image (--pull picks up the latest patched base images)
	docker build --pull -t $(IMG) .

docker-buildx: ## Multi-arch build and push
	docker buildx build --pull --platform $(PLATFORMS) -t $(IMG) --push .

docker-push: ## Push the image
	docker push $(IMG)

trivy-image: ## Scan the image for vulnerabilities and secrets
	$(TRIVY) image --scanners vuln,secret --severity $(TRIVY_SEVERITY) $(TRIVY_IMAGE_FLAGS) --exit-code 1 $(IMG)

trivy-config: ## Scan the Dockerfile and Helm chart for misconfigurations
	$(TRIVY) config --ignorefile ../.trivyignore.yaml --exit-code 1 .
	$(TRIVY) config --ignorefile ../.trivyignore.yaml --exit-code 1 $(CHART)

sbom: ## Write a CycloneDX SBOM of the image to bin/sbom.cdx.json
	mkdir -p bin
	$(TRIVY) image --format cyclonedx --output bin/sbom.cdx.json $(IMG)

helm-lint: ## Lint the Helm chart
	helm lint $(CHART) --strict

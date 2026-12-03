.PHONY: unit
unit:
	./hack/unit.sh

OUTPUT_DIR ?= ../build/_output

# GO_COMPLIANCE_POLICY=exempt_all is required for test binaries per ART compliance policy.
.PHONY: build-tests-ext
build-tests-ext: ## Build the OTE binary for Windows Containers tests.
	GOFLAGS="" GOWORK=off ./hack/download-ote-smoke-dependency.sh
	GOFLAGS="" GOWORK=off go mod download && \
	GOFLAGS="" GOWORK=off GO_COMPLIANCE_POLICY="exempt_all" go build -o "$(OUTPUT_DIR)/bin/wmco-tests-ext" ./cmd/wmco-tests-ext

.PHONY: ote-unit
ote-unit: ## Run focused unit tests for OTE TLS helper logic.
	./hack/tls-unit.sh

.PHONY: gen-csi-manifests
gen-csi-manifests: ## Regenerate test/e2e/csi_manifests_gen.go from hack/manifests/csi.
	./hack/gen-csi-manifests.sh

.PHONY: verify-csi-manifests
verify-csi-manifests: ## Verify the generated Windows CSI manifests match hack/manifests/csi.
	@tmp=$$(mktemp) || exit 1; trap 'rm -f "$$tmp"' EXIT; ./hack/gen-csi-manifests.sh "$$tmp" && diff -u test/e2e/csi_manifests_gen.go "$$tmp"

.PHONY: lint
lint: verify-csi-manifests ## Run OTE lint checks.

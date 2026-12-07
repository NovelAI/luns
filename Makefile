ENVTEST_K8S ?= 1.35.x
ENVTEST_DIR ?= $(HOME)/.local/share/kubebuilder-envtest
SETUP_ENVTEST ?= $(shell command -v setup-envtest 2>/dev/null || echo $(HOME)/go/bin/setup-envtest)

.PHONY: build test test-e2e envtest vet gen run-gui dist ci-local

build:
	go build -o bin/ ./cmd/...

vet:
	go vet ./...

envtest:
	@test -x $(SETUP_ENVTEST) || go install sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25
	@$(SETUP_ENVTEST) use $(ENVTEST_K8S) --bin-dir $(ENVTEST_DIR) -p path

test:
	KUBEBUILDER_ASSETS="$(shell $(MAKE) -s envtest)" go test ./... -count=1 -timeout 15m

# Runs the tests that need running pods against LUNS_E2E_KUBECONFIG and LUNS_E2E_CONTEXT.
test-e2e:
	LUNS_E2E=1 KUBEBUILDER_ASSETS="$(shell $(MAKE) -s envtest)" go test ./core/ ./tui/ -run 'E2E' -count=1 -timeout 20m -v

gen:
	tygo generate

gui/node_modules: gui/package.json gui/package-lock.json
	cd gui && npm install
	@touch $@

# Builds the sidecar into bin/ and starts the GUI in dev mode against it.
run-gui: build gui/node_modules
	cd gui && npm run dev

# Builds the GUI packages for the local platform into gui/release/: the unsigned arm64 and x64
# .dmg and .zip on macOS, the x64 and arm64 AppImages on Linux.
dist: gui/node_modules
	cd gui && npm run dist:$(if $(filter Darwin,$(shell uname -s)),mac,linux)

# Runs the CI envtest job in a Linux container with 2 CPUs and the race detector, as GitHub Actions
# does. Use it to reproduce CI failures. COUNT, PKGS, and RUN narrow or repeat the run.
ci-local:
	sh scripts/ci-local.sh

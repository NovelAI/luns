#!/bin/sh
# Runs the CI envtest job locally the way GitHub Actions runs it: Linux, 2 CPUs, the race detector.
# A fast macOS machine hides races and timing bugs that the CI runner hits, so this is the place to
# reproduce a CI failure. COUNT repeats every test; RUN and PKGS narrow the run.
#   scripts/ci-local.sh                         all packages once
#   COUNT=5 PKGS=./tui/ scripts/ci-local.sh     the TUI tests five times
#   RUN=TestDrain COUNT=10 scripts/ci-local.sh
set -eu
COUNT=${COUNT:-1}
PKGS=${PKGS:-./...}
RUN=${RUN:-.}
CPUS=${CPUS:-2}
cd "$(dirname "$0")/.."
# The container needs CPUS cores to itself to behave like the CI runner. With fewer spare cores in the
# Docker VM (Rancher Desktop defaults to 2, shared with its own cluster), the local API server starves
# and tests time out for reasons CI never sees.
VM_CPUS=$(docker info --format '{{.NCPU}}' 2>/dev/null || echo 0)
if [ "$VM_CPUS" -lt $((CPUS + 2)) ]; then
  echo "warning: the Docker VM has $VM_CPUS CPUs; give it at least $((CPUS + 2)) so this run gets $CPUS to itself, or timeouts here may not reproduce in CI" >&2
fi
exec docker run --rm --cpus "$CPUS" \
  -v "$PWD":/src -w /src \
  -v luns-ci-gomod:/go/pkg/mod -v luns-ci-gocache:/root/.cache/go-build -v luns-ci-envtest:/envtest \
  -e GOFLAGS=-buildvcs=false \
  golang:1.26 sh -c "
    set -e
    go install sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25
    export KUBEBUILDER_ASSETS=\$(setup-envtest use 1.35.x --bin-dir /envtest -p path)
    go vet ./...
    go test -race $PKGS -run '$RUN' -count=$COUNT -timeout 60m
  "

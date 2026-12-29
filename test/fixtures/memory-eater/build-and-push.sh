#!/usr/bin/env bash
# Build and push the memory-eater E2E fixture image to quay.io/kubernaut-cicd
#
# Authority: BR-PLATFORM-014 lineage (E2E fixture registry contract — the
# same quay.io/kubernaut-cicd namespace as the test-workflows and
# tekton-bundles fixtures).
#
# Usage:
#   ./build-and-push.sh              # Build and push multi-arch (amd64 + arm64)
#   ./build-and-push.sh --local      # Build local-only (no push, current arch only)
#
# Prerequisites:
#   - podman login quay.io (for push)
#   - podman with multi-arch manifest support
#
# The image MUST carry a POSIX shell (busybox base): the fullpipeline
# history-2496 journey execs a readiness probe
# (`sh -c 'cat /sys/fs/cgroup/memory.max ...'`) inside the container —
# see Dockerfile.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REGISTRY="quay.io/kubernaut-cicd"
IMAGE_NAME="memory-eater"
VERSION="1.0"
FULL_REF="${REGISTRY}/${IMAGE_NAME}:${VERSION}"
LOCAL_ONLY=false

if [[ "${1:-}" == "--local" ]]; then
    LOCAL_ONLY=true
fi

echo "============================================"
echo "Building memory-eater E2E fixture image"
echo "============================================"
echo "Image: ${FULL_REF}"
echo "Mode:  $(if $LOCAL_ONLY; then echo 'LOCAL ONLY'; else echo 'MULTI-ARCH + PUSH'; fi)"
echo ""

if $LOCAL_ONLY; then
    # Build for current architecture only (fast, for local testing)
    podman build -t "${FULL_REF}" "${SCRIPT_DIR}"
    echo "Built (local arch only)"
else
    # Build and push multi-arch manifest (amd64 + arm64)
    # Consistent with test/fixtures/job/build-and-push.sh
    # rm-if-exists then create: converges on fresh hosts (no leftover) and
    # dirty hosts (stale manifest from an aborted run) alike. The previous
    # `create || rm && create` form ran create twice on a fresh host and
    # aborted under set -e on the duplicate (CodeRabbit #2954).
    podman manifest rm "${FULL_REF}" 2>/dev/null || true
    podman manifest create "${FULL_REF}"

    podman build --platform linux/amd64 -t "${FULL_REF}-amd64" "${SCRIPT_DIR}"
    podman build --platform linux/arm64 -t "${FULL_REF}-arm64" "${SCRIPT_DIR}"

    podman manifest add "${FULL_REF}" "${FULL_REF}-amd64"
    podman manifest add "${FULL_REF}" "${FULL_REF}-arm64"

    podman manifest push "${FULL_REF}" "docker://${FULL_REF}"
    echo "Pushed multi-arch manifest"
fi

echo "============================================"
echo "Done"
if ! $LOCAL_ONLY; then
    echo "Pushed to: ${FULL_REF}"
fi
echo "============================================"

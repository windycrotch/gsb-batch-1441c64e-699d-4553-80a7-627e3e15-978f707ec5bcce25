#!/usr/bin/env bash
# Runs the controller test suite against a local envtest control plane.
#
# Usage:
#   KUBEBUILDER_ASSETS=/path/to/kubebuilder/bin hack/run-envtest-tests.sh
#
# If KUBEBUILDER_ASSETS is unset, setup-envtest (installed by `make envtest`)
# is used to fetch/download the assets for ENVTEST_K8S_VERSION.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [[ -z "${KUBEBUILDER_ASSETS:-}" ]]; then
  echo "KUBEBUILDER_ASSETS is not set; resolving via setup-envtest" >&2
  KUBEBUILDER_ASSETS="$("${ROOT_DIR}/bin/setup-envtest" use 1.27.1 --bin-dir "${ROOT_DIR}/bin" -p path)"
fi

echo "Using envtest assets: ${KUBEBUILDER_ASSETS}" >&2
cd "${ROOT_DIR}"
KUBEBUILDER_ASSETS="${KUBEBUILDER_ASSETS}" go test ./... "$@"

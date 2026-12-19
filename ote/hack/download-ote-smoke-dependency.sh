#!/bin/bash
set -o errexit
set -o nounset
set -o pipefail

module=github.com/openshift-eng/openshift-tests-extension
commit=07f9c213a1c8b492a5234381843be9294b534b85

if GOPROXY=off go mod download "${module}" 2>/dev/null; then
  exit 0
fi

# OTE PR #86 is outside Go's usual upstream branch and tag fetch. Make
# its pinned commit visible to Go while it verifies the checked-in go.sum.
source_dir=$(mktemp -d)
trap 'rm -rf -- "${source_dir}"' EXIT
git init --bare -q "${source_dir}"
git -C "${source_dir}" fetch -q "https://${module}" "${commit}:refs/heads/ote-mirror-smoke"

GONOPROXY="${module}" \
  GIT_CONFIG_COUNT=1 \
  GIT_CONFIG_KEY_0="url.file://${source_dir}.insteadOf" \
  GIT_CONFIG_VALUE_0="https://${module}" \
  go mod download "${module}"

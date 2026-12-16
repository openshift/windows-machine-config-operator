#!/usr/bin/env bash
#
# flip-revision.sh — pin a WMCO release stream's Components to its git branch.
#
# On branch day a new stream is added tracking `master`. Once the upstream
# `release-<X.Y>` branch is cut in openshift/windows-machine-config-operator,
# both the build and bundle Components must be retargeted from `master` to
# `release-<X.Y>`. This edits the single source file and rebuilds.
#
# Idempotent: if already pinned to release-<X.Y> it is a no-op.
#
# Usage:
#   flip-revision.sh <stream> [--krd DIR] [--to <revision>] [--no-build]
#
#   <stream>        e.g. 5-3 (or 5.3)
#   --to <rev>      Override the target revision (default: release-<X.Y>, e.g. release-5.3)
#   --krd DIR       konflux-release-data path (default: env / ~/gitlab/releng/konflux-release-data)
#   --no-build      Skip the auto-generated rebuild.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
source "$SCRIPT_DIR/lib.sh"

STREAM="" KRD_ARG="" TO="" DO_BUILD=1
while [ $# -gt 0 ]; do
  case "$1" in
    --krd)      KRD_ARG="${2:?}"; shift 2 ;;
    --to)       TO="${2:?}"; shift 2 ;;
    --no-build) DO_BUILD=0; shift ;;
    -h|--help)  sed -n '2,20p' "$0"; exit 0 ;;
    -*)         die "unknown option: $1" ;;
    *)          [ -z "$STREAM" ] && STREAM="$1" || die "unexpected argument: $1"; shift ;;
  esac
done
[ -n "$STREAM" ] || die "missing <stream> (e.g. 5-3). See --help."

KRD="$(resolve_krd "$KRD_ARG")"
compute_versions "$STREAM"            # sets S SDOT ...
TARGET="${TO:-release-${SDOT}}"

FILE="$KRD/$KRD_TENANT_REL/applications/wmco/windows-machine-config-operator-release-${S}.yaml"
[ -f "$FILE" ] || die "source not found: $FILE (run bump-release.sh ${S} first)"

step "Pinning release-${S} Components: revision -> ${TARGET}"
if grep -q "revision: ${TARGET}\b" "$FILE" && ! grep -q "revision: master" "$FILE"; then
  log "  already pinned to ${TARGET}; nothing to do."
else
  # Only the two Component blocks carry 'revision:'; replace master -> target.
  sed -i "s#^\([[:space:]]*\)revision: master\$#\1revision: ${TARGET}#" "$FILE"
  grep -q "revision: master" "$FILE" && die "unexpected leftover 'revision: master' in $FILE"
  log "  updated $FILE"
fi

if [ "$DO_BUILD" -eq 1 ]; then
  run_build "$KRD"
fi

step "Done: release-${S} pinned to ${TARGET}."
log  "Review 'git diff' in $KRD and commit source + auto-generated/."

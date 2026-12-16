#!/usr/bin/env bash
#
# validate.sh — validate konflux-release-data after a WMCO release bump.
#
# Runs, in order:
#   1. build-single.sh for the WMCO tenant  (regenerate auto-generated/)
#   2. tox -e yamllint                       (lint config/ + tenants-config/cluster)
#   3. tox -e test                           (schema + constraint validation)
#
# Does NOT run `tox -e tenants-config-test`: in a non-MR context that target does
# a full rebuild and then FAILS on any dirty working tree, so it always "fails"
# on an in-progress bump. CI validates generated output against committed files.
# `tox -e integration` is also skipped (needs PYXIS_URL / CGW_TOKEN_RO /
# PRODSEC_PRODUCT_DEFINITIONS_URL).
#
# Usage: validate.sh [--krd DIR] [--skip-build]
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
source "$SCRIPT_DIR/lib.sh"

KRD_ARG="" SKIP_BUILD=0
while [ $# -gt 0 ]; do
  case "$1" in
    --krd)        KRD_ARG="${2:?}"; shift 2 ;;
    --skip-build) SKIP_BUILD=1; shift ;;
    -h|--help)    sed -n '2,18p' "$0"; exit 0 ;;
    *)            die "unknown argument: $1" ;;
  esac
done

KRD="$(resolve_krd "$KRD_ARG")"
TOX="$(find_tox "$KRD")"

[ "$SKIP_BUILD" -eq 1 ] || run_build "$KRD"

rc=0
step "yamllint"
( cd "$KRD" && $TOX -e yamllint ) || { log "yamllint FAILED"; rc=1; }

step "schema + constraint tests (tox -e test)"
( cd "$KRD" && $TOX -e test ) || { log "tox -e test FAILED"; rc=1; }

if [ "$rc" -eq 0 ]; then
  step "VALIDATION PASSED"
else
  step "VALIDATION FAILED (see output above)"
fi
exit "$rc"

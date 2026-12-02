#!/usr/bin/env bash
#
# bump-release.sh — add a new WMCO release stream to konflux-release-data.
#
# Deterministic & idempotent: generates all source files from templates, inserts
# the new entries into the kustomizations and the two shared fbc RPAs, then
# regenerates the auto-generated manifests. Re-running with the same arguments
# reproduces byte-identical output.
#
# Usage:
#   bump-release.sh <new-stream> [options]
#
#   <new-stream>        e.g. 5-3  (or 5.3). The release stream being added.
#
# Options:
#   --old <stream>      Previous stream used as the kustomization/RPA anchor.
#                       Default: auto-detected as the highest existing release.
#   --author <user>     ReleasePlan author label. Default: $WMCO_RELEASE_AUTHOR,
#                       else your glab username, else git email local-part.
#   --krd <dir>         Path to konflux-release-data. Default:
#                       $KONFLUX_RELEASE_DATA_DIR else ~/gitlab/releng/konflux-release-data
#   --no-build          Do not run build-single.sh (skip auto-generated refresh).
#   --validate          After building, run validate.sh (yamllint + schema tests).
#   -h | --help         Show this help.
#
# New Components are created on `revision: master` (branch-day convention). After
# the upstream release-<X.Y> branch is cut, run flip-revision.sh to pin them.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
source "$SCRIPT_DIR/lib.sh"
# shellcheck source=templates.sh
source "$SCRIPT_DIR/templates.sh"

NEW="" OLD="" AUTHOR_ARG="" KRD_ARG="" DO_BUILD=1 DO_VALIDATE=0
while [ $# -gt 0 ]; do
  case "$1" in
    --old)      OLD="${2:?}"; shift 2 ;;
    --author)   AUTHOR_ARG="${2:?}"; shift 2 ;;
    --krd)      KRD_ARG="${2:?}"; shift 2 ;;
    --no-build) DO_BUILD=0; shift ;;
    --validate) DO_VALIDATE=1; shift ;;
    -h|--help)  sed -n '2,30p' "$0"; exit 0 ;;
    -*)         die "unknown option: $1" ;;
    *)          [ -z "$NEW" ] && NEW="$1" || die "unexpected argument: $1"; shift ;;
  esac
done
[ -n "$NEW" ] || die "missing <new-stream> (e.g. 5-3). See --help."

KRD="$(resolve_krd "$KRD_ARG")"
compute_versions "$NEW"                 # sets S SDOT W WDOT FBCCTX
AUTHOR="$(resolve_author "$AUTHOR_ARG")"
export S SDOT W WDOT FBCCTX AUTHOR

if [ -z "$OLD" ]; then
  OLD="$(detect_old_stream "$KRD" "$S")"
  [ -n "$OLD" ] || die "could not auto-detect previous stream; pass --old <stream>."
fi
[ "$OLD" != "$S" ] || die "previous stream equals new stream ($S); nothing to anchor against."

TENANT="$KRD/$KRD_TENANT_REL"
RPADIR="$KRD/$KRD_RPA_REL"

step "WMCO Konflux release bump"
log  "  konflux-release-data : $KRD"
log  "  new stream (S)       : $S        (OCP docs ${SDOT})"
log  "  WMCO version (W)     : $W      (${WDOT}, fbc context ${FBCCTX})"
log  "  previous stream      : $OLD   (anchor)"
log  "  author               : $AUTHOR"

# 1) config/ managed ReleasePlanAdmissions (per-version, registry) -------------
step "Writing managed RPAs (config/)"
tpl_rpa_staging | write_file "$RPADIR/windows-machine-config-operator-${W}-staging.yaml"
tpl_rpa_prod    | write_file "$RPADIR/windows-machine-config-operator-${W}-prod.yaml"

# 2) tenants-config source files ----------------------------------------------
step "Writing tenants-config source (applications / stage / prod)"
tpl_app_registry  | write_file "$TENANT/applications/wmco/windows-machine-config-operator-release-${S}.yaml"
tpl_app_fbc       | write_file "$TENANT/applications/wmco-fbc/windows-machine-config-operator-fbc-release-${S}.yaml"
tpl_stage_registry| write_file "$TENANT/stage/windows-machine-config-operator-release-${S}.yaml"
tpl_stage_fbc     | write_file "$TENANT/stage/windows-machine-config-operator-fbc-release-${S}.yaml"
tpl_prod_registry | write_file "$TENANT/prod/windows-machine-config-operator-release-${S}.yaml"
tpl_prod_fbc      | write_file "$TENANT/prod/windows-machine-config-operator-fbc-release-${S}.yaml"

# 3) kustomization.yaml entries (idempotent, inserted before the OLD entry) ----
step "Updating kustomizations"
reg_new="- windows-machine-config-operator-release-${S}.yaml"
reg_old="windows-machine-config-operator-release-${OLD}.yaml"
fbc_new="- windows-machine-config-operator-fbc-release-${S}.yaml"
fbc_old="windows-machine-config-operator-fbc-release-${OLD}.yaml"

insert_before "$TENANT/applications/wmco/kustomization.yaml"      "$reg_new" "$reg_old"
insert_before "$TENANT/applications/wmco-fbc/kustomization.yaml"  "$fbc_new" "$fbc_old"
for env in stage prod; do
  insert_before "$TENANT/$env/kustomization.yaml" "$fbc_new" "$fbc_old"
  insert_before "$TENANT/$env/kustomization.yaml" "$reg_new" "$reg_old"
done

# 4) shared fbc RPAs — add the new application to their `applications:` list ----
step "Updating shared fbc RPAs (config/)"
fbc_app_new="- windows-machine-config-operator-fbc-release-${S}"
fbc_app_old="windows-machine-config-operator-fbc-release-${OLD}"
insert_before "$RPADIR/windows-machine-config-operator-fbc-stage.yaml" "$fbc_app_new" "$fbc_app_old"
insert_before "$RPADIR/windows-machine-config-operator-fbc-prod.yaml"  "$fbc_app_new" "$fbc_app_old"

# 5) regenerate auto-generated manifests --------------------------------------
if [ "$DO_BUILD" -eq 1 ]; then
  run_build "$KRD"
else
  log ""
  log "Skipped build (--no-build). Run: (cd $KRD/tenants-config && ./build-single.sh $KRD_TENANT_NAME)"
fi

# 6) optional validation ------------------------------------------------------
if [ "$DO_VALIDATE" -eq 1 ]; then
  "$SCRIPT_DIR/validate.sh" --krd "$KRD"
fi

step "Done: added WMCO ${WDOT} (release-${S})."
cat >&2 <<EOF

Next steps:
  * Review 'git status' / 'git diff' in $KRD (commit source AND auto-generated/).
  * Validate (if not already):  $SCRIPT_DIR/validate.sh --krd "$KRD"
  * Branch-day retarget (after the upstream release-${SDOT} branch is cut):
        $SCRIPT_DIR/flip-revision.sh ${S} --krd "$KRD"
  * Open the MR in konflux-release-data (push a branch; never fork the repo).
EOF

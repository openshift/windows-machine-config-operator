# shellcheck shell=bash
# lib.sh — shared helpers for the WMCO Konflux release-bump scripts.
# Source this; it defines functions only (no side effects beyond that).

# --- paths inside the konflux-release-data (KRD) repo --------------------------
KRD_TENANT_REL="tenants-config/cluster/stone-prd-rh01/tenants/windows-machine-conf-tenant"
KRD_RPA_REL="config/stone-prd-rh01.pg1f.p1/product/ReleasePlanAdmission/windows-machine-conf"
KRD_TENANT_NAME="windows-machine-conf-tenant"

log()  { printf '%s\n' "$*" >&2; }
step() { printf '\n==> %s\n' "$*" >&2; }
die()  { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

# resolve_krd [path] -> absolute path to konflux-release-data, or die.
# Precedence: explicit arg > $KONFLUX_RELEASE_DATA_DIR > default checkout.
resolve_krd() {
  local k="${1:-${KONFLUX_RELEASE_DATA_DIR:-}}"
  [ -n "$k" ] || k="$HOME/gitlab/releng/konflux-release-data"
  [ -d "$k/tenants-config" ] || die "konflux-release-data not found at '$k'. Pass --krd DIR or set KONFLUX_RELEASE_DATA_DIR."
  ( cd "$k" && pwd )
}

# compute_versions <new-stream>  (accepts 5-3 or 5.3)
# Sets globals: S SDOT W WDOT FBCCTX
# WMCO product major = OCP major + 6  (4->10, 5->11, 6->12); minor is preserved.
compute_versions() {
  local new="${1//./-}"
  [[ "$new" =~ ^([0-9]+)-([0-9]+)$ ]] || die "invalid stream '$1' (expected like 5-3 or 5.3)"
  local maj="${BASH_REMATCH[1]}" min="${BASH_REMATCH[2]}"
  S="${maj}-${min}"
  SDOT="${maj}.${min}"
  local wmaj=$(( maj + 6 ))
  W="${wmaj}-${min}"
  WDOT="${wmaj}.${min}"
  FBCCTX="v${wmaj}.${min}"
}

# detect_old_stream <krd> <new-dash>  -> highest existing release-X-Y (dash), excluding <new>.
detect_old_stream() {
  local krd="$1" new="$2"
  local dir="$krd/$KRD_TENANT_REL/applications/wmco"
  ls "$dir"/windows-machine-config-operator-release-*.yaml 2>/dev/null \
    | sed -E 's#.*/windows-machine-config-operator-release-([0-9]+-[0-9]+)\.yaml$#\1#' \
    | grep -vx "$new" \
    | sort -t- -k1,1n -k2,2n \
    | tail -1
}

# resolve_author [explicit]  -> author label value, or die.
# Precedence: explicit arg > $WMCO_RELEASE_AUTHOR > glab username > git email local-part.
resolve_author() {
  local a="${1:-${WMCO_RELEASE_AUTHOR:-}}"
  if [ -z "$a" ] && command -v glab >/dev/null 2>&1; then
    a="$(glab api user --hostname gitlab.cee.redhat.com --jq .username 2>/dev/null || true)"
  fi
  if [ -z "$a" ]; then
    local email; email="$(git config user.email 2>/dev/null || true)"
    [ -n "$email" ] && a="${email%@*}"
  fi
  [ -n "$a" ] || die "cannot determine author; pass --author USER or set WMCO_RELEASE_AUTHOR."
  printf '%s' "$a"
}

# write_file <path> <content-on-stdin>  -> create/overwrite deterministically.
write_file() {
  local path="$1"; shift
  mkdir -p "$(dirname "$path")"
  cat > "$path"
  log "  wrote $path"
}

# insert_before <file> <line-no-indent> <anchor-substr>
# Idempotent: skips if <line> already present. Inserts <line> immediately before
# the first line containing <anchor-substr>, re-using that line's indentation.
insert_before() {
  local file="$1" line="$2" anchor="$3"
  [ -f "$file" ] || die "file not found: $file"
  if grep -qF -- "$line" "$file"; then
    log "  already present in $(basename "$file"): $line"
    return 0
  fi
  grep -qF -- "$anchor" "$file" || die "anchor not found in $file: '$anchor'"
  awk -v line="$line" -v anchor="$anchor" '
    (!ins && index($0, anchor) > 0) {
      match($0, /^[ \t]*/); ind = substr($0, 1, RLENGTH)
      print ind line
      ins = 1
    }
    { print }
  ' "$file" > "$file.wmcobump.tmp" && mv "$file.wmcobump.tmp" "$file"
  log "  patched $(basename "$file"): + $line"
}

# find_tox <krd>  -> a command string that runs tox.
find_tox() {
  local krd="$1"
  if command -v tox >/dev/null 2>&1; then echo "tox"; return 0; fi
  if [ -x "$krd/.venv/bin/tox" ]; then echo "$krd/.venv/bin/tox"; return 0; fi
  if command -v python3 >/dev/null 2>&1 && python3 -c 'import tox' >/dev/null 2>&1; then
    echo "python3 -m tox"; return 0
  fi
  die "tox not found. Install tox, or create a venv at $krd/.venv with tox installed."
}

# run_build <krd>  -> regenerate auto-generated manifests for the WMCO tenant only.
run_build() {
  local krd="$1"
  step "Regenerating auto-generated manifests (build-single.sh $KRD_TENANT_NAME)"
  ( cd "$krd/tenants-config" && ./build-single.sh "$KRD_TENANT_NAME" ) \
    || die "build-single.sh failed"
}

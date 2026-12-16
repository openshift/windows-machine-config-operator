---
name: konflux-release-bump
description: >-
  Add a new WMCO release stream to the Konflux GitOps repo (konflux-release-data):
  applications, components, image repositories, staging/prod ReleasePlans,
  EnterpriseContract IntegrationTestScenarios, and the managed ReleasePlanAdmissions.
  Use when bumping the Windows Machine Config Operator Konflux release config from
  one release-N.M to the next (e.g. 5.2 -> 5.3), on WMCO branch day, or when asked
  to onboard/add the next WMCO release to Konflux. Deterministic & idempotent via
  bundled scripts.
---

# WMCO Konflux Release Bump

## Description

When WMCO cuts a new release branch (e.g. `release-5.3`), a matching set of
Konflux GitOps resources must be added to the **konflux-release-data** repository
(`gitlab.cee.redhat.com/releng/konflux-release-data`). This skill adds one new
release stream end-to-end and deterministically:

- **config/** — two managed `ReleasePlanAdmission`s (registry staging + prod),
  and the new fbc application added to the two **shared** fbc RPAs.
- **tenants-config/** source — `Application` + build/bundle `Component`s +
  `ImageRepository`s (registry and fbc), plus staging/prod `ReleasePlan`s and
  EnterpriseContract `IntegrationTestScenario`s, wired into the `kustomization.yaml`
  files.
- **tenants-config/auto-generated/** — regenerated from source via
  `build-single.sh`.

The work is split: generation is handled by **bundled bash scripts** so each run
produces byte-identical output; your job is to run them, review the diff, validate,
and open the merge request.

> This skill operates on the **konflux-release-data** repo, not on the WMCO source
> repo. It does not change WMCO code — only the Konflux release configuration.

## When to Use

- A user asks to add/onboard the next WMCO release to Konflux (e.g. "add WMCO 5.3",
  "bump the WMCO Konflux config from 5.2 to 5.3", "WMCO branch day for release-5.3").
- A new `release-N.M` branch has been (or is about to be) cut in
  `openshift/windows-machine-config-operator`.

Do **not** use this to change build logic, pipelines inside the WMCO repo, or to
release an individual advisory.

## The version model (read this first)

A WMCO Konflux "stream" has two coupled numbers:

| Thing                         | 5.2 example            | Rule for the bump                         |
|-------------------------------|------------------------|-------------------------------------------|
| OCP release stream (`S`)      | `5-2` / `5.2`          | the number you are bumping (e.g. `5-3`)    |
| WMCO product version (`W`)    | `11-2` / `11.2`        | **OCP major + 6**, minor preserved (`11-3`)|
| FBC catalog context dir       | `v11.2`                | `v{W}` (e.g. `v11.3`)                      |
| OCP docs URL version          | `.../5.2/...`          | `= S` dotted (e.g. `.../5.3/...`)          |

So `5-3` → WMCO `11-3` (`11.3`), fbc context `v11.3`, docs `5.3`. The scripts
compute all of this; you only pass the new stream.

## Prerequisites

- A local clone of **konflux-release-data** (branch `main`, clean or with only your
  intended work). The scripts find it via, in order: `--krd DIR`, the
  `KONFLUX_RELEASE_DATA_DIR` env var, then `~/gitlab/releng/konflux-release-data`.
- Tools used by the repo: `python3` + `tox` (a repo `.venv/bin/tox` is auto-used if
  `tox` is not on `PATH`), `yq`, `kustomize`, and the repo's `build-single.sh`.
- `glab` authenticated to `gitlab.cee.redhat.com` (used only to default the
  ReleasePlan `author` label to your username; override with `--author`).
- **Never fork** konflux-release-data — push branches directly (requires `devel`
  LDAP group membership).

## Procedure

All scripts live in `scripts/` next to this file. Let `SC` be that directory.

### 1. Add the new stream

```bash
"$SC/bump-release.sh" <new-stream> [--krd DIR] [--author USER]
# e.g.
"$SC/bump-release.sh" 5-3
```

What it does (idempotent — safe to re-run):
1. Writes the two managed RPAs under `config/.../windows-machine-conf/`.
2. Writes the six tenants-config source files (applications/wmco, applications/wmco-fbc,
   stage ×2, prod ×2).
3. Inserts the new entries into the four `kustomization.yaml` files **and** into the
   two shared fbc RPAs' `applications:` lists (this last step is easy to forget by
   hand — it is what makes fbc releases admissible).
4. Runs `build-single.sh windows-machine-conf-tenant` to regenerate
   `auto-generated/`.

The previous stream is auto-detected as the highest existing `release-*` and used as
the insertion anchor; override with `--old <stream>` if needed (e.g. a cross-major
bump like `4-23` → `5-0`).

New `Component`s are intentionally created on **`revision: master`** — the branch-day
convention. The fbc `Component` has no git revision; it is pinned by its `context`
(`v{W}`) instead.

### 2. Validate

```bash
"$SC/validate.sh" [--krd DIR]
```

Runs `build-single.sh`, then `tox -e yamllint` and `tox -e test` (schema +
constraints). Both must pass.

> Do **not** judge the result by `tox -e tenants-config-test`: in a non-MR context it
> does a full rebuild and then fails on **any** dirty working tree, so it always
> "fails" on in-progress work. CI compares generated output against committed files;
> that is what matters.

### 3. Review and open the MR

- `git -C <krd> status` / `git diff` — expect only `windows-machine-conf-tenant` and
  the `windows-machine-conf` RPA dir to change. Commit **both** the source files and
  the `auto-generated/` directory.
- Confirm CODEOWNERS already covers these paths (it does for existing WMCO dirs);
  run `tox -e codeowners-lint` if unsure.
- Push a branch and open the MR (do not fork). Reference the WMCO ticket.

### 4. Branch-day retarget (follow-up, after the git branch is cut)

Once `release-<X.Y>` exists in `openshift/windows-machine-config-operator`, pin the
Components off `master`:

```bash
"$SC/flip-revision.sh" <new-stream> [--krd DIR]
# e.g.  "$SC/flip-revision.sh" 5-3    ->  revision: release-5.3  (build + bundle)
```

This is typically a **separate, later MR** (the add happens first at `master`). The
previous stream is normally already pinned, so you only retarget the stream whose
branch was just cut.

## What gets created (reference)

For stream `S` (= `5-3`), WMCO `W` (= `11-3`):

**config/stone-prd-rh01.pg1f.p1/product/ReleasePlanAdmission/windows-machine-conf/**
- `windows-machine-config-operator-<W>-staging.yaml` — new; registry policy
  `registry-windows-machine-conf-stage`, `registry.stage.redhat.io`, SA
  `release-registry-staging`, `intention: staging`, `product_version: "<W.dot>"`.
- `windows-machine-config-operator-<W>-prod.yaml` — new; prod equivalents
  (`registry.redhat.io`, `release-registry-prod`, `intention: production`).
- `windows-machine-config-operator-fbc-stage.yaml` / `-fbc-prod.yaml` — **edited**:
  `- windows-machine-config-operator-fbc-release-<S>` added to `applications:`.

**tenants-config/.../windows-machine-conf-tenant/**
- `applications/wmco/windows-machine-config-operator-release-<S>.yaml` — Application,
  build Component, bundle Component (`build-nudges-ref` → bundle,
  `nudge_renovate_config_map` on the bundle), two ImageRepositories. `revision: master`.
- `applications/wmco-fbc/windows-machine-config-operator-fbc-release-<S>.yaml` —
  Application, `fbc-builder` Component (`context: v<W.dot>`, `Containerfile.catalog`),
  ImageRepository.
- `stage/windows-machine-config-operator-release-<S>.yaml` — ReleasePlan
  (`auto-release: "true"`, RPA `…-<W>-staging`, `author`) + registry EC ITS.
- `stage/windows-machine-config-operator-fbc-release-<S>.yaml` — ReleasePlan (shared
  `fbc-stage` RPA) + fbc EC ITS.
- `prod/windows-machine-config-operator-release-<S>.yaml` — ReleasePlan
  (`auto-release: "false"`, RPA `…-<W>-prod`, no grace period, no ITS).
- `prod/windows-machine-config-operator-fbc-release-<S>.yaml` — ReleasePlan (shared
  `fbc-prod` RPA; name uses `-fbc-prod-release-<S>`; no author label).
- `applications/wmco/kustomization.yaml`, `applications/wmco-fbc/kustomization.yaml`,
  `stage/kustomization.yaml`, `prod/kustomization.yaml` — **edited** (new entries).
- `auto-generated/.../` — regenerated (Applications, Components, ImageRepositories,
  ReleasePlans, IntegrationTestScenarios). Never hand-edit; always rebuild.

## Lifecycle references (the three MRs this encodes)

- Branch-day add (RPAs + tenant apps/components/RPs/ITS + kustomizations):
  `releng/konflux-release-data!17553` ("Add WMCO 11.0.0 for release-5-0").
- Revision retarget (`master` → `release-X.Y`): `!22295` ("set revision to release-5-0").
  → `flip-revision.sh`.
- Shared fbc RPA `applications:` update: `!24807` ("add missing applications to
  staging and prod RPAs"). → folded into `bump-release.sh` step 3.

## Scripts

- `scripts/bump-release.sh` — orchestrator (generate + wire + build).
- `scripts/flip-revision.sh` — pin a stream's Components to `release-X.Y`.
- `scripts/validate.sh` — build + yamllint + schema/constraint tests.
- `scripts/lib.sh` — shared helpers (version math, repo resolution, idempotent
  inserts, tox discovery).
- `scripts/templates.sh` — exact, version-parameterized file bodies. These are
  verified to reproduce the committed 5.2 files byte-for-byte; if the team changes
  the canonical shape of a resource, update the matching template here.

# shellcheck shell=bash
# templates.sh — emits the exact source YAML for a WMCO Konflux release stream.
#
# Every function writes one file's content to stdout. They read these globals
# (set by lib.sh::compute_versions and the caller):
#   S       release stream, dash form      e.g. 5-3
#   SDOT    release stream, dot form       e.g. 5.3   (OCP docs version)
#   W       WMCO product version, dash     e.g. 11-3  (RPA name infix)
#   WDOT    WMCO product version, dot      e.g. 11.3  (release-notes text / product_version)
#   FBCCTX  FBC catalog context dir        e.g. v11.3
#   AUTHOR  release.appstudio.openshift.io/author label value
#
# NOTE: all heredocs below are UNQUOTED so that ${S}/${W}/... expand. The
# Konflux jinja tags ({{ git_short_sha }} etc.) contain no '$' and are emitted
# verbatim. Do not introduce a literal '$' into these templates.

# ---------------------------------------------------------------------------
# tenants-config SOURCE: applications/wmco/<release>.yaml
#   Application + build Component + bundle Component + 2 ImageRepositories.
#   New streams are created on `revision: master` (branch-day default); use
#   flip-revision.sh to pin to release-<SDOT> once the git branch is cut.
# ---------------------------------------------------------------------------
tpl_app_registry() {
cat <<EOF
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: Application
metadata:
    annotations:
        application.thumbnail: "1"
    name: windows-machine-config-operator-release-${S}
    namespace: windows-machine-conf-tenant
spec:
    appModelRepository:
        url: ""
    displayName: windows-machine-config-operator-release-${S}
    gitOpsRepository:
        url: ""
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: Component
metadata:
    annotations:
        build.appstudio.openshift.io/pipeline: '{"name":"docker-build-oci-ta","bundle":"latest"}'
        git-provider: github
        git-provider-url: https://github.com
    name: windows-machine-config-operator-release-${S}
    namespace: windows-machine-conf-tenant
spec:
    application: windows-machine-config-operator-release-${S}
    build-nudges-ref:
        - windows-machine-config-operator-bundle-release-${S}
    componentName: windows-machine-config-operator-release-${S}
    containerImage: quay.io/redhat-user-workloads/windows-machine-conf-tenant/windows-machine-config-operator/windows-machine-config-operator-release-${S}
    source:
        git:
            context: ./
            dockerfileUrl: Containerfile
            revision: master
            url: https://github.com/openshift/windows-machine-config-operator.git
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: Component
metadata:
    annotations:
        build.appstudio.openshift.io/pipeline: '{"name":"docker-build-oci-ta","bundle":"latest"}'
        build.appstudio.openshift.io/nudge_renovate_config_map: wmco-bundle-containerfile-nudge-config
        git-provider: github
        git-provider-url: https://github.com
    name: windows-machine-config-operator-bundle-release-${S}
    namespace: windows-machine-conf-tenant
spec:
    application: windows-machine-config-operator-release-${S}
    componentName: windows-machine-config-operator-bundle-release-${S}
    containerImage: quay.io/redhat-user-workloads/windows-machine-conf-tenant/windows-machine-config-operator/windows-machine-config-operator-bundle-release-${S}
    source:
        git:
            context: ./
            dockerfileUrl: Containerfile.bundle
            revision: master
            url: https://github.com/openshift/windows-machine-config-operator.git
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: ImageRepository
metadata:
    annotations:
        image-controller.appstudio.redhat.com/update-component-image: 'true'
    labels:
        appstudio.redhat.com/application: "windows-machine-config-operator-release-${S}"
        appstudio.redhat.com/component: "windows-machine-config-operator-release-${S}"
    name: imagerepository-for-windows-machine-config-operator-release-${S}-windows-machine-config-operator-release-${S}
    namespace: windows-machine-conf-tenant
spec:
    image:
        name: windows-machine-conf-tenant/windows-machine-config-operator/windows-machine-config-operator-release-${S}
        visibility: public
    notifications:
        - config:
              url: 'https://bombino.api.redhat.com/v1/sbom/quay/push'
          event: repo_push
          method: webhook
          title: SBOM-event-to-Bombino
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: ImageRepository
metadata:
    annotations:
        image-controller.appstudio.redhat.com/update-component-image: 'true'
    labels:
        appstudio.redhat.com/application: "windows-machine-config-operator-release-${S}"
        appstudio.redhat.com/component: "windows-machine-config-operator-bundle-release-${S}"
    name: imagerepository-for-windows-machine-config-operator-release-${S}-windows-machine-config-operator-bundle-release-${S}
    namespace: windows-machine-conf-tenant
spec:
    image:
        name: windows-machine-conf-tenant/windows-machine-config-operator/windows-machine-config-operator-bundle-release-${S}
        visibility: public
    notifications:
        - config:
              url: 'https://bombino.api.redhat.com/v1/sbom/quay/push'
          event: repo_push
          method: webhook
          title: SBOM-event-to-Bombino
EOF
}

# ---------------------------------------------------------------------------
# tenants-config SOURCE: applications/wmco-fbc/<fbc-release>.yaml
#   Application + fbc-builder Component (no git revision; pinned via `context`)
#   + ImageRepository.
# ---------------------------------------------------------------------------
tpl_app_fbc() {
cat <<EOF
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: Application
metadata:
  annotations:
    application.thumbnail: "3"
  name: windows-machine-config-operator-fbc-release-${S}
  namespace: windows-machine-conf-tenant
spec:
  displayName: windows-machine-config-operator-fbc-release-${S}
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: Component
metadata:
  annotations:
    build.appstudio.openshift.io/pipeline: '{"name":"fbc-builder","bundle":"latest"}'
    git-provider: github
    git-provider-url: https://github.com
  name: windows-machine-config-operator-fbc-release-${S}
  namespace: windows-machine-conf-tenant
spec:
  application: windows-machine-config-operator-fbc-release-${S}
  componentName: windows-machine-config-operator-fbc-release-${S}
  containerImage: quay.io/redhat-user-workloads/windows-machine-conf-tenant/windows-machine-config-operator-fbc/windows-machine-config-operator-fbc-release-${S}
  source:
    git:
      context: ${FBCCTX}
      dockerfileUrl: Containerfile.catalog
      url: https://github.com/openshift/windows-machine-config-operator-fbc
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: ImageRepository
metadata:
  labels:
    appstudio.redhat.com/application: "windows-machine-config-operator-fbc-release-${S}"
    appstudio.redhat.com/component: "windows-machine-config-operator-fbc-release-${S}"
  annotations:
    image-controller.appstudio.redhat.com/update-component-image: 'true'
  name: imagerepository-for-windows-machine-config-operator-fbc-windows-machine-config-operator-fbc-release-${S}
  namespace: windows-machine-conf-tenant
spec:
  image:
    name: windows-machine-conf-tenant/windows-machine-config-operator-fbc/windows-machine-config-operator-fbc-release-${S}
    visibility: public
  notifications:
    - config:
        url: 'https://bombino.api.redhat.com/v1/sbom/quay/push'
      event: repo_push
      method: webhook
      title: SBOM-event-to-Bombino
EOF
}

# ---------------------------------------------------------------------------
# tenants-config SOURCE: stage/<release>.yaml  (registry ReleasePlan + ITS)
#   auto-release true; targets the per-version 11-X-staging RPA.
# ---------------------------------------------------------------------------
tpl_stage_registry() {
cat <<EOF
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: ReleasePlan
metadata:
  labels:
    release.appstudio.openshift.io/auto-release: "true"
    release.appstudio.openshift.io/releasePlanAdmission: windows-machine-config-operator-${W}-staging
    release.appstudio.openshift.io/standing-attribution: "true"
    release.appstudio.openshift.io/author: ${AUTHOR}
  name: windows-machine-config-operator-${W}-staging
  namespace: windows-machine-conf-tenant
spec:
  application: windows-machine-config-operator-release-${S}
  data:
    releaseNotes:
      synopsis: 'Red Hat OpenShift for Windows Containers ${WDOT} product release'
      topic: |
        The components for Red Hat OpenShift for Windows Containers ${WDOT} are now available
      description: |
        Red Hat OpenShift for Windows Containers allows you to deploy Windows container workloads running on Windows Server containers.
      references: ["https://docs.redhat.com/en/documentation/openshift_container_platform/${SDOT}/html/windows_container_support_for_openshift/index"]
      solution: |
        For Windows Machine Config Operator upgrades, see the following documentation: https://docs.redhat.com/en/documentation/openshift_container_platform/${SDOT}/html-single/windows_container_support_for_openshift/index#windows-node-upgrades
  releaseGracePeriodDays: 30
  target: rhtap-releng-tenant
---
apiVersion: appstudio.redhat.com/v1beta2
kind: IntegrationTestScenario
metadata:
  name: windows-machine-config-operator-release-${S}-ec
  namespace: windows-machine-conf-tenant
spec:
  params:
    - name: POLICY_CONFIGURATION
      value: rhtap-releng-tenant/registry-windows-machine-conf-prod
  application: windows-machine-config-operator-release-${S}
  contexts:
    - description: Application testing
      name: application
  resolverRef:
    params:
      - name: url
        value: 'https://github.com/conforma/tekton-catalog'
      - name: revision
        value: main
      - name: pathInRepo
        value: pipelines/enterprise-contract/0.1/enterprise-contract.yaml
    resolver: git
EOF
}

# ---------------------------------------------------------------------------
# tenants-config SOURCE: stage/<fbc-release>.yaml  (fbc ReleasePlan + ITS)
#   auto-release true; targets the shared fbc-stage RPA.
# ---------------------------------------------------------------------------
tpl_stage_fbc() {
cat <<EOF
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: ReleasePlan
metadata:
  labels:
    release.appstudio.openshift.io/auto-release: "true"
    release.appstudio.openshift.io/releasePlanAdmission: windows-machine-config-operator-fbc-stage
    release.appstudio.openshift.io/standing-attribution: "true"
    release.appstudio.openshift.io/author: ${AUTHOR}
  name: windows-machine-config-operator-fbc-release-${S}
  namespace: windows-machine-conf-tenant
spec:
  application: windows-machine-config-operator-fbc-release-${S}
  data:
    releaseNotes:
      synopsis: 'Red Hat OpenShift for Windows Containers ${WDOT} product release'
      topic: |
        The components for Red Hat OpenShift for Windows Containers ${WDOT} are now available
      description: |
        Red Hat OpenShift for Windows Containers allows you to deploy Windows container workloads running on Windows Server containers.
      references: ["https://docs.redhat.com/en/documentation/openshift_container_platform/${SDOT}/html/windows_container_support_for_openshift/enabling-windows-container-workloads"]
      solution: |
        For Windows Machine Config Operator upgrades, see the following documentation: https://docs.redhat.com/en/documentation/openshift_container_platform/${SDOT}/html/windows_container_support_for_openshift/windows-node-upgrades
  releaseGracePeriodDays: 30
  target: rhtap-releng-tenant
---
apiVersion: appstudio.redhat.com/v1beta2
kind: IntegrationTestScenario
metadata:
  name: windows-machine-config-operator-fbc-release-${S}-ec
  namespace: windows-machine-conf-tenant
spec:
  params:
    - name: POLICY_CONFIGURATION
      value: rhtap-releng-tenant/fbc-stage
  application: windows-machine-config-operator-fbc-release-${S}
  contexts:
    - description: Application testing
      name: application
  resolverRef:
    params:
      - name: url
        value: 'https://github.com/conforma/tekton-catalog'
      - name: revision
        value: main
      - name: pathInRepo
        value: pipelines/enterprise-contract/0.1/enterprise-contract.yaml
    resolver: git
EOF
}

# ---------------------------------------------------------------------------
# tenants-config SOURCE: prod/<release>.yaml  (registry ReleasePlan only)
#   auto-release false; no grace period; no ITS. Targets 11-X-prod RPA.
# ---------------------------------------------------------------------------
tpl_prod_registry() {
cat <<EOF
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: ReleasePlan
metadata:
  labels:
    release.appstudio.openshift.io/auto-release: "false"
    release.appstudio.openshift.io/releasePlanAdmission: windows-machine-config-operator-${W}-prod
    release.appstudio.openshift.io/standing-attribution: "true"
    release.appstudio.openshift.io/author: ${AUTHOR}
  name: windows-machine-config-operator-${W}-prod
  namespace: windows-machine-conf-tenant
spec:
  application: windows-machine-config-operator-release-${S}
  data:
    releaseNotes:
      synopsis: 'Red Hat OpenShift for Windows Containers ${WDOT} product release'
      topic: |
        The components for Red Hat OpenShift for Windows Containers ${WDOT} are now available
      description: |
        Red Hat OpenShift for Windows Containers allows you to deploy Windows container workloads running on Windows Server containers.
      references: ["https://docs.redhat.com/en/documentation/openshift_container_platform/${SDOT}/html/windows_container_support_for_openshift/index"]
      solution: |
        For Windows Machine Config Operator upgrades, see the following documentation: https://docs.redhat.com/en/documentation/openshift_container_platform/${SDOT}/html-single/windows_container_support_for_openshift/index#windows-node-upgrades
  target: rhtap-releng-tenant
EOF
}

# ---------------------------------------------------------------------------
# tenants-config SOURCE: prod/<fbc-release>.yaml  (fbc ReleasePlan only)
#   auto-release false; NO author / standing-attribution labels; targets the
#   shared fbc-prod RPA. Name uses the `-fbc-prod-release-` infix.
#   (references uses "[ ... ]" spacing, matching the existing prod fbc files.)
# ---------------------------------------------------------------------------
tpl_prod_fbc() {
cat <<EOF
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: ReleasePlan
metadata:
  labels:
    release.appstudio.openshift.io/auto-release: "false"
    release.appstudio.openshift.io/releasePlanAdmission: windows-machine-config-operator-fbc-prod
  name: windows-machine-config-operator-fbc-prod-release-${S}
  namespace: windows-machine-conf-tenant
spec:
  application: windows-machine-config-operator-fbc-release-${S}
  data:
    releaseNotes:
      synopsis: 'Red Hat OpenShift for Windows Containers ${WDOT} product release'
      topic: |
        The components for Red Hat OpenShift for Windows Containers ${WDOT} are now available
      description: |
        Red Hat OpenShift for Windows Containers allows you to deploy Windows container workloads running on Windows Server containers.
      references: [ "https://docs.redhat.com/en/documentation/openshift_container_platform/${SDOT}/html/windows_container_support_for_openshift/enabling-windows-container-workloads" ]
      solution: |
        For Windows Machine Config Operator upgrades, see the following documentation: https://docs.redhat.com/en/documentation/openshift_container_platform/${SDOT}/html/windows_container_support_for_openshift/windows-node-upgrades
  target: rhtap-releng-tenant
EOF
}

# ---------------------------------------------------------------------------
# config/ MANAGED RPA: registry staging ReleasePlanAdmission (11-X-staging).
#   registry.stage.redhat.io, policy *-stage, SA release-registry-staging.
# ---------------------------------------------------------------------------
tpl_rpa_staging() {
cat <<EOF
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: ReleasePlanAdmission
metadata:
  labels:
    release.appstudio.openshift.io/block-releases: "false" # You must have this set to false to release at all
    pp.engineering.redhat.com/business-unit: "hybrid-platforms"
    # Options for business-unit:
    # "content/policy"
    # "bu/application-developer"
    # "bu/other"
    # "type/product"
    # "bu/rhel-platforms"
    # "bu/hybrid-platforms"
  name: windows-machine-config-operator-${W}-staging
  namespace: rhtap-releng-tenant
spec:
  applications:
    - windows-machine-config-operator-release-${S}
  origin: windows-machine-conf-tenant
  policy: registry-windows-machine-conf-stage
  data:
    releaseNotes:
      product_id: [ 984 ]
      product_name: Red Hat OpenShift for Windows Containers
      product_version: "${WDOT}"
      # To include more advisory information to more closely align with the classic pipeline
      # refer to:
      # https://gitlab.cee.redhat.com/konflux/docs/users/-/blob/main/topics/releasing/releasing-with-an-advisory.md
      # for more values to include here
      # WARNING: Don't include cpe or product_stream here, those should be provided by prodsec
      # under: prodsec/{your tenant}
    mapping:
      components:
        - name: windows-machine-config-operator-release-${S}
          repositories:
            - url: "registry.stage.redhat.io/openshift4-wincw/windows-machine-config-rhel9-operator"
        - name: windows-machine-config-operator-bundle-release-${S}
          repositories:
            - url: "registry.stage.redhat.io/openshift4-wincw/windows-machine-config-operator-bundle"
      defaults:
        tags:
          - "{{ git_short_sha }}"
          - "{{ labels.version }}"
          - "{{ labels.version }}-{{ timestamp }}"
          - "{{ release_timestamp }}"
        pushSourceContainer: true
    intention: staging
  pipeline:
    pipelineRef:
      resolver: git
      params:
        - name: url
          value: "https://github.com/konflux-ci/release-service-catalog.git"
        - name: revision
          value: production
        - name: pathInRepo
          value: "pipelines/managed/rh-advisories/rh-advisories.yaml"
    serviceAccountName: release-registry-staging # Use release-registry-prod for prod
    timeouts:
      pipeline: "1h15m0s"
      tasks: 1h15m0s
EOF
}

# ---------------------------------------------------------------------------
# config/ MANAGED RPA: registry prod ReleasePlanAdmission (11-X-prod).
#   registry.redhat.io, policy *-prod, SA release-registry-prod, production.
# ---------------------------------------------------------------------------
tpl_rpa_prod() {
cat <<EOF
---
apiVersion: appstudio.redhat.com/v1alpha1
kind: ReleasePlanAdmission
metadata:
  labels:
    release.appstudio.openshift.io/block-releases: "false" # You must have this set to false to release at all
    pp.engineering.redhat.com/business-unit: "hybrid-platforms"
    # Options for business-unit:
    # "content/policy"
    # "bu/application-developer"
    # "bu/other"
    # "type/product"
    # "bu/rhel-platforms"
    # "bu/hybrid-platforms"
  name: windows-machine-config-operator-${W}-prod
  namespace: rhtap-releng-tenant
spec:
  applications:
    - windows-machine-config-operator-release-${S}
  origin: windows-machine-conf-tenant
  policy: registry-windows-machine-conf-prod
  data:
    releaseNotes:
      product_id: [ 984 ]
      product_name: Red Hat OpenShift for Windows Containers
      product_version: "${WDOT}"
      # To include more advisory information to more closely align with the classic pipeline
      # refer to:
      # https://gitlab.cee.redhat.com/konflux/docs/users/-/blob/main/topics/releasing/releasing-with-an-advisory.md
      # for more values to include here
      # WARNING: Don't include cpe or product_stream here, those should be provided by prodsec
      # under: prodsec/{your tenant}
    mapping:
      components:
        - name: windows-machine-config-operator-release-${S}
          repositories:
            - url: "registry.redhat.io/openshift4-wincw/windows-machine-config-rhel9-operator"
        - name: windows-machine-config-operator-bundle-release-${S}
          repositories:
            - url: "registry.redhat.io/openshift4-wincw/windows-machine-config-operator-bundle"
      defaults:
        tags:
          - "{{ git_short_sha }}"
          - "{{ labels.version }}"
          - "{{ labels.version }}-{{ timestamp }}"
          - "{{ release_timestamp }}"
        pushSourceContainer: true
    intention: production
  pipeline:
    pipelineRef:
      resolver: git
      params:
        - name: url
          value: "https://github.com/konflux-ci/release-service-catalog.git"
        - name: revision
          value: production
        - name: pathInRepo
          value: "pipelines/managed/rh-advisories/rh-advisories.yaml"
    serviceAccountName: release-registry-prod
    timeouts:
      pipeline: "1h15m0s"
      tasks: 1h15m0s
EOF
}

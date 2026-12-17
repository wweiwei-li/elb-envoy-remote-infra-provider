#!/usr/bin/env bash
# Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
# SPDX-License-Identifier: Apache-2.0
# Checks that tools which install the chart from its registry path can use it. It pushes the
# chart to a local registry at the same path as CHART_REF, then installs it the way customers do:
#   1. CHART_REF ends with the chart name, and the docs point at CHART_REF.
#   2. helm show chart and helm template work from oci://.
#   3. kustomize helmCharts (also used by Argo CD) renders it, with the CRD and RBAC.
# v1.0.0 failed 1 and 3: Chart.yaml said elb-envoy-remote-infra-provider, the path ended in -chart.
# Run this script from the repo root. It needs helm, kustomize (v5.8.3 works with Helm 4) and Docker.
#
#   hack/check-chart-consumers.sh
#
# Options (environment variables):
#   CHART_REF         where the chart is published (default oci://public.ecr.aws/aws-elb-proxy/elb-envoy-remote-infra-provider-chart)
#   DOCKER=finch      run the local registry with Finch instead of Docker
#   STAGING_REGISTRY  host:port of a plain-HTTP registry to use. By default the script runs a
#                     temporary registry on localhost:5000 and stops it at the end.
set -euo pipefail

CHART_REF="${CHART_REF:-oci://public.ecr.aws/aws-elb-proxy/elb-envoy-remote-infra-provider-chart}"
DOCKER="${DOCKER:-docker}"
STAGING_REGISTRY="${STAGING_REGISTRY:-}"
chart_dir=charts/elb-envoy-remote-infra-provider

for tool in helm kustomize curl; do
  command -v "${tool}" > /dev/null || { echo "${tool} is required but isn't installed." >&2; exit 1; }
done

name="$(sed -n -E 's/^name:[[:space:]]*(.*)$/\1/p' "${chart_dir}/Chart.yaml")"
version="$(sed -n -E 's/^version:[[:space:]]*"?([^"]*)"?[[:space:]]*$/\1/p' "${chart_dir}/Chart.yaml")"
target="${CHART_REF#oci://}"
repo_name="${target##*/}"
repo_path="${target#*/}"
repo_path="${repo_path%/*}"

# 1. Tools such as kustomize and Argo CD derive the chart directory from the last path segment.
if [[ "${repo_name}" != "${name}" ]]; then
  echo "FAIL ${CHART_REF} must end with the chart name in ${chart_dir}/Chart.yaml (${name})." >&2
  exit 1
fi
other_refs="$(grep -rhoE "oci://${target%/*}/[A-Za-z0-9._/-]+" docs README.md hack 2> /dev/null | sort -u | grep -vxF "${CHART_REF}" || true)"
if [[ -n "${other_refs}" ]]; then
  echo "FAIL the docs point at a chart path other than ${CHART_REF}:" >&2
  echo "${other_refs}" >&2
  exit 1
fi
echo "ok ${CHART_REF} ends with the chart name ${name}, and the docs use it"

work="$(mktemp -d)"
cleanup() {
  rm -rf "${work}"
  [[ -n "${started_registry:-}" ]] && "${DOCKER}" rm -f chart-consumers-registry > /dev/null 2>&1
  return 0
}
trap cleanup EXIT

if [[ -z "${STAGING_REGISTRY}" ]]; then
  STAGING_REGISTRY=localhost:5000
  "${DOCKER}" rm -f chart-consumers-registry > /dev/null 2>&1 || true
  "${DOCKER}" run -d --name chart-consumers-registry -p 5000:5000 registry:2 > /dev/null
  started_registry=1
  for _ in $(seq 1 30); do
    curl -fs "http://${STAGING_REGISTRY}/v2/" > /dev/null 2>&1 && break
    sleep 1
  done
fi

# helm push names the repository after the chart, as the published one must be.
helm package "${chart_dir}" --destination "${work}" > /dev/null
helm push "${work}/${name}-${version}.tgz" "oci://${STAGING_REGISTRY}/${repo_path}" --plain-http > /dev/null
local_ref="oci://${STAGING_REGISTRY}/${repo_path}/${repo_name}"

# 2. Helm from the registry path.
pulled_name="$(helm show chart "${local_ref}" --version "${version}" --plain-http | sed -n -E 's/^name:[[:space:]]*(.*)$/\1/p')"
if [[ "${pulled_name}" != "${repo_name}" ]]; then
  echo "FAIL ${local_ref} holds chart ${pulled_name}, want ${repo_name}." >&2
  exit 1
fi
helm template ci "${local_ref}" --version "${version}" --plain-http --include-crds > /dev/null
helm template ci "${local_ref}" --version "${version}" --plain-http --set webhook.enabled=true --set clusterName=ci > /dev/null
echo "ok helm show chart and helm template work from ${local_ref}"

# 3. kustomize helmCharts. kustomize pulls only over HTTPS, so pull the chart where kustomize
# would put it (<chartHome>/<name>-<version>/<name>), and kustomize uses it from there. A chart
# whose name doesn't match the path unpacks under a different directory, and kustomize fails.
mkdir -p "${work}/kustomize"
cat > "${work}/kustomize/kustomization.yaml" << EOF
helmCharts:
  - name: ${repo_name}
    repo: oci://${STAGING_REGISTRY}/${repo_path}
    version: ${version}
    releaseName: elb-envoy-remote-infra-provider
    includeCRDs: true
EOF
helm pull "${local_ref}" --version "${version}" --plain-http --untar \
  --untardir "${work}/kustomize/charts/${repo_name}-${version}" > /dev/null
out="$(kustomize build --enable-helm "${work}/kustomize")"
for kind in CustomResourceDefinition ClusterRole ClusterRoleBinding; do
  echo "${out}" | grep -qx "kind: ${kind}" || { echo "FAIL kustomize build has no ${kind}." >&2; exit 1; }
done
echo "ok kustomize helmCharts renders ${repo_name} ${version} with its CRD and RBAC"

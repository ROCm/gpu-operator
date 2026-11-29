#!/usr/bin/env bash
# bump-version.sh — update PROJECT_VERSION across the gpu-operator repo
#
# Usage:
#   hack/bump-version.sh vX.Y.Z
#
# What it touches:
#   Makefile                                              PROJECT_VERSION ?= ...
#   hack/k8s-patch/metadata-patch/Chart.yaml             version: / appVersion:
#   helm-charts-k8s/Chart.yaml                           version: / appVersion:  (committed copy)
#   hack/k8s-patch/metadata-patch/values.yaml            operator.manager.image.tag:
#   helm-charts-k8s/values.yaml                          operator.manager.image.tag:  (committed copy)
#   internal/configmanager/configmanager.go              defaultConfigManagerImage tag
#   internal/metricsexporter/metricsexporter.go          defaultMetricsExporterImage tag
#   internal/testrunner/testrunner.go                    defaultTestRunnerImage tag
#   internal/controllers/remediation_handler.go          DefaultTestRunnerImage tag
#   bundle/manifests/amd-gpu-operator.clusterserviceversion.yaml  metadata.name + spec.version

set -euo pipefail

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "${REPO_ROOT}"

# ── Validate argument ──────────────────────────────────────────────────────────
if [[ $# -ne 1 ]]; then
  echo "Usage: hack/bump-version.sh vX.Y.Z" >&2
  exit 2
fi

NEW_VERSION="$1"
if [[ ! "${NEW_VERSION}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Error: version must be vX.Y.Z (e.g. v1.5.2), got '${NEW_VERSION}'" >&2
  exit 2
fi

# Strip the leading 'v' for fields that require bare semver (OLM spec.version)
NEW_VERSION_BARE="${NEW_VERSION#v}"

OLD_VERSION="$(grep -m1 '^PROJECT_VERSION ?=' Makefile | awk '{print $NF}')"
echo "Bumping ${OLD_VERSION} → ${NEW_VERSION}"

CHANGED=()

# ── Makefile ──────────────────────────────────────────────────────────────────
sed -i "s|^PROJECT_VERSION ?= .*|PROJECT_VERSION ?= ${NEW_VERSION}|" Makefile
CHANGED+=(Makefile)

# ── Chart.yaml files (both source and committed copy) ─────────────────────────
for chart in \
    hack/k8s-patch/metadata-patch/Chart.yaml \
    helm-charts-k8s/Chart.yaml
do
  sed -i "s|^version: v[0-9]*\.[0-9]*\.[0-9]*$|version: ${NEW_VERSION}|" "${chart}"
  sed -i "s|^appVersion: \".*\"$|appVersion: \"${NEW_VERSION}\"|" "${chart}"
  CHANGED+=("${chart}")
done

# ── values.yaml files (both source and committed copy) ────────────────────────
for values in \
    hack/k8s-patch/metadata-patch/values.yaml \
    helm-charts-k8s/values.yaml
do
  # Match exactly "      tag: <something>" at the operator.manager.image.tag line
  sed -i "s|^\(      tag: \).*$|\1${NEW_VERSION}|" "${values}"
  CHANGED+=("${values}")
done

# ── Go source: default image tags ─────────────────────────────────────────────
sed -i "s|defaultConfigManagerImage = \"docker.io/rocm/device-config-manager:[^\"]*\"|defaultConfigManagerImage = \"docker.io/rocm/device-config-manager:${NEW_VERSION}\"|" \
    internal/configmanager/configmanager.go
CHANGED+=(internal/configmanager/configmanager.go)

sed -i "s|defaultMetricsExporterImage\([ ]*\)= \"docker.io/rocm/device-metrics-exporter:[^\"]*\"|defaultMetricsExporterImage\1= \"docker.io/rocm/device-metrics-exporter:${NEW_VERSION}\"|" \
    internal/metricsexporter/metricsexporter.go
CHANGED+=(internal/metricsexporter/metricsexporter.go)

sed -i "s|defaultTestRunnerImage\([ ]*\)= \"docker.io/rocm/test-runner:[^\"]*\"|defaultTestRunnerImage\1= \"docker.io/rocm/test-runner:${NEW_VERSION}\"|" \
    internal/testrunner/testrunner.go
CHANGED+=(internal/testrunner/testrunner.go)

sed -i "s|DefaultTestRunnerImage\([ ]*\)= \"docker.io/rocm/test-runner:[^\"]*\"|DefaultTestRunnerImage\1= \"docker.io/rocm/test-runner:${NEW_VERSION}\"|" \
    internal/controllers/remediation_handler.go
CHANGED+=(internal/controllers/remediation_handler.go)

# ── OLM bundle CSV ────────────────────────────────────────────────────────────
CSV=bundle/manifests/amd-gpu-operator.clusterserviceversion.yaml
sed -i "s|  name: amd-gpu-operator\.v[0-9]*\.[0-9]*\.[0-9]*$|  name: amd-gpu-operator.${NEW_VERSION}|" "${CSV}"
sed -i "s|^  version: [0-9]*\.[0-9]*\.[0-9]*$|  version: ${NEW_VERSION_BARE}|" "${CSV}"
sed -i "s|containerImage: docker\.io/rocm/amd-gpu-operator:[^[:space:]]*|containerImage: docker.io/rocm/amd-gpu-operator:${NEW_VERSION}|" "${CSV}"
sed -i "s|image: docker\.io/rocm/amd-gpu-operator:[^[:space:]]*|image: docker.io/rocm/amd-gpu-operator:${NEW_VERSION}|" "${CSV}"
CHANGED+=("${CSV}")

# ── Dockerfile image labels ───────────────────────────────────────────────────
for dockerfile in Dockerfile internal/utils_container/Dockerfile; do
  sed -i "s|version=\"[^\"]*\"|version=\"${NEW_VERSION}\"|g" "${dockerfile}"
  sed -i "s|release=\"[^\"]*\"|release=\"${NEW_VERSION}\"|g" "${dockerfile}"
  CHANGED+=("${dockerfile}")
done

# ── Summary ───────────────────────────────────────────────────────────────────
echo ""
echo "Updated ${#CHANGED[@]} files:"
for f in "${CHANGED[@]}"; do
  echo "  ${f}"
done
echo ""
echo "Next: review the diff, then commit with:"
echo "  git add -p && git commit -m \"build: bump PROJECT_VERSION to ${NEW_VERSION}\""

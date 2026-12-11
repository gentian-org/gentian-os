#!/usr/bin/env bash
# Regenerate charts/infra/packages/ (classic Helm repo) from vendored source charts.
# The Cluster composition's provider-helm Releases pull their charts from this index.
# The index's chart URLs are relative, so it resolves against whatever ref or
# mirror serves it; CHART_PACKAGES_REPO_URL writes absolute ones instead.
#
#   publish-infra-charts.sh            package every chart that has no package
#                                      at its version yet, and rewrite the index
#   publish-infra-charts.sh --check    package every chart to a scratch directory
#                                      and fail when a committed package differs
#                                      from its source, or is missing
#
# provider-helm does not upgrade a Release whose chart version is unchanged,
# so a changed source needs a new version: --check is what makes `make verify`
# say so. Packages of a version already published are left alone, because
# `helm package` is not byte-reproducible and a rewritten archive would show
# as a change it is not.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
PACKAGES="${ROOT}/charts/infra/packages"
REPO_URL="${CHART_PACKAGES_REPO_URL:-}"

# OpenFGA's chart is vendored beside its Argo CD manifests (see its
# UPSTREAM.md); cluster-default installs the same patched chart from this repo.
SOURCES=(
  charts/infra/cache
  charts/infra/mariadb
  charts/infra/seaweedfs
  kernel/services/openfga/manifests/charts/openfga
)

# Files that ship in an archive but are never rendered. Upstream's README and
# our UPSTREAM.md notes may change without a new chart version.
UNRENDERED=(--exclude='README*' --exclude='UPSTREAM.md')

SCRATCH="$(mktemp -d)"
trap 'rm -rf "${SCRATCH}"' EXIT

chart_version() { awk '/^version:/ { print $2; exit }' "${ROOT}/$1/Chart.yaml"; }
chart_name() { awk '/^name:/ { print $2; exit }' "${ROOT}/$1/Chart.yaml"; }

if [[ "${1:-}" == "--check" ]]; then
  failed=0
  for src in "${SOURCES[@]}"; do
    pkg="$(chart_name "${src}")-$(chart_version "${src}").tgz"
    if [[ ! -f "${PACKAGES}/${pkg}" ]]; then
      echo "FAIL  ${src}: no package ${pkg} in charts/infra/packages" >&2
      failed=1; continue
    fi
    helm package "${ROOT}/${src}" -d "${SCRATCH}/new" >/dev/null
    mkdir -p "${SCRATCH}/a/${pkg}" "${SCRATCH}/b/${pkg}"
    tar -xzf "${SCRATCH}/new/${pkg}" -C "${SCRATCH}/a/${pkg}" -m
    tar -xzf "${PACKAGES}/${pkg}" -C "${SCRATCH}/b/${pkg}" -m
    if ! diff -r "${UNRENDERED[@]}" "${SCRATCH}/b/${pkg}" "${SCRATCH}/a/${pkg}" >"${SCRATCH}/diff" 2>&1; then
      echo "FAIL  ${src} differs from ${pkg}: raise its version and run scripts/tools/publish-infra-charts.sh" >&2
      sed 's/^/        /' "${SCRATCH}/diff" | head -20 >&2
      failed=1; continue
    fi
    echo "ok    ${pkg} is what ${src} packages"
  done
  # Every package in the index is one a source still builds.
  for tgz in "${PACKAGES}"/*.tgz; do
    built=0
    for src in "${SOURCES[@]}"; do
      [[ "$(basename "${tgz}")" == "$(chart_name "${src}")-$(chart_version "${src}").tgz" ]] && built=1
    done
    if [[ "${built}" -eq 0 ]]; then
      echo "FAIL  $(basename "${tgz}") is no source's current version: remove it and run scripts/tools/publish-infra-charts.sh" >&2
      failed=1
    fi
  done
  exit "${failed}"
fi

mkdir -p "${PACKAGES}"
for src in "${SOURCES[@]}"; do
  pkg="$(chart_name "${src}")-$(chart_version "${src}").tgz"
  [[ -f "${PACKAGES}/${pkg}" ]] && continue
  helm package "${ROOT}/${src}" -d "${PACKAGES}"
done

if [[ -n "${REPO_URL}" ]]; then
  helm repo index "${PACKAGES}" --url "${REPO_URL}"
else
  helm repo index "${PACKAGES}"
fi

echo "Packaged charts in ${PACKAGES} (index URL: ${REPO_URL:-relative}):"
ls -1 "${PACKAGES}"/*.tgz

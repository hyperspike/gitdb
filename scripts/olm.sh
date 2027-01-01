#!/usr/bin/env bash
# gitdb-operator's OLM packaging (docs/operator.md, "Installing with OLM").
#
#   scripts/olm.sh bundle VERSION IMG     the registry+v1 bundle in dist/bundle, from
#                                         config/manifests, validated with operator-sdk's
#                                         operatorframework suite; bundle.Dockerfile builds it
#   scripts/olm.sh catalog OUT CHANNEL BUNDLE_REPO
#                                         the file-based catalog of every release's bundle in
#                                         OUT/gitdb-operator, one channel upgrading from each
#                                         release to the next, validated with opm
#
# VERSION is a release's version without its "v" (the chart's and the images'); IMG is the
# operator image the bundle runs. The bundle isn't committed: each release makes its own.
# OPERATOR_SDK and OPM name the binaries (the Makefile downloads them, checksummed).
set -euo pipefail
cd "$(dirname "$0")/.."

package=gitdb-operator
sdk=${OPERATOR_SDK:-operator-sdk}
opm=${OPM:-opm}

# image_override is a kustomize images entry for REF: repo:tag, or repo[:tag]@sha256:... (the
# release pins the operator by digest).
image_override() {
	local ref=$1
	if [[ $ref == *@* ]]; then
		local repo=${ref%@*}
		repo=${repo%:*}
		printf '  newName: %s\n  digest: %s\n' "$repo" "${ref#*@}"
	else
		printf '  newName: %s\n  newTag: %s\n' "${ref%:*}" "${ref##*:}"
	fi
}

bundle() {
	local version=$1 img=$2
	[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || { echo "olm: $version isn't a semver version (no leading v)" >&2; exit 1; }
	local overlay=dist/olm-overlay out=dist/bundle
	rm -rf "$overlay" "$out"
	mkdir -p "$overlay"
	# An overlay, so the tracked kustomizations keep their placeholder image.
	cat >"$overlay/kustomization.yaml" <<YAML
resources:
- ../../config/manifests
images:
# config/manager already named the image ghcr.io/hyperspike/gitdb-operator:latest.
- name: ghcr.io/hyperspike/gitdb-operator
$(image_override "$img")
patches:
# The CSV's containerImage and createdAt, for OperatorHub.
- target: {kind: ClusterServiceVersion}
  patch: |
    - op: add
      path: /metadata/annotations/containerImage
      value: $img
    - op: add
      path: /metadata/annotations/createdAt
      value: "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
YAML
	kubectl kustomize "$overlay" | "$sdk" generate bundle -q --overwrite \
		--package "$package" --version "$version" --output-dir "$out" \
		--channels stable --default-channel stable
	# OLM v1 refuses bundles with dependencies; the operator declares none (cert-manager is a
	# prerequisite, docs/operator.md).
	[ ! -e "$out/metadata/dependencies.yaml" ] || { echo "olm: the bundle must declare no dependencies" >&2; exit 1; }
	"$sdk" bundle validate "$out" --select-optional suite=operatorframework
}

catalog() {
	local out=$1 channel=$2 repo=$3
	local tags=()
	while read -r tag; do
		git cat-file -e "$tag:config/manifests/kustomization.yaml" 2>/dev/null && tags+=("$tag")
	done < <(git tag --list 'v*' --sort=version:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$')
	[ ${#tags[@]} -gt 0 ] || { echo "olm: no release tag has config/manifests" >&2; exit 1; }
	local dir=$out/$package
	rm -rf "$dir"
	mkdir -p "$dir"
	{
		cat <<YAML
---
schema: olm.package
name: $package
defaultChannel: $channel
icon:
  base64data: $(base64 <config/manifests/icon.svg | tr -d '\n')
  mediatype: image/svg+xml
---
schema: olm.channel
package: $package
name: $channel
entries:
YAML
		local prev=""
		for tag in "${tags[@]}"; do
			echo "- name: $package.v${tag#v}"
			[ -n "$prev" ] && echo "  replaces: $package.v${prev#v}"
			prev=$tag
		done
		for tag in "${tags[@]}"; do
			"$opm" render "$repo:${tag#v}" -o yaml
		done
	} >"$dir/catalog.yaml"
	"$opm" validate "$out"
	echo "olm: rendered ${#tags[@]} bundles into $dir/catalog.yaml"
}

case ${1:-} in
bundle) shift; bundle "$@" ;;
catalog) shift; catalog "$@" ;;
*) echo "usage: $0 bundle VERSION IMG | catalog OUT CHANNEL BUNDLE_REPO" >&2; exit 2 ;;
esac

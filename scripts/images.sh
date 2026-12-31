#!/usr/bin/env bash
# make images: release images (M4.K1). For each service (router, node, reconciler, admin,
# operator) and each variant (standard, and -fips built with GOFIPS140=v1.0.0):
#   1. a build for each platform (linux/amd64, linux/arm64), pushed by digest, with an SPDX
#      SBOM and SLSA provenance attached as attestations by BuildKit;
#   2. one tagged multi-arch index made from those digests;
#   3. a cosign signature on the index digest: keyless (Sigstore, from CI's OIDC identity)
#      unless COSIGN_KEY names a key;
#   4. cosign verify of what was just signed, and a check that each platform has an SBOM.
#
#   REGISTRY=ghcr.io/hyperspike VERSION=1.2.0 scripts/images.sh [build|merge]
#
# With no argument it does both, building every platform on this host (non-native platforms
# need QEMU for the alpine stages; Go cross-compiles). The release workflow splits them so no
# emulation is involved: `build` runs once per platform on a native runner, each writing
# DIGESTS, and `merge` takes every DIGESTS file and makes, signs and verifies the indexes.
#
# Settings:
#   REGISTRY   where to push (required)
#   VERSION    the tag (required); -fips is appended for the FIPS variant
#   PLATFORMS  build: default linux/amd64,linux/arm64 (the platforms built here);
#              merge: the platforms every index must have an SBOM for (same default)
#   TARGETS    default "router node reconciler admin operator"
#   VARIANTS   default "standard fips"
#   DIGESTS    build: where the pushed digests go, one "<target> <variant> <digest>" per line
#              (default digests.txt); merge: the files to read (default digests*.txt)
#   COSIGN_KEY a cosign key (file, or kms:// URI); unset signs keyless
#   COSIGN_IDENTITY, COSIGN_ISSUER  keyless verification: the expected certificate identity
#              (regexp) and OIDC issuer; default the GitHub Actions workflow of this repo
#   SIGN=0     skip signing (a local rehearsal without cosign)
#   OUT        where index digests are written (default images.txt): one "<ref>@<digest>" per line
set -euo pipefail
cd "$(dirname "$0")/.."

: "${REGISTRY:?set REGISTRY}" "${VERSION:?set VERSION}"
PLATFORMS=${PLATFORMS:-linux/amd64,linux/arm64}
TARGETS=${TARGETS:-router node reconciler admin operator}
VARIANTS=${VARIANTS:-standard fips}
SIGN=${SIGN:-1}
OUT=${OUT:-images.txt}
COSIGN_IDENTITY=${COSIGN_IDENTITY:-^https://github.com/hyperspike/gitdb/.github/workflows/}
COSIGN_ISSUER=${COSIGN_ISSUER:-https://token.actions.githubusercontent.com}
BUILDER=${BUILDER:-gitdb-release}

tag_of() {
	case $1 in
	standard) echo "$VERSION" ;;
	fips) echo "$VERSION-fips" ;;
	*) echo "unknown variant $1" >&2 && exit 2 ;;
	esac
}

# retry CMD...: up to three tries. GHCR sometimes answers a push with "blob unknown to
# registry" after BuildKit mounts a shared base layer from another gitdb-* repository; the
# retry is a cached rebuild that pushes again.
retry() {
	local i
	for i in 1 2 3; do
		"$@" && return 0
		[ "$i" = 3 ] || { echo "attempt $i failed; retrying in $((i * 10))s" >&2 && sleep $((i * 10)); }
	done
	return 1
}

build() {
	local digests=${DIGESTS:-digests.txt} variant target fips ref digest
	# Attestations and push-by-digest need a BuildKit container builder. host networking lets
	# it reach a registry on localhost (the rehearsal's).
	if ! docker buildx inspect "$BUILDER" >/dev/null 2>&1; then
		docker buildx create --name "$BUILDER" --driver docker-container --driver-opt network=host >/dev/null
	fi
	meta=$(mktemp -d)
	trap 'rm -rf "$meta"' EXIT
	: >"$digests"
	for variant in $VARIANTS; do
		tag_of "$variant" >/dev/null
		fips=""
		[ "$variant" = fips ] && fips=v1.0.0
		for target in $TARGETS; do
			ref=$REGISTRY/gitdb-$target
			echo "=== build $ref:$(tag_of "$variant") ($PLATFORMS)"
			retry docker buildx build --builder "$BUILDER" \
				--platform "$PLATFORMS" --target "$target" \
				--build-arg VERSION="$(tag_of "$variant")" --build-arg GOFIPS140="$fips" \
				--sbom=true --provenance=mode=max \
				--output "type=image,name=$ref,push-by-digest=true,name-canonical=true,push=true" \
				--metadata-file "$meta/$target-$variant.json" .
			digest=$(sed -n 's/.*"containerimage.digest": *"\([^"]*\)".*/\1/p' "$meta/$target-$variant.json" | head -1)
			[ -n "$digest" ] || { echo "no digest for $ref ($PLATFORMS)" >&2 && exit 1; }
			echo "$target $variant $digest" >>"$digests"
		done
	done
}

merge() {
	local files variant target tag ref digest p n
	local -a sources
	# shellcheck disable=SC2086 # DIGESTS may be a glob or a list
	files=$(ls ${DIGESTS:-digests*.txt})
	: >"$OUT"
	for variant in $VARIANTS; do
		tag=$(tag_of "$variant")
		for target in $TARGETS; do
			ref=$REGISTRY/gitdb-$target
			sources=()
			# shellcheck disable=SC2086
			while read -r d; do sources+=("$ref@$d"); done < <(awk -v t="$target" -v v="$variant" '$1 == t && $2 == v { print $3 }' $files)
			[ "${#sources[@]}" -gt 0 ] || { echo "no digests for $ref:$tag in $files" >&2 && exit 1; }
			echo "=== merge $ref:$tag (${#sources[@]} builds)"
			retry docker buildx imagetools create --tag "$ref:$tag" "${sources[@]}"
			digest=$(docker buildx imagetools inspect "$ref:$tag" --format '{{ .Manifest.Digest }}')
			[ -n "$digest" ] || { echo "no digest for $ref:$tag" >&2 && exit 1; }
			echo "$ref:$tag@$digest" >>"$OUT"

			# Every platform is there and carries an SBOM.
			for p in ${PLATFORMS//,/ }; do
				n=$(docker buildx imagetools inspect "$ref@$digest" --format "{{ json (index .SBOM \"$p\") }}" |
					grep -c '"SPDX"' || true)
				[ "$n" -gt 0 ] || { echo "$ref@$digest: no SBOM for $p" >&2 && exit 1; }
			done

			if [ "$SIGN" = 1 ]; then
				if [ -n "${COSIGN_KEY:-}" ]; then
					cosign sign --yes --key "$COSIGN_KEY" "$ref@$digest"
					cosign verify --key "${COSIGN_PUB:-${COSIGN_KEY%.key}.pub}" "$ref@$digest" >/dev/null
				else
					cosign sign --yes "$ref@$digest"
					cosign verify --certificate-identity-regexp "$COSIGN_IDENTITY" \
						--certificate-oidc-issuer "$COSIGN_ISSUER" "$ref@$digest" >/dev/null
				fi
				echo "signed and verified $ref@$digest"
			fi
		done
	done
	echo "=== $(wc -l <"$OUT" | tr -d ' ') images in $OUT"
}

case ${1:-all} in
build) build ;;
merge) merge ;;
all)
	DIGESTS=${DIGESTS:-digests.txt}
	build
	merge
	;;
*) echo "usage: $0 [build|merge]" >&2 && exit 2 ;;
esac

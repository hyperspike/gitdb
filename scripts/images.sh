#!/usr/bin/env bash
# make images: release images (M4.K1). For each service (router, node, reconciler, admin,
# operator) and each variant (standard, and -fips built with GOFIPS140=v1.0.0):
#   1. a multi-arch build (linux/amd64, linux/arm64), pushed by digest, with an SPDX SBOM and
#      SLSA provenance attached as attestations by BuildKit;
#   2. a cosign signature on the index digest: keyless (Sigstore, from CI's OIDC identity)
#      unless COSIGN_KEY names a key;
#   3. cosign verify of what was just signed, and a check that each platform has an SBOM.
#
#   REGISTRY=ghcr.io/hyperspike VERSION=1.2.0 scripts/images.sh
#
# Settings:
#   REGISTRY   where to push (required)
#   VERSION    the tag (required); -fips is appended for the FIPS variant
#   PLATFORMS  default linux/amd64,linux/arm64
#   TARGETS    default "router node reconciler admin operator"
#   VARIANTS   default "standard fips"
#   COSIGN_KEY a cosign key (file, or kms:// URI); unset signs keyless
#   COSIGN_IDENTITY, COSIGN_ISSUER  keyless verification: the expected certificate identity
#              (regexp) and OIDC issuer; default the GitHub Actions workflow of this repo
#   SIGN=0     skip signing (a local rehearsal without cosign)
#   OUT        where digests are written (default images.txt): one "<ref>@<digest>" per line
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

# Attestations and multi-platform pushes need a BuildKit container builder. host networking
# lets it reach a registry on localhost (the rehearsal's).
if ! docker buildx inspect "$BUILDER" >/dev/null 2>&1; then
	docker buildx create --name "$BUILDER" --driver docker-container --driver-opt network=host >/dev/null
fi

meta=$(mktemp -d)
trap 'rm -rf "$meta"' EXIT
: >"$OUT"
for variant in $VARIANTS; do
	case $variant in
	standard) fips="" tag=$VERSION ;;
	fips) fips=v1.0.0 tag=$VERSION-fips ;;
	*) echo "unknown variant $variant" >&2 && exit 2 ;;
	esac
	for target in $TARGETS; do
		ref=$REGISTRY/gitdb-$target
		echo "=== $ref:$tag ($PLATFORMS)"
		docker buildx build --builder "$BUILDER" \
			--platform "$PLATFORMS" --target "$target" \
			--build-arg VERSION="$tag" --build-arg GOFIPS140="$fips" \
			--sbom=true --provenance=mode=max \
			--tag "$ref:$tag" --push \
			--metadata-file "$meta/$target-$variant.json" .
		digest=$(sed -n 's/.*"containerimage.digest": *"\([^"]*\)".*/\1/p' "$meta/$target-$variant.json" | head -1)
		[ -n "$digest" ] || { echo "no digest for $ref:$tag" >&2 && exit 1; }
		echo "$ref:$tag@$digest" >>"$OUT"

		# Every platform carries an SBOM.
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

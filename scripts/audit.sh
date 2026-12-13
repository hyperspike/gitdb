#!/usr/bin/env bash
# make audit: the dependency audit (M4.X2, design §10.4).
#   1. govulncheck over every package: no known vulnerability reachable or imported.
#   2. go-licenses over the shipped binaries (./cmd/...): no forbidden (AGPL, ...), restricted
#      (GPL, LGPL, ...) or unidentified licence.
#   3. The licence of every module the binaries link is recorded in
#      docs/security/licences.csv; a change fails until the file is regenerated and reviewed
#      (UPDATE=1 make audit).
# Needs network access for the vulnerability database.
set -euo pipefail
cd "$(dirname "$0")/.."
tool=(go tool -modfile=tools/go.mod)
record=docs/security/licences.csv
# Licences of what ships: linux binaries, whatever this machine is.
go build -modfile=tools/go.mod -o bin/go-licenses github.com/google/go-licenses/v2
lic=(env GOOS=linux GOARCH=amd64 CGO_ENABLED=0 bin/go-licenses)
quiet() { grep -v -e '^W' -e '^/.*\.[a-zA-Z]*$' >&2 || true; }

echo "=== govulncheck"
"${tool[@]}" govulncheck ./...
# Imported but unreachable findings don't fail govulncheck; they fail the audit.
if "${tool[@]}" govulncheck -show verbose ./... 2>&1 | grep -q '^Vulnerability #'; then
	echo "govulncheck: vulnerabilities in imported packages or required modules; upgrade them" >&2
	"${tool[@]}" govulncheck -show verbose ./... 2>&1 | grep -A6 '^Vulnerability #' >&2
	exit 1
fi

echo "=== licences"
"${lic[@]}" check ./cmd/... --ignore github.com/hyperspike/gitdb \
	--disallowed_types=forbidden,restricted,unknown 2> >(quiet)
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
{
	echo "module,licence_url,licence"
	"${lic[@]}" report ./cmd/... --ignore github.com/hyperspike/gitdb 2> >(quiet) | sort
} >"$tmp"
if [ "${UPDATE:-}" = 1 ]; then
	cp "$tmp" "$record"
	echo "wrote $record"
elif ! diff -u "$record" "$tmp"; then
	echo "licences changed: review the diff, then UPDATE=1 make audit" >&2
	exit 1
fi
echo "audit: clean ($(($(wc -l <"$record") - 1)) modules recorded)"

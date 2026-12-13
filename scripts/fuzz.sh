#!/usr/bin/env bash
# make fuzz: run every fuzz target for FUZZTIME each (default 1m), one after another (M4.X2).
# The targets cover what an attacker reaches first: the router's parsers of pkt-line,
# receive-pack commands and ref names, repository paths over HTTP and SSH, SSH exec commands,
# and every credential parser (gdb_ tokens, session tokens, federated JWTs).
#
# A failure leaves its input under the package's testdata/fuzz/<target>/; commit it, and plain
# `go test` replays it from then on.
set -euo pipefail
cd "$(dirname "$0")/.."
fuzztime=${FUZZTIME:-1m}
targets=(
	"./internal/pktline FuzzReader"
	"./internal/pktline FuzzParseCapabilities"
	"./internal/router FuzzReadPushRequest"
	"./internal/router FuzzCheckRefName"
	"./internal/router FuzzNormalizeRepoPath"
	"./internal/sshserver FuzzParseCommand"
	"./internal/auth FuzzParseToken"
	"./internal/auth FuzzVerifyJWT"
	"./internal/keys FuzzRingVerify"
)
# Every Fuzz function in the tree must be listed above, so a new one isn't silently skipped.
listed=$(printf '%s\n' "${targets[@]}" | awk '{print $2}' | sort)
found=$(grep -rhoE '^func (Fuzz[A-Za-z0-9_]+)' --include='*_test.go' internal cmd | awk '{print $2}' | sort)
if [ "$listed" != "$found" ]; then
	echo "fuzz targets in scripts/fuzz.sh differ from the Fuzz functions in the tree:" >&2
	diff <(echo "$listed") <(echo "$found") >&2 || true
	exit 1
fi
status=0
for t in "${targets[@]}"; do
	read -r pkg name <<<"$t"
	echo "=== $name ($pkg, $fuzztime)"
	go test "$pkg" -run '^$' -fuzz "^${name}\$" -fuzztime "$fuzztime" || status=1
done
exit $status

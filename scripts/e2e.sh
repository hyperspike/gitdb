#!/usr/bin/env bash
# make test-e2e: run test/e2e against the compose cluster (`make dev` first) from one container
# per git client (plan §4.7, M1.T1, M3.T1): three git versions, JGit and libgit2. Extra arguments go to the test binary, e.g.
#   scripts/e2e.sh -test.run TestNumbers        (with GITDB_E2E_NUMBERS=1)
# GITDB_E2E_LARGE=1073741824 makes the large push 1 GiB (the M1 exit run); the default is 256 MiB.
set -euo pipefail
cd "$(dirname "$0")/.."
compose=(docker compose -f deploy/compose/docker-compose.yml --profile e2e)
clients=(${GITDB_E2E_IMAGES:-e2e-git-oldest e2e-git-node e2e-git-latest e2e-jgit e2e-libgit2})

"${compose[@]}" build "${clients[@]}"
status=0
for c in "${clients[@]}"; do
	echo "=== $c"
	"${compose[@]}" run --rm --no-deps "$c" "$@" || status=1
done
exit $status

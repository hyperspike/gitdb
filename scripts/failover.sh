#!/usr/bin/env bash
# F12 against the compose cluster (plan M2.P1): pushes run from an e2e container while this
# kills the Patroni primary, waits, and starts it again. `make dev` first.
#
#   scripts/failover.sh [workload, default 90s] [kill after, default 20s] [down for, default 30s]
#
# Afterwards the test checks that no acknowledged push was lost, and this runs the invariant
# checker.
set -euo pipefail
cd "$(dirname "$0")/.."
workload=${1:-90s} kill_after=${2:-20} down_for=${3:-30}
compose=(docker compose -f deploy/compose/docker-compose.yml --profile e2e)

leader() {
	curl -fsS http://127.0.0.1:8008/cluster http://127.0.0.1:8009/cluster 2>/dev/null |
		python3 -c 'import json,sys
for line in sys.stdin.read().replace("}{", "}\n{").splitlines():
    for m in json.loads(line)["members"]:
        if m["role"] == "leader": print(m["name"]); sys.exit()'
}

"${compose[@]}" build e2e-git-latest
"${compose[@]}" run --rm --no-deps -e GITDB_E2E_FAILOVER="$workload" e2e-git-latest \
	-test.run TestF12Failover -test.v -test.timeout 30m &
test_pid=$!

sleep "$kill_after"
old=$(leader)
echo "=== killing the primary, $old"
"${compose[@]}" kill "$old"
for _ in $(seq 60); do
	new=$(leader || true)
	[ -n "$new" ] && [ "$new" != "$old" ] && break
	sleep 1
done
echo "=== new primary: ${new:-none}"
sleep "$down_for"
echo "=== restarting $old"
"${compose[@]}" start "$old"

status=0
wait "$test_pid" || status=1
echo "=== invariants"
"${compose[@]}" run --rm --no-deps migrate check \
	--dsn 'postgres://postgres:dev@pg1:5432,pg2:5432/gitdb?sslmode=require&target_session_attrs=read-write' || status=1
exit $status

#!/usr/bin/env bash
# shellcheck disable=SC2329 # the scenarios are called by name from the list at the bottom
# The game day (M4.G1), rehearsed on the compose cluster with two spare nodes
# (docker-compose.gameday.yml). Each scenario runs under the game-day load (TestGameDayLoad in
# an e2e client container), injects one fault, measures how long the cluster takes to get
# back, and runs the invariant checker. The numbers go to GAMEDAY_REPORT.
#
#   scripts/gameday.sh [scenario...]     (default: all of them, in this order)
#
#   upgrade      start on the previous build (GAMEDAY_PREV, default HEAD~1), migrate, then roll
#                reconciler, nodes and router to this one. Recreates the cluster from scratch.
#   node-kill    SIGKILL node3; time until it is dead and every repo is back to RF=3
#   router-kill  SIGKILL the router; time until it serves again; no acknowledged push lost
#   pg-failover  kill the Patroni primary; time until a new one; no acknowledged push lost
#   disk-wipe    wipe node2's data volume and restart it; time until RF=3 elsewhere
#   restore      remove every replica of one repo; rebuild it from backups; RPO and RTO
#
# The scenarios after upgrade expect the cluster that upgrade leaves (five nodes; node-kill
# and disk-wipe each use up one). GAMEDAY_LOAD sets each scenario's load (default 4m).
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD
report=${GAMEDAY_REPORT:-$root/gameday-report.md}
load_for=${GAMEDAY_LOAD:-4m}
prev=${GAMEDAY_PREV:-HEAD~1}
files=(-f deploy/compose/docker-compose.yml -f deploy/compose/docker-compose.gameday.yml)
dsn='postgres://postgres:dev@127.0.0.1:5432,127.0.0.1:5433/gitdb?sslmode=require&target_session_attrs=read-write'
in_dsn='postgres://postgres:dev@pg1:5432,pg2:5432/gitdb?sslmode=require&target_session_attrs=read-write'
rec_dsn='postgres://gitdb_reconciler:dev@pg1:5432,pg2:5432/gitdb?sslmode=require&target_session_attrs=read-write'
logs=$(mktemp -d)

dc() { docker compose "${files[@]}" --profile e2e "$@"; }
sql() { psql "$dsn" -AtqX -c "$1"; }
now() { date +%s; }
log() { printf '%s  %s\n' "$(date -u +%T)" "$*" >&2; }
out() { printf '%s\n' "$@" >>"$report"; }
cid() { dc ps -a -q "$1"; }

# Repos (of the game-day org, or all) without three healthy replicas on active nodes.
under_rf3() {
	sql "SELECT count(*) FROM repos r WHERE r.deleted_at IS NULL AND (SELECT count(*) FROM replicas rp
	       JOIN nodes n ON n.id = rp.node_id AND n.state = 'active'
	      WHERE rp.repo_id = r.id AND rp.state = 'healthy') < 3"
}

# load <name> [duration]: TestGameDayLoad in the background; its output goes to $logs/<name>.
load() {
	local name=$1 d=${2:-$load_for}
	dc run --rm --no-deps -e GITDB_E2E_GAMEDAY="$d" -e GITDB_E2E_TRANSPORTS=https e2e-git-latest \
		-test.run TestGameDayLoad >"$logs/$name" 2>&1 &
	load_pid=$!
	for _ in $(seq 120); do
		grep -q '^GAMEDAY_ORG ' "$logs/$name" && break
		sleep 1
	done
	org=$(sed -n 's/^GAMEDAY_ORG //p' "$logs/$name")
	[ -n "$org" ] || { cat "$logs/$name"; echo "load didn't start" >&2; exit 1; }
	log "load $name: org $org for $d"
}

# finish <name>: wait for the load, record its result and the invariants.
finish() {
	local name=$1 status=0
	wait "$load_pid" || status=$?
	local res
	res=$(sed -n 's/^GAMEDAY_RESULT //p' "$logs/$name")
	out "" "Load: \`${res:-none}\` (exit $status)"
	if [ "$status" -ne 0 ]; then
		out "" '```' "$(grep -E -- '--- FAIL|_test.go:[0-9]+:' "$logs/$name" | tail -20)" '```'
	fi
	log "load $name: exit $status $res"
	local check
	if check=$(dc run --rm --no-deps migrate check --dsn "$in_dsn" 2>&1); then
		out "" "Invariants: clean."
	else
		out "" "Invariants: **violations**" '```' "$check" '```'
		status=1
	fi
	failed=$((failed + (status != 0)))
}

wait_ready() { # wait_ready <url> <timeout seconds>
	for _ in $(seq "$2"); do
		curl -fsS -o /dev/null "$1" 2>/dev/null && return 0
		sleep 1
	done
	return 1
}

pg_leader() {
	curl -fsS http://127.0.0.1:8008/cluster http://127.0.0.1:8009/cluster 2>/dev/null |
		python3 -c 'import json,sys
for line in sys.stdin.read().replace("}{", "}\n{").splitlines():
    for m in json.loads(line)["members"]:
        if m["role"] == "leader": print(m["name"]); sys.exit()'
}

# --- scenarios ---------------------------------------------------------------------------

upgrade() {
	local rev
	rev=$(git rev-parse --short "$prev")
	out "" "## 6. Rolling upgrade from $rev to $(git describe --always --dirty)"
	log "building the previous build ($rev)"
	local wt
	wt=$(mktemp -d)
	git worktree add -q --detach "$wt" "$prev"
	for t in node router reconciler admin; do
		docker build -q --build-arg GO_TAGS=failpoints --target "$t" -t "gitdb-$t:prev" "$wt" >/dev/null
	done
	git worktree remove --force "$wt"
	log "building this one"
	dc build -q migrate pg1 node1 router reconciler e2e-git-latest
	log "recreating the cluster on the previous build"
	docker compose "${files[@]}" --profile '*' down -v --remove-orphans >/dev/null 2>&1
	scripts/dev-certs.sh deploy/compose/certs >/dev/null
	chmod a+r deploy/compose/certs/*.pem deploy/compose/certs/ssh_host_* deploy/compose/certs/s3-secret \
		deploy/compose/certs/s3-node-secret deploy/compose/certs/pg-backup.key
	GITDB_TAG=prev docker compose "${files[@]}" up -d --no-build --wait --wait-timeout 300 >/dev/null 2>&1
	sleep 10 # the previous build's routers learn new nodes only on their 5s registry refresh
	out "" "Schema before: $(sql 'SELECT version FROM gitdb.schema_version')."

	load upgrade "${GAMEDAY_UPGRADE_LOAD:-6m}"
	sleep 30
	local t0 t
	t0=$(now)
	dc run --rm --no-deps migrate >/dev/null
	out "" "Migrated to schema $(sql 'SELECT version FROM gitdb.schema_version') under load in $(($(now) - t0))s; the previous build kept running."
	# As the runbook says: one at a time, and a node only once the one before has caught up
	# (healed), or a push finds just one current replica (the first rehearsal did).
	out "" "| Service | Rolled at | Ready after | Caught up after |" "|---|---|---|---|"
	local ready caught
	for svc in reconciler node1 node2 node3 node4 node5 router; do
		t=$(now)
		GITDB_TAG=dev docker compose "${files[@]}" up -d --no-deps --no-build --wait --wait-timeout 120 "$svc" >/dev/null 2>&1
		ready=$(($(now) - t)) caught=
		if [[ $svc == node* ]]; then
			for _ in $(seq 120); do
				if [ "$(sql "SELECT count(*) FROM replicas rp JOIN repos r ON r.id = rp.repo_id
				             WHERE rp.node_id = '$svc' AND rp.applied_generation < r.generation - 2")" = 0 ]; then
					caught="$(($(now) - t))s"
					break
				fi
				sleep 1
			done
		fi
		out "| $svc | $(date -u +%T) | ${ready}s | ${caught:-n/a} |"
		sleep 5
	done
	finish upgrade
	out "" "Images now: $(docker ps --format '{{.Image}}' | grep -E '^gitdb-(node|router|reconciler)' | sort | uniq -c | tr -s ' ' | paste -sd, -)."
}

node_kill() {
	out "" "## 1. Kill a node (node3)"
	load node-kill "$load_for"
	sleep 30
	local c t0 tdead="" trf=""
	c=$(cid node3)
	docker update --restart=no "$c" >/dev/null
	t0=$(now)
	docker kill -s KILL "$c" >/dev/null
	log "node3 killed"
	for _ in $(seq 600); do
		if [ -z "$tdead" ] && [ "$(sql "SELECT state FROM nodes WHERE id = 'node3'")" = dead ]; then
			tdead=$(now)
			log "node3 dead after $((tdead - t0))s"
		fi
		if [ -n "$tdead" ] && [ "$(under_rf3)" = 0 ]; then
			trf=$(now)
			break
		fi
		sleep 2
	done
	out "" "| | Seconds after the kill |" "|---|---|" \
		"| node3 marked dead (dead_after = 2m) | ${tdead:+$((tdead - t0))} |" \
		"| every repo back to RF=3 | ${trf:+$((trf - t0))} |" \
		"| re-replication alone | ${trf:+$((trf - tdead))} |"
	out "" "Repos re-replicated: $(sql "SELECT count(*) FROM replicas WHERE node_id IN ('node4','node5')") replicas on node4/node5."
	finish node-kill
}

router_kill() {
	out "" "## 2. Kill the router"
	load router-kill "$load_for"
	sleep 30
	local c t0 tup
	c=$(cid router)
	docker update --restart=no "$c" >/dev/null
	t0=$(now)
	docker kill -s KILL "$c" >/dev/null
	log "router killed; starting it again in 5s"
	sleep 5
	docker update --restart=unless-stopped "$c" >/dev/null
	docker start "$c" >/dev/null
	wait_ready http://127.0.0.1:19090/readyz 120
	tup=$(now)
	out "" "Restarted 5s after the kill (standing in for the front door moving traffic to another router); /readyz passed $((tup - t0))s after the kill."
	finish router-kill
}

pg_failover() {
	out "" "## 3. Fail over the PostgreSQL primary"
	load pg-failover "$load_for"
	sleep 30
	local old new="" t0 tnew=""
	old=$(pg_leader)
	t0=$(now)
	dc kill "$old" >/dev/null 2>&1
	log "killed the primary, $old"
	for _ in $(seq 120); do
		new=$(pg_leader || true)
		if [ -n "$new" ] && [ "$new" != "$old" ]; then
			tnew=$(now)
			break
		fi
		sleep 1
	done
	log "new primary: ${new:-none}"
	sleep 30
	dc start "$old" >/dev/null 2>&1
	out "" "Killed $old; $new was primary ${tnew:+$((tnew - t0))}s later. $old restarted 30s after that, as a replica."
	finish pg-failover
}

disk_wipe() {
	out "" "## 4. Wipe a node's disk (node2)"
	load disk-wipe "$load_for"
	sleep 30
	local c t0 tdead="" trf="" held
	c=$(cid node2)
	held=$(sql "SELECT count(*) FROM replicas WHERE node_id = 'node2'")
	docker update --restart=no "$c" >/dev/null
	t0=$(now)
	docker stop -t 30 "$c" >/dev/null
	docker run --rm -v gitdb_node2-data:/d alpine:3.24 sh -c 'rm -rf /d/* /d/.[!.]*' >/dev/null
	docker start "$c" >/dev/null || true
	sleep 5
	out "" "node2 held $held replicas. Restarted on the wiped volume, it logged:" "" '```' \
		"$(docker logs --since 10s "$c" 2>&1 | grep -iE 'lost|refuse|error' | tail -3)" '```'
	for _ in $(seq 600); do
		if [ -z "$tdead" ] && [ "$(sql "SELECT state FROM nodes WHERE id = 'node2'")" = dead ]; then
			tdead=$(now)
			log "node2 dead after $((tdead - t0))s"
		fi
		if [ -n "$tdead" ] && [ "$(under_rf3)" = 0 ]; then
			trf=$(now)
			break
		fi
		sleep 2
	done
	out "" "| | Seconds after the wipe |" "|---|---|" \
		"| node2 marked dead (dead_after = 2m) | ${tdead:+$((tdead - t0))} |" \
		"| every repo back to RF=3 | ${trf:+$((trf - t0))} |" \
		"| re-replication alone | ${trf:+$((trf - tdead))} |"
	finish disk-wipe
}

restore() {
	out "" "## 5. Restore one repo from backup alone"
	load restore "${GAMEDAY_RESTORE_LOAD:-5m}"
	local repo b bgen btaken gen tloss t0 tdone res
	for _ in $(seq 300); do
		repo=$(sql "SELECT id FROM repos WHERE path = '$org/r0'")
		[ -n "$repo" ] && [ "$(sql "SELECT count(*) FROM backups WHERE repo_id = $repo")" -gt 0 ] && break
		sleep 2
	done
	log "repo $org/r0 (id $repo) has a backup; letting pushes land after it"
	sleep 45
	local dir
	dir=$(printf '/var/lib/gitdb/data/repos/%02x/%d.git' $((repo % 256)) "$repo")
	tloss=$(now)
	for n in $(sql "SELECT node_id FROM replicas WHERE repo_id = $repo"); do
		dc exec -T "$n" rm -rf "$dir"
	done
	gen=$(sql "SELECT generation FROM repos WHERE id = $repo")
	b=$(sql "SELECT generation || ' ' || extract(epoch FROM created_at)::bigint FROM backups WHERE repo_id = $repo ORDER BY generation DESC LIMIT 1")
	bgen=${b% *} btaken=${b#* }
	log "removed every replica of repo $repo at generation $gen; the latest backup is generation $bgen"
	# Detection: the nodes' replica check (replica_check_interval) and the reconciler's
	# status loop raise gitdb_repos_lost, which GitDBRepoReplicasLost fires on after 2m.
	local tdetect=""
	for _ in $(seq 300); do
		if grep -qE '^gitdb_repos_lost [1-9]' <<<"$(curl -fsS http://127.0.0.1:19091/metrics 2>/dev/null)"; then
			tdetect=$(now)
			break
		fi
		sleep 1
	done
	log "gitdb_repos_lost raised ${tdetect:+$((tdetect - tloss))s} after the loss"
	t0=$(now)
	res=$(dc run --rm --no-deps -e GITDB_ADMIN_DSN="$rec_dsn" migrate restore "$repo" --rebuild --prune-newer-refs --by gameday 2>&1 | grep -v '^ Container ') || true
	local done_gen
	done_gen=$(sed -n 's/^restored: the repo is at generation //p' <<<"$res")
	tdone=$(now)
	local tall=""
	if [ -n "$done_gen" ]; then
		for _ in $(seq 120); do
			if [ "$(sql "SELECT count(*) FROM replicas WHERE repo_id = $repo AND applied_generation >= $done_gen")" -ge 3 ]; then
				tall=$(now)
				break
			fi
			sleep 1
		done
	fi
	out "" '```' "$res" '```'
	out "" "| | |" "|---|---|" \
		"| generation at the loss | $gen |" \
		"| latest backup | generation $bgen, $((tloss - btaken))s before the loss |" \
		"| RPO | $((gen - bgen)) pushes, $((tloss - btaken))s (bound: backup_interval = 2m) |" \
		"| detected (gitdb_repos_lost > 0; the alert fires 2m later) | ${tdetect:+$((tdetect - tloss))}s after the loss |" \
		"| RTO: gitdb-admin restore --rebuild | $((tdone - t0))s |" \
		"| RTO: three replicas applied | ${tall:+$((tall - t0))}s |"
	finish restore
}

# --- main --------------------------------------------------------------------------------

scenarios=("$@")
[ ${#scenarios[@]} -gt 0 ] || scenarios=(upgrade node-kill router-kill pg-failover disk-wipe restore)
failed=0
{
	echo "# Game day rehearsal, $(date -u +%F) (compose)"
	echo
	echo "Build $(git describe --always --dirty); load $load_for per scenario; $(docker info --format '{{.NCPU}} CPUs, {{.MemTotal}} bytes') for Docker."
} >"$report"
for s in "${scenarios[@]}"; do
	log "=== $s"
	"${s//-/_}"
done
log "report: $report; $failed scenario(s) failed; load logs in $logs"
exit $((failed > 0))

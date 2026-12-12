#!/usr/bin/env bash
# Point-in-time recovery drill against the compose cluster (M4.B3). The cluster is left
# untouched: the recovery runs in a throwaway container from the same image.
#
#   1. Write probe row 1, note the time T, write probe row 2, and switch WAL so both are
#      archived.
#   2. In a scratch container, fetch the latest base backup and replay archived WAL up to T.
#   3. The recovered database must have row 1 and not row 2.
#
# docs/ops/pg-pitr.md is the runbook this exercises.
set -euo pipefail
cd "$(dirname "$0")/.."
compose=(docker compose -f deploy/compose/docker-compose.yml)
primary=pg2
if [ "$("${compose[@]}" exec -T pg1 psql -Atc 'select pg_is_in_recovery()')" = f ]; then primary=pg1; fi
psql_primary() { "${compose[@]}" exec -T -e PGOPTIONS='-c client_min_messages=warning' "$primary" psql -v ON_ERROR_STOP=1 -Atq -d postgres "$@"; }

psql_primary -c "CREATE TABLE IF NOT EXISTS pitr_probe (run text, n int, at timestamptz DEFAULT clock_timestamp())"
run=$(date +%s)
psql_primary -c "INSERT INTO pitr_probe (run, n) VALUES ('$run', 1)"
sleep 2
target=$(psql_primary -c "SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.US') || '+00'")
sleep 2
psql_primary -c "INSERT INTO pitr_probe (run, n) VALUES ('$run', 2)"
wal=$(psql_primary -c "SELECT pg_walfile_name(pg_switch_wal())")
echo "probe run $run, target $target, waiting for $wal to be archived"
for _ in $(seq 120); do
	last=$(psql_primary -c "SELECT coalesce(last_archived_wal, '') FROM pg_stat_archiver")
	[[ "$last" > "$wal" || "$last" == "$wal" ]] && break
	sleep 1
done

image=$("${compose[@]}" images -q "$primary" | head -1)
network=$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}}{{end}}' "$("${compose[@]}" ps -q "$primary")")
got=$(docker run --rm --network "$network" -v "$PWD/deploy/compose/certs:/certs:ro" --entrypoint bash "$image" -c "
	set -euo pipefail
	d=/tmp/pitr
	gitdb-walg backup-fetch \$d LATEST >/dev/null 2>&1
	touch \$d/recovery.signal
	cat >> \$d/postgresql.auto.conf <<CONF
restore_command = 'gitdb-walg wal-fetch %f %p'
recovery_target_time = '$target'
recovery_target_action = 'promote'
CONF
	printf 'local all all trust\n' > /tmp/hba.conf
	pg=/usr/lib/postgresql/17/bin
	\$pg/pg_ctl -D \$d -l /tmp/pg.log -w -t 300 start -o \"-c archive_mode=off -c ssl=off -c listen_addresses='' \
		-c unix_socket_directories=/tmp -c synchronous_standby_names='' -c hba_file=/tmp/hba.conf\" >/dev/null \
		|| { cat /tmp/pg.log >&2; exit 1; }
	for _ in \$(seq 300); do
		[ \"\$(psql -h /tmp -Atc 'select pg_is_in_recovery()' postgres 2>/dev/null)\" = f ] && break
		sleep 1
	done
	psql -h /tmp -Atc \"select string_agg(n::text, ',' order by n) from pitr_probe where run = '$run'\" postgres
")
echo "recovered probe rows: ${got:-none}"
if [ "$got" != "1" ]; then
	echo "FAIL: recovery to $target should have row 1 only" >&2
	exit 1
fi
echo "OK: point-in-time recovery stopped at $target"

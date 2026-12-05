#!/usr/bin/env bash
# Runs every scenario against both routers, interleaved per repetition so
# drift (thermal, page cache, VM noise) hits both equally.
# Output: one JSON line per (rep, router, scenario) in $OUT.
set -euo pipefail

DATA=${DATA:-/data}
OUT=${OUT:-/results/results.jsonl}
REPS=${REPS:-3}
ROUTERS=${ROUTERS:-"go rust"}
mkdir -p "$(dirname "$OUT")"
: > "$OUT"

# name | mode | size-mib | pushes | rounds
SCENARIOS=(
  "idle|fsync|0|0|1"
  "tee-2g-discard|discard|2048|1|1"
  "tee-2g-fsync|fsync|2048|1|1"
  "many-64x16m-discard|discard|16|64|4"
  "many-64x16m-fsync|fsync|16|64|4"
)

pids=()
cleanup() { kill "${pids[@]}" 2>/dev/null || true; wait 2>/dev/null || true; }
trap cleanup EXIT

for i in 1 2 3; do
  rm -rf "$DATA/sink$i"
  sink -addr 127.0.0.1:900$i -dir "$DATA/sink$i" 2>/dev/null &
  pids+=($!)
done

start_router() {
  case $1 in
    go)   router 2>/dev/null & ;;
    rust) router-tee 2>/dev/null & ;;
  esac
  RPID=$!
  for _ in $(seq 50); do
    curl_ok=$(bash -c 'exec 3<>/dev/tcp/127.0.0.1/8080' 2>/dev/null && echo y || true)
    [[ $curl_ok == y ]] && return
    sleep 0.1
  done
  echo "router $1 did not start" >&2; exit 1
}

for rep in $(seq "$REPS"); do
  for r in $ROUTERS; do
    for s in "${SCENARIOS[@]}"; do
      start_router "$r"   # fresh process per scenario: clean peak RSS
      IFS='|' read -r name mode size pushes rounds <<<"$s"
      sync; echo 1 > /proc/sys/vm/drop_caches 2>/dev/null || true
      line=$(bench -name "$r" -scenario "$name" -pid "$RPID" -mode "$mode" \
        -size-mib "$size" -pushes "$pushes" -rounds "$rounds" -idle 10s)
      echo "${line%\}},\"rep\":$rep}" | tee -a "$OUT"
      kill "$RPID"; wait "$RPID" 2>/dev/null || true
    done
  done
done

#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEMO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
COMPOSE=(docker compose -f "$DEMO_DIR/docker-compose.yml")

"${COMPOSE[@]}" config --quiet
"${COMPOSE[@]}" up -d --build qaqd
"${COMPOSE[@]}" run --rm demo
"${COMPOSE[@]}" run --rm bench
"${COMPOSE[@]}" run --rm --entrypoint sh qaqd -ec '
  test -s /data/run-evidence/feishu/demo-card.json
  latest="$(ls -1t /data/bench-results/minimal-loop-*.jsonl | head -n 1)"
  test -s "$latest"
  test -s "$latest.meta.json"
  printf "verified_demo=/data/run-evidence/feishu/demo-card.json\n"
  printf "verified_bench=%s\n" "$latest"
'
"${COMPOSE[@]}" ps

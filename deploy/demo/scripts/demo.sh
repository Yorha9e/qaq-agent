#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEMO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
ROOT="$(cd "$DEMO_DIR/../.." && pwd)"
COMPOSE=(docker compose -f "$DEMO_DIR/docker-compose.yml")

"${COMPOSE[@]}" config --quiet
"${COMPOSE[@]}" up -d --build qaqd
"${COMPOSE[@]}" run --rm demo

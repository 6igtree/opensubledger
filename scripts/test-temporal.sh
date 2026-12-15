#!/bin/sh
# Run against an isolated Compose project after docker compose build app.
set -eu
export COMPOSE_PROJECT_NAME="osltemporal$(date +%s)$$"
export OSL_TEMPORAL_UI_PORT=0
trap 'docker compose --profile tools down -v' EXIT
core() { docker compose run --no-deps --rm -T core "$@"; }
count_closes() {
 docker compose exec -T db psql -U subledger -Atc "SELECT count(*) FROM accounting_closes"
}
docker compose up -d --wait db temporal worker
core init
core rules apply examples/accounting/policy.yaml
core post examples/accounting/delivery.json >/dev/null
docker compose stop worker
first=$(core close demo primary 2026-12 --async)
second=$(core close demo primary 2026-12 --async)
echo "$first"
test "$first" = "$second"
test "$(count_closes)" = 0
docker compose restart temporal
docker compose up -d --wait temporal worker
# Wait for the original request to finish without resubmitting it.
for attempt in $(seq 1 60); do
 if [ "$(count_closes)" = 1 ]; then break; fi
 sleep 1
done
test "$(count_closes)" = 1
core close demo primary 2026-12
test "$(count_closes)" = 1
core replay demo primary dispatch e1 >/dev/null
echo "Temporal recovery and idempotency verified"

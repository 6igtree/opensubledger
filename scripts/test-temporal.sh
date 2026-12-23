#!/bin/sh
# Run against an isolated Compose project after docker compose build app.
set -eu
export COMPOSE_PROJECT_NAME="osltemporal$(date +%s)$$"
export OSL_TEMPORAL_UI_PORT=0
fault_image="$COMPOSE_PROJECT_NAME-fault"
cleanup() {
 if [ -n "${fault:-}" ]; then docker rm -f "$fault" >/dev/null; fi
 docker compose --profile tools down -v
 docker image rm "$fault_image" >/dev/null 2>&1 || true
}
trap cleanup EXIT
docker build --target fault-worker -t "$fault_image" .
core() { docker compose run --no-deps --rm -T core "$@"; }
count_closes() {
 docker compose exec -T db psql -U subledger -Atc "SELECT count(*) FROM accounting_closes"
}
docker compose up -d --wait db temporal worker
core init
core types apply examples/event-types.yaml
core rules apply examples/accounting/policy.yaml
core submit examples/accounting/delivery.json >/dev/null
docker compose stop worker
first=$(core close demo primary 2026-12)
second=$(core close demo primary 2026-12)
echo "$first"
test "$first" = "$second"
test "$(count_closes)" = 0
docker compose restart temporal
docker compose up -d --wait temporal
fault=$(docker run -d --network "${COMPOSE_PROJECT_NAME}_default" \
 -e OSL_CRASH_TEST=isolated -e TEMPORAL_ADDRESS=temporal:7233 \
 -e 'OPENSUBLEDGER_DATABASE_URL=postgres://osl_app:localdev@db:5432/subledger?sslmode=disable' \
 "$fault_image" -test.run '^TestCrashAfterCommit$' -test.timeout 90s)
run_id=$(echo "$first" | sed -n 's/.*"run_id": "\([^"]*\)".*/\1/p')
test -n "$run_id"
for attempt in $(seq 1 60); do
 if docker compose exec -T db psql -U subledger -Atc "SELECT count(*) FROM close_reviews" | grep -qx 1; then break; fi
 sleep 1
done
core review "$run_id" | grep PENDING
test "$(count_closes)" = 0
# The application role can neither approve nor write a close directly.
as_app() { docker compose exec -T db psql "postgres://osl_app:localdev@localhost/subledger" -c "$1" 2>&1 || true; }
as_app "SELECT osl_decide_close('$run_id','x',true,'app')" | grep -q "permission denied for function"
as_app "INSERT INTO accounting_closes(entity,book,period,closed_by) VALUES('demo','primary','2026-12-01','app')" | grep -q "permission denied for table"
core approve "$run_id" demo-reviewer
core approve "$run_id" demo-reviewer >/dev/null 2>&1 || true
if [ "$(docker wait "$fault")" != 77 ]; then docker logs "$fault"; exit 1; fi
counts() {
 docker compose exec -T db psql -U subledger -Atc "SELECT (SELECT count(*) FROM accounting_closes),(SELECT count(*) FROM close_approvals),(SELECT count(*) FROM close_results),(SELECT count(*) FROM accounting_snapshots),(SELECT count(*) FROM journal_entries)"
}
test "$(counts)" = '1|1|1|1|2'
docker compose up -d --wait worker
# Wait for the exact original run, not just the already committed DB row.
for attempt in $(seq 1 60); do
 status=$(docker compose exec -T temporal temporal workflow describe --workflow-id close/demo/primary/2026-12 --run-id "$run_id" --output json)
 if echo "$status" | grep -q WORKFLOW_EXECUTION_STATUS_COMPLETED; then break; fi
 sleep 1
done
echo "$status" | grep WORKFLOW_EXECUTION_STATUS_COMPLETED
core review "$run_id" | grep CLOSED
test "$(counts)" = '1|1|1|1|2'
core replay demo primary dispatch e1 >/dev/null
echo "Temporal recovery and idempotency verified"

# No dispatch call follows Submit: the worker must recover the backlog
# directly from PostgreSQL after it starts again.
docker compose stop worker
core rules apply examples/payment-events/policy.yaml
core submit examples/payment-events/collection.jsonl | grep WAITING_DEPENDENCY
core submit examples/payment-events/service.jsonl >/dev/null
docker compose up -d --wait worker
for attempt in $(seq 1 60); do
 recovered=$(docker compose exec -T db psql -U subledger -Atc "SELECT count(*) FROM osl_processing WHERE entity='services' AND status='COMPLETED' AND attempt=2")
 if [ "$recovered" = 2 ]; then break; fi
 sleep 1
done
test "$recovered" = 2
test "$(docker compose exec -T db psql -U subledger -Atc "SELECT count(*) FROM journal_entries WHERE entity='services'")" = 3
echo "Dependency recovery after worker restart verified"

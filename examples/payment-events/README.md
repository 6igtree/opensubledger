# Follow a transaction from service to settlement

Run from the repository root in a local demo environment. The files contain synthetic, normalized JPY events. No PSP, OpenPayment installation or real funds are involved. Tax is omitted. The review UI has no authentication.

```sh
docker compose up -d --build
docker compose run --rm core init
docker compose run --rm core parties apply examples/payment-events/parties.yaml
docker compose run --rm core types apply examples/event-types.yaml
docker compose run --rm core rules apply examples/payment-events/policy.yaml
docker compose run --rm core submit examples/payment-events/service.jsonl
docker compose run --rm core balances services primary 2026-12
docker compose run --rm core submit examples/payment-events/collection.jsonl
docker compose run --rm core trace services primary order:42
docker compose run --rm core balances services primary 2027-01
docker compose run --rm core schedule-deferral services primary jan-43 2027-01-20 service service:43 10000
docker compose run --rm core close-check services primary 2027-01
docker compose run --rm core submit examples/payment-events/prepaid.jsonl
docker compose run --rm core deferrals services primary
```

Import both examples before locking December. After schema changes, recreate the development database.

* [Postpaid · order:42](http://127.0.0.1:8096/trace?entity=services&book=primary&transaction=order%3A42) — December service creates a JPY 10,000 receivable. A failed attempt and exhausted retries leave it intact. January capture transfers the balance to the PSP receivable. A JPY 9,700 deposit plus a JPY 300 fee clears it.
* [Prepaid · order:43](http://127.0.0.1:8096/trace?entity=services&book=primary&transaction=order%3A43) — December capture creates an advance. January service releases it to revenue. The PSP receivable stays open because this example includes no deposit.

The January check lists one pending deferred recognition. The schedule leaves December unaffected. The service event in `prepaid.jsonl` posts the journal and satisfies the schedule. Check `deferrals` for the matching event ID, accounting date and recognized amount. The schedule itself never posts a journal.

## Contract

The integration supplies [AccountingEvent](../../proto/opensubledger/v1alpha1/event.proto) facts: amounts as decimal strings, party roles, coverage keys and explicit `settlements`. The optional `transactionId` groups related events. Each event keeps its entity, source and ID for retries. Each book registers the coverage keys per purpose, so a second event for the same object is held instead of posted.

In [policy.yaml](policy.yaml), a matching `outcome: NO_POSTING_REQUIRED` requires a reason and forbids posting lines. The decision retains its policy version. Unmatched events fail. Period locks apply to both kinds of decisions.

Each event in a JSONL file commits on its own, and the order does not matter. In [collection.jsonl](collection.jsonl) the bank event appears first. It is accepted and stays in WAITING_DEPENDENCY until the worker finds that its capture has arrived.

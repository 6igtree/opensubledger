# Follow a transaction from service to settlement

Run from the repository root in a local demo environment. The files contain synthetic, normalized JPY events. No PSP, OpenPayment installation or real funds are involved. Tax is omitted. The review UI has no authentication.

```sh
docker compose up -d --build
docker compose run --rm core init
docker compose run --rm core parties apply examples/payment-events/parties.yaml
docker compose run --rm core rules apply examples/payment-events/policy.yaml
docker compose run --rm core batch examples/payment-events/service.jsonl
docker compose run --rm core balances services primary 2026-12
docker compose run --rm core batch examples/payment-events/collection.jsonl
docker compose run --rm core trace services primary order:42
docker compose run --rm core balances services primary 2027-01
docker compose run --rm core batch examples/payment-events/prepaid.jsonl
```

Run `core init` on upgrades too. Import both examples before locking December.

* [Postpaid · order:42](http://127.0.0.1:8096/trace?entity=services&book=primary&transaction=order%3A42) — December service creates a JPY 10,000 receivable. A failed attempt and exhausted retries leave it intact. January capture transfers the balance to the PSP receivable. A JPY 9,700 deposit plus a JPY 300 fee clears it.
* [Prepaid · order:43](http://127.0.0.1:8096/trace?entity=services&book=primary&transaction=order%3A43) — December capture creates an advance. January service releases it to revenue. The PSP receivable stays open because this example includes no deposit.

## Contract

The integration supplies terms, amounts and explicit allocation targets. The optional `transaction_id` groups related events within a book. Each event keeps its source and ID for retries. Each journal uses the subject and purpose as its recognition key within that book.

In [policy.yaml](policy.yaml), a matching `action: NO_POSTING` requires a reason and forbids posting lines. The decision retains its policy version. Unmatched events fail. Period locks apply to both kinds of decisions.

A small JSONL batch commits atomically within one entity and book. In [collection.jsonl](collection.jsonl) the bank event appears first. Its allocation waits for the capture in the same batch. Missing or cyclic dependencies roll back the batch. Import missing prerequisites and retry. There is no persistent waiting queue across requests.

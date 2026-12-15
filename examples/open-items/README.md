# Open items and month-end reports

This example uses the generic accounting core. It tracks a receivable and a payable from December through a partial collection and full supplier payment in January. The amounts are illustrative, in JPY, with tax omitted.

After each `close` command, pause and follow the [review and approval steps](../../README.md#review-and-close-december) with the returned run ID and the example operations book. Wait for CLOSED before continuing. Run against a development database. Use the same build for the CLI and worker. Run `core init` again after updating to install the views, validation triggers, and snapshot table. It does not reset posted entries.

```sh
docker compose up -d --build
docker compose run --rm core init
docker compose run --rm core rules apply examples/open-items/policy.yaml
docker compose run --rm core post examples/open-items/delivery.json
docker compose run --rm core close example operations 2026-12
docker compose run --rm core post examples/open-items/payment.json
docker compose run --rm core post examples/open-items/receipt.json
docker compose run --rm core close example operations 2027-01
docker compose run --rm core balances example operations 2026-12
docker compose run --rm core balances example operations 2027-01
docker compose run --rm -T core journal example operations 2027-01 > january.csv
```

| Month end | Receivable | Payable | Net bank movement since inception |
|---|---:|---:|---:|
| December | 20,000 | 15,000 | 0 |
| January | 8,000 | 0 | −3,000 |

## How matching works

A policy line with `item: open` opens a balance. The `party` field names an attribute on the event, such as `customer`. A line with `item: settle` consumes the event's explicit allocations. Each allocation identifies the original subject and purpose. The original and settling lines must use the same entity, book, account and party, opposite sides and a valid date order.

Only one settlement line per event is supported. One payment can cover multiple items. Use a distinct subject for each payment and list each target once. Allocations must be positive and sum to the settlement line. For example, to distribute JPY 12,000 across two existing items:

```json
[
  {"subject":"order:1","purpose":"service","yen":8000},
  {"subject":"order:2","purpose":"service","yen":4000}
]
```

Preview checks the policy and arithmetic. Posting checks the database and rejects the whole event if any target is missing or overdrawn. Missing allocations are never inferred. Ordinary postings without an item action affect account totals only. Use consistent tracking on control accounts.

## Reports

- `balances` shows cumulative debits, credits and net debits through the end of the selected month. Totals are decimal strings to preserve large sums. Only tracked items with a positive remainder appear under `open_items`.
- `journal` exports one row per posting for that month. Use the source and event ID with `core show` to inspect the original event and its allocations.
- Before closing, reports reflect the current journal. A close writes the lock, balance snapshot and CSV in one transaction. Later reports use the stored snapshot. A pre-upgrade close without a snapshot returns an error because its original balances cannot be certified.
- Close in chronological order. Each lock covers its own month only. Late postings to earlier unlocked periods affect live reports but cannot change a stored snapshot. The current implementation scans journal lines and buffers the monthly CSV during close. It targets small test datasets.

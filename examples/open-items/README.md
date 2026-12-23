# Open items and month-end reports

This example uses the generic accounting core. It tracks a receivable and a payable from December through a partial collection and full supplier payment in January. The amounts are illustrative, in JPY, with tax omitted.

After each `close` command, pause and follow the [review and approval steps](../../docs/en/guide.md#review-and-close-december) with the returned run ID and the example operations book. Wait for CLOSED before continuing. Run against a development database. Use the same build for the CLI and worker. Before the first release there are no migrations: after schema changes, recreate the database with `docker compose down -v`.

```sh
docker compose up -d --build
docker compose run --rm core init
docker compose run --rm core types apply examples/event-types.yaml
docker compose run --rm core rules apply examples/open-items/policy.yaml
docker compose run --rm core submit examples/open-items/delivery.json
docker compose run --rm core close example operations 2026-12
docker compose run --rm core submit examples/open-items/payment.json
docker compose run --rm core submit examples/open-items/receipt.json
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

A policy line with `item: open` opens a balance. The `party` field names a role in the event's `parties`, such as `customer`. A line with `item: settle` consumes the event's `settlements`. Each one identifies the coverage key (`itemKey`) of the original recognition. The line's `settles` lists the purposes it may close, so the sender does not need to know them. The original and settling lines must use the same entity, book, account and party, opposite sides and a valid date order.

Only one settlement line per event is supported. One payment can cover multiple items. Give each payment its own coverage key and list each target once. Allocations must be positive and sum to the settlement line. For example, to distribute JPY 12,000 across two existing items:

```json
[
  {"item":"order:1","amount":"8000"},
  {"item":"order:2","amount":"4000"}
]
```

Preview checks the policy and arithmetic. Submission waits for missing targets and fails the book attempt if any allocation exceeds the remaining balance. No partial allocation is committed. Missing allocations are never inferred. Ordinary lines without an item action affect account totals only. Use consistent tracking on control accounts.

## Reconciling the final receipt

After closing January, choose **one** of these February receipts. They share the same bank coverage key and each settles the remaining JPY 8,000.

| Example | Bank debit | Other posting | Receivable credit |
|---|---:|---|---:|
| [Fee deducted](receipt-fee.json) | 7,700 | Debit bank fees 300 | 8,000 |
| [Excess received](receipt-excess.json) | 8,500 | Credit customer deposits 500 | 8,000 |

```sh
docker compose run --rm core submit examples/open-items/receipt-fee.json
docker compose run --rm core balances example operations 2027-02
```

For the second case, substitute `receipt-excess.json`. The deposit remains open for buyer:1 under `deposit:2` and purpose `collection`. Both rules require the upstream amounts. A difference between the settlement and its allocations or between total debits and credits puts the receipt on hold with `SETTLEMENT_DIFFERENCE`. No fee or deposit is inferred.

## Reports

- `balances` shows cumulative debits, credits and net debits through the end of the selected month. Amounts are decimal strings in the book currency. Only tracked items with a positive remainder appear under `open_items`.
- `journal` exports one row per journal line for that month. Use the source and event ID with `core show` to inspect the original event and its allocations.
- Before closing, reports reflect the current journal. A close writes the lock, balance snapshot and CSV in one transaction. Later reports use the stored snapshot. The database refuses a close without its snapshot.
- Close in chronological order. Each lock covers its own month only. Events dated on or before the latest closed month are held instead of posted. The current implementation scans journal lines and buffers the monthly CSV during close. It targets small test datasets.

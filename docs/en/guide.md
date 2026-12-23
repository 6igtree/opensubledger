# Guide

The [Japanese guide](../accounting.md) is the complete reference. This page covers setup, a walkthrough, policy files and processing statuses. If the two disagree, trust the Japanese guide and please open an issue.

Keep your chart of accounts and rules in any directory you like. The [sample policy](../../examples/accounting/policy.yaml) is for development. The core never reads `examples/` by itself. It uses the definitions registered in PostgreSQL.

## Setup

`rules validate` and `preview` need only Go 1.26 or later. Everything else needs PostgreSQL, and the monthly close also needs Temporal. Docker Compose starts both.

In the commands below, `docker compose run --rm core` can be replaced with `go run ./cmd/opensubledger` when these variables are set:

| Variable | Used by | Database role |
|---|---|---|
| `OPENSUBLEDGER_ADMIN_URL` | `init` | An administrator who can create roles and become `osl_owner` |
| `OPENSUBLEDGER_APPROVER_URL` | `approve`, `reject`, `resolve`, `dismiss-conflict`, `approve-reinstatement`, `reject-reinstatement`, `withdraw-reinstatement` | `osl_approver` |
| `OPENSUBLEDGER_DATABASE_URL` | Everything else that uses the database | `osl_app` |
| `TEMPORAL_ADDRESS` | `close`, `approve`, `reject` and the worker | None |

`init` creates missing roles without a login and gives `osl_owner` ownership of the schema. Grant logins per environment. Compose creates development logins with [postgres-roles.sql](../../scripts/postgres-roles.sql).

To use your own files, mount them read-only. They do not need to be in the image.

```sh
docker compose run --rm -v "$HOME/accounting:/config:ro" core preview /config/policy.yaml /config/event.json
```

## Walkthrough

Run these commands from the repository root with Docker Compose. The first command starts PostgreSQL, a Temporal development server, a worker, and the separate logistics review demo.

```sh
docker compose up -d --build
docker compose run --rm core rules validate examples/accounting/policy.yaml
docker compose run --rm core preview examples/accounting/policy.yaml examples/accounting/marketplace.json
```

Compare [logistics](http://127.0.0.1:8096/patterns) and [marketplace](http://127.0.0.1:8096/marketplace) previews. [Dashboard settings (日本語)](../dashboard.md) define groups and displayed fields independently of accounting policies.

Preview evaluates the policy without writing to the ledger. To store the policy, submit a delivery, and check the result, use the sample book below.

```sh
docker compose run --rm core init
docker compose run --rm core types apply examples/event-types.yaml
docker compose run --rm core rules apply examples/accounting/policy.yaml
docker compose run --rm core submit examples/accounting/delivery.json
docker compose run --rm core show demo dispatch e1
docker compose run --rm core replay demo primary dispatch e1
```

Reusing a stored event ID with different content rejects that event and quarantines the conflicting version. Other events in the same input are registered. Run `docker compose run --rm core quarantine demo primary 2026-12` to compare them with the original. Unresolved conflicts block affected closes. See [review and dismissal (日本語)](../accounting.md).

For a correction walkthrough, use the [shared scenarios](../../examples/scenarios/README.md) in a separate database. Run `docker compose run --rm core series demo primary dispatch d1 sales` to inspect the original recognition, signed changes and running balance. Partial payments affect the receivable separately.

### Review and close December

Run `docker compose run --rm core close demo primary 2026-12` to request a review. Copy the returned `run_id` into the commands below in place of RUN_ID. Wait for the worker to prepare the review. Check the monthly debit and credit totals, open items and source records before approving.

```sh
docker compose run --rm core review RUN_ID
docker compose run --rm core balances demo primary 2026-12
docker compose run --rm core journal demo primary 2026-12
docker compose run --rm core approve RUN_ID reviewer1
docker compose run --rm core review RUN_ID
```

Use `reject RUN_ID reviewer1` to send the request back. Submission is asynchronous. Only `CLOSED` confirms the lock. A change during review yields `STALE` and requires a new request. Approvals are recorded through the `osl_approver` database role, which the application role cannot use; reviewer IDs are still self-reported. The checks cover internal journal coverage and balance. Upstream completeness and user authentication remain pending.

Close consecutive months starting no later than the earliest decision. The database and the worker check each month's journals against the entries frozen with each decision. Events that happened on or before the last closed month, or that cover an object already recognized, return `HELD` without changing balances. Unresolved holds and failures block closing through the selected month. Inspect them with `docker compose run --rm core unresolved demo primary 2026-12`. Approvers can authorize a late posting into an open month or document a dismissal. See the [resolution guide (日本語)](../accounting.md#遅延と未解決案件). Before the first release there are no database migrations: after pulling schema changes, recreate the development database with `docker compose down -v`. See the [CLI guide (日本語)](../accounting.md).

Reopening is currently unsupported. Follow the workflow in the [Temporal UI](http://127.0.0.1:8233/). Stop the services with `docker compose down`. Named volumes retain data.

Use synthetic data only. The local development services use development credentials and unauthenticated review interfaces.

### Track outstanding balances

The [open items walkthrough](../../examples/open-items/README.md) shows how a JPY 20,000 receivable becomes JPY 8,000 after a partial payment. Use `core balances ENTITY BOOK YYYY-MM` to inspect month-end balances and `core journal ENTITY BOOK YYYY-MM` to export journal lines.

### Who owes whom?

Register [counterparties and external codes](../../examples/open-items/parties.yaml) per entity. The [strict policy](../../examples/open-items/strict.yaml) requires a registered customer on receivables and supplier on payables. The [balance view](http://127.0.0.1:8096/parties) groups outstanding items by party, account and side. It keeps amounts owed in opposite directions separate.

Use a fresh demo book for the strict policy. It is an alternative to the open items walkthrough's version 1. If you already ran that walkthrough, import just the directory and query the existing balances. Use a new policy version and a later effective date to enforce requirements prospectively.

```sh
docker compose run --rm core parties apply examples/open-items/parties.yaml
docker compose run --rm core types apply examples/event-types.yaml
docker compose run --rm core rules apply examples/open-items/strict.yaml
docker compose run --rm core submit examples/open-items/delivery.json
docker compose run --rm core submit examples/open-items/payment.json
docker compose run --rm core submit examples/open-items/receipt.json
docker compose run --rm core party-balances example operations 2027-01
docker compose run --rm core party-code example buyer:1 customer erp-demo
```

The remaining receivable is JPY 8,000. The external customer code is `00101`. Mappings support lookup only. ERP posting and control account configuration are planned.

### Follow a transaction across systems

The [payment events demo](../../examples/payment-events/README.md) follows a service through failed collection, successful capture and a bank deposit. The read-only [transaction history](http://127.0.0.1:8096/trace) shows why an event produced no entry. Payment execution and retries belong to an external system such as the proposed OpenPayment. OpenSubledger can run independently.

## One schema, eight use cases

Upstream systems send facts, never accounts or journals: an [AccountingEvent](../../proto/opensubledger/v1alpha1/event.proto) carries occurrence time, decimal amounts, externally calculated taxes, party roles, coverage keys or scopes, settlements and references. Each book decides the accounting date, purpose, recognition and journal from its own policy. The [scenario walkthrough (日本語)](../../examples/scenarios/README.md) runs a delivery, a monthly campaign rebate, a marketplace order, a failed payment, a partial payment, a correction, a late event after close and an externally taxed invoice through one book.

## One core, different business models

### Marketplace

A platform collects JPY 10,000, retains a JPY 1,000 commission, and owes the merchant JPY 9,000. The [sample event](../../examples/accounting/marketplace.json) generates one debit and two credits. The [separate journal example](../../examples/journal.csv) illustrates a later deposit of JPY 9,700, processing fees of JPY 300, payout, refund, and recovery. Automating that settlement cycle follows the logistics MVP.

### B2B logistics

Under the sample policy, a December delivery creates an unconditional receivable. Issuing an invoice in January does not recognize revenue again.

| Event | Debit | Credit | JPY |
|---|---|---|---:|
| Delivery completed | Accounts receivable | Service revenue | 20,000 |
| Delivery completed | Subcontracting expense | Accounts payable | 15,000 |
| Supplier paid | Accounts payable | Bank | 15,000 |
| Customer payment received | Bank | Accounts receivable | 20,000 |

The core generates the first two entries. A separate [logistics prototype](../../examples/logistics/README.md) demonstrates combined invoices, partial payments, corrections, and CSV exports. Run `docker compose run --rm app import examples/logistics/combined.jsonl` and open the [monthly review](http://127.0.0.1:8096/). This screen reads the prototype's own data.

These examples omit tax and assume specific contractual terms. They illustrate possible policies and do not prescribe accounting treatment.

## Policy files

- One file holds the chart of accounts, recognition settings and rules for one `entity` and `book`. `version` is a positive integer and `effectiveFrom` is the first day it applies. `timezone` and `currency` are fixed per book.
- To change a policy, advance both the version and the effective date. A version that reaches back into decided dates or closed months is refused.
- `accounts` have a unique `code`, a `name`, and a `type`: asset, liability, equity, revenue or expense. Quote codes made only of digits.
- `recognition` sets how each `purpose` avoids double counting. `coverage: item` registers the keys in the event's `coverage.items`. `coverage: scope` registers all values of its dimensions plus the month of the event's `period`. Neither can change after registration.
- A used `purpose` cannot be deleted. Retire it with `status: retired`.
- Register event types before policies with `types apply`. A type declares the names its events may use, and later changes may only add optional names and allowed values. See the [sample types](../../examples/event-types.yaml). A policy that uses an undeclared name is refused. `rules validate POLICY.yaml EVENT_TYPES.yaml` checks this without a database.
- `rules` match a registered event type and exact string values in `attributes`. `outcome: NO_POSTING_REQUIRED` needs a `reason` and has no postings.
- A settlement line has `item: settle` and `settles`, the purposes whose open items it closes, for example `settles: [sales, invoiced_sales]`. Events name only the objects a payment is for. If an object has more than one open item among those purposes on the account, the book fails instead of guessing.
- When an event carries `settlements` that this book does not settle, state `allocations: ignore` in the matching rules, with or without postings. Otherwise the book fails instead of silently dropping them. A rule with an `item: settle` line cannot use it.
- In `postings`, `amount` names an entry in the event's `amounts`, and `party` names a role in its `parties`. There are no formulas and no custom code.
- By default, the accounting date is `occurredAt` in the book's time zone. `dateBasis: source_period_end` uses the last day of the event's `period` instead.

## Processing statuses

`submit` returns one status per book. Check each book even when the command succeeds.

| Status | Meaning | What to do |
|---|---|---|
| `COMPLETED` | Decided: `RECOGNIZE` with journals, or `NO_POSTING_REQUIRED` with a reason | Nothing |
| `HELD` | A person must look, for example at a closed period or an object already recognized | Read `hold.reason`, then `resolve` |
| `WAITING_DEPENDENCY` | The allocation target or original event has not arrived | The worker retries, and holds the event after 24 hours |
| `FAILED` | The policy, master data or a database check stopped this book | Fix the cause, then `retry` |

A hold or failure creates no journal and claims no coverage key. Errors common to all books, such as a contract violation, reject the event and store nothing. Each event is registered on its own, so other events in the same input are not affected.

## Current limits

This is a development CLI on a single database. Approver identity, separation of duties and tenant isolation are not implemented. Reviewer IDs are self-reported.

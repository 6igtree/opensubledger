# OpenSubledger

The accounting infrastructure between your product and your ERP.

[日本語](README.ja.md) · [Architecture & design (日本語)](ARCHITECTURE.md) · [Roadmap (日本語)](ROADMAP.md)

![Language: Go](https://img.shields.io/badge/Language-Go-00ADD8?logo=go&logoColor=white)
![Workflow: Temporal](https://img.shields.io/badge/Workflow-Temporal-4B5563)
![Database: PostgreSQL](https://img.shields.io/badge/Database-PostgreSQL-4169E1?logo=postgresql&logoColor=white)
![Status: Early developer preview](https://img.shields.io/badge/Status-Early%20developer%20preview-orange)

OpenSubledger is a self-hosted accounting infrastructure project that aims to turn economic events into consistent, traceable, auditable accounting records. We plan to release it as open source once the license is finalized.

**Project status: early developer preview.** Implemented features include a public [Accounting Event Schema v1](spec/accounting-event.v1.schema.json), versioned YAML accounting policies, per-book decisions and recognitions with a duplicate-recognition registry, normalized JPY journals in PostgreSQL, open-item allocations, transaction tracing, and month locking through Temporal. Until the first release, schemas and commands change without migrations. Review the [roadmap](ROADMAP.md) for planned work. The project is not ready for production.

**Design principle** — Keep the core independent of the business model. Account for when, how much and why each entry was recorded. The [design principles](VISION.md), [accounting event model](DOMAIN.md) and [recognition policy](docs/adr/0004-recognition-policy.md) describe the intended design. The [implementation review](ARCHITECTURE.md) tracks current coverage in Japanese.

## Why OpenSubledger?

A delivery can earn revenue in December, appear on an invoice in January, and be paid in February. A marketplace can refund a customer after paying the merchant. Each step changes what the business owes or is owed. Finance teams need to explain those changes even after a period closes.

OpenSubledger aims to let teams keep their existing billing and payment systems, define how business events affect the books, and trace exported entries back to the original transaction and policy.

## Quick start

Run these commands from the repository root with Docker Compose. The first command starts PostgreSQL, a Temporal development server, a worker, and the separate logistics review demo.

```sh
docker compose up -d --build
docker compose run --rm core rules validate examples/accounting/policy.yaml
docker compose run --rm core preview examples/accounting/policy.yaml examples/accounting/marketplace.json
```

Compare [logistics](http://127.0.0.1:8096/patterns) and [marketplace](http://127.0.0.1:8096/marketplace) previews. [Dashboard settings (日本語)](docs/dashboard.md) define groups and displayed fields independently of accounting policies.

Preview evaluates the policy without writing to the ledger. To store the policy, submit a delivery, and check the result, use the sample book below.

```sh
docker compose run --rm core init
docker compose run --rm core rules apply examples/accounting/policy.yaml
docker compose run --rm core submit examples/accounting/delivery.json
docker compose run --rm core show demo dispatch e1
docker compose run --rm core replay demo primary dispatch e1
```

Reusing a stored event ID with different content rejects the whole batch and quarantines the conflicting versions. Run `docker compose run --rm core quarantine demo primary 2026-12` to compare them with the original. Unresolved conflicts block affected closes. See [review and dismissal (日本語)](docs/accounting.md).

For a correction walkthrough, use the [shared scenarios](examples/scenarios/README.md) in a separate database. Run `docker compose run --rm core series demo primary dispatch d1 sales` to inspect the original recognition, signed changes and running balance. Partial payments affect the receivable separately.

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

Close consecutive months starting no later than the earliest decision. The database and the worker check each month's journals against the entries frozen with each decision. Events that happened on or before the last closed month, or that cover an object already recognized, return `HELD` without changing balances. Unresolved holds and failures block closing through the selected month. Inspect them with `docker compose run --rm core unresolved demo primary 2026-12`. Approvers can authorize a late posting into an open month or document a dismissal. See the [resolution guide](docs/accounting.md#遅延と未解決案件). Before the first release there are no database migrations: after pulling schema changes, recreate the development database with `docker compose down -v`. See the [CLI guide](docs/accounting.md).

Reopening is currently unsupported. Follow the workflow in the [Temporal UI](http://127.0.0.1:8233/). Stop the services with `docker compose down`. Named volumes retain data.

Use synthetic data only. The local development services use development credentials and unauthenticated review interfaces.

### Track outstanding balances

The [open items walkthrough](examples/open-items/README.md) shows how a JPY 20,000 receivable becomes JPY 8,000 after a partial payment. Use `core balances ENTITY BOOK YYYY-MM` to inspect month-end balances and `core journal ENTITY BOOK YYYY-MM` to export journal lines.

### Who owes whom?

Register [counterparties and external codes](examples/open-items/parties.yaml) per entity. The [strict policy](examples/open-items/strict.yaml) requires a registered customer on receivables and supplier on payables. The [balance view](http://127.0.0.1:8096/parties) groups outstanding items by party, account and side. It keeps amounts owed in opposite directions separate.

Use a fresh demo book for the strict policy. It is an alternative to the open items walkthrough's version 1. If you already ran that walkthrough, import just the directory and query the existing balances. Use a new policy version and a later effective date to enforce requirements prospectively.

```sh
docker compose run --rm core parties apply examples/open-items/parties.yaml
docker compose run --rm core rules apply examples/open-items/strict.yaml
docker compose run --rm core submit examples/open-items/delivery.json
docker compose run --rm core submit examples/open-items/payment.json
docker compose run --rm core submit examples/open-items/receipt.json
docker compose run --rm core party-balances example operations 2027-01
docker compose run --rm core party-code example buyer:1 customer erp-demo
```

The remaining receivable is JPY 8,000. The external customer code is `00101`. Mappings support lookup only. ERP posting and control account configuration are planned.

### Follow a transaction across systems

The [payment events demo](examples/payment-events/README.md) follows a service through failed collection, successful capture and a bank deposit. The read-only [transaction history](http://127.0.0.1:8096/trace) shows why an event produced no entry. Payment execution and retries belong to an external system such as the proposed OpenPayment. OpenSubledger can run independently.

## One schema, eight use cases

Upstream systems send facts, never accounts or journals: [Accounting Event Schema v1](spec/accounting-event.v1.schema.json) carries occurrence time, decimal amounts, externally calculated taxes, party roles, coverage keys or scopes, allocations and references. Each book decides the accounting date, purpose, recognition and journal from its own policy. The [scenario walkthrough (日本語)](examples/scenarios/README.md) runs a delivery, a monthly campaign rebate, a marketplace order, a failed payment, a partial payment, a correction, a late event after close and an externally taxed invoice through one book.

## One core, different business models

### Marketplace

A platform collects JPY 10,000, retains a JPY 1,000 commission, and owes the merchant JPY 9,000. The [sample event](examples/accounting/marketplace.json) generates one debit and two credits. The [separate journal example](examples/journal.csv) illustrates a later deposit of JPY 9,700, processing fees of JPY 300, payout, refund, and recovery. Automating that settlement cycle follows the logistics MVP.

### B2B logistics

Under the sample policy, a December delivery creates an unconditional receivable. Issuing an invoice in January does not recognize revenue again.

| Event | Debit | Credit | JPY |
|---|---|---|---:|
| Delivery completed | Accounts receivable | Service revenue | 20,000 |
| Delivery completed | Subcontracting expense | Accounts payable | 15,000 |
| Supplier paid | Accounts payable | Bank | 15,000 |
| Customer payment received | Bank | Accounts receivable | 20,000 |

The core generates the first two entries. A separate [logistics prototype](examples/logistics/README.md) demonstrates combined invoices, partial payments, corrections, and CSV exports. Run `docker compose run --rm app import examples/logistics/combined.jsonl` and open the [monthly review](http://127.0.0.1:8096/). This screen reads the prototype's own data.

These examples omit tax and assume specific contractual terms. They illustrate possible policies and do not prescribe accounting treatment.

## Accounting as configurable rules

Keep your policy in your own repository. This excerpt from the [sample policy](examples/accounting/policy.yaml) maps finalized fares to accounts in the chart.

```yaml
- id: delivery-revenue
  event: delivery.completed
  purpose: service_revenue
  conditions: {fare_status: finalized}
  postings:
    - {account: ar, side: debit, amount: fare}
    - {account: revenue, side: credit, amount: fare}
```

The engine resolves each amount from the event, checks that debits equal credits, and records the event and policy version with the entries. A [consulting example](examples/accounting/consulting.json) uses the same engine. See the [CLI and external configuration guide (日本語)](docs/accounting.md).

## Architecture and roadmap

Go evaluates rules and writes journals in PostgreSQL transactions. The Compose worker coordinates monthly locking and resumes events waiting for earlier records on separate Temporal task queues. See [out-of-order intake](docs/accounting.md#依存待ちと自動再処理). PostgreSQL holds the accounting record independently of workflow history.

| Stage | Scope |
|---|---|
| Available today | Policy validation, effective dates, journal posting, duplicate protection, historical replay, partial allocations, balances, monthly snapshots and journal CSV |
| Developer MVP | Accounting Event Schema v1, recognition controls, adjustments, upstream reconciliation and logistics integration |
| Immediately after MVP | Merchant settlement, refunds across periods, recovery through subsequent payouts |
| Financial operations | Review dashboard, journal aggregation, export and ERP connectors |
| Planned extensions | Billing, documents, rule packs, parallel books, SDKs and OpenPayment integration |

The goal is to let accountants and auditors follow a journal entry back to its evidence and forward to the ERP posting, even after aggregation. Reviewer authorization, ERP posting, Connect RPC and the React admin interface remain planned.

OpenSubledger does not process card credentials, hold funds, calculate tax, or replace a general ledger. Accounting policies and audit features cannot guarantee compliance.

## Development and contributions

The [acceptance tests](docs/acceptance.md) cover retries, concurrent recognition, historical replay, closing and recovery after a worker exits immediately after a database commit. The guide lists the assumptions behind each check.

Use Go 1.26 or later. Run `go test -race ./...` and `go vet ./...`. Set `OPENSUBLEDGER_TEST_URL` to a disposable PostgreSQL database to include integration tests. After building the Docker image, run `scripts/test-temporal.sh` to test recovery in an isolated Compose project.

Use public information, independently developed code, and synthetic scenarios. Keep employer and customer data out of contributions.

## License

The project aims to be open source. Apache-2.0 is proposed. A final license has not been adopted.

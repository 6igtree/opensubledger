# Roadmap

This is a translation of [ROADMAP.md](../../ROADMAP.md). The Japanese version is authoritative.

OpenSubledger is open source software that you embed in your own system. It is not offered as a hosted service. The features that protect accounting integrity are [implemented (日本語)](../implemented.md), so the next goal is to make embedding simple, with few moving parts. The order below is not a promise of dates.

| Version | What you can do |
|---|---|
| v0.1 | Try it locally |
| v0.2 | Embed it in your Go application |
| v0.3 | Use it from other languages and keep up with updates |
| v0.4 | Hand entries to your accounting software |
| v1.0 | Run it in production |

## v0.1: try it locally

- [ ] Build release artifacts automatically ([#1](https://github.com/6igtree/opensubledger/issues/1)).
- [ ] Check the Compose steps and failure recovery on a clean machine ([#4](https://github.com/6igtree/opensubledger/issues/4)).
- [ ] Enable private vulnerability reporting ([#2](https://github.com/6igtree/opensubledger/issues/2)) and settle the product name ([#3](https://github.com/6igtree/opensubledger/issues/3)).
- [ ] Publish the release ([#5](https://github.com/6igtree/opensubledger/issues/5)).

## v0.2: embed it in your Go application

- [ ] **Public Go package.** ([#22](https://github.com/6igtree/opensubledger/issues/22)) The core is under `internal/` and cannot be imported. Publish a small package for registering policies and events, queries and the close. Tables and internal types stay outside the public contract.
- [ ] **Register events in your own transaction.** ([#21](https://github.com/6igtree/opensubledger/issues/21)) Every operation opens its own transaction today. Accept the caller's `pgx.Tx`, so a business update and its event commit together. An ADR must first decide:
  - whether to decide and post in that transaction, or only store the event and process it later. The former holds the entity lock until the caller's transaction ends.
  - how to keep the record of a conflicting resend when the caller rolls back.
  - what to do for applications that use an isolation level other than READ COMMITTED.
- [ ] **Share an existing PostgreSQL database.** ([#23](https://github.com/6igtree/opensubledger/issues/23)) Test and document a dedicated schema, the privileges needed, role name collisions and connection pool settings.
- [ ] **Make Temporal optional.** ([#24](https://github.com/6igtree/opensubledger/issues/24)) Run the monthly close and dependency retries without it, through a scheduled command or function. Both paths must finalize through the same database functions and give the same results for approvals, deadlines and retries.
- [ ] **Embedding examples.** Connect a delivery management application and compare the results in parallel ([#25](https://github.com/6igtree/opensubledger/issues/25)). Then run a marketplace through receipts, payouts, returns after payout and offsetting ([#26](https://github.com/6igtree/opensubledger/issues/26)). Put examples anyone can run in `examples/`, with no industry-specific branches in the core. Tidy up the separate logistics prototype ([#9](https://github.com/6igtree/opensubledger/issues/9)).

Done when a small Go application with PostgreSQL as its only other component can go from a business update to a monthly close.

## v0.3: use it from other languages and keep up with updates

- [ ] **Database migrations.** Upgrade between versions while keeping confirmed records and reproducible decisions. From this version on, recreating the database is no longer expected.
- [ ] **An API server you run yourself.** Use Connect RPC for event registration, statuses and decisions, journals, holds, open items and balances ([#6](https://github.com/6igtree/opensubledger/issues/6)). It only calls the public Go package and makes no accounting decisions. Your system authenticates users. The server covers protection between services and the separation of approval rights.
- [ ] **Load tests.** Measure throughput, p95 and p99 latency, lock waits, batch sizes, commit-time checks, the close and balance queries. Include the effect on the caller when events share its transaction. Do not add partitioning in advance.
- [ ] **USD and EUR, one currency per book** ([#7](https://github.com/6igtree/opensubledger/issues/7)).
- [ ] **A payment service example.** Convert Stripe webhooks to accounting events ([#8](https://github.com/6igtree/opensubledger/issues/8)).

## v0.4: hand entries to your accounting software

- [ ] **[Upstream reconciliation (日本語)](../audit.md).** Make the close compare counts and totals, and record missing events, differences and how they were resolved.
- [ ] **[Journal aggregation and export (日本語)](../integrations.md).** Export a generic CSV with mapped account, party and dimension codes. Aggregated lines stay traceable to the original journal lines.
- [ ] **Queries and a sample for accounting screens.** Provide the lists and details a [monthly review (日本語)](../accountant.md) needs. Screens are expected to live in your own admin tool, so the project provides only a sample.

## v1.0: run it in production

All of these must be true:

- [ ] Compatibility and deprecation rules exist for the Go package, API, event contract and policy files.
- [ ] A closed month can be closed again with approval, keeping the earlier version.
- [ ] Journals, closes and past decisions can be verified after restoring a backup.
- [ ] Approvers authenticated by your system are recorded, and requester and approver can be separated.
- [ ] An accounting professional has reviewed the examples, and a third party has reviewed database privileges and integrity checks.
- [ ] At least one outside company has completed a month's close with synthetic data or in parallel with its own books.

## Possible later

These depend on demand and on people willing to maintain them: connectors for specific accounting software, currency conversion and several currencies per book, SDKs for other languages, and [external validation hooks (日本語)](../extensions.md).

## Not planned for now

- A hosted service, user management or tenant management
- Creating invoices or payment notices
- Rule packs for specific accounting standards
- A dedicated OpenPayment integration. Payment results can already arrive as accounting events.

Running payments, pricing and tax calculation stay outside the project.

## What will not change

- Versioned policies, rules and evaluators, reproducible decisions, immutable records, correction history and audit trails are required in every version.
- No way of embedding weakens the invariants. The library, API and CLI go through the same core and database checks.
- The core has no industry-specific branches. Accounting decisions stay in Go and invariants stay in the database.
- Versions up to v0.3 do not keep backward compatibility. Until v1.0, breaking changes are listed in the changelog.

# Roadmap

This is a translation of [ROADMAP.md](../../ROADMAP.md). The Japanese version is authoritative.

OpenSubledger is an open source subledger for your private cloud. It runs as a service of its own and accepts accounting events over gRPC. Business services keep their own databases, and a queue in between is recommended. See the [reasoning (日本語)](../adr/0010-service-boundary.md). It is not offered as a hosted service.

The features that protect accounting integrity are [implemented (日本語)](../implemented.md), so the next goal is dependable use from business services. The order below is not a promise of dates.

| Version | What you can do |
|---|---|
| v0.1 | Try it locally |
| v0.2 | Use it from your services over gRPC |
| v0.3 | Detect missing events and keep up with updates |
| v0.4 | Hand entries to your accounting software |
| v1.0 | Run it in production |

## v0.1: try it locally

- [ ] Build release artifacts automatically ([#1](https://github.com/6igtree/opensubledger/issues/1)).
- [ ] Check the Compose steps and failure recovery on a clean machine ([#4](https://github.com/6igtree/opensubledger/issues/4)).
- [ ] Enable private vulnerability reporting ([#2](https://github.com/6igtree/opensubledger/issues/2)) and settle the product name ([#3](https://github.com/6igtree/opensubledger/issues/3)).
- [ ] Publish the release ([#5](https://github.com/6igtree/opensubledger/issues/5)).

## v0.2: use it from your services over gRPC

- [ ] **gRPC server ([#6](https://github.com/6igtree/opensubledger/issues/6)).** Follow the [contract](../../proto/opensubledger/v1alpha1). Register event types and check events against them on receipt. Register events; read statuses, decisions, journals, holds, open items and balances; request and approve closes. It calls the same functions as the CLI and makes no accounting decisions. It authenticates calling services and limits their entities, sources and operations.
- [ ] **API decisions before release.** Limits and paging of lists ([#35](https://github.com/6igtree/opensubledger/issues/35)) and error mapping ([#36](https://github.com/6igtree/opensubledger/issues/36)).
- [ ] **Performance of intake and closes.** Fewer database round trips per event ([#39](https://github.com/6igtree/opensubledger/issues/39)) and closes that work for months with many events ([#34](https://github.com/6igtree/opensubledger/issues/34)).
- [ ] **A dependable delivery example ([#23](https://github.com/6igtree/opensubledger/issues/23)).** An outbox table, a sender, a queue, a consumer and a dead-letter queue in `examples/`, tested with outages, duplicates and reordering.
- [ ] **Running in a private cloud.** Sharing an existing Temporal cluster ([#24](https://github.com/6igtree/opensubledger/issues/24)), logs that show why something failed ([#37](https://github.com/6igtree/opensubledger/issues/37)), health checks, and how to deploy the server and worker.
- [ ] **Connect a delivery management service ([#25](https://github.com/6igtree/opensubledger/issues/25)).** Send its events and compare the results with its existing calculation. Tidy up the separate logistics prototype ([#9](https://github.com/6igtree/opensubledger/issues/9)).

Done when a business service with its own database can deliver events without loss or duplicates, even across an outage of OpenSubledger, and close a month.

## v0.3: detect missing events and keep up with updates

- [ ] **[Upstream reconciliation (日本語)](../audit.md) ([#45](https://github.com/6igtree/opensubledger/issues/45)).** Make the close compare the counts and totals a service finalized with what arrived, and record differences and how they were resolved.
- [ ] **Database migrations ([#42](https://github.com/6igtree/opensubledger/issues/42)).** Upgrade between versions while keeping confirmed records and reproducible decisions. From this version on, recreating the database is no longer expected.
- [ ] **Load tests.** Measure both the gRPC and the queue path: throughput, p95 and p99 latency, lock waits, closes and balance queries. Do not add partitioning in advance.
- [ ] **Marketplace settlement ([#26](https://github.com/6igtree/opensubledger/issues/26)).** Receipts, payouts, returns after payout and offsetting, with no industry-specific branches in the core.
- [ ] **USD and EUR, one currency per book** ([#7](https://github.com/6igtree/opensubledger/issues/7)).
- [ ] **A payment service example.** Convert Stripe webhooks to accounting events ([#8](https://github.com/6igtree/opensubledger/issues/8)).

## v0.4: hand entries to your accounting software

- [ ] **[Journal aggregation and export (日本語)](../integrations.md).** Export a generic CSV with mapped account, party and dimension codes. Aggregated lines stay traceable to the original journal lines.
- [ ] **Queries and a sample for accounting screens.** Provide the lists and details a [monthly review (日本語)](../accountant.md) needs. Screens are expected to live in your own admin tool, so the project provides only a sample.

## v1.0: run it in production

All of these must be true:

- [ ] Compatibility and deprecation rules exist for the API, event contract and policy files.
- [ ] A closed month can be closed again with approval, keeping the earlier version.
- [ ] Journals, closes and past decisions can be verified after restoring a backup.
- [ ] Approvers authenticated by the calling system are recorded, and requester and approver can be separated.
- [ ] An accounting professional has reviewed the examples, and a third party has reviewed database privileges and integrity checks.
- [ ] At least one outside company has completed a month's close with synthetic data or in parallel with its own books.

## Possible later

These depend on demand and on people willing to maintain them: connectors for specific accounting software, currency conversion and several currencies per book, SDKs for other languages, and [external validation hooks (日本語)](../extensions.md).

## Not planned for now

- A hosted service, user management or tenant management
- A Go package to embed in business services. Use gRPC instead.
- Support for specific queue products in the server. An example consumer is provided.
- Creating invoices or payment notices
- Rule packs for specific accounting standards
- A dedicated OpenPayment integration. Payment results can already arrive as accounting events.

Running payments, pricing and tax calculation stay outside the project.

## What will not change

- Versioned policies, rules and evaluators, reproducible decisions, immutable records, correction history and audit trails are required in every version.
- No entry point weakens the invariants. The API and CLI go through the same core and database checks.
- PostgreSQL holds the records. Temporal handles waiting, approvals and retries. Events are registered and posted even while Temporal is down.
- Only OpenSubledger connects to the accounting database.
- The core has no industry-specific branches. Accounting decisions stay in Go and invariants stay in the database.
- Versions up to v0.3 do not keep backward compatibility. Until v1.0, breaking changes are listed in the changelog.

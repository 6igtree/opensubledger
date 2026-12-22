# OpenSubledger

**Turn business events into journal entries you can explain.**

[日本語](README.ja.md) · [Guide](docs/en/guide.md) · [Design principles](docs/en/vision.md) · [Event model](docs/en/domain.md) · [Contributing](CONTRIBUTING.md)

![License: Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-blue)
![Language: Go](https://img.shields.io/badge/Language-Go-00ADD8?logo=go&logoColor=white)
![Status: Early developer preview](https://img.shields.io/badge/Status-Early%20developer%20preview-orange)

OpenSubledger is a self-hosted subledger that sits between your product and your ERP. Your product sends facts, such as "this delivery was completed". Your accounting policy, a YAML file, decides when, how much and to which accounts to post. Every entry keeps its source event and the policy version that produced it.

> **Early developer preview, not ready for production.** JPY only. Schemas and commands change without migrations until the first stable release. Use synthetic data.

## Try it in one command

You need Go 1.26 or later. No database is required.

```sh
git clone https://github.com/6igtree/opensubledger && cd opensubledger
go run ./cmd/opensubledger preview examples/accounting/policy.yaml examples/accounting/marketplace.json
```

A marketplace collects JPY 10,000 and keeps a JPY 1,000 commission. The [event](examples/accounting/marketplace.json) carries only facts:

```json
{
  "type": "transaction.recognized",
  "amounts": {"gross": {"value": "10000"}, "merchant_net": {"value": "9000"}, "commission": {"value": "1000"}},
  "attributes": {"model": "agency"}
}
```

The [policy](examples/accounting/policy.yaml) maps them to accounts:

```yaml
- id: marketplace
  event: transaction.recognized
  purpose: agency_sale
  conditions: {model: agency}
  postings:
    - {account: psp, side: debit, amount: gross}
    - {account: ap, side: credit, amount: merchant_net}
    - {account: commission, side: credit, amount: commission}
```

The preview returns the balanced entry as JSON:

| Account | Debit | Credit |
|---|---:|---:|
| Receivable from the payment provider (`psp`) | 10,000 | |
| Payable to the merchant (`ap`) | | 9,000 |
| Commission revenue (`commission`) | | 1,000 |

The JSON above is shortened. See [all required fields](docs/en/domain.md#accounting-event-schema-v1).

## Why use it?

A delivery can earn revenue in December, appear on an invoice in January and be paid in February. A marketplace can refund a customer after paying the merchant. Finance still has to explain each balance after the month closes.

- **No double counting.** Each object is recognized once per purpose and book, enforced by a database constraint.
- **Nothing is overwritten.** Corrections are appended and linked to the original entry.
- **Every entry is traceable.** Replay a decision with the policy version that made it.
- **Months lock.** A close needs an approval and is checked again before it is final.
- **Any business model.** Deliveries, marketplaces and consulting use the same engine and event schema.

It does not run payments, hold funds, calculate tax or replace a general ledger. It cannot guarantee compliance with an accounting standard.

## Embed it in a Go application

The business update and its accounting commit together, or not at all:

```go
err := ledger.Transact(ctx, func(tx *opensubledger.Tx) error {
	if _, err := tx.Exec(ctx, "UPDATE deliveries SET status='completed' WHERE id=$1", id); err != nil {
		return err
	}
	_, err := tx.Submit(ctx, event)
	return err
})
```

The [example application](examples/embed/main.go) completes a delivery, receives a payment and closes the month. You need PostgreSQL and [Temporal](https://temporal.io), which carries on approvals and retries. Events are posted directly in PostgreSQL, so registering them does not depend on Temporal being up. Run it against a disposable database:

```sh
cd examples/embed
DATABASE_URL='postgres://postgres:test@localhost:5432/postgres?sslmode=disable' TEMPORAL_ADDRESS=localhost:7233 go run .
```

## Run the full stack

Docker Compose starts PostgreSQL, Temporal, the worker and a demo review screen.

```sh
docker compose up -d --build
docker compose run --rm core init
docker compose run --rm core rules apply examples/accounting/policy.yaml
docker compose run --rm core submit examples/accounting/delivery.json
docker compose run --rm core balances demo primary 2026-12
```

The [guide](docs/en/guide.md) continues with the monthly close, partial payments, corrections and late events.

## How it works

Go evaluates policies and writes journals in PostgreSQL transactions. PostgreSQL holds every accounting record. Temporal only coordinates waiting, approvals and retries.

What comes next: tested setup in an existing database and Temporal cluster, and larger embedding examples. See the [roadmap](docs/en/roadmap.md) and [architecture (日本語)](ARCHITECTURE.md).

## Contributing

Code, translations and accounting policy examples are all welcome, in English or Japanese. Start with [CONTRIBUTING.md](CONTRIBUTING.md). Report vulnerabilities as described in [SECURITY.md](SECURITY.md).

## License

[Apache License 2.0](LICENSE)

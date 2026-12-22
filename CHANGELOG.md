# Changelog

Until the first stable release, any version may change the event schema, commands and database without migrations.

## v0.1.0 (unreleased)

First developer preview.

- Accounting Event Schema v1 and versioned YAML policies, with an offline `preview`
- A Go package to embed the ledger and commit events with your own data
- Journals in PostgreSQL with duplicate protection, append-only records and replay
- Partial settlement, corrections, full reversals and approved re-recognition
- Late events, conflicting resends, out-of-order events and backfills into new books
- Receipt fees, excess receipts and deferred recognitions
- Monthly close with approval, coordinated by Temporal

Known limits: JPY only, no HTTP API, no user authentication and no ERP posting.

# Accounting event model

This is a translation of the terms, first scenario and event schema in [DOMAIN.md](../../DOMAIN.md). The Japanese version is authoritative and also covers the marketplace settlement scenario and planned invariants.

## Terms

| Term | Role | Today |
|---|---|---|
| Transaction | Groups related activity for a person to follow | Optional `transactionId`. There is no transaction master. |
| Business event | A single fact that happened upstream | Not handled by the core. Upstream or an adapter converts it to an accounting event. |
| Accounting event | An economic fact subject to accounting | [AccountingEvent](../../proto/opensubledger/v1alpha1/event.proto). The normalized content and its hash are stored per entity. Entity, source and event ID identify it. |
| Accounting decision | The result and reason of applying one book's policy | `RECOGNIZE` or `NO_POSTING_REQUIRED`, with the policy version, evaluator version and expected journals |
| Accounting recognition | A confirmed object, purpose, accounting date and amount | `accounting_recognitions`, plus the duplicate registry `recognition_coverage` |
| Journal entry | A balanced record based on a decision | `journal_entries`, currently one per recognition |
| Journal line | Account, side, amount, party and dimensions | `journal_lines` and `allocations` |

One transaction can have many business events. One input can produce several recognitions, such as revenue and expense. Several inputs can also support one aggregated recognition. A decision not to post keeps its reason and is not counted as a journal.

## Example: pay later

[order:42](../../examples/payment-events/README.md) is one transaction with five inputs, two decisions not to post and three journals.

1. Providing the service recognizes revenue.
2. A failed payment and the end of retries post nothing.
3. A successful payment moves the receivable from the customer to the payment provider.
4. The bank deposit posts one entry with three lines: JPY 9,700 in the bank, a JPY 300 fee and JPY 10,000 off the provider receivable.

## Accounting event contract

The public contract is the Protobuf message [AccountingEvent](../../proto/opensubledger/v1alpha1/event.proto). See [ADR 0011 (日本語)](../adr/0011-event-contract.md). The core checks the rules in the contract, then what the contract cannot express: whether it supports the currency and whether amounts fit its precision. Each event type is registered with the names it may use, and events that do not fit are rejected. JSON follows the [Protobuf JSON mapping](https://protobuf.dev/programming-guides/json/).

| Area | Facts and limits |
|---|---|
| Identity | `schema`, entity, source, event ID and an open-ended type. Resending an ID with different content is quarantined. The book is not included. |
| Time and scope | `occurredAt` with an offset and up to six fractional digits, and an optional half-open `period`. Aggregates use `coverage.aggregate` with a scope, a count and a total, and require `period`. Single objects use `coverage.items`. |
| Amounts | Named amounts in one currency per event. Values are decimal strings and may be marked as including, excluding or outside tax. Omitted means unknown. Do not send a made-up zero for a notice without an amount. |
| Tax | Optional `taxes` with references, taxable amount, rate, code, who calculated it, status and evidence. The core checks references and format and never calculates tax. |
| Parties and attributes | `parties` with roles, `dimensions` for management accounting and business-specific `attributes`. The transaction ID is optional correlation data. |
| Relations and evidence | `references` hold a relation (`supports`, `corrects`, `reverses`, `relates_to`), the target (an event, document or external record), and an optional hash. `settlements` hold the item key or adjusting event, and the amount to settle. |

The receiver adds the time received and the hash of the original. The input never contains the choice of book, accounting date, recognition method, accounts, journals or ERP posting results.

# Design principles

This is a translation of [VISION.md](../../VISION.md). The Japanese version is authoritative.

**Indifferent to the business domain. Thorough about the accounting domain.**

Your business systems decide what to sell, how to price it and how it was paid for. OpenSubledger explains which fact led to an entry, when, for whom, how much, and why it went to that account. It also records decisions that produced no entry.

## Five ideas

1. **Business agnostic. Accounting focused.** Take responsibility for accounting in any industry.
2. **Standardize the structure, not the business.** Give economic events one common structure.
3. **Separate facts from decisions.** Upstream systems supply facts. Each book makes its own accounting decisions.
4. **Recognize once. Trace everything.** Recognize an object once and keep the evidence, including corrections.
5. **Accounting is independent of payment.** Decide revenue and expense separately from whether a payment succeeded.

**Immutability of posted records** is a hard requirement. Confirmed recognitions and journals are never updated or deleted. Corrections, reversals and re-recognitions are appended and linked to the original.

## Seven implementation principles

### What makes the project distinct

| Principle | Boundary the core keeps |
|---|---|
| 1. Domain independence | No branches for an industry, product or payment provider. Adapters and settings turn business input into accounting meaning. |
| 2. Accounting-event-driven | Handle single transactions and aggregates. Process accounting events such as recognition, transfer, settlement and correction, and keep the evidence. |
| 3. Separation of concerns | Payment execution, retries, pricing, fees, rebates and tax calculation stay outside. The core manages input integrity, journals, balances and allocations. |

### What makes it reliable

| Principle | Condition the core keeps |
|---|---|
| 4. Accrual accounting | Business facts and accounting policy set the timing of revenue and expense. Invoicing, payment and cash movement are judged separately. |
| 5. Accounting integrity | Extensions cannot bypass balanced entries, duplicate protection, append-only journals, settlement limits or period locks. |
| 6. Auditability | Source data, policy version, reasons, journals, corrections, closes and exports can be followed in both directions. |
| 7. Durable execution | Temporal carries on work that waits for approvals or retries. PostgreSQL holds the accounting data and final results. |

## Deciding on new features

When a new industry fits existing accounting events, handle it with settings or upstream conversion. Calculating a fare from distance belongs upstream. Recording the final amount as a receivable, from whom and in which period, belongs in the core. A new accounting concept in the core needs invariants that hold in any industry, plus tests for resending, correction and replay.

## Four checks of accounting integrity

| Aspect | Question |
|---|---|
| Completeness | Did everything finalized upstream arrive? |
| Recognition integrity | Did each book recognize each required object and purpose exactly once? |
| Journal integrity | Was every line recorded as decided, and does it balance? |
| Period integrity | Can the journals and balances at closing be reproduced later? |

Each is checked separately. If revenue and expense are posted as separate entries, the books still balance when the whole expense entry is missing. Matching the expected journals still cannot reveal an event that never arrived. That needs independent evidence from upstream, which is [planned (日本語)](../audit.md).

## Policies and extensions

- **Accounting standard agnostic, policy driven.** Decisions follow the policy each entity and book has adopted. Templates for specific standards are optional and do not guarantee compliance.
- **Tax agnostic, tax aware.** Tax rates and amounts are calculated elsewhere. The core keeps the breakdown and evidence it receives.

## Who it is for

These are goals. See the [roadmap](roadmap.md) for what is planned.

| User | Intended experience |
|---|---|
| Developer | Send events from your services over gRPC or through a queue, using a public event contract and YAML. The accounting database stays separate from business services. Add custom validation when needed. |
| Accountant | Review monthly differences and decisions from your own admin tool, without SQL or the Temporal UI. |
| Auditor | Follow evidence, policy versions, approvals, corrections and reconciliation, down to single records after aggregation. |

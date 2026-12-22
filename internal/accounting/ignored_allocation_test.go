package accounting

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// annualPolicy books a prepaid year. The rules for the monthly event differ
// per book; everything before them is shared.
func annualPolicy(t *testing.T, book, invoiceCredit, monthly string) (Policy, error) {
	t.Helper()
	return Parse([]byte(fmt.Sprintf(`
entity: vendor
book: %s
version: 1
effectiveFrom: "2026-01-01"
timezone: Asia/Tokyo
currency: JPY
accounts:
  - {code: ar, name: Receivable, type: asset}
  - {code: deferred, name: Deferred revenue, type: liability, openItemManagement: true}
  - {code: revenue, name: Revenue, type: revenue}
  - {code: memo_debit, name: Usage memo, type: expense}
  - {code: memo_credit, name: Usage memo offset, type: revenue}
recognition:
  - {purpose: billing, coverage: item, namespace: invoices}
  - {purpose: service, coverage: item, namespace: months, measure: {accounts: [revenue, memo_credit], side: credit}}
rules:
  - id: invoice
    event: subscription.invoiced
    purpose: billing
    postings:
      - {account: ar, side: debit, amount: total}
      - %s
%s`, book, invoiceCredit, monthly)))
}

const (
	deferInvoice   = "{account: deferred, side: credit, amount: total, item: open, party: customer}"
	revenueInvoice = "{account: revenue, side: credit, amount: total}"
	settleMonth    = `  - id: month
    event: subscription.month_earned
    purpose: service
    postings:
      - {account: deferred, side: debit, amount: earned, item: settle, party: customer}
      - {account: revenue, side: credit, amount: earned}
`
	skipMonth = `  - id: month
    event: subscription.month_earned
    purpose: service
    outcome: NO_POSTING_REQUIRED
    reason: revenue recognized at invoice
`
	memoMonth = `  - id: month
    event: subscription.month_earned
    purpose: service
    postings:
      - {account: memo_debit, side: debit, amount: earned}
      - {account: memo_credit, side: credit, amount: earned}
`
	ignore = "    allocations: ignore\n"
)

func annualEvents() (invoice Event, months []Event) {
	e := Event{Schema: "opensubledger.accounting-event.v1", Entity: "vendor", Source: "billing", Currency: "JPY",
		Parties: []PartyRole{{Role: "customer", ID: "customer:1"}}}
	invoice = e
	invoice.ID, invoice.Type, invoice.OccurredAt = "invoice", "subscription.invoiced", "2026-12-01T00:00:00+09:00"
	invoice.Amounts, invoice.Coverage = amounts("total", "100000"), &Coverage{Items: []string{"invoice:1"}}
	for i := range 12 {
		m := e
		year, month, earned := 2027, i, "8333"
		if i == 0 {
			year, month = 2026, 12
		}
		if i == 11 {
			earned = "8337"
		}
		m.ID, m.Type = fmt.Sprintf("month-%d", i+1), "subscription.month_earned"
		m.OccurredAt = fmt.Sprintf("%d-%02d-20T00:00:00+09:00", year, month)
		m.Amounts, m.Coverage = amounts("earned", earned), &Coverage{Items: []string{fmt.Sprintf("invoice:1:%d", i+1)}}
		m.Allocations = []Allocation{{Item: "invoice:1", Purpose: "billing", Amount: earned}}
		months = append(months, m)
	}
	return invoice, months
}

// The same events settle deferred revenue in one book, need no entry in
// another and post without settling in a third. Books that do not say so
// still fail, and no book affects another.
func TestBooksThatDoNotSettle(t *testing.T) {
	ctx, c, _ := testDB(t)
	for _, b := range []struct{ book, invoice, month string }{
		{"settles", deferInvoice, settleMonth},
		{"skips", revenueInvoice, skipMonth + ignore},
		{"memo", revenueInvoice, memoMonth + ignore},
		{"skips-unsaid", revenueInvoice, skipMonth},
		{"memo-unsaid", revenueInvoice, memoMonth},
	} {
		p, err := annualPolicy(t, b.book, b.invoice, b.month)
		requireSuccess(t, err)
		requireSuccess(t, Apply(ctx, c, p))
	}
	invoice, months := annualEvents()
	_, err := post(ctx, c, invoice)
	requireSuccess(t, err)
	for i, e := range months {
		s, err := post(ctx, c, e)
		requireSuccess(t, err)
		for book, want := range map[string]string{"settles": StatusCompleted, "skips": StatusCompleted, "memo": StatusCompleted, "skips-unsaid": StatusFailed, "memo-unsaid": StatusFailed} {
			b := s.Book(book)
			if b.Status != want {
				t.Fatalf("%s %s: %s %+v", e.ID, book, b.Status, b.Failure)
			}
			if want == StatusFailed && !strings.Contains(b.Failure.Message, "allocations: ignore") {
				t.Fatal("the failure does not name the setting", b.Failure.Message)
			}
		}
		if d := s.Book("skips").Decision; d.Outcome != OutcomeNoPosting || d.Reason == "" {
			t.Fatalf("%+v", d)
		}
		for _, book := range []string{"settles", "skips", "memo"} {
			_, err := Replay(ctx, c, e.Entity, book, e.Source, e.ID)
			requireSuccess(t, err)
			requireSuccess(t, closeForMonth(ctx, c, book, e.OccurredAt[:7]))
		}
		if i == 0 {
			if err := closeForMonth(ctx, c, "skips-unsaid", "2026-12"); err == nil {
				t.Fatal("closed over a failure")
			}
		}
	}
	for book, want := range map[string]string{"settles": "0", "skips": "", "memo": ""} {
		r, err := MonthEnd(ctx, c, "vendor", book, "2027-11")
		requireSuccess(t, err)
		if len(r.Items) != 0 {
			t.Fatal(book, r.Items)
		}
		got := ""
		for _, b := range r.Balances {
			if b.Account == "deferred" {
				got = b.Net
			}
			if b.Account == "revenue" && b.Net != "-100000" {
				t.Fatal(book, b)
			}
		}
		if got != want {
			t.Fatal(book, "deferred", got)
		}
	}
}

func closeForMonth(ctx context.Context, c *pgx.Conn, book, month string) error {
	r := Request{"vendor", book, month, book + "-" + month}
	if _, err := r.Prepare(ctx, c); err != nil {
		return err
	}
	if _, err := approve(ctx, c, r.RunID, true); err != nil {
		return err
	}
	got, err := Confirm(ctx, c, r.RunID)
	if err == nil && got != "CLOSED" {
		return fmt.Errorf("%s %s: %s", book, month, got)
	}
	return err
}

// Only the settling book waits for a target that has not arrived.
func TestIgnoredAllocationDoesNotWait(t *testing.T) {
	ctx, c, _ := testDB(t)
	for book, rules := range map[string][2]string{"settles": {deferInvoice, settleMonth}, "skips": {revenueInvoice, skipMonth + ignore}, "memo": {revenueInvoice, memoMonth + ignore}} {
		p, err := annualPolicy(t, book, rules[0], rules[1])
		requireSuccess(t, err)
		requireSuccess(t, Apply(ctx, c, p))
	}
	invoice, months := annualEvents()
	s, err := post(ctx, c, months[0])
	requireSuccess(t, err)
	if s.Book("settles").Status != StatusWaiting || s.Book("skips").Status != StatusCompleted || s.Book("memo").Status != StatusCompleted {
		t.Fatalf("%+v", s.Books)
	}
	_, err = post(ctx, c, invoice)
	requireSuccess(t, err)
	if n, err := ResumeDependencies(ctx, c); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	s, err = Lookup(ctx, c, "vendor", "billing", months[0].ID)
	requireSuccess(t, err)
	if s.Book("settles").Status != StatusCompleted {
		t.Fatalf("%+v", s.Book("settles"))
	}
}

// A correction that waits for its original must resume in a book that has
// no target for the allocation and never will.
func TestIgnoredAllocationInWaitingSeries(t *testing.T) {
	ctx, c, _ := testDB(t)
	adjust := `  - id: reduce
    event: subscription.reduced
    purpose: service
    series: {op: adjust, target: service, amount: reduction, direction: decrease}
    allocations: ignore
    postings:
      - {account: memo_credit, side: debit, amount: reduction}
      - {account: memo_debit, side: credit, amount: reduction}
`
	p, err := annualPolicy(t, "memo", revenueInvoice, memoMonth+ignore+adjust)
	requireSuccess(t, err)
	requireSuccess(t, Apply(ctx, c, p))
	_, months := annualEvents()
	reduce := months[0]
	reduce.ID, reduce.Type, reduce.OccurredAt, reduce.Coverage = "reduce", "subscription.reduced", "2026-12-25T00:00:00+09:00", nil
	reduce.Amounts = amounts("reduction", "333")
	reduce.Allocations = []Allocation{{Item: "elsewhere", Purpose: "billing", Amount: "333"}}
	reduce.References = []Reference{{Relation: "corrects", Type: "event", Source: "billing", ID: months[0].ID}}
	reduce.Attributes = map[string]string{"reason_code": "short_service"}
	s, err := post(ctx, c, reduce)
	requireSuccess(t, err)
	if b := only(t, s); b.Status != StatusWaiting {
		t.Fatalf("%+v %+v", b, b.Failure)
	}
	_, err = post(ctx, c, months[0])
	requireSuccess(t, err)
	if n, err := ResumeDependencies(ctx, c); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	s, err = Lookup(ctx, c, reduce.Entity, reduce.Source, reduce.ID)
	requireSuccess(t, err)
	if b := only(t, s); b.Status != StatusCompleted {
		t.Fatalf("%+v %+v", b, b.Failure)
	}
}

func TestIgnoreAllocationsPolicy(t *testing.T) {
	for name, monthly := range map[string]string{
		"settles and ignores": settleMonth + ignore,
		"unknown value":       skipMonth + "    allocations: drop\n",
	} {
		if _, err := annualPolicy(t, "book", deferInvoice, monthly); err == nil {
			t.Fatal("accepted", name)
		}
	}
	// One matching rule cannot speak for another.
	second := strings.Replace(strings.Replace(memoMonth, "id: month", "id: month-2", 1), "purpose: service", "purpose: billing", 1)
	p, err := annualPolicy(t, "book", revenueInvoice, memoMonth+ignore+second)
	requireSuccess(t, err)
	_, months := annualEvents()
	if _, err := p.Evaluate(months[0]); err == nil || !strings.Contains(err.Error(), "allocations: ignore") {
		t.Fatal(err)
	}
}

// SQL that skips the application cannot drop a settlement either: the
// database reads the setting from the registered policy.
func TestIgnoredAllocationGuard(t *testing.T) {
	ctx, c, _ := testDB(t)
	invoice, months := annualEvents()
	e := months[0]
	for _, b := range []struct {
		book, month string
		allowed     bool
	}{{"settles", settleMonth, false}, {"unsaid", skipMonth, false}, {"skips", skipMonth + ignore, true}} {
		credit := revenueInvoice
		if b.book == "settles" {
			credit = deferInvoice
		}
		p, err := annualPolicy(t, b.book, credit, b.month)
		requireSuccess(t, err)
		requireSuccess(t, Apply(ctx, c, p))
	}
	_, err := post(ctx, c, invoice)
	requireSuccess(t, err)
	_, err = c.Exec(ctx, "INSERT INTO accounting_events(entity,source,event_id,payload,raw) VALUES($1,$2,$3,$4,'')", e.Entity, e.Source, e.ID, e)
	requireSuccess(t, err)
	for book, allowed := range map[string]bool{"settles": false, "unsaid": false, "skips": true} {
		p := Policy{Entity: "vendor", Book: book, Version: 1, Currency: "JPY"}
		d := Decision{Outcome: OutcomeNoPosting, PolicyVersion: 1, Evaluator: Evaluator, Rule: "month", Reason: "direct", Recognitions: []Recognition{}}
		err := pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			return record(ctx, tx, attempt{book: book, number: 1, date: "2026-12-20", version: 1}, p, d, e)
		})
		if allowed != (err == nil) || !allowed && !strings.Contains(err.Error(), "settlement allocations differ") {
			t.Fatal(book, err)
		}
	}
}

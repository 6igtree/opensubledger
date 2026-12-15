package accounting

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func assertCounts(t *testing.T, ctx context.Context, c *pgx.Conn, want int) {
	t.Helper()
	var events, journals int
	if err := c.QueryRow(ctx, "SELECT (SELECT count(*) FROM accounting_events),(SELECT count(*) FROM journal_entries)").Scan(&events, &journals); err != nil {
		t.Fatal(err)
	}
	if events != want || journals != want {
		t.Fatalf("events=%d journals=%d want %d each", events, journals, want)
	}
}

func TestAcceptanceRetry100(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := paymentPolicy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	e := paymentExample(t, "service")[0]
	want, err := p.Evaluate(e)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		got, err := Post(ctx, []*pgx.Conn{c, c2}[i%2], e)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("delivery %d: %v %v", i+1, got, err)
		}
	}
	assertCounts(t, ctx, c, 1)
	r, err := MonthEnd(ctx, c, e.Entity, e.Book, "2026-12")
	if err != nil || len(r.Items) != 1 || r.Items[0].Remaining != 10000 {
		t.Fatal(r, err)
	}
}

func TestAcceptanceConcurrentRecognition(t *testing.T) {
	ctx, c, c2 := testDB(t)
	if err := Apply(ctx, c, paymentPolicy(t)); err != nil {
		t.Fatal(err)
	}
	e := paymentExample(t, "service")[0]
	start := make(chan struct{})
	done := make(chan error, 2)
	for i, db := range []*pgx.Conn{c, c2} {
		input := e
		if i == 1 {
			input.ID = "second"
			input.Source = "other"
		}
		go func() { <-start; _, err := Post(ctx, db, input); done <- err }()
	}
	close(start)
	a, b := <-done, <-done
	if (a == nil) == (b == nil) {
		t.Fatalf("expected one winner: %v / %v", a, b)
	}
	if a == nil {
		a = b
	}
	assertRecognitionConflict(t, a)
	assertCounts(t, ctx, c, 1)
}

func assertRecognitionConflict(t *testing.T, err error) {
	t.Helper()
	var dbErr *pgconn.PgError
	if !errors.As(err, &dbErr) || dbErr.Code != "23505" || dbErr.ConstraintName != "journal_entries_pkey" {
		t.Fatalf("expected recognition key conflict, got %v", err)
	}
}

func TestAcceptanceYAMLChange(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := policy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	e := event(t, "consulting")
	first, err := Post(ctx, c, e)
	if err != nil {
		t.Fatal(err)
	}
	raw := bytes.Replace(example(t, "policy.yaml"), []byte("version: 1"), []byte("version: 2"), 1)
	raw = bytes.Replace(raw, []byte("2026-01-01"), []byte("2027-01-01"), 1)
	raw = bytes.Replace(raw, []byte("account: revenue, side: credit, amount: fee"), []byte("account: commission, side: credit, amount: fee"), 1)
	next, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = Apply(ctx, c, next); err != nil {
		t.Fatal(err)
	}
	newer := e
	newer.ID, newer.Subject, newer.Date = "next", "next", "2027-01-03"
	got, err := Post(ctx, c, newer)
	if err != nil || got.Version != 2 || got.Entries[0].Postings[1].Account != "commission" {
		t.Fatal(got, err)
	}
	replay, err := Replay(ctx, c, e)
	if err != nil || !reflect.DeepEqual(first, replay) || replay.Version != 1 || replay.Entries[0].Postings[1].Account != "revenue" {
		t.Fatal(replay, err)
	}
}

func TestAcceptanceCaptureBeforeSale(t *testing.T) {
	ctx, c, _ := testDB(t)
	if err := Apply(ctx, c, paymentPolicy(t)); err != nil {
		t.Fatal(err)
	}
	capture := paymentExample(t, "collection")[1]
	sale := paymentExample(t, "service")[0]
	if _, err := Post(ctx, c, capture); err == nil {
		t.Fatal("cleared a missing receivable")
	}
	assertCounts(t, ctx, c, 0)
	if _, err := PostBatch(ctx, c, []Event{capture, sale}); err != nil {
		t.Fatal(err)
	}
	if _, err := Post(ctx, c, capture); err != nil {
		t.Fatal(err)
	}
	assertCounts(t, ctx, c, 2)
	for month, account := range map[string]string{"2026-12": "ar", "2027-01": "psp"} {
		r, err := MonthEnd(ctx, c, sale.Entity, sale.Book, month)
		if err != nil || len(r.Items) != 1 || r.Items[0].Account != account || r.Items[0].Remaining != 10000 {
			t.Fatal(r, err)
		}
	}
}

func TestAcceptancePostingDuringReview(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := paymentPolicy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	req := Request{p.Entity, p.Book, "2026-12", "first"}
	if closed, err := req.Prepare(ctx, c); err != nil || closed {
		t.Fatal(closed, err)
	}
	if _, err := Post(ctx, c2, paymentExample(t, "service")[0]); err != nil {
		t.Fatal(err)
	}
	if state, err := req.Decide(ctx, c, "alice", true); err != nil || state != "STALE" {
		t.Fatal(state, err)
	}
	var snapshots int
	if err := c.QueryRow(ctx, "SELECT count(*) FROM accounting_snapshots").Scan(&snapshots); err != nil || snapshots != 0 {
		t.Fatal(snapshots, err)
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, req.Month); err != nil {
		t.Fatal(err)
	}
	r, err := MonthEnd(ctx, c, p.Entity, p.Book, req.Month)
	if err != nil || !r.Closed || len(r.Items) != 1 || r.Items[0].Remaining != 10000 {
		t.Fatal(r, err)
	}
}

// The current API requires an upstream canonical subject. This does not
// test deriving coverage from dimensions or detecting partial overlap.
func TestAcceptanceStableScopeSubject(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, err := Parse([]byte(`entity: demo
book: primary
version: 1
effectiveFrom: "2026-01-01"
accounts:
  - {code: expense, name: Expense, type: expense}
  - {code: ap, name: Payable, type: liability}
rules:
  - id: rebate
    event: rebate.confirmed
    purpose: campaign_rebate
    postings:
      - {account: expense, side: debit, amount: total}
      - {account: ap, side: credit, amount: total, party: beneficiary, item: open}
`))
	if err != nil {
		t.Fatal(err)
	}
	if err = Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	e := Event{Entity: p.Entity, Book: p.Book, ID: "batch1", Source: "campaign", Type: "rebate.confirmed", Subject: "partner1:campaign1:2026-12", Date: "2026-12-31", Currency: "JPY", Amounts: map[string]int64{"total": 1000000}, Attributes: map[string]string{"beneficiary": "partner1", "campaign_id": "campaign1", "source_period": "2026-12"}}
	if _, err = Post(ctx, c, e); err != nil {
		t.Fatal(err)
	}
	if err = closeForTest(ctx, c, p.Entity, p.Book, "2026-12"); err != nil {
		t.Fatal(err)
	}
	e.Date, e.ID = "2027-01-05", "batch2"
	_, err = Post(ctx, c, e)
	assertRecognitionConflict(t, err)
	assertCounts(t, ctx, c, 1)
	r, err := MonthEnd(ctx, c, p.Entity, p.Book, "2027-01")
	if err != nil || len(r.Items) != 1 || r.Items[0].Remaining != 1000000 {
		t.Fatal(r, err)
	}
}

// Exercise append-only bookkeeping using supplied deltas. The core does
// not yet enforce correction lineage or derive the remaining reversible sum.
func TestAcceptanceAppendOnlyHistory(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := policy(t)
	original := event(t, "consulting")
	original.Amounts["fee"] = 100000
	reverse := Rule{ID: "reverse", Event: "amount.reduced", Purpose: "reverse", Postings: []Line{
		{Account: "revenue", Side: "debit", Amount: "fee"}, {Account: "ar", Side: "credit", Amount: "fee"},
	}}
	p.Rules = append(p.Rules, reverse)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	original.TransactionID = "contract:1"
	var history []Result
	for i, step := range []struct {
		id     string
		amount int64
		want   string
	}{
		{"initial", 100000, "100000"}, {"adjust", 20000, "80000"}, {"cancel", 80000, "0"}, {"recognize-again", 80000, "80000"},
	} {
		e := original
		if i != 0 {
			e.ID, e.Subject = step.id, step.id
			e.Attributes = map[string]string{"original": original.Subject}
			e.Amounts = map[string]int64{"fee": step.amount}
			if i == 1 || i == 2 {
				e.Type = reverse.Event
			}
		}
		got, err := Post(ctx, c, e)
		if err != nil {
			t.Fatal(err)
		}
		history = append(history, got)
		for _, prev := range history {
			retry, err := Post(ctx, c, prev.Event)
			if err != nil || !reflect.DeepEqual(retry, prev) {
				t.Fatal(step.id, retry, err)
			}
		}
		assertCounts(t, ctx, c, i+1)
		r, err := MonthEnd(ctx, c, e.Entity, e.Book, "2026-12")
		if err != nil || len(r.Balances) != 2 || r.Balances[0].Account != "ar" || r.Balances[0].Net != step.want {
			t.Fatal(step.id, r, err)
		}
	}
	duplicate := original
	duplicate.ID = "late-retry"
	_, err := Post(ctx, c, duplicate)
	assertRecognitionConflict(t, err)
	rows, err := Trace(ctx, c, p.Entity, p.Book, original.TransactionID)
	if err != nil || !reflect.DeepEqual(rows, history) {
		t.Fatal(rows, err)
	}
}

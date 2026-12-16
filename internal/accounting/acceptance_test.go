package accounting

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func assertCounts(t *testing.T, ctx context.Context, c *pgx.Conn, decisions, entries int) {
	t.Helper()
	var d, j int
	if err := c.QueryRow(ctx, "SELECT (SELECT count(*) FROM accounting_decisions),(SELECT count(*) FROM journal_entries)").Scan(&d, &j); err != nil {
		t.Fatal(err)
	}
	if d != decisions || j != entries {
		t.Fatalf("decisions=%d entries=%d want %d/%d", d, j, decisions, entries)
	}
}

func TestAcceptanceRetry100(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := paymentPolicy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	e := paymentExample(t, "service")[0]
	first, err := post(ctx, c, e)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		got, err := post(ctx, []*pgx.Conn{c, c2}[i%2], e)
		if err != nil || !reflect.DeepEqual(got, first) {
			t.Fatalf("delivery %d: %v %v", i+1, got, err)
		}
	}
	assertCounts(t, ctx, c, 1, 1)
	r, err := MonthEnd(ctx, c, e.Entity, p.Book, "2026-12")
	if err != nil || len(r.Items) != 1 || r.Items[0].Remaining != "10000" {
		t.Fatal(r, err)
	}
}

// Different deliveries of the same object race. The entity lock serializes
// them; the loser is held with the winner as the conflict.
func TestAcceptanceConcurrentRecognition(t *testing.T) {
	ctx, c, c2 := testDB(t)
	if err := Apply(ctx, c, paymentPolicy(t)); err != nil {
		t.Fatal(err)
	}
	e := paymentExample(t, "service")[0]
	start := make(chan struct{})
	done := make(chan Submission, 2)
	for i, db := range []*pgx.Conn{c, c2} {
		input := e
		if i == 1 {
			input.ID, input.Source = "second", "other"
		}
		go func() {
			<-start
			s, err := post(ctx, db, input)
			if err != nil {
				t.Error(err)
			}
			done <- s
		}()
	}
	close(start)
	a, b := <-done, <-done
	if a.Books[0].Status == StatusHeld {
		a, b = b, a
	}
	if a.Books[0].Status != StatusCompleted || b.Books[0].Status != StatusHeld || b.Books[0].Hold.Conflicts[0].EventID != a.Event.ID {
		t.Fatal(a, b)
	}
	assertCounts(t, ctx, c, 1, 1)
}

func TestAcceptanceYAMLChange(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := policy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	e := event(t, "consulting")
	first, err := post(ctx, c, e)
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
	newer.ID, newer.OccurredAt, newer.Coverage = "next", "2027-01-03T10:00:00+09:00", &Coverage{Items: []string{"next"}}
	got, err := post(ctx, c, newer)
	if d := only(t, got).Decision; err != nil || d.PolicyVersion != 2 || d.Recognitions[0].Lines[1].Account != "commission" {
		t.Fatal(got, err)
	}
	replay, err := Replay(ctx, c, e.Entity, p.Book, e.Source, e.ID)
	if err != nil || !reflect.DeepEqual(*first.Books[0].Decision, replay) || replay.PolicyVersion != 1 || replay.Recognitions[0].Lines[1].Account != "revenue" {
		t.Fatal(replay, err)
	}
	next.Version, next.EffectiveFrom = 3, "2027-02-01"
	next.Recognition[0].Namespace = "renamed"
	if err := Apply(ctx, c, next); err == nil || !strings.Contains(err.Error(), "cannot change") {
		t.Fatal("changed recognition coverage", err)
	}
}

func TestAcceptanceCaptureBeforeSale(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := paymentPolicy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	capture := paymentExample(t, "collection")[1]
	sale := paymentExample(t, "service")[0]
	// Without its receivable the capture fails in the book, keeping the
	// fact; once the sale arrives an explicit retry posts it.
	s, err := post(ctx, c, capture)
	if b := only(t, s); err != nil || b.Status != StatusFailed || !strings.Contains(b.Failure.Message, "no open") {
		t.Fatal("cleared a missing receivable", s, err)
	}
	assertCounts(t, ctx, c, 0, 0)
	if _, err := post(ctx, c, sale); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		r, err := Retry(ctx, c, capture.Entity, p.Book, capture.Source, capture.ID, "capture-after-sale", 0)
		if b := r.Result; err != nil || b.Status != StatusCompleted || b.Attempt != 2 || len(b.Earlier) != 1 {
			t.Fatal(r, err)
		}
	}
	assertCounts(t, ctx, c, 2, 2)
	for month, account := range map[string]string{"2026-12": "ar", "2027-01": "psp"} {
		r, err := MonthEnd(ctx, c, sale.Entity, p.Book, month)
		if err != nil || len(r.Items) != 1 || r.Items[0].Account != account || r.Items[0].Remaining != "10000" {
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
	if _, err := post(ctx, c2, paymentExample(t, "service")[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := approve(ctx, c, req.RunID, true); err != nil {
		t.Fatal(err)
	}
	if state, err := Confirm(ctx, c, req.RunID); err != nil || state != "STALE" {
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
	if err != nil || !r.Closed || len(r.Items) != 1 || r.Items[0].Remaining != "10000" {
		t.Fatal(r, err)
	}
}

const rebatePolicy = `entity: demo
book: primary
version: 1
effectiveFrom: "2026-01-01"
timezone: Asia/Tokyo
currency: JPY
accounts:
  - {code: expense, name: Expense, type: expense}
  - {code: ap, name: Payable, type: liability}
recognition:
  - {purpose: campaign_rebate, coverage: scope, namespace: awards, dimensions: [beneficiary, campaign_id], period: month}
  - {purpose: line_rebate, coverage: item, namespace: award_lines}
rules:
  - id: rebate
    event: rebate.confirmed
    purpose: campaign_rebate
    postings:
      - {account: expense, side: debit, amount: total}
      - {account: ap, side: credit, amount: total, party: beneficiary, item: open}
  - id: lines
    event: rebate.lines_confirmed
    purpose: line_rebate
    postings:
      - {account: expense, side: debit, amount: total}
      - {account: ap, side: credit, amount: total}
`

// The registry derives the scope from the policy's dimensions and the
// source month, so a later batch for the same scope is held whatever its ID
// or accounting date.
func TestAcceptanceScopeCoverage(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, err := Parse([]byte(rebatePolicy))
	if err != nil {
		t.Fatal(err)
	}
	if err = Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	e := Event{Schema: "opensubledger.accounting-event.v1", Entity: p.Entity, ID: "batch1", Source: "campaign", Type: "rebate.confirmed",
		OccurredAt: "2026-12-31T23:00:00+09:00", SourcePeriod: &Interval{"2026-12-01T00:00:00+09:00", "2027-01-01T00:00:00+09:00"},
		Currency: "JPY", Amounts: amounts("total", "1000000"), Parties: []PartyRole{{"beneficiary", "partner1"}},
		Coverage: &Coverage{Scope: map[string]string{"beneficiary": "partner1", "campaign_id": "campaign1"}, Count: 10000, Total: "1000000"}}
	s, err := post(ctx, c, e)
	if err != nil || only(t, s).Decision.Recognitions[0].Coverage.Keys[0] != "beneficiary=partner1|campaign_id=campaign1|period=2026-12" {
		t.Fatal(s, err)
	}
	if err = closeForTest(ctx, c, p.Entity, p.Book, "2026-12"); err != nil {
		t.Fatal(err)
	}
	e.OccurredAt, e.ID = "2027-01-05T10:00:00+09:00", "batch2"
	if s, err = post(ctx, c, e); err != nil || only(t, s).Status != StatusHeld || only(t, s).Hold.Conflicts[0].EventID != "batch1" {
		t.Fatal(s, err)
	}
	assertCounts(t, ctx, c, 1, 1)
	for i, change := range []func(*Event){
		func(e *Event) { e.SourcePeriod.From = "2026-12-02T00:00:00+09:00" },
		func(e *Event) { e.SourcePeriod = &Interval{"2026-12-01T00:00:00Z", "2027-01-01T00:00:00Z"} },
		func(e *Event) { delete(e.Coverage.Scope, "campaign_id") },
		func(e *Event) { e.Coverage = &Coverage{Items: []string{"x"}} },
	} {
		bad := e
		bad.ID = fmt.Sprintf("bad%d", i)
		bad.Coverage = &Coverage{Scope: map[string]string{"beneficiary": "p2", "campaign_id": "c2"}, Count: 1, Total: "1"}
		period := *e.SourcePeriod
		bad.SourcePeriod = &period
		change(&bad)
		if s, err := post(ctx, c, bad); err == nil && only(t, s).Status != StatusFailed {
			t.Fatal("accepted an incomplete scope", bad)
		}
	}
	r, err := MonthEnd(ctx, c, p.Entity, p.Book, "2027-01")
	if err != nil || len(r.Items) != 1 || r.Items[0].Remaining != "1000000" {
		t.Fatal(r, err)
	}
}

// Items 1-5 are recognized. A set of 4-8 is held as a whole without
// consuming 6-8, which can still be recognized later.
func TestAcceptancePartialOverlap(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, err := Parse([]byte(rebatePolicy))
	if err != nil {
		t.Fatal(err)
	}
	if err = Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	lines := func(id string, from, to int) Event {
		var items []string
		for i := from; i <= to; i++ {
			items = append(items, fmt.Sprintf("line:%d", i))
		}
		return Event{Schema: "opensubledger.accounting-event.v1", Entity: p.Entity, ID: id, Source: "campaign", Type: "rebate.lines_confirmed",
			OccurredAt: "2026-12-20T10:00:00+09:00", Currency: "JPY", Amounts: amounts("total", "500"), Coverage: &Coverage{Items: items}}
	}
	for _, step := range []struct {
		e         Event
		status    string
		conflicts int
	}{
		{lines("a", 1, 5), StatusCompleted, 0}, {lines("b", 4, 8), StatusHeld, 2}, {lines("c", 6, 8), StatusCompleted, 0}, {lines("d", 8, 9), StatusHeld, 1},
	} {
		s, err := post(ctx, c, step.e)
		if err != nil {
			t.Fatal(err)
		}
		if b := only(t, s); b.Status != step.status || (b.Hold != nil) != (step.conflicts > 0) || b.Hold != nil && len(b.Hold.Conflicts) != step.conflicts {
			t.Fatal(step.e.ID, b)
		}
	}
	assertCounts(t, ctx, c, 2, 2)
	held, err := Held(ctx, c, p.Entity, p.Book, "2026-12")
	if err != nil || len(held) != 2 || held[0].Event.ID != "b" {
		t.Fatal(held, err)
	}
}

// Corrections are new recognitions with their own keys. Retries leave the
// history unchanged and the original key stays consumed.
func TestAcceptanceAppendOnlyHistory(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := policy(t)
	original := event(t, "consulting")
	original.Amounts["fee"] = AmountFact{Value: "100000"}
	p.Recognition = append(p.Recognition, Recognizing{Purpose: "reverse", Coverage: CoverageItem, Namespace: "corrections"})
	p.Rules = append(p.Rules, Rule{ID: "reverse", Event: "amount.reduced", Purpose: "reverse", Postings: []Posting{
		{Account: "revenue", Side: "debit", Amount: "fee"}, {Account: "ar", Side: "credit", Amount: "fee"},
	}})
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	original.TransactionID = "contract:1"
	var history []Submission
	for i, step := range []struct {
		id, amount, want string
	}{
		{"initial", "100000", "100000"}, {"adjust", "20000", "80000"}, {"cancel", "80000", "0"}, {"recognize-again", "80000", "80000"},
	} {
		e := original
		if i != 0 {
			e.ID, e.Coverage = step.id, &Coverage{Items: []string{"op:" + step.id}}
			e.References = []Reference{{Relation: "corrects", Type: "event", Source: original.Source, ID: original.ID}}
			e.Amounts = amounts("fee", step.amount)
			if i == 1 || i == 2 {
				e.Type = "amount.reduced"
			}
		}
		got, err := post(ctx, c, e)
		if err != nil {
			t.Fatal(err)
		}
		history = append(history, got)
		for _, prev := range history {
			retry, err := post(ctx, c, prev.Event)
			if err != nil || !reflect.DeepEqual(retry, prev) {
				t.Fatal(step.id, retry, err)
			}
		}
		assertCounts(t, ctx, c, i+1, i+1)
		r, err := MonthEnd(ctx, c, e.Entity, p.Book, "2026-12")
		if err != nil || len(r.Balances) != 2 || r.Balances[0].Account != "ar" || r.Balances[0].Net != step.want {
			t.Fatal(step.id, r, err)
		}
	}
	duplicate := original
	duplicate.ID = "late-retry"
	if s, err := post(ctx, c, duplicate); err != nil || only(t, s).Status != StatusHeld {
		t.Fatal(s, err)
	}
	rows, err := Trace(ctx, c, p.Entity, p.Book, original.TransactionID)
	if err != nil || len(rows) != 5 || !reflect.DeepEqual(rows[:4], history) {
		t.Fatal(rows, err)
	}
}

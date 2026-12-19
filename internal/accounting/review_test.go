package accounting

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestQuarantineEarlierSourcePeriod(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := policy(t)
	p.DateBasis = "source_period_end"
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	e := event(t, "delivery")
	e.OccurredAt = "2027-01-10T11:00:00+09:00"
	e.SourcePeriod = &Interval{"2027-01-01T00:00:00+09:00", "2027-02-01T00:00:00+09:00"}
	if _, err := post(ctx, c, e); err != nil {
		t.Fatal(err)
	}
	e.SourcePeriod = &Interval{"2026-12-01T00:00:00+09:00", "2027-01-01T00:00:00+09:00"}
	if _, err := post(ctx, c, e); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal(err)
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2026-12"); !errors.Is(err, ErrQuarantine) {
		t.Fatal("December must be blocked", err)
	}
	dismissTestConflict(t, ctx, c, e)
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2026-12"); err != nil {
		t.Fatal(err)
	}
}

func TestDuplicateNewPurpose(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := policy(t)
	p.Rules = p.Rules[:1]
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	e := event(t, "delivery")
	if _, err := post(ctx, c, e); err != nil {
		t.Fatal(err)
	}
	p = policy(t)
	p.Version, p.EffectiveFrom = 2, "2027-01-01"
	if err := Apply(ctx, c, p, "subcontracting_cost"); err != nil {
		t.Fatal(err)
	}
	e.ID, e.OccurredAt = "second", "2027-01-10T11:00:00+09:00"
	s, err := post(ctx, c, e)
	if err != nil || only(t, s).Status != StatusHeld {
		t.Fatal(err, s)
	}
	_, err = Resolve(ctx, connectAs(t, ctx, c, RoleApprover), p.Entity, p.Book, e.Source, e.ID, 1, "duplicate", "", 0, "alice", "same amounts")
	if err == nil {
		t.Fatal("dismissed missing cost")
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2026-12"); err != nil {
		t.Fatal(err)
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2027-01"); !errors.Is(err, ErrUnresolved) {
		t.Fatal(err)
	}
}

func TestRetryHistoryStopsAtAttempt(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := policy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	e := event(t, "delivery")
	delete(e.Amounts, "fare")
	if _, err := post(ctx, c, e); err != nil {
		t.Fatal(err)
	}
	retry := func() BookResult {
		r, err := Retry(ctx, c, p.Entity, p.Book, e.Source, e.ID, "again", 0)
		if err != nil {
			t.Fatal(err)
		}
		return r.Result
	}
	before := retry()
	dismissAttempt(t, ctx, c, p, e.Source, e.ID, 2)
	if !reflect.DeepEqual(before, retry()) {
		t.Fatal("later dismissal leaked into replay")
	}
	s, err := Lookup(ctx, c, p.Entity, e.Source, e.ID)
	if err != nil || len(only(t, s).Resolutions) != 1 {
		t.Fatal(s, err)
	}
}

func TestOmittedReversalDBBalance(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, e := seriesExample(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	for _, ev := range []Event{e, changeFee(e, "reduce", "adjust", "20000")} {
		s, err := post(ctx, c, ev)
		if err != nil || only(t, s).Status != StatusCompleted {
			t.Fatal(err, s)
		}
	}
	for _, amount := range []string{"70000", "90000"} {
		x := changeFee(e, "direct", "reverse", amount)
		d, err := p.Evaluate(x)
		if err != nil {
			t.Fatal(err)
		}
		x.Amounts = nil
		err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO accounting_events(entity,source,event_id,payload,raw) VALUES($1,$2,$3,$4,'')`, x.Entity, x.Source, x.ID, x)
			if err != nil {
				return err
			}
			return record(ctx, tx, attempt{book: p.Book, date: d.AccountingDate, number: 1, version: 1}, p, d, x)
		})
		if err == nil || !strings.Contains(err.Error(), "SERIES_BALANCE_CONFLICT") {
			t.Fatal(amount, err)
		}
	}
}

func TestOmittedReversalNeedsExplicitBreakdown(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, e := seriesExample(t)
	rule := &p.Rules[len(p.Rules)-1]
	rule.Postings = []Posting{{Account: "revenue", Side: "debit", Amount: "fee"}, {Account: "ap", Side: "debit", Amount: "tax"}, {Account: "ar", Side: "credit", Amount: "gross"}}
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	if _, err := post(ctx, c, e); err != nil {
		t.Fatal(err)
	}
	x := changeFee(e, "missing", "reverse", "100000")
	x.Amounts = nil
	s, err := post(ctx, c, x)
	if err != nil || only(t, s).Status != StatusFailed || !strings.Contains(only(t, s).Failure.Message, "requires explicit amounts") {
		t.Fatal(s, err)
	}
	x.ID = "explicit"
	x.Amounts = amounts("fee", "100000", "tax", "10000", "gross", "110000")
	s, err = post(ctx, c, x)
	if err != nil || only(t, s).Status != StatusCompleted {
		t.Fatal(s, err)
	}
}

func TestOmittedReversalPerBookAndPurpose(t *testing.T) {
	ctx, c, _ := testDB(t)
	e := event(t, "delivery")
	e.Amounts = amounts("fare", "20000", "cost", "15000", "other_fare", "18000", "other_cost", "14000")
	for _, book := range []string{"primary", "secondary"} {
		p := policy(t)
		p.Book = book
		p.Recognition[0].Measure = &Measure{[]string{"revenue"}, "credit"}
		p.Recognition[1].Measure = &Measure{[]string{"expense"}, "debit"}
		for _, r := range p.Rules[:2] {
			rev := Rule{ID: "reverse-" + r.ID, Event: "delivery.canceled", Purpose: r.Purpose, Series: &SeriesOperation{"reverse", r.Purpose, "balance", "decrease"}}
			for i, l := range r.Postings {
				if book == "secondary" {
					r.Postings[i].Amount = "other_" + l.Amount
				}
				if l.Side == "debit" {
					l.Side = "credit"
				} else {
					l.Side = "debit"
				}
				l.Amount = "balance"
				rev.Postings = append(rev.Postings, l)
			}
			p.Rules = append(p.Rules, rev)
		}
		if err := Apply(ctx, c, p); err != nil {
			t.Fatal(err)
		}
	}
	x := changeFee(e, "cancel", "reverse", "0")
	x.Type = "delivery.canceled"
	x.Amounts = nil
	s, err := post(ctx, c, x)
	if err != nil || len(s.Books) != 2 {
		t.Fatal(err, s)
	}
	for _, b := range s.Books {
		if b.Status != StatusWaiting {
			t.Fatal(b)
		}
	}
	if _, err = post(ctx, c, e); err != nil {
		t.Fatal(err)
	}
	for book, want := range map[string][]string{"primary": {"-20000", "-15000"}, "secondary": {"-18000", "-14000"}} {
		r, err := Retry(ctx, c, e.Entity, book, x.Source, x.ID, "retry-"+book, 0)
		if err != nil || r.Result.Status != StatusCompleted {
			t.Fatal(r, err)
		}
		d, err := Replay(ctx, c, e.Entity, book, x.Source, x.ID)
		if err != nil || len(d.Recognitions) != 2 || d.Recognitions[0].Effect != want[0] || d.Recognitions[1].Effect != want[1] {
			t.Fatal(d, err)
		}
	}
	s, err = Lookup(ctx, c, e.Entity, x.Source, x.ID)
	if err != nil || s.Event.Amounts != nil {
		t.Fatal(s, err)
	}
}

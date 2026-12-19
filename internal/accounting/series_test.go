package accounting

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func seriesExample(t *testing.T) (Policy, Event) {
	p := policy(t)
	for i, rp := range p.Recognition {
		if rp.Purpose == "service_revenue" {
			p.Recognition[i].Measure = &Measure{[]string{"revenue"}, "credit"}
		}
	}
	for _, op := range []string{"adjust", "reverse"} {
		p.Rules = append(p.Rules, Rule{ID: op, Event: "fee." + op, Purpose: "service_revenue", Series: &SeriesOperation{op, "service_revenue", "fee", "decrease"},
			Postings: []Posting{{Account: "revenue", Side: "debit", Amount: "fee"}, {Account: "ar", Side: "credit", Amount: "fee"}}})
	}
	e := event(t, "consulting")
	e.Amounts = amounts("fee", "100000")
	return p, e
}

func changeFee(original Event, id, op, value string) Event {
	ref := "corrects"
	if op == "reverse" {
		ref = "reverses"
	}
	e := original
	e.ID, e.Type, e.Coverage = id, "fee."+op, nil
	e.Amounts = amounts("fee", value)
	e.References = []Reference{{Relation: ref, Type: "event", Source: original.Source, ID: original.ID}}
	return e
}

func TestSeriesHistory(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p, e := seriesExample(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(Apply(ctx, c, p))
	_, err := post(ctx, c, e)
	must(err)
	change := changeFee(e, "discount", "adjust", "20000")
	errs := make(chan error, 2)
	for _, db := range []*pgx.Conn{c, c2} {
		go func() {
			for range 50 {
				s, err := post(ctx, db, change)
				if err != nil {
					errs <- err
					return
				}
				if len(s.Books) != 1 || s.Books[0].Status != StatusCompleted {
					errs <- errors.New("adjustment failed")
					return
				}
			}
			errs <- nil
		}()
	}
	must(<-errs)
	must(<-errs)
	for _, x := range []Event{changeFee(e, "too-much", "adjust", "90000"), changeFee(e, "zero", "adjust", "80000"), changeFee(e, "short", "reverse", "70000")} {
		s, err := post(ctx, c, x)
		must(err)
		if b := only(t, s); b.Status != StatusHeld || b.Hold.Reason != "SERIES_BALANCE_CONFLICT" {
			t.Fatal(b)
		}
	}
	reverse := changeFee(e, "cancel", "reverse", "80000")
	s, err := post(ctx, c, reverse)
	must(err)
	if b := only(t, s); b.Status != StatusCompleted {
		t.Fatal(b)
	}
	for _, event := range []Event{e, change, reverse} {
		_, err = Replay(ctx, c, p.Entity, p.Book, event.Source, event.ID)
		must(err)
	}
	dup := e
	dup.ID = "new-notice"
	s, err = post(ctx, c, dup)
	must(err)
	if b := only(t, s); b.Status != StatusHeld || b.Hold.Reason != HoldCoverageConflict {
		t.Fatal(b)
	}
	history, err := Series(ctx, c, p.Entity, p.Book, e.Source, change.ID, "service_revenue")
	must(err)
	if len(history) != 3 || history[0].Balance != "100000" || history[1].Effect != "-20000" || history[1].Balance != "80000" || history[2].Balance != "0" || history[2].SeriesID != history[0].ID {
		t.Fatal(history)
	}
	var n int
	must(c.QueryRow(ctx, "SELECT count(*) FROM recognition_coverage").Scan(&n))
	if n != 1 {
		t.Fatal(n)
	}
}

func TestConcurrentSeries(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p, e := seriesExample(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	if _, err := post(ctx, c, e); err != nil {
		t.Fatal(err)
	}
	outcomes := make(chan string, 2)
	for id, db := range map[string]*pgx.Conn{"a": c, "b": c2} {
		go func() {
			s, err := post(ctx, db, changeFee(e, id, "adjust", "60000"))
			if err != nil {
				outcomes <- err.Error()
				return
			}
			outcomes <- s.Books[0].Status
		}()
	}
	a, b := <-outcomes, <-outcomes
	if !(a == StatusHeld && b == StatusCompleted || b == StatusHeld && a == StatusCompleted) {
		t.Fatal(a, b)
	}
	h, err := Series(ctx, c, p.Entity, p.Book, e.Source, e.ID, "service_revenue")
	if err != nil || len(h) != 2 || h[1].Balance != "40000" {
		t.Fatal(h, err)
	}
}

func TestSeriesOriginAndMeasure(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, e := seriesExample(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	x := changeFee(e, "early", "adjust", "1000")
	s, err := post(ctx, c, x)
	if err != nil || only(t, s).Status != StatusWaiting {
		t.Fatal(s, err)
	}
	if _, err := post(ctx, c, e); err != nil {
		t.Fatal(err)
	}
	retry, err := Retry(ctx, c, e.Entity, p.Book, x.Source, x.ID, "retry-origin", 0)
	if err != nil || retry.Result.Status != StatusCompleted {
		t.Fatal(retry, err)
	}
	backdated := changeFee(e, "before", "adjust", "2000")
	backdated.OccurredAt = "2026-12-01T10:00:00+09:00"
	s, err = post(ctx, c, backdated)
	if err != nil || only(t, s).Hold == nil || only(t, s).Hold.Reason != "SERIES_DATE_CONFLICT" {
		t.Fatal(s, err)
	}
	missing := x
	missing.References = nil
	if _, err = p.Evaluate(missing); err == nil {
		t.Fatal("missing reference")
	}
	wrong := changeFee(x, "noninitial", "adjust", "1000")
	s, err = post(ctx, c, wrong)
	if err != nil || only(t, s).Status != StatusHeld {
		t.Fatal(s, err)
	}
	p.Version++
	p.EffectiveFrom = "2027-01-01"
	for _, rp := range p.Recognition {
		if rp.Measure != nil {
			rp.Measure.Side = "debit"
		}
	}
	if Apply(ctx, c, p) == nil {
		t.Fatal("changed measure")
	}
}

func TestSeriesDatabaseChecks(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, e := seriesExample(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	if _, err := post(ctx, c, e); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ op, want string }{{"adjust", "unbalanced or incomplete"}, {"reverse", "SERIES_BALANCE_CONFLICT"}} {
		x := changeFee(e, "direct", tc.op, "20000")
		d, err := p.Evaluate(x)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate a faulty writer: the plan and both sides agree on 30k,
		// but the measured effect and original request say 20k.
		if tc.op == "adjust" {
			for i := range d.Recognitions[0].Lines {
				d.Recognitions[0].Lines[i].Amount = "30000"
			}
		}
		err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO accounting_events(entity,source,event_id,payload,raw) VALUES($1,$2,$3,$4,'')`,
				x.Entity, x.Source, x.ID, x)
			if err != nil {
				return err
			}
			return record(ctx, tx, attempt{book: p.Book, date: d.AccountingDate, number: 1, version: 1}, p, d, x)
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatal(tc.op, err)
		}
	}
}

// The evaluator recognizes an event once per purpose and book, so a series
// has one origin. A writer cannot commit a second recognition of the same
// purpose, even with its own plan, journal and coverage key.
func TestSeriesOriginUnique(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, e := seriesExample(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	d, err := p.Evaluate(e)
	if err != nil {
		t.Fatal(err)
	}
	second := d.Recognitions[0]
	second.Coverage.Keys = []string{"duplicate"}
	d.Recognitions = append(d.Recognitions, second)
	err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO accounting_events(entity,source,event_id,payload,raw) VALUES($1,$2,$3,$4,'')`, e.Entity, e.Source, e.ID, e)
		if err != nil {
			return err
		}
		return record(ctx, tx, attempt{book: p.Book, date: d.AccountingDate, number: 1, version: 1}, p, d, e)
	})
	if err == nil || !strings.Contains(err.Error(), "event_id_purpose_key") {
		t.Fatal("recognized one event twice for a purpose", err)
	}
}

func TestSeriesIncrease(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, e := seriesExample(t)
	rule := &p.Rules[len(p.Rules)-2]
	rule.Series.Direction = "increase"
	rule.Postings[0].Side, rule.Postings[1].Side = "credit", "debit"
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	if _, err := post(ctx, c, e); err != nil {
		t.Fatal(err)
	}
	x := changeFee(e, "increase", "adjust", "5000")
	if _, err := p.Evaluate(x); err == nil {
		t.Fatal("missing reason")
	}
	x.Attributes = map[string]string{"reason_code": "scope_change"}
	if _, err := post(ctx, c, x); err != nil {
		t.Fatal(err)
	}
	h, err := Series(ctx, c, p.Entity, p.Book, e.Source, e.ID, "service_revenue")
	if err != nil || len(h) != 2 || h[1].Balance != "105000" {
		t.Fatal(h, err)
	}
}

func TestReversalWithoutAmounts(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p, e := seriesExample(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(Apply(ctx, c, p))
	_, err := post(ctx, c, e)
	must(err)
	_, err = post(ctx, c, changeFee(e, "discount", "adjust", "20000"))
	must(err)
	cancel := changeFee(e, "cancel", "reverse", "0")
	cancel.Amounts = nil
	if _, err := p.Evaluate(cancel); err == nil {
		t.Fatal("preview guessed the balance")
	}
	typo := cancel
	typo.ID = "typo"
	typo.Amounts = amounts("other", "100")
	s, err := post(ctx, c, typo)
	must(err)
	if only(t, s).Status != StatusFailed {
		t.Fatal("ignored supplied amount")
	}
	type result struct {
		s   Submission
		err error
	}
	results := make(chan result, 2)
	for i, db := range []*pgx.Conn{c, c2} {
		x := cancel
		if i == 1 {
			x.ID = "second"
		}
		go func() { s, err := post(ctx, db, x); results <- result{s, err} }()
	}
	var posted, held int
	for range 2 {
		r := <-results
		must(r.err)
		b := only(t, r.s)
		switch b.Status {
		case StatusCompleted:
			posted++
			if r.s.Event.Amounts != nil || b.Decision.Recognitions[0].Effect != "-80000" {
				t.Fatal(r.s)
			}
			_, err = post(ctx, c, r.s.Event)
			must(err)
			_, err = Replay(ctx, c, p.Entity, p.Book, r.s.Event.Source, r.s.Event.ID)
			must(err)
		case StatusHeld:
			held++
			if b.Hold.Reason != "SERIES_BALANCE_CONFLICT" {
				t.Fatal(b)
			}
		default:
			t.Fatal(b.Failure)
		}
	}
	h, err := Series(ctx, c, p.Entity, p.Book, e.Source, e.ID, "service_revenue")
	must(err)
	if posted != 1 || held != 1 || len(h) != 3 || h[2].Balance != "0" {
		t.Fatal(posted, held, h)
	}
}

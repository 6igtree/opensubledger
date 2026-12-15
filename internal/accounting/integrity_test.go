package accounting

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPeriodBoundary(t *testing.T) {
	ctx, c, c2 := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := paymentPolicy(t)
	must(Apply(ctx, c, p))
	dec := paymentExample(t, "service")[0]
	jan := dec
	jan.Date, jan.Subject, jan.ID = "2027-01-15", "jan", "jan"
	_, err := Post(ctx, c, jan)
	must(err)
	must(closeForTest(ctx, c, p.Entity, p.Book, "2027-01"))
	dec.Amounts["price"] = 1000000
	for _, db := range []*pgx.Conn{c, c2} {
		got, err := Post(ctx, db, dec)
		must(err)
		if got.Action != ActionHeld || len(got.Entries) != 0 {
			t.Fatal(got)
		}
	}
	held, err := Held(ctx, c, p.Entity, p.Book, "2026-12")
	must(err)
	if len(held) != 1 || held[0].ClosedThrough != "2027-01" || !reflect.DeepEqual(held[0].Event, dec) {
		t.Fatal(held)
	}
	dec.Date = "2027-02-15"
	if _, err = Post(ctx, c, dec); err == nil {
		t.Fatal("reused held ID")
	}
	_, err = c.Exec(ctx, `INSERT INTO accounting_events(entity,book,source,event_id,subject,accounting_date,version,payload)
 VALUES($1,$2,'direct','late','late','2026-12-01',1,'{}')`, p.Entity, p.Book)
	if err == nil {
		t.Fatal("direct backdating succeeded")
	}
	saved, err := MonthEnd(ctx, c, p.Entity, p.Book, "2027-01")
	must(err)
	must(pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		live, err := compute(ctx, tx, p.Entity, p.Book, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
		if err == nil && !reflect.DeepEqual(saved.Balances, live.Balances) {
			t.Error("snapshot drift")
		}
		return err
	}))
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2027-03"); !errors.Is(err, ErrPeriodOrder) {
		t.Fatal(err)
	}
	must(closeForTest(ctx, c, p.Entity, p.Book, "2027-02"))
}

func TestPeriodOrderDuringReview(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := policy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	r := Request{p.Entity, p.Book, "2027-01", "jan"}
	if _, err := r.Prepare(ctx, c); err != nil {
		t.Fatal(err)
	}
	if _, err := Post(ctx, c2, event(t, "delivery")); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Decide(ctx, c, "reviewer", true); err != nil || got != "STALE" {
		t.Fatal(got, err)
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, r.Month); !errors.Is(err, ErrPeriodOrder) {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "INSERT INTO accounting_closes(entity,book,period) VALUES($1,$2,'2027-01-01')", p.Entity, p.Book); err == nil {
		t.Fatal("skipped December")
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2026-12"); err != nil {
		t.Fatal(err)
	}
}

func TestJournalPlan(t *testing.T) {
	for _, scenario := range []string{"missing", "wrong_amount", "extra", "legacy_missing", "legacy_ok", "during_review"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, c, _ := testDB(t)
			p := policy(t)
			if err := Apply(ctx, c, p); err != nil {
				t.Fatal(err)
			}
			e := event(t, "delivery")
			r := Request{p.Entity, p.Book, "2026-12", "review"}
			if scenario == "during_review" {
				if _, err := r.Prepare(ctx, c); err != nil {
					t.Fatal(err)
				}
			}
			result, err := p.Evaluate(e)
			if err != nil {
				t.Fatal(err)
			}
			var expected any = result.Entries
			if scenario == "legacy_missing" || scenario == "legacy_ok" {
				expected = nil
			}
			_, err = c.Exec(ctx, `INSERT INTO accounting_events(entity,book,source,event_id,subject,accounting_date,version,payload,expected_entries)
 VALUES($1,$2,$3,$4,$5,$6::text::date,1,$7,$8)`, e.Entity, e.Book, e.Source, e.ID, e.Subject, e.Date, e, expected)
			if err != nil {
				t.Fatal(err)
			}
			entries := result.Entries
			switch scenario {
			case "wrong_amount":
				for i := range entries[0].Postings {
					entries[0].Postings[i].Yen++
				}
			case "extra":
				extra := entries[0]
				extra.Purpose = "extra"
				entries = append(entries, extra)
			case "legacy_ok":
			default:
				entries = entries[:1]
			}
			for i, j := range entries {
				_, err = c.Exec(ctx, `INSERT INTO journal_entries(entity,book,source,event_id,subject,purpose,rule_id,ordinal,postings)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, e.Entity, e.Book, e.Source, e.ID, e.Subject, j.Purpose, j.Rule, i, j.Postings)
				if err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "during_review" {
				_, err = r.Decide(ctx, c, "reviewer", true)
			} else {
				_, err = r.Prepare(ctx, c)
			}
			if scenario == "legacy_ok" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrReconcile) {
				t.Fatal("expected reconciliation failure", err)
			}
		})
	}
}

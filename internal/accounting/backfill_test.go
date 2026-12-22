package accounting

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestBackfillScopeAndRecovery(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := policy(t)
	requireSuccess(t, Apply(ctx, c, p))
	makeEvent := func(id, date string) Event {
		e := event(t, "consulting")
		e.ID = id
		e.OccurredAt = date + "T10:00:00+09:00"
		e.Coverage = &Coverage{Items: []string{"project:" + id}}
		return e
	}
	first, last := makeEvent("first", "2026-12-01"), makeEvent("last", "2026-12-31")
	outside, other := makeEvent("outside", "2027-01-01"), event(t, "delivery")
	before, err := postAll(ctx, c, first, last, outside, other)
	requireSuccess(t, err)
	p.Book = "new"
	requireSuccess(t, Apply(ctx, c, p))
	if n, err := ResumeDependencies(ctx, c); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	live := makeEvent("live", "2026-12-10")
	_, err = post(ctx, c, live)
	requireSuccess(t, err)
	b := Backfill{p.Entity, p.Book, "dec", "2026-12-01", "2026-12-31", first.Type, 1}
	status, err := b.Request(ctx, c)
	if err != nil || status.Total != 2 || status.Pending != 2 {
		t.Fatal(status, err)
	}
	overlap := b
	overlap.OperationID = "overlap"
	if _, err := overlap.Request(ctx, c); err == nil {
		t.Fatal("two requests own the same pending target")
	}
	if _, err := c.Exec(ctx, "DELETE FROM backfill_targets"); err == nil {
		t.Fatal("mutable manifest")
	}
	changed := b
	changed.From = "2026-12-02"
	if _, err := changed.Request(ctx, c); !errors.Is(err, ErrOperationUsed) {
		t.Fatal(err)
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2026-12"); !errors.Is(err, ErrUnresolved) {
		t.Fatal(err)
	}
	w := dependency{p.Entity, p.Book, first.Source, first.ID, 0}
	ok, err := resumeDependency(ctx, c, w)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err = resumeDependency(ctx, c2, w); err != nil || ok {
		t.Fatal(ok, err)
	}
	status, err = b.Request(ctx, c2)
	if err != nil || status.Pending != 1 || status.Completed != 1 {
		t.Fatal(status, err)
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 2)
	for _, db := range []DB{c, c2} {
		go func() { n, err := ResumeDependencies(ctx, db); done <- result{n, err} }()
	}
	a, z := <-done, <-done
	if a.err != nil || z.err != nil || a.n+z.n != 1 {
		t.Fatal(a, z)
	}
	status, err = GetBackfill(ctx, c, p.Entity, b.OperationID)
	if err != nil || status.Completed != 2 || status.Pending != 0 {
		t.Fatal(status, err)
	}
	for _, prior := range before {
		e := prior.Event
		now, err := Lookup(ctx, c, e.Entity, e.Source, e.ID)
		requireSuccess(t, err)
		if !reflect.DeepEqual(prior.Book("primary"), now.Book("primary")) {
			t.Fatal("original changed", now)
		}
		r := now.Book(p.Book)
		if e.ID == first.ID || e.ID == last.ID {
			if r == nil || r.Status != StatusCompleted || r.Attempt != 1 {
				t.Fatal(now)
			}
			_, err = Replay(ctx, c, e.Entity, p.Book, e.Source, e.ID)
			requireSuccess(t, err)
		} else if r != nil {
			t.Fatal("out of scope", now)
		}
	}
	requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
}

func TestBackfillVersionAndClose(t *testing.T) {
	for _, mode := range []string{"changed", "closed", "approved"} {
		t.Run(mode, func(t *testing.T) {
			ctx, c, _ := testDB(t)
			p, e := seriesExample(t)
			requireSuccess(t, Apply(ctx, c, p))
			e.OccurredAt = "2027-01-02T10:00:00+09:00"
			e.SourcePeriod = &Interval{"2026-12-01T00:00:00+09:00", "2027-01-01T00:00:00+09:00"}
			_, err := post(ctx, c, e)
			requireSuccess(t, err)
			p.Book, p.DateBasis = "new", "source_period_end"
			requireSuccess(t, Apply(ctx, c, p))
			req := Request{p.Entity, p.Book, "2026-12", "review"}
			if mode == "closed" {
				requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, req.Month))
			}
			if mode == "approved" {
				_, err = req.Prepare(ctx, c)
				requireSuccess(t, err)
				_, err = approve(ctx, c, req.RunID, true)
				requireSuccess(t, err)
			}
			b := Backfill{p.Entity, p.Book, "load", "2026-12-31", "2026-12-31", e.Type, 1}
			s, err := b.Request(ctx, c)
			if err != nil || s.Pending != 1 {
				t.Fatal(s, err)
			}
			if mode == "changed" {
				p.Version, p.EffectiveFrom = 2, "2026-12-01"
				requireSuccess(t, Apply(ctx, c, p))
			}
			if mode == "changed" {
				_, err = c.Exec(ctx, `INSERT INTO event_processing(entity,book,source,event_id,attempt,status,policy_version,accounting_date)
 VALUES($1,$2,$3,$4,1,'COMPLETED',2,'2026-12-31')`, p.Entity, p.Book, e.Source, e.ID)
				if err == nil || !strings.Contains(err.Error(), "backfill version mismatch") {
					t.Fatal(err)
				}
			}
			if mode == "approved" {
				outcome, err := Confirm(ctx, c, req.RunID)
				if err != nil || outcome != "STALE" {
					t.Fatal(outcome, err)
				}
			}
			if n, err := ResumeDependencies(ctx, c); err != nil || n != 1 {
				t.Fatal(n, err)
			}
			v, err := Lookup(ctx, c, p.Entity, e.Source, e.ID)
			requireSuccess(t, err)
			r := v.Book(p.Book)
			if r.AccountingDate != "2026-12-31" {
				t.Fatal(r)
			}
			switch mode {
			case "closed":
				if r.Status != StatusHeld || r.Hold.Reason != "CLOSED_PERIOD" {
					t.Fatal(r)
				}
			case "approved":
				if r.Status != StatusCompleted {
					t.Fatal(r)
				}
			case "changed":
				if r.Status != StatusFailed || r.Failure.Code != "POLICY_VERSION_MISMATCH" {
					t.Fatal(r)
				}
				if _, err = Retry(ctx, c, p.Entity, p.Book, e.Source, e.ID, "implicit", 0); !errors.Is(err, ErrVersionChange) {
					t.Fatal(err)
				}
				_, err = c.Exec(ctx, `INSERT INTO event_processing(entity,book,source,event_id,attempt,status,policy_version,accounting_date,operation_id)
 VALUES($1,$2,$3,$4,2,'COMPLETED',2,'2026-12-31','implicit')`, p.Entity, p.Book, e.Source, e.ID)
				if err == nil || !strings.Contains(err.Error(), "explicit policy version") {
					t.Fatal(err)
				}
				retry, err := Retry(ctx, c, p.Entity, p.Book, e.Source, e.ID, "explicit", 2)
				if err != nil || retry.Result.Status != StatusCompleted {
					t.Fatal(retry, err)
				}
			}
		})
	}
}

func TestBackfillPendingOrigin(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, e := seriesExample(t)
	requireSuccess(t, Apply(ctx, c, p))
	_, err := post(ctx, c, e)
	requireSuccess(t, err)
	p.Book = "new"
	requireSuccess(t, Apply(ctx, c, p))
	b := Backfill{p.Entity, p.Book, "load", "2026-12-01", "2026-12-31", e.Type, 1}
	_, err = b.Request(ctx, c)
	requireSuccess(t, err)
	x := changeFee(e, "cancel", "reverse", "100000")
	x.Amounts = nil
	v, err := post(ctx, c, x)
	if err != nil || v.Book(p.Book).Status != StatusWaiting {
		t.Fatal(v, err)
	}
	for _, want := range []int{1, 1, 0} {
		if n, err := ResumeDependencies(ctx, c); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	v, err = Lookup(ctx, c, x.Entity, x.Source, x.ID)
	if err != nil || v.Book(p.Book).Status != StatusCompleted {
		t.Fatal(v, err)
	}
}

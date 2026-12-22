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

func TestBackfillSeriesOrder(t *testing.T) {
	for _, mode := range []string{"sweep", "restart", "race"} {
		t.Run(mode, func(t *testing.T) {
			ctx, c, c2 := testDB(t)
			p, e := seriesExample(t)
			p.Rules = append(p.Rules, Rule{ID: "raise", Event: "fee.raise", Purpose: "service_revenue", Series: &SeriesOperation{"adjust", "service_revenue", "fee", "increase"},
				Postings: []Posting{{Account: "revenue", Side: "credit", Amount: "fee"}, {Account: "ar", Side: "debit", Amount: "fee"}}})
			requireSuccess(t, Apply(ctx, c, p))
			e.OccurredAt = "2026-12-16T09:00:00+09:00"
			inc := changeFee(e, "zz-increase", "adjust", "5000")
			inc.Type, inc.OccurredAt = "fee.raise", "2026-12-16T09:30:00+09:00"
			inc.Attributes = map[string]string{"reason_code": "extra"}
			dec := changeFee(e, "z-adjust", "adjust", "20000")
			dec.OccurredAt = "2026-12-16T10:00:00+09:00"
			cancel := changeFee(e, "a-cancel", "reverse", "0")
			cancel.OccurredAt, cancel.Amounts = "2026-12-16T11:00:00+09:00", nil
			if mode == "tie" {
				cancel.OccurredAt = inc.OccurredAt
			}
			for _, x := range []Event{e, inc, dec, cancel} {
				s, err := post(ctx, c, x)
				requireSuccess(t, err)
				if only(t, s).Status != StatusCompleted {
					t.Fatal(s)
				}
			}
			history := func(book string) []SeriesEntry {
				h, err := Series(ctx, c, p.Entity, book, e.Source, e.ID, "service_revenue")
				requireSuccess(t, err)
				for i := range h {
					h[i].ID, h[i].SeriesID = 0, 0
				}
				return h
			}
			original := history(p.Book)
			p.Book = "copy"
			requireSuccess(t, Apply(ctx, c, p))
			request := func(x Event) {
				b := Backfill{p.Entity, p.Book, "load-" + x.ID, "2026-12-16", "2026-12-16", x.Type, 1}
				s, err := b.Request(ctx, c)
				if err != nil || s.Pending != 1 {
					t.Fatal(s, err)
				}
			}
			request(e)
			_, err := ResumeDependencies(ctx, c)
			requireSuccess(t, err)
			request(cancel)
			request(dec)
			request(inc)
			if mode == "restart" {
				// Refuse even a direct attempt to finalize the reversal first.
				_, err = c.Exec(ctx, `INSERT INTO event_processing(entity,book,source,event_id,attempt,status,accounting_date,policy_version)
 VALUES($1,$2,$3,$4,1,'COMPLETED','2026-12-16',1)`, p.Entity, p.Book, cancel.Source, cancel.ID)
				if err == nil || !strings.Contains(err.Error(), "backfill series order") {
					t.Fatal(err)
				}
				// Simulate a stale worker picking the last row before the other two.
				_, err = resumeDependency(ctx, c, dependency{p.Entity, p.Book, cancel.Source, cancel.ID, 0})
				requireSuccess(t, err)
				pending, err := Lookup(ctx, c, p.Entity, cancel.Source, cancel.ID)
				requireSuccess(t, err)
				if b := pending.Book(p.Book); b == nil || b.Status != StatusWaiting || b.Hold == nil || b.Hold.Reason != "BACKFILL_PREDECESSOR_PENDING" {
					t.Fatal(b)
				}
				// Commit one predecessor, then continue the sweep on a new connection.
				_, err = resumeDependency(ctx, c, dependency{p.Entity, p.Book, inc.Source, inc.ID, 0})
				requireSuccess(t, err)
				if got := history(p.Book); len(got) != 2 || got[1].EventID != inc.ID {
					t.Fatalf("posted out of order: %+v", got)
				}
			}
			if mode == "race" {
				done := make(chan error, 2)
				for _, db := range []DB{c, c2} {
					go func() { _, err := ResumeDependencies(ctx, db); done <- err }()
				}
				requireSuccess(t, <-done)
				requireSuccess(t, <-done)
			}
			for range 5 {
				n, err := ResumeDependencies(ctx, c2)
				requireSuccess(t, err)
				if n == 0 {
					break
				}
			}
			if mode == "tie" {
				if got := history(p.Book); len(got) != 1 {
					t.Fatalf("ambiguous cancellation was posted: %+v", got)
				}
				return
			}
			if got := history(p.Book); !reflect.DeepEqual(original, got) {
				t.Fatalf("want %+v, got %+v", original, got)
			}
		})
	}
}

// A live cancellation has no backfill target of its own. Only the new
// book must wait for the already registered adjustment.
func TestLiveReversalDuringBackfill(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p, origin := seriesExample(t)
	requireSuccess(t, Apply(ctx, c, p))
	origin.OccurredAt = "2026-12-16T09:00:00+09:00"
	adjustment := changeFee(origin, "z-adjust", "adjust", "20000")
	adjustment.OccurredAt = "2026-12-16T10:00:00+09:00"
	cancel := changeFee(origin, "a-cancel", "reverse", "0")
	cancel.OccurredAt, cancel.Amounts = "2026-12-16T11:00:00+09:00", nil
	for _, e := range []Event{origin, adjustment} {
		s, err := post(ctx, c, e)
		requireSuccess(t, err)
		if only(t, s).Status != StatusCompleted {
			t.Fatal(s)
		}
	}
	originalBook := p.Book
	p.Book = "copy"
	requireSuccess(t, Apply(ctx, c, p))
	request := func(e Event) {
		t.Helper()
		b := Backfill{p.Entity, p.Book, "load-" + e.ID, "2026-12-16", "2026-12-16", e.Type, 1}
		s, err := b.Request(ctx, c)
		if err != nil || s.Pending != 1 {
			t.Fatal(s, err)
		}
	}
	sweep := func(want int) {
		t.Helper()
		if n, err := ResumeDependencies(ctx, c2); err != nil || n != want {
			t.Fatalf("sweep got %d, want %d: %v", n, want, err)
		}
	}
	request(origin)
	sweep(1)
	request(adjustment)

	// A normal receipt waits for the backfill adjustment and then itself
	// becomes a predecessor that the later cancellation must observe.
	liveAdjustment := changeFee(origin, "live-adjust", "adjust", "10000")
	liveAdjustment.OccurredAt = "2026-12-16T10:30:00+09:00"
	liveResult, err := post(ctx, c, liveAdjustment)
	requireSuccess(t, err)
	if b := liveResult.Book(p.Book); b == nil || b.Status != StatusWaiting || b.Hold == nil || b.Hold.Reason != "BACKFILL_PREDECESSOR_PENDING" {
		t.Fatal(b)
	}
	if b := liveResult.Book(originalBook); b == nil || b.Status != StatusCompleted {
		t.Fatal(b)
	}

	// A different origin on the same day and purpose remains independent.
	other := origin
	other.ID, other.Coverage = "other", &Coverage{Items: []string{"project:other"}}
	otherCancel := changeFee(other, "cancel-other", "reverse", "0")
	otherCancel.OccurredAt, otherCancel.Amounts = cancel.OccurredAt, nil
	for _, e := range []Event{other, otherCancel} {
		sub, err := post(ctx, c, e)
		requireSuccess(t, err)
		if b := sub.Book(p.Book); b == nil || b.Status != StatusCompleted {
			t.Fatal(b)
		}
	}

	s, err := post(ctx, c, cancel)
	requireSuccess(t, err)
	if b := s.Book(originalBook); b == nil || b.Status != StatusCompleted || b.Decision == nil || len(b.Decision.Recognitions) != 1 || b.Decision.Recognitions[0].Effect != "-70000" {
		t.Fatal(b)
	}
	waiting := func(b *BookResult) {
		t.Helper()
		if b == nil || b.Status != StatusWaiting || b.Hold == nil || b.Hold.Reason != "BACKFILL_PREDECESSOR_PENDING" || b.Decision != nil {
			t.Fatalf("expected predecessor wait, got %+v", b)
		}
	}
	waiting(s.Book(p.Book))
	// A stale worker, direct SQL and manual retry all see the same predecessor.
	changed, err := resumeDependency(ctx, c2, dependency{p.Entity, p.Book, cancel.Source, cancel.ID, 1})
	if err != nil || changed {
		t.Fatal(changed, err)
	}
	_, err = c.Exec(ctx, `INSERT INTO event_processing(entity,book,source,event_id,attempt,status,accounting_date,policy_version,operation_id)
 VALUES($1,$2,$3,$4,2,'COMPLETED','2026-12-16',1,'skip')`, p.Entity, p.Book, cancel.Source, cancel.ID)
	if err == nil || !strings.Contains(err.Error(), "backfill series order") {
		t.Fatal(err)
	}
	retry, err := Retry(ctx, c, p.Entity, p.Book, cancel.Source, cancel.ID, "retry-before-adjust", 0)
	requireSuccess(t, err)
	waiting(&retry.Result)
	n, err := ResumeDependencies(ctx, c2)
	requireSuccess(t, err)
	if n < 1 || n > 2 {
		t.Fatal("first release sweep", n)
	}
	n, err = ResumeDependencies(ctx, c2)
	requireSuccess(t, err)
	if n < 1 || n > 2 {
		t.Fatal("finalization sweep", n)
	}
	sweep(0)
	for _, book := range []string{originalBook, p.Book} {
		h, err := Series(ctx, c, p.Entity, book, origin.Source, origin.ID, "service_revenue")
		requireSuccess(t, err)
		if len(h) != 4 || h[1].EventID != adjustment.ID || h[1].Effect != "-20000" || h[2].EventID != liveAdjustment.ID || h[2].Effect != "-10000" || h[3].EventID != cancel.ID || h[3].Effect != "-70000" || h[3].Balance != "0" {
			t.Fatal(book, h)
		}
	}
}

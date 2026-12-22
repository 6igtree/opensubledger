package accounting

import (
	"errors"
	"testing"
	"time"
)

func TestExplicitFirstPeriod(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := policy(t)
	p.FirstPeriod = "2026-13"
	if p.Validate() == nil {
		t.Fatal("invalid month")
	}
	p.FirstPeriod = "2025-12"
	if Apply(ctx, c, p) == nil {
		t.Fatal("no policy at opening")
	}
	p.FirstPeriod = "2027-01"
	requireSuccess(t, Apply(ctx, c, p))
	p.Version, p.EffectiveFrom = 2, "2027-02-01"
	p.FirstPeriod = "2027-02"
	if Apply(ctx, c, p) == nil {
		t.Fatal("moved first period")
	}
	p.FirstPeriod = "2027-01"
	requireSuccess(t, Apply(ctx, c, p))
	for _, m := range []string{"2026-12", "2027-02"} {
		if err := closeForTest(ctx, c, p.Entity, p.Book, m); !errors.Is(err, ErrPeriodOrder) {
			t.Fatal(m, err)
		}
	}
	e := event(t, "consulting")
	s, err := post(ctx, c, e)
	requireSuccess(t, err)
	if b := only(t, s); b.Status != StatusHeld || b.Hold.Reason != HoldClosedPeriod {
		t.Fatal(b)
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2027-01"); !errors.Is(err, ErrUnresolved) {
		t.Fatal(err)
	}
	dismissAttempt(t, ctx, c, p, e.Source, e.ID, 1)
	requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2027-01"))
	review, err := LoadReview(ctx, c, "test-2027-01")
	if err != nil || review.Summary.FirstPeriod != p.FirstPeriod || review.Summary.Decisions != 0 {
		t.Fatal(review, err)
	}
	requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2027-02"))
	prior, err := MonthEnd(ctx, c, p.Entity, p.Book, "2026-12")
	if err != nil || prior.Closed {
		t.Fatal(prior, err)
	}
}

func TestCloseDeadline(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := policy(t)
	requireSuccess(t, Apply(ctx, c, p))
	r := Request{p.Entity, p.Book, "2026-12", "elapsed"}
	deadline := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	_, err := r.PrepareUntil(ctx, c, deadline)
	requireSuccess(t, err)
	_, err = r.Prepare(ctx, c2)
	requireSuccess(t, err)
	v, err := LoadReview(ctx, c, r.RunID)
	if err != nil || v.Decision != "EXPIRED" || !v.ExpiresAt.Equal(deadline) {
		t.Fatal(v, err)
	}
	if _, err = approve(ctx, c, r.RunID, true); !errors.Is(err, ErrDecided) {
		t.Fatal(err)
	}
	if n, err := RecoverExpiredCloses(ctx, c); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if outcome, err := Confirm(ctx, c2, r.RunID); err != nil || outcome != "EXPIRED" {
		t.Fatal(outcome, err)
	}
	r.RunID = "fresh"
	_, err = r.Prepare(ctx, c)
	requireSuccess(t, err)
	if n, err := RecoverExpiredCloses(ctx, c); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if outcome, err := Confirm(ctx, c, r.RunID); err != nil || outcome != "PENDING" {
		t.Fatal(outcome, err)
	}
}

func TestRecoverTimedOutDecision(t *testing.T) {
	for _, want := range []string{"CLOSED", "STALE", "REJECTED"} {
		t.Run(want, func(t *testing.T) {
			ctx, c, c2 := testDB(t)
			p := policy(t)
			requireSuccess(t, Apply(ctx, c, p))
			r := Request{p.Entity, p.Book, "2026-12", "timeout"}
			_, err := r.Prepare(ctx, c)
			requireSuccess(t, err)
			_, err = approve(ctx, c, r.RunID, want != "REJECTED")
			requireSuccess(t, err)
			if want == "STALE" {
				_, err = post(ctx, c, event(t, "delivery"))
				requireSuccess(t, err)
			}
			// Advance the isolated fixture past its deadline without a seven-day sleep.
			requireSuccess(t, asOwner(ctx, c, `ALTER TABLE close_reviews DISABLE TRIGGER USER;
 UPDATE close_reviews SET expires_at=clock_timestamp()-interval '1 second';
 ALTER TABLE close_reviews ENABLE TRIGGER USER`))
			done := make(chan error, 2)
			for _, db := range []DB{c, c2} {
				go func() { _, err := RecoverExpiredCloses(ctx, db); done <- err }()
			}
			requireSuccess(t, <-done)
			requireSuccess(t, <-done)
			v, err := LoadReview(ctx, c, r.RunID)
			if err != nil || v.Decision != want || v.RecordedAt == nil {
				t.Fatal(v, err)
			}
			m, err := MonthEnd(ctx, c, p.Entity, p.Book, r.Month)
			if err != nil || m.Closed != (want == "CLOSED") {
				t.Fatal(m, err)
			}
			if n, err := RecoverExpiredCloses(ctx, c); err != nil || n != 0 {
				t.Fatal(n, err)
			}
		})
	}
}

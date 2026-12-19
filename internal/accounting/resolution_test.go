package accounting

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
)

func dismissAttempt(t *testing.T, ctx context.Context, c *pgx.Conn, p Policy, source, id string, n int) {
	t.Helper()
	_, err := Resolve(ctx, connectAs(t, ctx, c, RoleApprover), p.Entity, p.Book, source, id, n, "dismiss-"+id, "", 0, "reviewer", "verified invalid or redundant input")
	if err != nil {
		t.Fatal(err)
	}
}

func TestLateResolution(t *testing.T) {
	ctx, c, _ := testDB(t)
	a := connectAs(t, ctx, c, RoleApprover)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := policy(t)
	p.DateBasis = "source_period_end"
	must(Apply(ctx, c, p))
	must(closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
	before, err := MonthEnd(ctx, c, p.Entity, p.Book, "2026-12")
	must(err)
	p.Version, p.EffectiveFrom = 2, "2027-01-01"
	must(Apply(ctx, c, p))
	e := event(t, "consulting")
	e.OccurredAt = "2027-01-03T12:00:00+09:00"
	e.SourcePeriod = &Interval{"2026-12-01T00:00:00+09:00", "2027-01-01T00:00:00+09:00"}
	s, err := post(ctx, c, e)
	must(err)
	if b := only(t, s); b.AccountingDate != "2026-12-31" || b.Status != StatusHeld {
		t.Fatal(b)
	}
	approve := func(db DB, date string, v int) error {
		_, err := Resolve(ctx, db, p.Entity, p.Book, e.Source, e.ID, 1, "late", date, v, "alice", "received after close")
		return err
	}
	if approve(c, "2027-01-10", 2) == nil || approve(a, "2026-12-31", 1) == nil || approve(a, "2027-01-10", 1) == nil {
		t.Fatal("invalid approval")
	}
	_, err = Resolve(ctx, a, p.Entity, p.Book, e.Source, e.ID, 1, "old", "2027-01-05", 2, "alice", "first date")
	must(err)
	must(approve(a, "2027-01-10", 2))
	if _, err = Retry(ctx, c, p.Entity, p.Book, e.Source, e.ID, "old", 2); !errors.Is(err, ErrNotRetryable) {
		t.Fatal("obsolete approval", err)
	}
	must(approve(a, "2027-01-10", 2))
	if err = closeForTest(ctx, c, p.Entity, p.Book, "2027-01"); !errors.Is(err, ErrUnresolved) {
		t.Fatal(err)
	}
	pending, err := Unresolved(ctx, c, p.Entity, p.Book, "2027-01")
	must(err)
	if len(pending) != 1 {
		t.Fatal(pending)
	}
	for i := range 2 {
		r, err := Retry(ctx, c, p.Entity, p.Book, e.Source, e.ID, "late", 2)
		must(err)
		if r.Replayed != (i == 1) || r.Result.Decision == nil || r.Result.Decision.AccountingDate != "2027-01-10" || r.Result.Decision.DateBasis != "approved" || r.Result.Earlier[0].AccountingDate != "2026-12-31" {
			t.Fatal(r)
		}
	}
	_, err = Replay(ctx, c, p.Entity, p.Book, e.Source, e.ID)
	must(err)
	s, err = Lookup(ctx, c, p.Entity, e.Source, e.ID)
	must(err)
	if len(only(t, s).Resolutions) != 2 || !reflect.DeepEqual(s.Event, e) {
		t.Fatal(s)
	}
	pending, err = Unresolved(ctx, c, p.Entity, p.Book, "2027-01")
	must(err)
	if len(pending) != 0 {
		t.Fatal(pending)
	}
	must(closeForTest(ctx, c, p.Entity, p.Book, "2027-01"))
	after, err := MonthEnd(ctx, c, p.Entity, p.Book, "2026-12")
	must(err)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("snapshot changed")
	}
}

package accounting

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
)

func dismissTestConflict(t *testing.T, ctx context.Context, c *pgx.Conn, e Event) {
	t.Helper()
	list, err := Quarantine(ctx, c, e.Entity, "primary", "2027-02")
	if err != nil || len(list) != 1 {
		t.Fatal(list, err)
	}
	a := connectAs(t, ctx, c, RoleApprover)
	if _, err = DismissConflict(ctx, a, e.Entity, e.Source, e.ID, list[0].Digest, "tester", "verified original"); err != nil {
		t.Fatal(err)
	}
}

func TestQuarantine(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := policy(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(Apply(ctx, c, p))
	e := event(t, "delivery")
	original, err := post(ctx, c, e)
	must(err)
	r := Request{p.Entity, p.Book, "2026-12", "review"}
	_, err = r.Prepare(ctx, c)
	must(err)
	_, err = approve(ctx, c, r.RunID, true)
	must(err)
	changed := e
	changed.OccurredAt = "2027-02-01T00:00:00Z"
	next := event(t, "consulting")
	errs := make(chan error, 2)
	for _, conn := range []*pgx.Conn{c, c2} {
		go func() { _, err := postAll(ctx, conn, next, changed); errs <- err }()
	}
	for range 2 {
		if err := <-errs; !errors.Is(err, ErrConflictingEvent) {
			t.Fatal(err)
		}
	}
	// The conflict rejects only the event that has it.
	if s, err := Lookup(ctx, c, next.Entity, next.Source, next.ID); err != nil || s.Books[0].Attempt != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	got, err := post(ctx, c, e)
	must(err)
	if !reflect.DeepEqual(got, original) {
		t.Fatal("original changed")
	}
	earlier, err := Quarantine(ctx, c, p.Entity, p.Book, "2026-11")
	must(err)
	if len(earlier) != 0 {
		t.Fatal(earlier)
	}
	list, err := Quarantine(ctx, c, p.Entity, p.Book, r.Month)
	must(err)
	if len(list) != 1 || !reflect.DeepEqual(list[0].Original, e) || !reflect.DeepEqual(list[0].Incoming, changed) || list[0].Digest == list[0].OriginalDigest {
		t.Fatal(list)
	}
	if got, err := Confirm(ctx, c, r.RunID); err != nil || got != "STALE" {
		t.Fatal(got, err)
	}
	r.RunID = "blocked"
	if _, err := r.Prepare(ctx, c); !errors.Is(err, ErrQuarantine) {
		t.Fatal(err)
	}
	digest := list[0].Digest
	a := connectAs(t, ctx, c, RoleApprover)
	dismiss := func(conn *pgx.Conn, key, reason string) error {
		_, err := DismissConflict(ctx, conn, e.Entity, e.Source, e.ID, key, "tester", reason)
		return err
	}
	if dismiss(c, digest, "ok") == nil || dismiss(a, "wrong", "ok") == nil || dismiss(a, digest, " ") == nil {
		t.Fatal("unauthorized dismissal")
	}
	must(dismiss(a, digest, "ok"))
	must(dismiss(a, digest, "ok"))
	if dismiss(a, digest, "changed") == nil {
		t.Fatal("changed history")
	}
	if _, err := post(ctx, c, changed); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal(err)
	}
	list, err = Quarantine(ctx, c, p.Entity, p.Book, r.Month)
	must(err)
	if len(list) != 1 || list[0].Reason != "ok" || list[0].DecidedAt == nil {
		t.Fatal(list)
	}
	must(closeForTest(ctx, c, p.Entity, p.Book, r.Month))
}

func TestQuarantineScopeAndHistory(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := policy(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(Apply(ctx, c, p))
	p.Book, p.Timezone = "utc", "UTC"
	must(Apply(ctx, c, p))
	e := event(t, "delivery")
	e.OccurredAt = "2026-12-31T16:00:00Z"
	_, err := post(ctx, c, e)
	must(err)
	r := Request{p.Entity, p.Book, "2026-12", "original-review"}
	_, err = r.Prepare(ctx, c)
	must(err)
	_, err = approve(ctx, c, r.RunID, true)
	must(err)
	x, y := e, e
	x.Amounts = amounts("fare", "21000", "cost", "15000")
	y.Amounts = amounts("fare", "22000", "cost", "15000")
	if _, err = postAll(ctx, c, x, y); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(x, "", "  ")
	must(err)
	outcomes, err := SubmitJSON(ctx, c, raw)
	must(err)
	if r := outcomes[0].Rejected; r == nil || r.Reason != RejectedConflict {
		t.Fatalf("%+v", outcomes[0])
	}
	tokyo, err := Quarantine(ctx, c, p.Entity, "primary", "2026-12")
	must(err)
	if len(tokyo) != 0 {
		t.Fatal(tokyo)
	}
	utc, err := Quarantine(ctx, c, p.Entity, "utc", "2026-12")
	must(err)
	if len(utc) != 2 {
		t.Fatal(utc)
	}
	a := connectAs(t, ctx, c, RoleApprover)
	for i, q := range utc {
		if i == 1 {
			// Resolving one variant leaves the other blocking all affected books.
			if err := closeForTest(ctx, c, p.Entity, "primary", "2027-01"); !errors.Is(err, ErrQuarantine) {
				t.Fatal(err)
			}
		}
		_, err = DismissConflict(ctx, a, e.Entity, e.Source, e.ID, q.Digest, "reviewer", "verified original")
		must(err)
	}
	// Even a resolved conflict changes the evidence after the first approval.
	if result, err := Confirm(ctx, c, r.RunID); err != nil || result != "STALE" {
		t.Fatal(result, err)
	}
	must(closeForTest(ctx, c, p.Entity, "utc", "2026-12"))
	must(closeForTest(ctx, c, p.Entity, "primary", "2027-01"))
}

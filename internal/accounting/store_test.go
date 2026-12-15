package accounting

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func testDB(t *testing.T) (context.Context, *pgx.Conn, *pgx.Conn) {
	t.Helper()
	url := os.Getenv("OPENSUBLEDGER_TEST_URL")
	if url == "" {
		t.Skip("set OPENSUBLEDGER_TEST_URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	name := fmt.Sprintf("core_test_%d", time.Now().UnixNano())
	connect := func() *pgx.Conn {
		c, err := pgx.Connect(ctx, url)
		must(err)
		_, err = c.Exec(ctx, "SET search_path TO "+name)
		must(err)
		return c
	}
	c := connect()
	t.Cleanup(func() { c.Close(ctx) })
	_, err := c.Exec(ctx, "CREATE SCHEMA "+name)
	must(err)
	t.Cleanup(func() { c.Exec(context.Background(), "DROP SCHEMA "+name+" CASCADE") })
	must(Init(ctx, c))
	must(Init(ctx, c))
	c2 := connect()
	t.Cleanup(func() { c2.Close(ctx) })
	return ctx, c, c2
}

func TestBook(t *testing.T) {
	ctx, c, c2 := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := policy(t)
	must(Apply(ctx, c, p))
	must(Apply(ctx, c, p))
	changed := policy(t)
	changed.Accounts[0].Name = "changed"
	if Apply(ctx, c, changed) == nil {
		t.Fatal("mutated policy")
	}
	e := event(t, "delivery")
	errs := make(chan error, 2)
	for _, db := range []*pgx.Conn{c, c2} {
		go func() { _, err := post(ctx, db, e); errs <- err }()
	}
	for range 2 {
		must(<-errs)
	}
	want, err := policy(t).Evaluate(e)
	must(err)
	check := func(s Submission, err error) {
		t.Helper()
		must(err)
		b := only(t, s)
		if b.Status != StatusCompleted || !reflect.DeepEqual(*b.Decision, want) || !reflect.DeepEqual(s.Event, e) {
			t.Fatal(b, want)
		}
	}
	check(Lookup(ctx, c, e.Entity, e.Source, e.ID))
	// Another notice of the same delivery is held, not recognized twice.
	duplicate := e
	duplicate.ID = "another"
	held, err := post(ctx, c, duplicate)
	must(err)
	if b := only(t, held); b.Status != StatusHeld || b.Hold.Reason != HoldCoverageConflict || len(b.Hold.Conflicts) != 2 || b.Hold.Conflicts[0].EventID != "e1" {
		t.Fatal(b)
	}
	changedEvent := e
	changedEvent.Coverage = &Coverage{Items: []string{"another"}}
	if _, err := post(ctx, c, changedEvent); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal("event conflict", err)
	}
	for _, q := range []string{
		"UPDATE journal_lines SET amount=1",
		"DELETE FROM accounting_events",
		"DELETE FROM accounting_policies",
		"TRUNCATE journal_lines CASCADE",
		"UPDATE accounting_decisions SET reason='x'",
		// A posted entry cannot gain lines, even balanced ones, in a later transaction.
		`INSERT INTO journal_lines SELECT entry_id,9,entity,book,account,side,amount,field,party,item,dimensions FROM journal_lines LIMIT 1`,
	} {
		if _, err := c.Exec(ctx, q); err == nil {
			t.Fatal(q)
		}
	}
	p.Version = 2
	p.EffectiveFrom = "2026-11-01"
	if Apply(ctx, c, p) == nil {
		t.Fatal("retroactive version")
	}
	p.EffectiveFrom = "2027-01-01"
	p.Rules[0].Postings[1].Account = "commission"
	must(Apply(ctx, c, p))
	p.Timezone = "UTC"
	p.Version, p.EffectiveFrom = 3, "2027-02-01"
	if Apply(ctx, c, p) == nil {
		t.Fatal("changed book timezone")
	}
	p.Timezone = "Asia/Tokyo"
	must(closeForTest(ctx, c, "demo", "primary", "2026-12"))
	check(post(ctx, c, e))
	if _, err := Replay(ctx, c, e.Entity, "primary", e.Source, e.ID); err != nil {
		t.Fatal(err)
	}
	late, err := post(ctx, c, event(t, "consulting"))
	must(err)
	if b := only(t, late); b.Status != StatusHeld || b.Hold.Reason != HoldClosedPeriod || b.Hold.ClosedThrough != "2026-12" || b.Decision != nil {
		t.Fatal("posted to closed month", b)
	}
	e.ID = "next"
	e.OccurredAt = "2027-01-10T10:00:00+09:00"
	e.Coverage = &Coverage{Items: []string{"delivery:456"}}
	got, err := post(ctx, c, e)
	must(err)
	if d := only(t, got).Decision; d.PolicyVersion != 2 || d.Recognitions[0].Lines[1].Account != "commission" {
		t.Fatal(got)
	}
	// A second book of the entity decides the same facts independently.
	p.Book, p.Version, p.EffectiveFrom = "second", 1, "2026-01-01"
	must(Apply(ctx, c, p))
	e.ID = "both"
	e.Coverage = &Coverage{Items: []string{"delivery:789"}}
	got, err = post(ctx, c, e)
	must(err)
	if len(got.Books) != 2 || got.Book("primary").Decision == nil || got.Book("second").Decision == nil {
		t.Fatal(got)
	}
}

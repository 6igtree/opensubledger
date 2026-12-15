package accounting

import (
	"context"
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
	p.Accounts[0].Name = "changed"
	if Apply(ctx, c, p) == nil {
		t.Fatal("mutated policy")
	}
	e := event(t, "delivery")

	errors := make(chan error, 2)
	for _, db := range []*pgx.Conn{c, c2} {
		go func() { _, err := Post(ctx, db, e); errors <- err }()
	}
	for range 2 {
		must(<-errors)
	}
	want, err := policy(t).Evaluate(e)
	must(err)
	check := func(r Result, err error) {
		t.Helper()
		must(err)
		if !reflect.DeepEqual(r, want) {
			t.Fatal(r, want)
		}
	}
	check(Lookup(ctx, c, e))
	conflict := e
	conflict.ID = "another"
	if _, err := Post(ctx, c, conflict); err == nil {
		t.Fatal("duplicate recognition")
	}
	if _, err := Lookup(ctx, c, conflict); err == nil {
		t.Fatal("failed post left an event")
	}
	conflict = e
	conflict.Subject = "another"
	if _, err := Post(ctx, c, conflict); err == nil {
		t.Fatal("event conflict")
	}
	for _, q := range []string{
		"UPDATE journal_entries SET purpose='other'",
		"DELETE FROM accounting_events",
		"DELETE FROM accounting_policies",
		`INSERT INTO journal_entries VALUES('demo','primary','dispatch','e1','delivery:123','other','r',4,'[{"account":"ar","side":"debit","yen":2},{"account":"ap","side":"credit","yen":1}]')`,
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
	must(closeForTest(ctx, c, "demo", "primary", "2026-12"))
	check(Post(ctx, c, e))
	check(Replay(ctx, c, e))
	if got, err := Post(ctx, c, event(t, "consulting")); err != nil || got.Action != ActionHeld || len(got.Entries) != 0 {
		t.Fatal("posted to closed month")
	}
	e.ID = "next"
	e.Date = "2027-01-10"
	e.Subject = "delivery:456"
	got, err := Post(ctx, c, e)
	must(err)
	if got.Version != 2 || got.Entries[0].Postings[1].Account != "commission" {
		t.Fatal(got)
	}
	p.Book = "second"
	must(Apply(ctx, c, p))
	e.Book = "second"
	_, err = Post(ctx, c, e)
	must(err)
}

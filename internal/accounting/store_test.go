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
	admin, err := pgx.Connect(ctx, url)
	must(err)
	t.Cleanup(func() { admin.Close(context.Background()) })
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+name+"; SET search_path TO "+name)
	must(err)
	t.Cleanup(func() { admin.Exec(context.Background(), "DROP SCHEMA "+name+" CASCADE") })
	must(Init(ctx, admin))
	must(Init(ctx, admin))
	c, c2 := connectAs(t, ctx, admin, RoleApp), connectAs(t, ctx, admin, RoleApp)
	return ctx, c, c2
}

// connectAs opens a connection to the schema of base that acts as role.
// The test server's login is a superuser, so SET ROLE stands in for the
// role's own login; RESET ROLE gives the owner's powers back to tests that
// simulate a bypass.
func connectAs(t *testing.T, ctx context.Context, base *pgx.Conn, role string) *pgx.Conn {
	t.Helper()
	var path string
	if err := base.QueryRow(ctx, "SELECT current_setting('search_path')").Scan(&path); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, os.Getenv("OPENSUBLEDGER_TEST_URL"))
	if err == nil {
		_, err = c.Exec(ctx, "SET search_path TO "+path+"; SET ROLE "+role)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	return c
}

// factSQL inserts a minimal fact for tests that write with SQL. The
// database derives type, time and transaction from the payload and the
// digest from the raw bytes.
func factSQL(entity, source, id, typ, at string) string {
	return fmt.Sprintf(`INSERT INTO accounting_events(entity,source,event_id,payload,raw) VALUES('%[1]s','%[2]s','%[3]s',
 jsonb_build_object('schema','opensubledger.accounting-event.v1','entity','%[1]s','source','%[2]s','id','%[3]s','type','%[4]s','occurred_at','%[5]s'),'')`,
		entity, source, id, typ, at)
}

// asOwner runs SQL with the test login's own powers.
func asOwner(ctx context.Context, c *pgx.Conn, sql string, args ...any) error {
	if _, err := c.Exec(ctx, "RESET ROLE"); err != nil {
		return err
	}
	_, err := c.Exec(ctx, sql, args...)
	if _, e := c.Exec(ctx, "SET ROLE "+RoleApp); err == nil {
		err = e
	}
	return err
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
	dismissTestConflict(t, ctx, c, e)
	dismissAttempt(t, ctx, c, p, duplicate.Source, duplicate.ID, 1)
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

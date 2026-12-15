package accounting

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"testing"
)

func closeForTest(ctx context.Context, c *pgx.Conn, entity, book, month string) error {
	r := Request{entity, book, month, "test-" + month}
	closed, err := r.Prepare(ctx, c)
	if err != nil || closed {
		return err
	}
	result, err := r.Decide(ctx, c, "tester", true)
	if err == nil && result != "CLOSED" {
		return errors.New(result)
	}
	return err
}
func TestApproval(t *testing.T) {
	ctx, c, c2 := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := paymentPolicy(t)
	must(Apply(ctx, c, p))
	events := paymentExample(t, "service")
	_, err := Post(ctx, c, events[0])
	must(err)
	r := Request{p.Entity, p.Book, "2026-12", "first"}
	check := func(want string, approve bool) {
		t.Helper()
		got, err := r.Decide(ctx, c, "tester", approve)
		must(err)
		if got != want {
			t.Fatalf("got %s want %s", got, want)
		}
	}
	_, err = r.Prepare(ctx, c)
	must(err)
	_, err = Post(ctx, c2, events[1])
	must(err)
	_, err = r.Prepare(ctx, c)
	must(err)
	check("STALE", true)
	r.RunID = "second"
	_, err = r.Prepare(ctx, c)
	must(err)
	check("REJECTED", false)
	check("REJECTED", true)
	report, err := MonthEnd(ctx, c, p.Entity, p.Book, r.Month)
	must(err)
	if report.Closed {
		t.Fatal("closed before approval")
	}
	r.RunID = "third"
	_, err = r.Prepare(ctx, c)
	must(err)
	check("CLOSED", true)
	check("CLOSED", true)
	report, err = MonthEnd(ctx, c, p.Entity, p.Book, r.Month)
	must(err)
	if !report.Closed || len(report.Items) != 1 {
		t.Fatal(report)
	}
}
func TestMissingJournal(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := paymentPolicy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	_, err := c.Exec(ctx, `INSERT INTO accounting_events(entity,book,source,event_id,subject,accounting_date,version,payload) VALUES('services','primary','product','missing','s','2026-12-15',1,'{}')`)
	if err != nil {
		t.Fatal(err)
	}
	r := Request{p.Entity, p.Book, "2026-12", "test"}
	if _, err = r.Prepare(ctx, c); !errors.Is(err, ErrReconcile) {
		t.Fatal(err)
	}
}

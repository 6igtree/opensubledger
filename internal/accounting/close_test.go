package accounting

import (
	"context"
	"errors"
	"testing"
)

func closeForTest(ctx context.Context, c DB, entity, book, month string) error {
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
	_, err := post(ctx, c, events[0])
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
	_, err = post(ctx, c2, events[1])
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
	if !report.Closed || len(report.Items) != 1 || report.Items[0].Remaining != "10000" {
		t.Fatal(report)
	}
}

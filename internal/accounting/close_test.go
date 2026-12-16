package accounting

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// closeForTest prepares, approves as osl_approver and confirms as osl_app.
func closeForTest(ctx context.Context, c *pgx.Conn, entity, book, month string) error {
	r := Request{entity, book, month, "test-" + month}
	closed, err := r.Prepare(ctx, c)
	if err != nil || closed {
		return err
	}
	if _, err = approve(ctx, c, r.RunID, true); err != nil {
		return err
	}
	result, err := Confirm(ctx, c, r.RunID)
	if err == nil && result != "CLOSED" {
		return errors.New(result)
	}
	return err
}

// approve decides the stored review of the run as osl_approver.
func approve(ctx context.Context, c *pgx.Conn, runID string, yes bool) (string, error) {
	var path string
	if err := c.QueryRow(ctx, "SELECT current_setting('search_path')").Scan(&path); err != nil {
		return "", err
	}
	a, err := pgx.Connect(ctx, os.Getenv("OPENSUBLEDGER_TEST_URL"))
	if err != nil {
		return "", err
	}
	defer a.Close(ctx)
	if _, err = a.Exec(ctx, "SET search_path TO "+path+"; SET ROLE "+RoleApprover); err != nil {
		return "", err
	}
	v, err := LoadReview(ctx, a, runID)
	if err != nil {
		return "", err
	}
	return Decide(ctx, a, runID, v.Summary.Digest, "tester", yes)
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
	decide := func(want string, yes bool) {
		t.Helper()
		got, err := approve(ctx, c, r.RunID, yes)
		must(err)
		if got != want {
			t.Fatalf("got %s want %s", got, want)
		}
	}
	confirm := func(want string) {
		t.Helper()
		got, err := Confirm(ctx, c, r.RunID)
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
	decide("APPROVED", true)
	confirm("STALE")
	confirm("STALE")
	r.RunID = "second"
	_, err = r.Prepare(ctx, c)
	must(err)
	decide("REJECTED", false)
	decide("REJECTED", false)
	if _, err := approve(ctx, c, r.RunID, true); !errors.Is(err, ErrDecided) {
		t.Fatal("changed a decision", err)
	}
	confirm("REJECTED")
	report, err := MonthEnd(ctx, c, p.Entity, p.Book, r.Month)
	must(err)
	if report.Closed {
		t.Fatal("closed before approval")
	}
	r.RunID = "third"
	_, err = r.Prepare(ctx, c)
	must(err)
	confirm("PENDING")
	decide("APPROVED", true)
	confirm("CLOSED")
	confirm("CLOSED")
	report, err = MonthEnd(ctx, c, p.Entity, p.Book, r.Month)
	must(err)
	if !report.Closed || len(report.Items) != 1 || report.Items[0].Remaining != "10000" {
		t.Fatal(report)
	}
	review, err := LoadReview(ctx, c, r.RunID)
	must(err)
	if review.Decision != "CLOSED" || review.Reviewer != "tester" || review.DecidedBy == "" || review.Summary.Digest == "" {
		t.Fatalf("%+v", review)
	}
}

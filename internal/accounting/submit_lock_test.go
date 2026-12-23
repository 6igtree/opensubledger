package accounting

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// submitOpen registers events and leaves the transaction open, as an intake
// looks to others just before it commits.
func submitOpen(t *testing.T, ctx context.Context, c *pgx.Conn, events ...Event) pgx.Tx {
	t.Helper()
	raws := make([]json.RawMessage, len(events))
	for i, e := range events {
		var err error
		raws[i], err = json.Marshal(e)
		requireSuccess(t, err)
	}
	b, err := decodeBatch(raws)
	requireSuccess(t, err)
	tx, err := c.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	requireSuccess(t, err)
	_, quarantined, err := b.submit(ctx, tx)
	if err != nil || quarantined {
		t.Fatal(quarantined, err)
	}
	return tx
}

// waitForLock returns once the session waits for a lock. The application
// role cannot see the state of other sessions.
func waitForLock(t *testing.T, ctx context.Context, c *pgx.Conn, pid uint32) {
	t.Helper()
	if _, err := c.Exec(ctx, "RESET ROLE"); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		var waiting bool
		if err := c.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE pid=$1 AND wait_event_type='Lock')", pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("session never waited for the entity lock")
}

// An event resent while its first registration is open waits for it and then
// sees its outcome: the stored result, or nothing after a rollback.
func TestResendWaitsForOpenSubmit(t *testing.T) {
	for _, commit := range []bool{true, false} {
		ctx, c, c2 := testDB(t)
		requireSuccess(t, Apply(ctx, c, policy(t)))
		watch, pid := connectAs(t, ctx, c, RoleApp), c2.PgConn().PID()
		e := event(t, "delivery")
		first := submitOpen(t, ctx, c, e)
		done := make(chan error, 1)
		go func() { _, err := post(ctx, c2, e); done <- err }()
		waitForLock(t, ctx, watch, pid)
		if commit {
			requireSuccess(t, first.Commit(ctx))
		} else {
			requireSuccess(t, first.Rollback(ctx))
		}
		requireSuccess(t, <-done)
		assertCounts(t, ctx, c, 1, 2)
	}
}

// A close prepared while a registration is open waits for it and includes
// its journals.
func TestCloseWaitsForOpenSubmit(t *testing.T) {
	ctx, c, c2 := testDB(t)
	requireSuccess(t, Apply(ctx, c, policy(t)))
	watch, pid := connectAs(t, ctx, c, RoleApp), c2.PgConn().PID()
	_, err := post(ctx, c, event(t, "delivery"))
	requireSuccess(t, err)
	open := submitOpen(t, ctx, c, event(t, "consulting"))
	r := Request{"demo", "primary", "2026-12", "waits"}
	done := make(chan error, 1)
	go func() { _, err := r.Prepare(ctx, c2); done <- err }()
	waitForLock(t, ctx, watch, pid)
	requireSuccess(t, open.Commit(ctx))
	requireSuccess(t, <-done)
	_, err = approve(ctx, c, r.RunID, true)
	requireSuccess(t, err)
	// The digest covers the late commit: nothing changed since the review.
	if got, err := Confirm(ctx, c, r.RunID); err != nil || got != "CLOSED" {
		t.Fatal(got, err)
	}
	report, err := MonthEnd(ctx, c, r.Entity, r.Book, r.Month)
	requireSuccess(t, err)
	for _, b := range report.Balances {
		if b.Account == "ar" && b.Net != "95000" {
			t.Fatal("the close left out the open registration", b)
		}
	}
}

package accounting

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// callerDB adds a business table to the accounting schema, as an
// application that embeds the core would have next to it.
func callerDB(t *testing.T) (context.Context, *pgx.Conn, *pgx.Conn) {
	t.Helper()
	ctx, c, c2 := testDB(t)
	if err := asOwner(ctx, c, "CREATE TABLE deliveries(id text PRIMARY KEY, status text NOT NULL); GRANT SELECT, INSERT, UPDATE ON deliveries TO "+RoleApp); err != nil {
		t.Fatal(err)
	}
	if err := Apply(ctx, c, policy(t)); err != nil {
		t.Fatal(err)
	}
	return ctx, c, c2
}

func rawEvent(t *testing.T, e Event) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func counts(t *testing.T, ctx context.Context, c *pgx.Conn) (n struct{ Deliveries, Events, Journals, Conflicts int }) {
	t.Helper()
	if err := c.QueryRow(ctx, `SELECT (SELECT count(*) FROM deliveries),(SELECT count(*) FROM accounting_events),
 (SELECT count(*) FROM journal_entries),(SELECT count(*) FROM event_quarantine)`).Scan(&n.Deliveries, &n.Events, &n.Journals, &n.Conflicts); err != nil {
		t.Fatal(err)
	}
	return n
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

func TestSubmitInCallerTransaction(t *testing.T) {
	ctx, c, c2 := callerDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	raw := rawEvent(t, event(t, "delivery"))
	complete := func(tx pgx.Tx) []Submission {
		t.Helper()
		_, err := tx.Exec(ctx, "INSERT INTO deliveries VALUES('d1','completed')")
		must(err)
		s, err := SubmitTx(ctx, tx, raw)
		must(err)
		if s[0].Book("primary").Status != StatusCompleted {
			t.Fatalf("%+v", s)
		}
		return s
	}

	tx, err := c.Begin(ctx)
	must(err)
	complete(tx)
	if n := counts(t, ctx, c2); n.Events != 0 {
		t.Fatal("visible before the caller committed", n)
	}
	must(tx.Rollback(ctx))
	if n := counts(t, ctx, c); n.Deliveries+n.Events+n.Journals != 0 {
		t.Fatal("rollback left records", n)
	}

	tx, err = c.Begin(ctx)
	must(err)
	complete(tx)
	// A resend in the same transaction returns the stored outcome.
	_, err = SubmitTx(ctx, tx, raw)
	must(err)
	must(tx.Commit(ctx))
	if n := counts(t, ctx, c2); n.Deliveries != 1 || n.Events != 1 || n.Journals != 2 {
		t.Fatal("commit lost records", n)
	}
	_, err = Replay(ctx, c, "demo", "primary", "dispatch", "e1")
	must(err)
}

// The caller decides what to do about an error: its own changes survive it.
func TestSubmitErrorKeepsCallerTransaction(t *testing.T) {
	ctx, c, _ := callerDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	good, unhandled, stranger := event(t, "delivery"), event(t, "consulting"), event(t, "delivery")
	unhandled.Type, stranger.Entity = "nobody.handles", "stranger"
	tx, err := c.Begin(ctx)
	must(err)
	_, err = tx.Exec(ctx, "INSERT INTO deliveries VALUES('d1','completed')")
	must(err)
	for name, raws := range map[string][]json.RawMessage{
		"empty":          {},
		"invalid":        {[]byte(`{}`)},
		"unknown entity": {rawEvent(t, stranger)},
		// The first event of this batch succeeds before the second fails.
		"unhandled type": {rawEvent(t, good), rawEvent(t, unhandled)},
	} {
		if _, err := SubmitTx(ctx, tx, raws...); err == nil {
			t.Fatal("accepted", name)
		}
	}
	must(tx.Commit(ctx))
	if n := counts(t, ctx, c); n.Deliveries != 1 || n.Events != 0 || n.Journals != 0 {
		t.Fatal("a failed batch left records or undid the caller", n)
	}

	// A book that cannot decide is an outcome, not an error.
	failed := good
	failed.Amounts = amounts("cost", "15000")
	tx, err = c.Begin(ctx)
	must(err)
	s, err := SubmitTx(ctx, tx, rawEvent(t, failed))
	must(err)
	if s[0].Book("primary").Status != StatusFailed {
		t.Fatalf("%+v", s)
	}
	must(tx.Commit(ctx))
	if n := counts(t, ctx, c); n.Events != 1 || n.Journals != 0 {
		t.Fatal(n)
	}
}

func TestSubmitConflictInCallerTransaction(t *testing.T) {
	ctx, c, c2 := callerDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	original := event(t, "delivery")
	changed := original
	changed.Amounts = amounts("fare", "23000", "cost", "15000")
	other := event(t, "consulting")

	// The original is not committed, so rolling back leaves no conflict.
	// RecordConflicts must not register the resend in its place.
	tx, err := c.Begin(ctx)
	must(err)
	_, err = SubmitTx(ctx, tx, rawEvent(t, original))
	must(err)
	if _, err = SubmitTx(ctx, tx, rawEvent(t, changed)); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal(err)
	}
	must(tx.Rollback(ctx))
	if found, err := RecordConflicts(ctx, c, rawEvent(t, changed)); err != nil || found {
		t.Fatal(found, err)
	}
	if n := counts(t, ctx, c); n.Events+n.Conflicts != 0 {
		t.Fatal(n)
	}

	_, err = post(ctx, c, original)
	must(err)
	batch := []json.RawMessage{rawEvent(t, other), rawEvent(t, changed)}
	tx, err = c.Begin(ctx)
	must(err)
	if _, err = SubmitTx(ctx, tx, batch...); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal(err)
	}
	must(tx.Rollback(ctx))
	if n := counts(t, ctx, c); n.Conflicts != 0 {
		t.Fatal("quarantine survived the rollback", n)
	}
	for range 2 {
		if found, err := RecordConflicts(ctx, c2, batch...); err != nil || !found {
			t.Fatal(found, err)
		}
	}
	if n := counts(t, ctx, c); n.Events != 1 || n.Conflicts != 1 {
		t.Fatal("expected one conflict and no new event", n)
	}
	_, err = (Request{"demo", "primary", "2026-12", "blocked"}).Prepare(ctx, c)
	if !errors.Is(err, ErrQuarantine) {
		t.Fatal("the recorded conflict does not block the close", err)
	}

	// A caller that commits anyway keeps the record without a second call.
	changed.Amounts = amounts("fare", "24000", "cost", "15000")
	tx, err = c.Begin(ctx)
	must(err)
	_, err = tx.Exec(ctx, "INSERT INTO deliveries VALUES('d1','completed')")
	must(err)
	if _, err = SubmitTx(ctx, tx, rawEvent(t, other), rawEvent(t, changed)); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal(err)
	}
	must(tx.Commit(ctx))
	if n := counts(t, ctx, c); n.Deliveries != 1 || n.Events != 1 || n.Conflicts != 2 {
		t.Fatal(n)
	}
}

func TestSubmitNeedsReadCommittedCaller(t *testing.T) {
	ctx, c, _ := callerDB(t)
	raw := rawEvent(t, event(t, "delivery"))
	for _, level := range []pgx.TxIsoLevel{pgx.RepeatableRead, pgx.Serializable} {
		tx, err := c.BeginTx(ctx, pgx.TxOptions{IsoLevel: level})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = SubmitTx(ctx, tx, raw); !errors.Is(err, ErrIsolation) {
			t.Fatal(level, err)
		}
		if _, err = tx.Exec(ctx, "INSERT INTO deliveries VALUES($1,'completed')", string(level)); err != nil {
			t.Fatal("caller transaction no longer usable", err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := counts(t, ctx, c); n.Deliveries != 2 || n.Events != 0 {
		t.Fatal(n)
	}
}

// Two callers register the same event. The second waits for the first and
// then sees its outcome: the stored result, or nothing after a rollback.
func TestConcurrentCallerTransactions(t *testing.T) {
	for _, commit := range []bool{true, false} {
		ctx, c, c2 := callerDB(t)
		watch := connectAs(t, ctx, c, RoleApp)
		raw := rawEvent(t, event(t, "delivery"))
		first, err := c.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = SubmitTx(ctx, first, raw); err != nil {
			t.Fatal(err)
		}
		pid := c2.PgConn().PID()
		done := make(chan error, 1)
		go func() {
			done <- pgx.BeginFunc(ctx, c2, func(tx pgx.Tx) error { _, err := SubmitTx(ctx, tx, raw); return err })
		}()
		waitForLock(t, ctx, watch, pid)
		if commit {
			err = first.Commit(ctx)
		} else {
			err = first.Rollback(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err = <-done; err != nil {
			t.Fatal(err)
		}
		if n := counts(t, ctx, c); n.Events != 1 || n.Journals != 2 {
			t.Fatal("first committed:", commit, n)
		}
	}
}

// A close prepared while a caller's transaction is open waits for it and
// includes its journals.
func TestCloseWaitsForCallerTransaction(t *testing.T) {
	ctx, c, c2 := callerDB(t)
	watch := connectAs(t, ctx, c, RoleApp)
	if _, err := post(ctx, c, event(t, "delivery")); err != nil {
		t.Fatal(err)
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = SubmitTx(ctx, tx, rawEvent(t, event(t, "consulting"))); err != nil {
		t.Fatal(err)
	}
	pid := c2.PgConn().PID()
	r := Request{"demo", "primary", "2026-12", "waits"}
	done := make(chan error, 1)
	go func() { _, err := r.Prepare(ctx, c2); done <- err }()
	waitForLock(t, ctx, watch, pid)
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if _, err = approve(ctx, c, r.RunID, true); err != nil {
		t.Fatal(err)
	}
	// The digest covers the late commit: nothing changed since the review.
	if got, err := Confirm(ctx, c, r.RunID); err != nil || got != "CLOSED" {
		t.Fatal(got, err)
	}
	var total int64
	if err = c.QueryRow(ctx, "SELECT sum(amount) FROM journal_lines WHERE side='debit'").Scan(&total); err != nil || total != 110000 {
		t.Fatal(total, err)
	}
}

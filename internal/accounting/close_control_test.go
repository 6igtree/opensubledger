package accounting

import (
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// osl_app records decisions but cannot write, change or bypass the close,
// and only the approver role can approve (ADR 0007).
func TestCloseControl(t *testing.T) {
	ctx, c, _ := testDB(t)
	approver := connectAs(t, ctx, c, RoleApprover)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	denied := func(db *pgx.Conn, sql string) {
		t.Helper()
		_, err := db.Exec(ctx, sql)
		if pg, ok := errors.AsType[*pgconn.PgError](err); !ok || pg.Code != "42501" {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	p := paymentPolicy(t)
	must(Apply(ctx, c, p))
	service := paymentExample(t, "service")
	_, err := post(ctx, c, service[0])
	must(err)
	for _, sql := range []string{
		"INSERT INTO accounting_closes(entity,book,period,closed_by) VALUES('services','primary','2026-12-01','app')",
		"INSERT INTO accounting_snapshots VALUES('services','primary','2026-12-01','{}','',1)",
		"INSERT INTO close_reviews(run_id,entity,book,period,summary,digest,requested_by) VALUES('x','services','primary','2026-12-01','{}','d','app')",
		"INSERT INTO close_approvals(run_id,digest,approve,reviewer,decided_by) VALUES('x','d',true,'app','app')",
		"INSERT INTO close_results(run_id,outcome) VALUES('x','CLOSED')",
		"UPDATE journal_lines SET amount=amount",
		"DELETE FROM accounting_events",
		"TRUNCATE journal_lines",
		"ALTER TABLE journal_lines DISABLE TRIGGER ALL",
		"CREATE TABLE accounting_shadow(x int)",
		"SET session_replication_role = replica",
		"SELECT osl_decide_close('x','d',true,'app')",
	} {
		denied(c, sql)
	}
	for _, sql := range []string{
		"INSERT INTO close_approvals(run_id,digest,approve,reviewer,decided_by) VALUES('x','d',true,'a','a')",
		"INSERT INTO journal_entries(entity,book) VALUES('services','primary')",
		"SELECT osl_confirm_close('x')",
		"SELECT osl_prepare_close('x','services','primary','2026-12-01')",
	} {
		denied(approver, sql)
	}
	var unpinned int
	must(c.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE pronamespace=current_schema()::regnamespace
 AND NOT coalesce(proconfig,'{}')::text LIKE '%search_path%'`).Scan(&unpinned))
	if unpinned != 0 {
		t.Fatal("functions follow the caller's search path:", unpinned)
	}

	run := func(id string) Request {
		t.Helper()
		r := Request{p.Entity, p.Book, "2026-12", id}
		closed, err := r.Prepare(ctx, c)
		must(err)
		if closed {
			t.Fatal("already closed")
		}
		return r
	}
	confirm := func(r Request, want string) {
		t.Helper()
		got, err := Confirm(ctx, c, r.RunID)
		must(err)
		if got != want {
			t.Fatalf("%s: got %s want %s", r.RunID, got, want)
		}
	}
	decide := func(r Request) {
		t.Helper()
		_, err := approve(ctx, c, r.RunID, true)
		must(err)
	}

	// Knowing the digest is not enough: without an approval nothing closes.
	a := run("a")
	confirm(a, "PENDING")
	if _, err := Decide(ctx, approver, a.RunID, "0000", "tester", true); !errors.Is(err, ErrDigest) {
		t.Fatal("approved a digest that was not reviewed", err)
	}
	// Changes after approval make the run STALE: a new journal, ...
	decide(a)
	extra := service[0]
	extra.ID, extra.Coverage = "svc-extra", &Coverage{Items: []string{"service:extra"}}
	_, err = post(ctx, c, extra)
	must(err)
	confirm(a, "STALE")
	if _, err := approve(ctx, c, a.RunID, true); err != nil {
		t.Fatal("repeating the same approval failed", err)
	}
	confirm(a, "STALE")
	// ... another attempt of the failed event, with the same counts ...
	b := run("b")
	decide(b)
	// A deposit the book cannot decide waits for its capture in the month.
	_, err = Submit(ctx, c, []byte(`{"schema":"opensubledger.accounting-event.v1","entity":"services","source":"bank","id":"stray",
"type":"bank.deposit_confirmed","occurred_at":"2026-12-20T10:00:00+09:00","currency":"JPY","amounts":{"gross":{"value":"100"},"net":{"value":"100"},"fee":{"value":"0"}},
"parties":[{"role":"processor","id":"psp:1"}],"coverage":{"items":["deposit:stray"]},
"allocations":[{"item":"capture:unknown","purpose":"capture","amount":"100"}],"transaction_id":"order:42"}`))
	must(err)

	if _, err := (Request{p.Entity, p.Book, "2026-12", "blocked"}).Prepare(ctx, c); !errors.Is(err, ErrUnresolved) {
		t.Fatal(err)
	}
	_, err = Retry(ctx, c, p.Entity, p.Book, "bank", "stray", "stray-again", 0)
	must(err)
	dismissAttempt(t, ctx, c, p, "bank", "stray", 2)
	confirm(b, "STALE")
	before, _ := LoadReview(ctx, c, b.RunID)
	cr := run("c")
	after, _ := LoadReview(ctx, c, cr.RunID)
	if after.Summary.Failed != before.Summary.Failed || after.Summary.Decisions != before.Summary.Decisions || after.Summary.Digest == before.Summary.Digest {
		t.Fatalf("%+v %+v", before.Summary, after.Summary)
	}
	// ... and a new policy version in force within the month.
	decide(cr)
	v2 := paymentPolicy(t)
	v2.Version, v2.EffectiveFrom = 2, "2026-12-31"
	must(Apply(ctx, c, v2))
	confirm(cr, "STALE")

	d := run("d")
	live, err := MonthEnd(ctx, c, p.Entity, p.Book, d.Month)
	must(err)
	decide(d)
	confirm(d, "CLOSED")
	confirm(d, "CLOSED")
	confirm(d, "CLOSED")
	var closes, snapshots, results int
	must(c.QueryRow(ctx, `SELECT (SELECT count(*) FROM accounting_closes),(SELECT count(*) FROM accounting_snapshots),
 (SELECT count(*) FROM close_results WHERE run_id='d')`).Scan(&closes, &snapshots, &results))
	if closes != 1 || snapshots != 1 || results != 1 {
		t.Fatal(closes, snapshots, results)
	}
	saved, err := MonthEnd(ctx, c, p.Entity, p.Book, d.Month)
	must(err)
	if !saved.Closed || !reflect.DeepEqual(saved.Balances, live.Balances) || !reflect.DeepEqual(saved.Items, live.Items) {
		t.Fatalf("snapshot differs from the view\n%+v\n%+v", saved, live)
	}

	// A run left without a decision expires when the month is requested
	// again; an approved run left unconfirmed is confirmed then.
	jan := Request{p.Entity, p.Book, "2027-01", "j1"}
	_, err = jan.Prepare(ctx, c)
	must(err)
	jan.RunID = "j2"
	_, err = jan.Prepare(ctx, c)
	must(err)
	if v, _ := LoadReview(ctx, c, "j1"); v.Decision != "EXPIRED" {
		t.Fatal(v)
	}
	if _, err := approve(ctx, c, "j1", true); !errors.Is(err, ErrDecided) {
		t.Fatal("approved an expired run", err)
	}
	decide(jan)
	jan.RunID = "j3"
	if closed, err := jan.Prepare(ctx, c); err != nil || !closed {
		t.Fatal("approved run left unconfirmed", closed, err)
	}
	if v, _ := LoadReview(ctx, c, "j2"); v.Decision != "CLOSED" {
		t.Fatal(v)
	}
}

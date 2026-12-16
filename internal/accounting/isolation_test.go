package accounting

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The entity lock only serializes writers that read after acquiring it. A
// transaction with an older snapshot (REPEATABLE READ, SERIALIZABLE) would
// check against data from before the lock, so every locked write in the
// database refuses it, while the Go API always asks for READ COMMITTED.
func TestLockedWritesNeedReadCommitted(t *testing.T) {
	ctx, c, c2 := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := paymentPolicy(t)
	must(Apply(ctx, c, p))
	service := paymentExample(t, "service")
	_, err := post(ctx, c, service[0])
	must(err)
	r := Request{p.Entity, p.Book, "2026-12", "approved"}
	_, err = r.Prepare(ctx, c)
	must(err)
	_, err = approve(ctx, c, r.RunID, true)
	must(err)

	// The confirmation takes its snapshot, a journal commits, then the
	// confirmation locks the entity and recomputes the digest.
	for _, level := range []string{"REPEATABLE READ", "SERIALIZABLE"} {
		tx, err := c.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.TxIsoLevel(strings.ToLower(level))})
		must(err)
		_, err = tx.Exec(ctx, "SELECT 1")
		must(err)
		if level == "REPEATABLE READ" {
			extra := service[0]
			extra.ID, extra.Coverage = "during-confirm", &Coverage{Items: []string{"service:during"}}
			_, err = post(ctx, c2, extra)
			must(err)
		}
		var outcome string
		err = tx.QueryRow(ctx, "SELECT osl_confirm_close($1)", r.RunID).Scan(&outcome)
		tx.Rollback(ctx)
		if err == nil || !strings.Contains(err.Error(), "READ COMMITTED") {
			t.Fatalf("%s: confirmed with an old snapshot: %s %v", level, outcome, err)
		}
	}
	if got, err := Confirm(ctx, c, r.RunID); err != nil || got != "STALE" {
		t.Fatal("a journal added after approval did not make the run stale", got, err)
	}

	// Through the Go API every write names READ COMMITTED itself, so a
	// stricter default on the connection, database or login role does not
	// stop intake, policy registration, retries or the close.
	approver := connectAs(t, ctx, c, RoleApprover)
	for n, level := range []string{"repeatable read", "serializable"} {
		for _, db := range []*pgx.Conn{c, approver} {
			_, err = db.Exec(ctx, "SET default_transaction_isolation = '"+level+"'")
			must(err)
		}
		late := service[0]
		late.ID, late.Coverage = fmt.Sprintf("isolated-%d", n), &Coverage{Items: []string{fmt.Sprintf("service:isolated-%d", n)}}
		_, err = post(ctx, c, late)
		must(err)
		v := paymentPolicy(t)
		v.Version, v.EffectiveFrom = n+2, fmt.Sprintf("2027-0%d-01", n+1)
		must(Apply(ctx, c, v))
		// A deposit the book cannot decide, retried unchanged.
		stray := fmt.Sprintf("stray-%d", n)
		_, err = Submit(ctx, c, []byte(`{"schema":"opensubledger.accounting-event.v1","entity":"services","source":"bank","id":"`+stray+`",
"type":"bank.deposit_confirmed","occurred_at":"2027-01-20T10:00:00+09:00","currency":"JPY","amounts":{"gross":{"value":"100"},"net":{"value":"100"},"fee":{"value":"0"}},
"parties":[{"role":"processor","id":"psp:1"}],"coverage":{"items":["deposit:`+stray+`"]},
"allocations":[{"item":"capture:unknown","purpose":"capture","amount":"100"}],"transaction_id":"order:42"}`))
		must(err)
		retried, err := Retry(ctx, c, p.Entity, p.Book, "bank", stray, "retry-"+stray, 0)
		must(err)
		if retried.Result.Status != StatusFailed || retried.Result.Attempt != 2 {
			t.Fatalf("%+v", retried)
		}
	}
	closing := Request{p.Entity, p.Book, "2026-12", "serializable-default"}
	_, err = closing.Prepare(ctx, c)
	must(err)
	review, err := LoadReview(ctx, approver, closing.RunID)
	must(err)
	_, err = Decide(ctx, approver, closing.RunID, review.Summary.Digest, "tester", true)
	must(err)
	if got, err := Confirm(ctx, c, closing.RunID); err != nil || got != "CLOSED" {
		t.Fatal(got, err)
	}

	// SQL in a transaction of another level is still refused.
	tx, err := c.Begin(ctx)
	must(err)
	_, err = tx.Exec(ctx, `INSERT INTO accounting_events(entity,source,event_id,event_type,occurred_at,payload,raw,digest)
 VALUES('services','direct','x','t','2027-01-05T00:00:00Z','{}','','');
INSERT INTO event_processing(entity,source,event_id,book,attempt,status,accounting_date,policy_version) VALUES('services','direct','x','primary',1,'HELD','2027-01-05',2)`)
	tx.Rollback(ctx)
	if err == nil || !strings.Contains(err.Error(), "READ COMMITTED") {
		t.Fatal("wrote processing under serializable", err)
	}
	_, err = c.Exec(ctx, "RESET default_transaction_isolation")
	must(err)
}

// Policy versions advance under the entity lock without touching decided or
// closed history, also when inserted with SQL.
func TestPolicyHistoryInDatabase(t *testing.T) {
	ctx, c, _ := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := paymentPolicy(t)
	must(Apply(ctx, c, p))
	_, err := post(ctx, c, paymentExample(t, "service")[0]) // decided 2026-12-15
	must(err)
	insert := func(version int, from string) error {
		q := p
		q.Version, q.EffectiveFrom = version, from
		_, err := c.Exec(ctx, `INSERT INTO accounting_policies(entity,book,version,effective_from,definition,digest)
 VALUES($1,$2,$3,$4::text::date,$5::jsonb,$6)`, q.Entity, q.Book, q.Version, q.EffectiveFrom, q, q.Digest())
		return err
	}
	q := p
	q.Version = 3
	for name, err := range map[string]error{
		"older version": insert(0, "2027-02-01"),
		"same date":     insert(2, p.EffectiveFrom),
		"earlier date":  insert(2, "2026-01-01"),
		"decided date":  insert(2, "2026-12-10"),
		"definition mismatch": func() error {
			_, err := c.Exec(ctx, `INSERT INTO accounting_policies(entity,book,version,effective_from,definition,digest) VALUES($1,$2,2,'2027-02-01',$3::jsonb,'x')`, p.Entity, p.Book, q)
			return err
		}(),
	} {
		if err == nil {
			t.Fatal("inserted a policy with", name)
		}
	}
	must(closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
	must(closeForTest(ctx, c, p.Entity, p.Book, "2027-01"))
	if err := insert(2, "2027-01-20"); err == nil {
		t.Fatal("inserted a policy into a closed month")
	}
	must(insert(2, "2027-02-01"))
}

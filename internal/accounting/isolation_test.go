package accounting

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The entity lock only serializes writers that read after acquiring it. A
// transaction with an older snapshot (REPEATABLE READ, SERIALIZABLE) would
// check against data from before the lock, so every locked write refuses it.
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

	// Intake and policy registration refuse older snapshots the same way.
	for _, sql := range []string{"SET default_transaction_isolation = 'repeatable read'", "SET default_transaction_isolation = 'serializable'"} {
		_, err = c.Exec(ctx, sql)
		must(err)
		late := service[0]
		late.ID, late.Coverage = "isolated", &Coverage{Items: []string{"service:isolated"}}
		if _, err := post(ctx, c, late); err == nil || !strings.Contains(err.Error(), "READ COMMITTED") {
			t.Fatal(sql, "accepted an event", err)
		}
		v2 := paymentPolicy(t)
		v2.Version, v2.EffectiveFrom = 2, "2027-01-01"
		if err := Apply(ctx, c, v2); err == nil || !strings.Contains(err.Error(), "READ COMMITTED") {
			t.Fatal(sql, "applied a policy", err)
		}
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

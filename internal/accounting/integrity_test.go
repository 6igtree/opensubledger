package accounting

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPeriodBoundary(t *testing.T) {
	ctx, c, c2 := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := paymentPolicy(t)
	must(Apply(ctx, c, p))
	dec := paymentExample(t, "service")[0]
	jan := dec
	jan.OccurredAt, jan.ID, jan.Coverage = "2027-01-15T10:00:00+09:00", "jan", &Coverage{Items: []string{"jan"}}
	_, err := post(ctx, c, jan)
	must(err)
	must(closeForTest(ctx, c, p.Entity, p.Book, "2027-01"))
	dec.Amounts = amounts("price", "1000000")
	for _, db := range []*pgx.Conn{c, c2} {
		got, err := post(ctx, db, dec)
		must(err)
		if b := only(t, got); b.Status != StatusHeld || b.Decision != nil || b.AccountingDate != "2026-12-15" {
			t.Fatal(got)
		}
	}
	held, err := Held(ctx, c, p.Entity, p.Book, "2026-12")
	must(err)
	if len(held) != 1 || held[0].Books[0].Hold.ClosedThrough != "2027-01" || !reflect.DeepEqual(held[0].Event, dec) {
		t.Fatal(held)
	}
	dec.OccurredAt = "2027-02-15T10:00:00+09:00"
	if _, err = post(ctx, c, dec); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal("reused held ID", err)
	}
	_, err = c.Exec(ctx, `INSERT INTO accounting_events(entity,source,event_id,event_type,occurred_at,payload,raw,digest)
 VALUES('services','direct','late','t','2026-12-01T00:00:00Z','{}','','');
 INSERT INTO event_processing(entity,source,event_id,book,attempt,status,accounting_date,policy_version) VALUES('services','direct','late','primary',1,'COMPLETED','2026-12-01',1)`)
	if err == nil {
		t.Fatal("direct backdating succeeded")
	}
	saved, err := MonthEnd(ctx, c, p.Entity, p.Book, "2027-01")
	must(err)
	must(pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		live, err := compute(ctx, tx, p.Entity, p.Book, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
		if err == nil && !reflect.DeepEqual(saved.Balances, live.Balances) {
			t.Error("snapshot drift")
		}
		return err
	}))
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2027-03"); !errors.Is(err, ErrPeriodOrder) {
		t.Fatal(err)
	}
	dismissTestConflict(t, ctx, c, dec)
	must(closeForTest(ctx, c, p.Entity, p.Book, "2027-02"))
	if err := asOwner(ctx, c, "INSERT INTO accounting_closes(entity,book,period,closed_by) VALUES($1,$2,'2027-03-01','owner')", p.Entity, p.Book); err == nil {
		t.Fatal("closed without a snapshot")
	}
}

func TestPeriodOrderDuringReview(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := policy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	r := Request{p.Entity, p.Book, "2027-01", "jan"}
	if _, err := r.Prepare(ctx, c); err != nil {
		t.Fatal(err)
	}
	if _, err := post(ctx, c2, event(t, "delivery")); err != nil {
		t.Fatal(err)
	}
	if _, err := approve(ctx, c, r.RunID, true); err != nil {
		t.Fatal(err)
	}
	if got, err := Confirm(ctx, c, r.RunID); err != nil || got != "STALE" {
		t.Fatal(got, err)
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, r.Month); !errors.Is(err, ErrPeriodOrder) {
		t.Fatal(err)
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2026-12"); err != nil {
		t.Fatal(err)
	}
}

// Writers that bypass the application, including SQL in the same
// transaction as a genuine decision, cannot commit a journal that differs
// from the plan frozen with its decision.
func TestCommitChecks(t *testing.T) {
	for scenario, want := range map[string]string{
		"extra_line": "unbalanced or incomplete", "extra_recognition": "incomplete journal", "decision_only": "differs from the decision plan",
		"no_posting_journal": "incomplete journal", "wrong_version": "not in force", "over_allocation": "exceeds the remainder",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx, c, _ := testDB(t)
			p := paymentPolicy(t)
			if err := Apply(ctx, c, p); err != nil {
				t.Fatal(err)
			}
			sale := paymentExample(t, "service")[0]
			if scenario == "wrong_version" {
				next := p
				next.Version, next.EffectiveFrom = 2, "2027-01-01"
				if err := Apply(ctx, c, next); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "over_allocation" {
				if _, err := post(ctx, c, sale); err != nil {
					t.Fatal(err)
				}
			}
			err := pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
				exec := func(q string, args ...any) error { _, err := tx.Exec(ctx, q, args...); return err }
				switch scenario {
				case "extra_line", "extra_recognition":
					books, err := loadBooks(ctx, tx, p.Entity)
					if err == nil {
						_, err = receive(ctx, tx, books, sale, []byte("{}"))
					}
					if err != nil {
						return err
					}
					if scenario == "extra_line" {
						// Balanced on its own, but no longer equal to the recognized amount.
						return exec(`INSERT INTO journal_lines SELECT entry_id,8+line_no,entity,book,'revenue',side,1,field,NULL,NULL,NULL FROM journal_lines`)
					}
					return exec(`INSERT INTO accounting_recognitions(entity,book,source,event_id,ordinal,purpose,rule_id,coverage_mode,namespace,currency,amount)
 SELECT entity,book,source,event_id,1,purpose,rule_id,coverage_mode,namespace,currency,amount FROM accounting_recognitions`)
				case "decision_only", "no_posting_journal", "wrong_version":
					outcome, plan, version := "RECOGNIZE", `[{"purpose":"service"}]`, 1
					if scenario == "no_posting_journal" {
						outcome, plan = "NO_POSTING_REQUIRED", `[]`
					}
					if scenario == "wrong_version" {
						version = 2
					}
					err := exec(`INSERT INTO accounting_events(entity,source,event_id,event_type,occurred_at,payload,raw,digest)
 VALUES('services','direct','x','service.completed','2026-12-15T00:00:00Z','{}','','')`)
					if err == nil {
						err = exec(`INSERT INTO event_processing(entity,source,event_id,book,attempt,status,accounting_date,policy_version) VALUES('services','direct','x','primary',1,'COMPLETED','2026-12-15',$1)`, version)
					}
					if err == nil {
						err = exec(`INSERT INTO accounting_decisions(entity,book,source,event_id,policy_version,evaluator,outcome,rule_id,reason,attempt,accounting_date,plan,created_xact)
 VALUES('services','primary','direct','x',$1,'sql',$2,$3,$4,1,'2026-12-15',$5,'0')`, version, outcome,
							map[bool]any{true: "r", false: nil}[outcome != "RECOGNIZE"], map[bool]any{true: "manual", false: nil}[outcome != "RECOGNIZE"], plan)
					}
					if err == nil && scenario == "no_posting_journal" {
						err = exec(`INSERT INTO accounting_recognitions(entity,book,source,event_id,ordinal,purpose,rule_id,coverage_mode,namespace,currency,amount)
 VALUES('services','primary','direct','x',0,'service','service-revenue','item','services','JPY',1)`)
					}
					return err
				case "over_allocation":
					capture := paymentExample(t, "collection")[1]
					books, err := loadBooks(ctx, tx, p.Entity)
					if err == nil {
						_, err = receive(ctx, tx, books, capture, []byte("{}"))
					}
					if err != nil {
						t.Fatal(err)
					}
					// The second capture fails in its book; the remainder is
					// the database's check, not the application's.
					capture.ID, capture.Coverage = "again", &Coverage{Items: []string{"capture:again"}}
					s, err := receive(ctx, tx, books, capture, []byte("{}"))
					if err == nil && s.Books[0].Status == StatusFailed {
						err = errors.New(s.Books[0].Failure.Message)
					}
					return err
				}
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatal("expected", want, "got", err)
			}
			assertCounts(t, ctx, c, map[bool]int{true: 1}[scenario == "over_allocation"], map[bool]int{true: 1}[scenario == "over_allocation"])
		})
	}
}

// Commit-time checks run as table triggers, which a superuser or the table
// owner can bypass. The close re-verifies every decision of the month so
// such a change cannot be locked into a period unnoticed.
func TestCloseDetectsBypassedTriggers(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := paymentPolicy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	if _, err := post(ctx, c, paymentExample(t, "service")[0]); err != nil {
		t.Fatal(err)
	}
	err := pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "SET LOCAL ROLE NONE; SET LOCAL session_replication_role = replica")
		if err == nil {
			_, err = tx.Exec(ctx, "INSERT INTO journal_lines SELECT entry_id,9,entity,book,'revenue','debit',1,field,NULL,NULL,NULL FROM journal_lines LIMIT 1")
		}
		if err == nil {
			_, err = tx.Exec(ctx, "INSERT INTO journal_lines SELECT entry_id,10,entity,book,'ar','credit',1,field,NULL,NULL,NULL FROM journal_lines LIMIT 1")
		}
		return err
	})
	if err != nil {
		t.Skip("needs a superuser to simulate a bypass:", err)
	}
	r := Request{p.Entity, p.Book, "2026-12", "tampered"}
	if _, err = r.Prepare(ctx, c); !errors.Is(err, ErrReconcile) {
		t.Fatal("tampered journal passed the close", err)
	}
}

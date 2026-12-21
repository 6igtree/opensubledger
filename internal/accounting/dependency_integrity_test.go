package accounting

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func requireSuccess(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestAllocationDependencies(t *testing.T) {
	for _, mode := range []string{"audit", "late"} {
		t.Run(mode, func(t *testing.T) {
			ctx, c, _ := testDB(t)
			p := paymentPolicy(t)
			requireSuccess(t, Apply(ctx, c, p))
			e := paymentExample(t, "collection")[1]
			service := paymentExample(t, "service")[0]
			if mode == "audit" {
				e.References = append(e.References, Reference{Relation: "corrects", Type: "event", Source: "audit", ID: "missing"})
			} else {
				e.OccurredAt = "2026-12-19T10:00:00+09:00"
				service.OccurredAt = "2027-01-01T10:00:00+09:00"
				requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
			}
			v, err := post(ctx, c, e)
			requireSuccess(t, err)
			retry := func() (RetryResult, error) { return Retry(ctx, c, e.Entity, p.Book, e.Source, e.ID, "manual", 1) }
			if mode == "late" {
				_, err = Resolve(ctx, connectAs(t, ctx, c, RoleApprover), p.Entity, p.Book, e.Source, e.ID, 1, "manual", "2027-01-20", 1, "alice", "late event")
				requireSuccess(t, err)
				if _, err = retry(); !errors.Is(err, ErrLateDependency) {
					t.Fatal(err)
				}
				v, err = Lookup(ctx, c, e.Entity, e.Source, e.ID)
				requireSuccess(t, err)
				if b := only(t, v); b.Attempt != 1 || b.Hold.Reason != HoldClosedPeriod {
					t.Fatal(b)
				}
			} else if only(t, v).Status != StatusWaiting {
				t.Fatal(v)
			}
			_, err = post(ctx, c, service)
			requireSuccess(t, err)
			n, err := ResumeDependencies(ctx, c)
			requireSuccess(t, err)
			if mode == "late" {
				r, err := retry()
				if err != nil || n != 0 || r.Result.Status != StatusCompleted || r.Result.AccountingDate != "2027-01-20" {
					t.Fatal(n, r, err)
				}
			} else {
				v, err = Lookup(ctx, c, e.Entity, e.Source, e.ID)
				if err != nil || n != 1 || only(t, v).Status != StatusCompleted {
					t.Fatal(n, v, err)
				}
			}
		})
	}
}

// A missing master blocks the original only in the strict book.

func TestPendingOriginalPerBook(t *testing.T) {
	for _, op := range []string{"adjust", "reverse"} {
		for _, first := range []bool{true, false} {
			ctx, c, _ := testDB(t)
			p, e := seriesExample(t)
			requireSuccess(t, Apply(ctx, c, p))
			p.Book = "strict"
			p.Accounts = append(p.Accounts, Account{Code: "buyer", Name: "Buyer", Type: "asset", Counterparty: &CounterpartyRequirement{Required: true, Role: "customer"}})
			for _, r := range p.Rules {
				if r.ID == "consulting" {
					r.Postings[0].Account = "buyer"
					r.Postings[0].Party = "customer"
				}
			}
			requireSuccess(t, Apply(ctx, c, p))
			e.Parties = []PartyRole{{"customer", "buyer:1"}}
			x := changeFee(e, "change", op, "1000")
			if op == "reverse" {
				x.Amounts = nil
			}
			send := func(y Event) Submission { t.Helper(); v, err := post(ctx, c, y); requireSuccess(t, err); return v }
			if first {
				send(x)
			}
			if v := send(e); v.Book("strict").Status != StatusFailed || v.Book("primary").Status != StatusCompleted {
				t.Fatal(v)
			}
			if !first {
				send(x)
			}
			sweep := func(want int) {
				t.Helper()
				n, err := ResumeDependencies(ctx, c)
				if err != nil || n != want {
					t.Fatal(n, err)
				}
			}
			if first {
				sweep(1)
			}
			sweep(0)
			v := send(x)
			if b := v.Book("strict"); b.Status != StatusWaiting || b.Attempt != 1 || v.Book("primary").Status != StatusCompleted {
				t.Fatal(v)
			}
			requireSuccess(t, ImportParties(ctx, c, []byte("entity: demo\nparties:\n  - {id: 'buyer:1', name: Buyer, roles: [customer]}")))
			r, err := Retry(ctx, c, e.Entity, p.Book, e.Source, e.ID, "fix", 0)
			if err != nil || r.Result.Status != StatusCompleted {
				t.Fatal(r, err)
			}
			sweep(1)
			v = send(x)
			if b := v.Book("strict"); b.Status != StatusCompleted || b.Attempt != 2 {
				t.Fatal(b)
			}
		}
	}
}

func TestReversalAcrossReinstatedBooks(t *testing.T) {
	ctx, c, _ := testDB(t)
	a := connectAs(t, ctx, c, RoleApprover)
	read := func(f string) []byte {
		b, err := os.ReadFile("../../examples/series/" + f)
		requireSuccess(t, err)
		return b
	}
	p, err := Parse(read("policy.yaml"))
	requireSuccess(t, err)
	// Reinstate two purposes independently in each book.
	secondary := p.Recognition[0]
	secondary.Purpose = "secondary"
	p.Recognition = append(p.Recognition, secondary)
	for _, r := range p.Rules {
		r.ID += "-secondary"
		r.Purpose = secondary.Purpose
		if r.Series != nil {
			op := *r.Series
			op.Target = r.Purpose
			r.Series = &op
			if op.Op == "re_recognize" {
				r.Event = "secondary.reinstate"
			}
		}
		p.Rules = append(p.Rules, r)
	}
	books := []string{p.Book, "second"}
	for _, b := range books {
		p.Book = b
		requireSuccess(t, Apply(ctx, c, p))
	}
	_, err = Submit(ctx, c, read("original.json"), read("cancel-remaining.json"))
	requireSuccess(t, err)
	x, err := DecodeEvent(read("restore.json"))
	requireSuccess(t, err)
	y, err := DecodeEvent(read("cancel-remaining.json"))
	requireSuccess(t, err)
	y.ID = "again"
	for _, b := range books {
		for _, kind := range []string{"fee.reinstate", "secondary.reinstate"} {
			x.Type = kind
			x.ID = "restore-" + b + "-" + kind
			raw, err := json.Marshal(x)
			requireSuccess(t, err)
			q, err := RequestReinstatement(ctx, c, b, raw)
			requireSuccess(t, err)
			_, err = DecideReinstatement(ctx, a, p.Entity, x.ID, q.Digest, "alice", true)
			requireSuccess(t, err)
			_, err = PostReinstatement(ctx, c, p.Entity, x.ID)
			requireSuccess(t, err)
			y.References = append(y.References, Reference{Relation: "relates_to", Type: "event", Source: x.Source, ID: x.ID})
		}
	}
	bad := y
	bad.ID = "unknown"
	bad.References = append(bad.References, Reference{Relation: "relates_to", Type: "event", Source: x.Source, ID: "unknown"})
	rejected, err := post(ctx, c, bad)
	requireSuccess(t, err)
	for _, b := range rejected.Books {
		if b.Hold == nil || b.Hold.Reason != "SERIES_GENERATION_CONFLICT" {
			t.Fatal(b)
		}
	}
	v, err := post(ctx, c, y)
	requireSuccess(t, err)
	if len(v.Books) != 2 {
		t.Fatal(v)
	}
	for _, b := range v.Books {
		if b.Status != StatusCompleted || len(b.Decision.Recognitions) != 2 {
			t.Fatal(b)
		}
	}
}

func TestOmittedReversalMultipleFields(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, e := seriesExample(t)
	for i, r := range p.Rules {
		if r.ID == "reverse" {
			p.Rules[i].Postings = append(r.Postings, Posting{Account: "ar", Side: "debit", Amount: "tax"})
			p.Rules[i].Postings[1].Amount = "total"
		}
	}
	requireSuccess(t, Apply(ctx, c, p))
	_, err := post(ctx, c, e)
	requireSuccess(t, err)
	x := changeFee(e, "direct", "reverse", "100000")
	x.Amounts = amounts("fee", "100000", "total", "110000", "tax", "10000")
	d, err := p.Evaluate(x)
	requireSuccess(t, err)
	x.Amounts = nil
	probe := x
	probe.ID = "normal"
	v, err := post(ctx, c, probe)
	requireSuccess(t, err)
	if only(t, v).Status != StatusFailed {
		t.Fatal(v)
	}
	err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO accounting_events(entity,source,event_id,payload,raw) VALUES($1,$2,$3,$4,'')", x.Entity, x.Source, x.ID, x)
		if err != nil {
			return err
		}
		return record(ctx, tx, attempt{book: p.Book, date: d.AccountingDate, number: 1, version: 1}, p, d, x)
	})
	if err == nil || !strings.Contains(err.Error(), "invalid derived reversal amount") {
		t.Fatal(err)
	}
}

func TestDismissEmptyConflict(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, x := seriesExample(t)
	for _, r := range p.Rules {
		if r.ID == "consulting" {
			r.Postings[0].Amount = "missing"
		}
	}
	requireSuccess(t, Apply(ctx, c, p))
	v, err := post(ctx, c, x)
	requireSuccess(t, err)
	b := only(t, v)
	if b.Status != StatusFailed {
		t.Fatal(b)
	}
	h := map[string]any{"reason": "COVERAGE_CONFLICT", "expected": []any{}, "conflicts": []any{map[string]string{"source": x.Source, "event_id": x.ID, "key": "project:789", "purpose": "service_revenue"}}}
	x.ID = "fake"
	err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		raw, err := json.Marshal(x)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO accounting_events(entity,source,event_id,payload,raw) VALUES($1,$2,$3,$4,$5)", x.Entity, x.Source, x.ID, x, []byte(raw))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO event_processing(entity,source,event_id,book,attempt,status,hold,accounting_date,policy_version) VALUES($1,$2,$3,$4,1,'HELD',$5,$6::text::date,1)", x.Entity, x.Source, x.ID, p.Book, h, b.AccountingDate)
		return err
	})
	requireSuccess(t, err)
	res, err := Resolve(ctx, connectAs(t, ctx, c, RoleApprover), p.Entity, p.Book, x.Source, x.ID, 1, "duplicate", "", 0, "alice", "same amounts")
	if err == nil || !strings.Contains(err.Error(), "expected recognitions differ") {
		t.Fatal(res, err)
	}
}

func TestOriginalWithoutPosting(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, e := seriesExample(t)
	for i, r := range p.Rules {
		if r.ID == "consulting" {
			p.Rules[i] = Rule{ID: r.ID, Event: r.Event, Purpose: r.Purpose, Outcome: OutcomeNoPosting, Reason: "no revenue"}
		}
	}
	requireSuccess(t, Apply(ctx, c, p))
	x := changeFee(e, "cancel", "reverse", "100000")
	x.Amounts = nil
	v, err := post(ctx, c, x)
	requireSuccess(t, err)
	if only(t, v).Status != StatusWaiting {
		t.Fatal(v)
	}
	v, err = post(ctx, c, e)
	requireSuccess(t, err)
	if only(t, v).Status != StatusCompleted {
		t.Fatal(v)
	}
	n, err := ResumeDependencies(ctx, c)
	requireSuccess(t, err)
	v, err = Lookup(ctx, c, x.Entity, x.Source, x.ID)
	requireSuccess(t, err)
	if b := only(t, v); n != 1 || b.Status != StatusHeld || b.Hold.Reason != "SERIES_ORIGIN_MISSING" {
		t.Fatal(n, b)
	}
}

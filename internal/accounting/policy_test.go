package accounting

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func example(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../examples/accounting/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func policy(t *testing.T) Policy {
	t.Helper()
	p, err := Parse(example(t, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func event(t *testing.T, name string) Event {
	t.Helper()
	e, err := DecodeEvent(example(t, name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// post submits one event as JSON, the way every client does.
func post(ctx context.Context, db DB, e Event) (Submission, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return Submission{}, err
	}
	s, err := Submit(ctx, db, raw)
	if err != nil {
		return Submission{}, err
	}
	return s[0], nil
}
func postAll(ctx context.Context, db DB, events ...Event) ([]Submission, error) {
	raws := make([]json.RawMessage, len(events))
	for i, e := range events {
		raws[i], _ = json.Marshal(e)
	}
	return Submit(ctx, db, raws...)
}
func amounts(kv ...string) map[string]AmountFact {
	m := map[string]AmountFact{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = AmountFact{Value: kv[i+1]}
	}
	return m
}

// only returns the single book's result, failing otherwise.
func only(t *testing.T, s Submission) BookResult {
	t.Helper()
	if len(s.Books) != 1 {
		t.Fatalf("expected one book: %+v", s.Books)
	}
	return s.Books[0]
}

func TestExamples(t *testing.T) {
	p := policy(t)
	for name, want := range map[string][]string{"delivery": {"20000", "20000", "15000", "15000"}, "marketplace": {"10000", "9000", "1000"}, "consulting": {"75000", "75000"}} {
		e := event(t, name)
		d, err := p.Evaluate(e)
		if err != nil {
			t.Fatal(err)
		}
		if d.Evaluator != Evaluator || d.PolicyVersion != 1 || d.AccountingDate != e.OccurredAt[:10] {
			t.Fatal(d)
		}
		for _, r := range d.Recognitions {
			if r.Amount != want[0] || len(r.Coverage.Keys) != 1 {
				t.Fatal(r)
			}
			for _, line := range r.Lines {
				if len(want) == 0 || line.Amount != want[0] {
					t.Fatal(line)
				}
				want = want[1:]
			}
		}
		if len(want) != 0 {
			t.Fatal(want)
		}
	}
	e := event(t, "delivery")
	delete(e.Attributes, "cost_status")
	delete(e.Amounts, "cost")
	got, err := p.Evaluate(e)
	if err != nil || len(got.Recognitions) != 1 || got.Recognitions[0].Purpose != "service_revenue" {
		t.Fatal(got, err)
	}
	// The book's timezone, not the sender's offset, decides the date.
	e.OccurredAt = "2026-12-31T16:00:00Z"
	if got, err = p.Evaluate(e); err != nil || got.AccountingDate != "2027-01-01" {
		t.Fatal(got, err)
	}
}

func TestInvalidPolicy(t *testing.T) {
	s := string(example(t, "policy.yaml"))
	for _, pair := range [][2]string{
		{"effectiveFrom", "effective_from"}, {"side: debit", "side: cash"}, {"account: ar", "account: typo"},
		{"version: 1", "version: 0"}, {"code: ap", "code: ar"}, {"id: consulting", "id: marketplace"},
		{"purpose: subcontracting_cost, coverage", "purpose: other, coverage"},
		{"purpose: subcontracting_cost\n", "purpose: service_revenue\n"}, {"entity: demo", "entity: x\nentity: y"},
		{"timezone: Asia/Tokyo", "timezone: Mars/Base"}, {"currency: JPY", "currency: USD"},
		{"coverage: item, namespace: orders}\n  - {purpose: subcontracting_cost", "coverage: scope, namespace: orders}\n  - {purpose: subcontracting_cost"},
		{"  - {purpose: agency_sale, coverage: item, namespace: orders}", "  - {purpose: agency_sale, coverage: item, namespace: orders}\n  - {purpose: agency_sale, coverage: item, namespace: other}"},
	} {
		if !strings.Contains(s, pair[0]) {
			t.Fatal("stale fixture", pair[0])
		}
		if _, err := Parse([]byte(strings.Replace(s, pair[0], pair[1], 1))); err == nil {
			t.Fatal(pair)
		}
	}
}

func TestRejected(t *testing.T) {
	p := policy(t)
	for _, change := range []func(*Event){
		func(e *Event) { e.Currency = "USD" }, func(e *Event) { e.Entity = "other" },
		func(e *Event) { e.OccurredAt = "2025-12-31T10:00:00+09:00" }, func(e *Event) { e.Attributes = nil },
		func(e *Event) { e.Amounts["gross"] = AmountFact{Value: "10001"} }, func(e *Event) { delete(e.Amounts, "gross") },
		func(e *Event) { e.Amounts["merchant_net"] = AmountFact{Value: "9223372036854775807"} },
		func(e *Event) { e.Amounts["commission"] = AmountFact{Value: "-1"} },
		func(e *Event) { e.Amounts["commission"] = AmountFact{Value: "1000.5"} },
		func(e *Event) { e.Amounts["commission"] = AmountFact{Value: "0"} },
		func(e *Event) { e.Coverage = nil },
		func(e *Event) {
			e.Coverage = &Coverage{Scope: map[string]string{"a": "b"}, Count: 1, Total: "1"}
			e.SourcePeriod = &Interval{"2026-12-01T00:00:00+09:00", "2027-01-01T00:00:00+09:00"}
		},
		func(e *Event) { e.Allocations = []Allocation{{"order:1", "agency_sale", "10000"}} },
	} {
		e := event(t, "marketplace")
		change(&e)
		if _, err := p.Evaluate(e); err == nil {
			t.Fatal(e)
		}
	}
}

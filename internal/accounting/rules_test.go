package accounting

import (
	"math"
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
func TestExamples(t *testing.T) {
	p := policy(t)
	for name, want := range map[string][]int64{"delivery": {20000, 20000, 15000, 15000}, "marketplace": {10000, 9000, 1000}, "consulting": {75000, 75000}} {
		out, err := p.Evaluate(event(t, name))
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range out.Entries {
			for _, line := range j.Postings {
				if len(want) == 0 || line.Yen != want[0] {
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
	if err != nil || len(got.Entries) != 1 || got.Entries[0].Purpose != "service_revenue" {
		t.Fatal(got, err)
	}
}
func TestInvalidPolicy(t *testing.T) {
	s := string(example(t, "policy.yaml"))
	for _, pair := range [][2]string{{"effectiveFrom", "effective_from"}, {"side: debit", "side: cash"}, {"account: ar", "account: typo"}, {"version: 1", "version: 0"}, {"code: ap", "code: ar"}, {"id: consulting", "id: marketplace"}, {"purpose: subcontracting_cost", "purpose: service_revenue"}, {"entity: demo", "entity: x\nentity: y"}} {
		if _, err := Parse([]byte(strings.Replace(s, pair[0], pair[1], 1))); err == nil {
			t.Fatal(pair)
		}
	}
}
func TestRejected(t *testing.T) {
	p := policy(t)
	for _, change := range []func(*Event){
		func(e *Event) { e.Currency = "USD" }, func(e *Event) { e.Book = "other" }, func(e *Event) { e.Entity = "other" },
		func(e *Event) { e.Date = "2025-12-31" }, func(e *Event) { e.Attributes = nil },
		func(e *Event) { e.Amounts["gross"]++ }, func(e *Event) { delete(e.Amounts, "gross") },
		func(e *Event) { e.Amounts["merchant_net"] = math.MaxInt64 }, func(e *Event) { e.Amounts["commission"] = -1 },
	} {
		e := event(t, "marketplace")
		change(&e)
		if _, err := p.Evaluate(e); err == nil {
			t.Fatal(e)
		}
	}
}

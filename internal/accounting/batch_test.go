package accounting

import (
	"os"
	"reflect"
	"testing"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"github.com/6igtree/opensubledger/internal/contract"
)

func paymentExample(t *testing.T, name string) []Event {
	t.Helper()
	data, err := os.ReadFile("../../examples/payment-events/" + name + ".jsonl")
	if err != nil {
		t.Fatal(err)
	}
	events, err := DecodeEvents(data)
	if err != nil {
		t.Fatal(err)
	}
	return events
}
func paymentPolicy(t *testing.T) Policy {
	t.Helper()
	data, err := os.ReadFile("../../examples/payment-events/policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNoPostingRules(t *testing.T) {
	p := paymentPolicy(t)
	e := paymentExample(t, "service")[1]
	out, err := p.Evaluate(e)
	if err != nil || out.Outcome != OutcomeNoPosting || out.Reason == "" || out.Rule != "unsuccessful-attempt" || len(out.Recognitions) != 0 {
		t.Fatal(out, err)
	}
	e.Type = "payment.unknown"
	if _, err := p.Evaluate(e); err == nil {
		t.Fatal("unknown event silently ignored")
	}
	for _, change := range []func(*Policy){
		func(p *Policy) { p.Rules[1].Reason = " " },
		func(p *Policy) { p.Rules[1].Outcome = "skip" },
		func(p *Policy) { p.Rules[1].Postings = p.Rules[0].Postings },
		func(p *Policy) { p.Rules[0].Event = p.Rules[1].Event },
	} {
		p := paymentPolicy(t)
		change(&p)
		if p.Validate() == nil {
			t.Fatal("invalid policy accepted")
		}
	}
}

// A failed payment changes neither revenue nor the receivable. Payment and
// bank events are traced through the same correlation ID across months.
func TestPaymentIndependence(t *testing.T) {
	ctx, c, c2 := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := paymentPolicy(t)
	must(Apply(ctx, c, p))
	dec := paymentExample(t, "service")
	jan := paymentExample(t, "collection")
	report := func(month string) Report {
		r, err := MonthEnd(ctx, c, p.Entity, p.Book, month)
		must(err)
		return r
	}
	before, err := postAll(ctx, c, dec...)
	must(err)
	if before[1].Books[0].Decision.Outcome != OutcomeNoPosting || before[2].Books[0].Decision.Outcome != OutcomeNoPosting {
		t.Fatal(before)
	}
	snap := report("2026-12")
	if len(snap.Items) != 1 || snap.Items[0].Remaining != "10000" || snap.Items[0].Account != "ar" {
		t.Fatal(snap)
	}
	must(closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
	p.Version = 2
	p.EffectiveFrom = "2027-01-01"
	p.Rules[1].Reason = "new"
	must(Apply(ctx, c, p))
	retry, err := postAll(ctx, c2, dec...)
	must(err)
	if !reflect.DeepEqual(before, retry) {
		t.Fatal(retry)
	}
	got, err := Replay(ctx, c2, p.Entity, p.Book, dec[1].Source, dec[1].ID)
	must(err)
	if !reflect.DeepEqual(got, *before[1].Books[0].Decision) {
		t.Fatal(got)
	}
	after, err := postAll(ctx, c, jan...)
	must(err)
	if after[0].Event.ID != "bank1" || after[1].Books[0].Decision.PolicyVersion != 2 {
		t.Fatal(after)
	}
	r := report("2027-01")
	if len(r.Items) != 0 || len(r.Balances) != 5 {
		t.Fatal(r)
	}
	nets := map[string]string{}
	for _, b := range r.Balances {
		nets[b.Account] = b.Net
	}
	if !reflect.DeepEqual(nets, map[string]string{"ar": "0", "psp": "0", "bank": "9700", "fee": "300", "revenue": "-10000"}) {
		t.Fatal(nets)
	}
	trace, err := Trace(ctx, c2, p.Entity, p.Book, "order:42")
	must(err)
	if !reflect.DeepEqual(trace, append(before, after[1], after[0])) {
		t.Fatal(trace)
	}
	other, err := Trace(ctx, c, "other", p.Book, "order:42")
	must(err)
	if len(other) != 0 {
		t.Fatal(other)
	}
}

// Events commit one by one: a rejected event does not hold back the others.
func TestSubmitOutcomes(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := paymentPolicy(t)
	requireSuccess(t, Apply(ctx, c, p))
	dec := paymentExample(t, "service")
	unhandled, unknown, undeclared, invalid, foreign, reserved, conflict := event(t, "consulting"), dec[0], dec[1], dec[0], dec[0], dec[0], dec[1]
	unhandled.Entity = p.Entity
	unknown.ID, unknown.Type = "x", "missing.type"
	// Not a conflict with dec[1]: it can never be a valid event of its type.
	undeclared.Attributes = map[string]string{"changed": "yes"}
	invalid.ID, invalid.Amounts = "i", amounts("price", "0.5")
	foreign.Entity = "unknown"
	reserved.Source = reinstatementSource
	conflict.Attributes = map[string]string{"failure_code": "expired"}
	var events []*pb.AccountingEvent
	for _, e := range []Event{unhandled, dec[0], invalid, foreign, reserved, dec[1], conflict, dec[1], dec[2], unknown, undeclared} {
		m, err := e.Proto()
		requireSuccess(t, err)
		events = append(events, m)
	}
	events = append(events, nil, &pb.AccountingEvent{})
	want := []string{RejectedUnhandled, "", RejectedInvalid, RejectedUnhandled, RejectedInvalid, "", RejectedConflict, "", "", RejectedUnknownType, RejectedInvalid, RejectedInvalid, RejectedInvalid}
	for range 2 { // a repeated request gives the same outcomes
		outcomes, err := Submit(ctx, c, events...)
		requireSuccess(t, err)
		if len(outcomes) != len(want) {
			t.Fatal(len(outcomes))
		}
		for i, o := range outcomes {
			if (o.Accepted == nil) == (o.Rejected == nil) || (o.Rejected == nil) != (want[i] == "") || o.Rejected != nil && o.Rejected.Reason != want[i] {
				t.Errorf("event %d: want %q, got %+v", i, want[i], o)
			}
		}
		if v := outcomes[2].Rejected.Violations; len(v) != 1 || v[0].Field != `amounts["price"].value` {
			t.Error(v)
		}
		if v := outcomes[10].Rejected.Violations; len(v) != 1 || v[0].Rule != contract.RuleTypeUndeclared {
			t.Error(v)
		}
	}
	got, err := Trace(ctx, c, p.Entity, p.Book, "order:42")
	requireSuccess(t, err)
	if len(got) != 3 {
		t.Fatal(got)
	}
	list, err := Quarantine(ctx, c, p.Entity, p.Book, "2026-12")
	requireSuccess(t, err)
	if len(list) != 1 {
		t.Fatal(list)
	}
}

func TestAdvance(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := paymentPolicy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	events := paymentExample(t, "prepaid")
	results, err := postAll(ctx, c, events[1], events[0])
	if err != nil {
		t.Fatal(err)
	}
	if results[1].Books[0].Decision.Recognitions[0].Lines[1].Account != "advance" || results[0].Books[0].Decision.Recognitions[0].Lines[1].Account != "revenue" {
		t.Fatal(results)
	}
	r, err := MonthEnd(ctx, c, p.Entity, p.Book, "2026-12")
	if err != nil || len(r.Items) != 2 || len(r.Balances) != 2 || r.Balances[0].Account != "advance" || r.Balances[1].Account != "psp" {
		t.Fatal(r, err)
	}
}

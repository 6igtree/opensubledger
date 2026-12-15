package accounting

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func paymentExample(t *testing.T, name string) []Event {
	t.Helper()
	events, err := DecodeBatch(bytes.NewReader(example(t, "../payment-events/"+name+".jsonl")))
	if err != nil {
		t.Fatal(err)
	}
	return events
}
func paymentPolicy(t *testing.T) Policy {
	t.Helper()
	p, err := Parse(example(t, "../payment-events/policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNoPostingRules(t *testing.T) {
	p := paymentPolicy(t)
	e := paymentExample(t, "service")[1]
	out, err := p.Evaluate(e)
	if err != nil || out.Action != ActionSkip || out.Reason == "" || out.DecisionRule != "unsuccessful-attempt" || len(out.Entries) != 0 {
		t.Fatal(out, err)
	}
	e.Type = "payment.unknown"
	if _, err := p.Evaluate(e); err == nil {
		t.Fatal("unknown event silently ignored")
	}
	for _, change := range []func(*Policy){
		func(p *Policy) { p.Rules[1].Reason = " " },
		func(p *Policy) { p.Rules[1].Action = "skip" },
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
	before, err := PostBatch(ctx, c, dec)
	must(err)
	if before[1].Action != ActionSkip || before[2].Action != ActionSkip {
		t.Fatal(before)
	}
	snap := report("2026-12")
	if len(snap.Items) != 1 || snap.Items[0].Remaining != 10000 || snap.Items[0].Account != "ar" {
		t.Fatal(snap)
	}
	_, err = c.Exec(ctx, `INSERT INTO journal_entries VALUES('services','primary','openpayment','fail1','attempt:1','x','r',0,'[{"account":"ar","side":"debit","yen":1},{"account":"revenue","side":"credit","yen":1}]')`)
	if err == nil {
		t.Fatal("journal on NO_POSTING event")
	}
	must(closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
	p.Version = 2
	p.EffectiveFrom = "2027-01-01"
	p.Rules[1].Reason = "new"
	must(Apply(ctx, c, p))
	retry, err := PostBatch(ctx, c2, dec)
	must(err)
	if !reflect.DeepEqual(before, retry) {
		t.Fatal(retry)
	}
	got, err := Replay(ctx, c2, dec[1])
	must(err)
	if !reflect.DeepEqual(got, before[1]) {
		t.Fatal(got)
	}
	after, err := PostBatch(ctx, c, jan)
	must(err)
	if after[0].Event.ID != "bank1" || after[1].Version != 2 {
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

func TestBatchAtomicity(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := paymentPolicy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	dec := paymentExample(t, "service")
	jan := paymentExample(t, "collection")
	if _, err := PostBatch(ctx, c, append(dec, jan[0])); err == nil || !strings.Contains(err.Error(), "dependency") {
		t.Fatal(err)
	}
	got, err := Trace(ctx, c, p.Entity, p.Book, "order:42")
	if err != nil || len(got) > 0 {
		t.Fatal(got, err)
	}
	if _, err := PostBatch(ctx, c, append(jan, dec...)); err != nil {
		t.Fatal(err)
	}
	dec[1].Subject = "changed"
	if _, err := PostBatch(ctx, c, dec); err == nil {
		t.Fatal("conflicting retry")
	}
}

func TestAdvance(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := paymentPolicy(t)
	if err := Apply(ctx, c, p); err != nil {
		t.Fatal(err)
	}
	events := paymentExample(t, "prepaid")
	results, err := PostBatch(ctx, c, []Event{events[1], events[0]})
	if err != nil {
		t.Fatal(err)
	}
	if results[1].Entries[0].Postings[1].Account != "advance" || results[0].Entries[0].Postings[1].Account != "revenue" {
		t.Fatal(results)
	}
	r, err := MonthEnd(ctx, c, p.Entity, p.Book, "2026-12")
	if err != nil || len(r.Items) != 2 || len(r.Balances) != 2 || r.Balances[0].Account != "advance" || r.Balances[1].Account != "psp" {
		t.Fatal(r, err)
	}
}

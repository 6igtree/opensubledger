package accounting

import (
	"os"
	"reflect"
	"testing"
)

// The eight use cases in examples/scenarios share one schema, one evaluator
// and one book. Nothing in the core knows about deliveries, campaigns,
// marketplaces or taxes.
func TestScenarios(t *testing.T) {
	ctx, c, _ := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) []byte {
		b, err := os.ReadFile("../../examples/scenarios/" + name)
		must(err)
		return b
	}
	p, err := Parse(read("policy.yaml"))
	must(err)
	must(Apply(ctx, c, p))
	submit := func(file string) []BookResult {
		t.Helper()
		raws, err := SplitEvents(read(file))
		must(err)
		subs, err := submitRaw(ctx, c, raws...)
		must(err)
		var out []BookResult
		for _, s := range subs {
			out = append(out, only(t, s))
		}
		return out
	}
	status := func(rs []BookResult) (got []string) {
		for _, r := range rs {
			s := r.Status
			if r.Hold != nil {
				s += "/" + r.Hold.Reason
			}
			if r.Decision != nil {
				s += "/" + r.Decision.Outcome
			}
			got = append(got, s)
		}
		return got
	}
	expect := func(file string, want ...string) []BookResult {
		t.Helper()
		rs := submit(file)
		if got := status(rs); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: %v", file, got)
		}
		return rs
	}
	// 1. One delivery recognizes revenue and cost; a second notice of the
	// same delivery from another system is held instead of recognized again.
	delivery := expect("01-delivery.jsonl", "COMPLETED/RECOGNIZE", "HELD/COVERAGE_CONFLICT")
	if n := len(delivery[0].Decision.Recognitions); n != 2 {
		t.Fatal("expected revenue and cost", n)
	}
	// 3. One recognition, three parties, agency collection.
	mp := expect("03-marketplace.jsonl", "COMPLETED/RECOGNIZE")[0].Decision.Recognitions[0]
	if mp.Amount != "10000" || mp.Lines[1].Party != "merchant:1" || mp.Lines[0].Party != "psp:1" {
		t.Fatal(mp)
	}
	// 4. A failed payment is a recorded decision with no journal.
	if r := expect("04-payment-failed.jsonl", "COMPLETED/NO_POSTING_REQUIRED")[0]; r.Decision.Reason == "" {
		t.Fatal(r)
	}
	dismissAttempt(t, ctx, c, p, "billing", "notice-1001", 1)
	must(closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
	// 2. A month of campaign awards is recognized once as a scope in
	// January, covering December; a rerun for the same scope is held.
	rebate := expect("02-campaign-rebate.jsonl", "COMPLETED/RECOGNIZE", "HELD/COVERAGE_CONFLICT")
	if cov := rebate[0].Decision.Recognitions[0].Coverage; rebate[0].AccountingDate != "2027-01-05" || cov.Count != 10000 || cov.Keys[0] != "beneficiary=partner:1|campaign_id=winter|period=2026-12" {
		t.Fatal(rebate[0])
	}
	// 5. A partial payment settles part of the receivable.
	expect("05-partial-payment.jsonl", "COMPLETED/RECOGNIZE")
	// 6. A reduction is a new recognition linked to the original, not an edit.
	expect("06-correction.jsonl", "COMPLETED/RECOGNIZE")
	series, err := Series(ctx, c, p.Entity, p.Book, "dispatch", "d1", "sales")
	must(err)
	if len(series) != 2 || series[1].Effect != "-2000" || series[1].Balance != "18000" {
		t.Fatal(series)
	}
	// 7. A delivery that happened in closed December is held with its
	// occurrence date; nothing is posted into December or moved to January.
	late := expect("07-late-event.jsonl", "HELD/CLOSED_PERIOD")[0]
	if late.AccountingDate != "2026-12-28" || late.Hold.ClosedThrough != "2026-12" {
		t.Fatal(late)
	}
	// 8. Externally calculated tax is posted as supplied and kept on the event.
	taxed := expect("08-external-tax.jsonl", "COMPLETED/RECOGNIZE")[0].Decision.Recognitions[0]
	if taxed.Amount != "20000" || taxed.Effect != "20000" || taxed.Lines[2].Account != "tax_received" || taxed.Lines[2].Amount != "2000" {
		t.Fatal(taxed)
	}
	s, err := Lookup(ctx, c, "demo", "billing", "invoice-2")
	must(err)
	if tax := s.Event.Taxes[0]; tax.CalculatedBy != "billing" || tax.Rate != "0.1" || tax.Status != "final" {
		t.Fatal(tax)
	}

	r, err := MonthEnd(ctx, c, p.Entity, p.Book, "2027-01")
	must(err)
	remaining := map[string]string{}
	for _, i := range r.Items {
		remaining[i.Account+" "+i.Keys[0]] = i.Remaining
	}
	if !reflect.DeepEqual(remaining, map[string]string{
		"ar delivery:1001": "6000", "ap delivery:1001": "15000", "psp order:mp-1": "10000", "merchant_payable order:mp-1": "9000",
		"rebate_payable beneficiary=partner:1|campaign_id=winter|period=2026-12": "1000000", "ar invoice:2": "22000",
	}) {
		t.Fatal(remaining)
	}
	dec, err := MonthEnd(ctx, c, p.Entity, p.Book, "2026-12")
	must(err)
	if !dec.Closed || len(dec.Items) != 4 {
		t.Fatal("closed December changed", dec)
	}
	trace, err := Trace(ctx, c, p.Entity, p.Book, "order:1001")
	must(err)
	if len(trace) != 5 || trace[4].Event.References[0].Relation != "corrects" {
		t.Fatal(len(trace))
	}
	held, err := Held(ctx, c, p.Entity, p.Book, "2026-12")
	must(err)
	if len(held) != 2 {
		t.Fatal(held)
	}
}

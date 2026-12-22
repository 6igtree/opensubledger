package accounting

import (
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestAdjustmentOpenItem(t *testing.T) {
	ctx, c, c2 := testDB(t)
	p := paymentPolicy(t)
	p.Recognition[0].Measure = &Measure{[]string{"revenue"}, "credit"}
	p.Rules = append(p.Rules, Rule{ID: "extra", Event: "fee.adjust", Purpose: "service", Series: &SeriesOperation{"adjust", "service", "fee", "increase"},
		Postings: []Posting{{Account: "ar", Side: "debit", Amount: "fee", Party: "customer", Item: "open"}, {Account: "revenue", Side: "credit", Amount: "fee"}}})
	requireSuccess(t, Apply(ctx, c, p))
	origin := paymentExample(t, "service")[0]
	extra := changeFee(origin, "extra", "adjust", "2000")
	extra.Attributes = map[string]string{"reason_code": "additional_work"}
	const key = "adjustment/product/extra"
	capture := paymentExample(t, "collection")[1]
	capture.Amounts = amounts("gross", "500")
	capture.Allocations = []Allocation{{key, "service", "500"}}
	submit := func(e Event, want string) {
		t.Helper()
		s, err := post(ctx, c, e)
		requireSuccess(t, err)
		if b := only(t, s); b.Status != want {
			t.Fatalf("%s: %+v failure=%+v", e.ID, b, b.Failure)
		}
	}
	submit(origin, StatusCompleted)
	submit(capture, StatusWaiting)
	submit(extra, StatusCompleted)
	submit(extra, StatusCompleted)
	if n, err := ResumeDependencies(ctx, c); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
	dec, err := MonthEnd(ctx, c, p.Entity, p.Book, "2026-12")
	requireSuccess(t, err)
	if len(dec.Items) != 2 {
		t.Fatal(dec.Items)
	}
	var found bool
	for _, i := range dec.Items {
		if i.EventID == extra.ID && reflect.DeepEqual(i.Keys, []string{key}) && i.Remaining == "2000" {
			found = true
		}
	}
	if !found {
		t.Fatal(dec.Items)
	}
	var count int
	requireSuccess(t, c.QueryRow(ctx, "SELECT count(*) FROM recognition_coverage WHERE purpose='service'").Scan(&count))
	if count != 1 {
		t.Fatal("adjustment claimed coverage", count)
	}
	// Both payments fit separately, but together would exceed the remaining 1500.
	results := make(chan string, 2)
	for i, db := range []*pgx.Conn{c, c2} {
		e := capture
		e.ID = []string{"a", "b"}[i]
		e.Coverage = &Coverage{Items: []string{"capture:" + e.ID}}
		e.Amounts = amounts("gross", "1000")
		e.Allocations = []Allocation{{key, "service", "1000"}}
		go func() {
			s, err := post(ctx, db, e)
			if err != nil || len(s.Books) != 1 {
				t.Error(err)
				results <- ""
				return
			}
			results <- s.Books[0].Status
		}()
	}
	statuses := map[string]int{}
	for range 2 {
		statuses[<-results]++
	}
	if statuses[StatusCompleted] != 1 || statuses[StatusFailed] != 1 {
		t.Fatal(statuses)
	}
	jan, err := MonthEnd(ctx, c, p.Entity, p.Book, "2027-01")
	requireSuccess(t, err)
	remaining := map[string]string{}
	for _, i := range jan.Items {
		if i.Account == "ar" {
			remaining[i.EventID] = i.Remaining
		}
	}
	if remaining[origin.ID] != "10000" || remaining[extra.ID] != "500" {
		t.Fatal(jan.Items)
	}
	for _, e := range []Event{extra, capture} {
		_, err := Replay(ctx, c, p.Entity, p.Book, e.Source, e.ID)
		requireSuccess(t, err)
	}
	again, err := MonthEnd(ctx, c, p.Entity, p.Book, "2026-12")
	requireSuccess(t, err)
	if !reflect.DeepEqual(again, dec) {
		t.Fatal("closed snapshot changed")
	}
}

// The policy selects a refund liability after collection. The sale's
// receivable stays settled, even when the refund arrives out of order.
func TestAdjustmentRefund(t *testing.T) {
	ctx, c, _ := testDB(t)
	p := paymentPolicy(t)
	p.Recognition[0].Measure = &Measure{[]string{"revenue"}, "credit"}
	p.Accounts = append(p.Accounts, Account{Code: "refund", Name: "Refund payable", Type: "liability", OpenItemManagement: true})
	p.Recognition = append(p.Recognition, Recognizing{Purpose: "refund_payment", Namespace: "refunds", Coverage: "item"})
	p.Rules = append(p.Rules,
		Rule{ID: "discount", Event: "fee.adjust", Purpose: "service", Series: &SeriesOperation{"adjust", "service", "fee", "decrease"},
			Postings: []Posting{{Account: "revenue", Side: "debit", Amount: "fee"}, {Account: "refund", Side: "credit", Amount: "fee", Party: "customer", Item: "open"}}},
		Rule{ID: "refund", Event: "refund.paid", Purpose: "refund_payment",
			Postings: []Posting{{Account: "refund", Side: "debit", Amount: "fee", Party: "customer", Item: "settle"}, {Account: "bank", Side: "credit", Amount: "fee"}}})
	requireSuccess(t, Apply(ctx, c, p))
	origin := paymentExample(t, "service")[0]
	capture := paymentExample(t, "collection")[1]
	discount := changeFee(origin, "discount", "adjust", "2000")
	discount.OccurredAt = "2027-01-20T00:00:00+09:00"
	refund := discount
	refund.Source, refund.ID, refund.Type = "bank", "rf1", "refund.paid"
	refund.OccurredAt = "2027-02-01T00:00:00+09:00"
	refund.References = nil
	refund.Coverage = &Coverage{Items: []string{"refund:1"}}
	refund.Allocations = []Allocation{{"adjustment/product/discount", "service", "2000"}}
	subs, err := postAll(ctx, c, origin, capture, refund, discount)
	requireSuccess(t, err)
	for _, s := range subs {
		if b := only(t, s); b.Status != StatusCompleted {
			t.Fatalf("%s: %+v %+v", s.Event.ID, b, b.Failure)
		}
	}
	for _, month := range []string{"2027-01", "2027-02"} {
		r, err := MonthEnd(ctx, c, p.Entity, p.Book, month)
		requireSuccess(t, err)
		var outstanding bool
		for _, i := range r.Items {
			if i.Account == "ar" {
				t.Fatal("collection was undone", i)
			}
			if i.Account == "refund" {
				outstanding = true
				if i.Side != "credit" || i.Remaining != "2000" || i.Party != "customer:7" {
					t.Fatal(i)
				}
			}
		}
		if outstanding != (month == "2027-01") {
			t.Fatal(month, r.Items)
		}
	}
}

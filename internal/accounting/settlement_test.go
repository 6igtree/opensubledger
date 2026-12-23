package accounting

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func receiptExample(t *testing.T, name string) Event {
	t.Helper()
	e, err := DecodeEvent(itemFile(t, name+".json"))
	requireSuccess(t, err)
	return e
}

func TestSettlementDifference(t *testing.T) {
	p, err := Parse(itemFile(t, "policy.yaml"))
	requireSuccess(t, err)
	for _, tc := range []struct{ received, allocated, debit string }{
		{"7700", "7999", "8000"}, {"7700", "8001", "8000"}, {"7600", "8000", "7900"}, {"7800", "8000", "8100"},
	} {
		e := receiptExample(t, "receipt-fee")
		e.Amounts["received"] = AmountFact{Value: tc.received}
		e.Allocations[0].Amount = tc.allocated
		_, err := p.Evaluate(e)
		diff, ok := errors.AsType[*SettlementDifference](err)
		if !ok || *diff != (SettlementDifference{"receipt-with-fee", "JPY", "8000", tc.allocated, tc.debit, "8000"}) {
			t.Fatal(tc, err)
		}
	}
}

func TestReceiptReconciliation(t *testing.T) {
	for _, kind := range []string{"fee", "excess"} {
		t.Run(kind, func(t *testing.T) {
			ctx, c, _ := testDB(t)
			p, err := Parse(itemFile(t, "policy.yaml"))
			requireSuccess(t, err)
			requireSuccess(t, Apply(ctx, c, p))
			submit := func(e Event, want string) BookResult {
				t.Helper()
				s, err := post(ctx, c, e)
				requireSuccess(t, err)
				b := only(t, s)
				if b.Status != want {
					t.Fatalf("%s: %+v %+v", e.ID, b, b.Failure)
				}
				return b
			}
			submit(receiptExample(t, "delivery"), StatusCompleted)
			requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
			submit(receiptExample(t, "receipt"), StatusCompleted)
			requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2027-01"))
			before, err := MonthEnd(ctx, c, p.Entity, p.Book, "2027-01")
			requireSuccess(t, err)
			bad := receiptExample(t, "receipt-"+kind)
			bad.ID = "unexplained"
			bad.Amounts["received"] = AmountFact{Value: "7900"}
			held := submit(bad, StatusHeld)
			if held.Decision != nil || held.Hold.Reason != HoldSettlementDifference || held.Hold.Difference == nil || held.Hold.Difference.Allocated != "8000" || !reflect.DeepEqual(held, submit(bad, StatusHeld)) {
				t.Fatal(held)
			}
			assertCounts(t, ctx, c, 2, 3)
			if err := closeForTest(ctx, c, p.Entity, p.Book, "2027-02"); !errors.Is(err, ErrUnresolved) {
				t.Fatal(err)
			}
			dismissAttempt(t, ctx, c, p, bad.Source, bad.ID, 1)
			fixed := receiptExample(t, "receipt-"+kind)
			fixed.Allocations[0].Amount = "8000.00"
			stored, err := post(ctx, c, fixed)
			requireSuccess(t, err)
			if b := only(t, stored); b.Status != StatusCompleted {
				t.Fatal(b, b.Failure)
			}
			if stored.Event.Allocations[0].Amount != "8000" {
				t.Fatal("stored without normalization")
			}
			_, err = Replay(ctx, c, p.Entity, p.Book, fixed.Source, fixed.ID)
			requireSuccess(t, err)
			requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, "2027-02"))
			after, err := MonthEnd(ctx, c, p.Entity, p.Book, "2027-01")
			requireSuccess(t, err)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("prior snapshot changed")
			}
			r, err := MonthEnd(ctx, c, p.Entity, p.Book, "2027-02")
			requireSuccess(t, err)
			net := map[string]string{}
			for _, b := range r.Balances {
				net[b.Account] = b.Net
			}
			if net["ar"] != "0" {
				t.Fatal(net)
			}
			if kind == "fee" {
				if net["bank"] != "19700" || net["bank_fee"] != "300" || len(r.Items) != 1 {
					t.Fatal(r)
				}
			} else {
				if net["bank"] != "20500" || net["deposit"] != "-500" || len(r.Items) != 2 {
					t.Fatal(r)
				}
				i := r.Items[1]
				if i.Account != "deposit" || i.Party != "buyer:1" || i.Remaining != "500" || i.Keys[0] != "deposit:2" {
					t.Fatal(i)
				}
			}
		})
	}
}

// Even a balanced plan cannot replace the bank's fee or allocation.
func TestSettlementSourceGuard(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, err := Parse(itemFile(t, "policy.yaml"))
	requireSuccess(t, err)
	requireSuccess(t, Apply(ctx, c, p))
	_, err = post(ctx, c, receiptExample(t, "delivery"))
	requireSuccess(t, err)
	e := receiptExample(t, "receipt-fee")
	for _, what := range []string{"amount", "swapped fields", "account", "side", "item", "allocations"} {
		d, err := p.Evaluate(e)
		requireSuccess(t, err)
		lines := d.Recognitions[0].Lines
		want := "settlement line differs"
		switch what {
		case "amount":
			lines[0].Amount, lines[1].Amount = "7900", "100"
		case "swapped fields":
			lines[0].Field, lines[1].Field = lines[1].Field, lines[0].Field
			lines[0].Amount, lines[1].Amount = lines[1].Amount, lines[0].Amount
		case "account":
			lines[0].Account, lines[1].Account = lines[1].Account, lines[0].Account
		case "side":
			lines[0].Side = "credit"
		case "item":
			lines[0].Item = "open"
		case "allocations":
			want = "settlement allocations differ"
			lines[2].Allocations[0].Item = "order:2"
		}
		err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			err := insertFact(ctx, tx, e)
			if err != nil {
				return err
			}
			return record(ctx, tx, attempt{book: p.Book, number: 1, date: d.AccountingDate, version: p.Version}, p, d, e)
		})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(what, err)
		}
	}
	assertCounts(t, ctx, c, 1, 2)
}

func TestDuplicateReceiptAmounts(t *testing.T) {
	ctx, c, _ := testDB(t)
	p, err := Parse(itemFile(t, "policy.yaml"))
	requireSuccess(t, err)
	requireSuccess(t, Apply(ctx, c, p))
	for _, name := range []string{"delivery", "receipt", "receipt-fee"} {
		s, err := post(ctx, c, receiptExample(t, name))
		requireSuccess(t, err)
		if only(t, s).Status != StatusCompleted {
			t.Fatal(s)
		}
	}
	a := connectAs(t, ctx, c, RoleApprover)
	for _, kind := range []string{"allocation", "value", "different", "target", "partial", "extra"} {
		e := receiptExample(t, "receipt-fee")
		e.ID = kind
		if kind != "allocation" && kind != "value" {
			e.OccurredAt = "2027-03-01T10:00:00+09:00"
		}
		switch kind {
		case "allocation":
			e.Allocations[0].Amount = "8000.00"
		case "value":
			e.Amounts["applied"] = AmountFact{Value: "8000.00"}
		case "different":
			e.Amounts["fee"] = AmountFact{Value: "301"}
			e.Amounts["received"] = AmountFact{Value: "7699"}
		case "target":
			e.Allocations[0].Item = "order:2"
		case "extra":
			e.Amounts["other"] = AmountFact{Value: "1"}
		case "partial":
			e.Coverage.Items = append(e.Coverage.Items, "deposit:3")
		}
		s, err := post(ctx, c, e)
		requireSuccess(t, err)
		if b := only(t, s); b.Status != StatusHeld || b.Hold.Reason != HoldCoverageConflict {
			t.Fatal(b)
		}
		_, err = Resolve(ctx, a, p.Entity, p.Book, e.Source, e.ID, 1, "check-"+kind, "", 0, "alice", "compared with bank record")
		if kind == "allocation" || kind == "value" {
			requireSuccess(t, err)
			v, err := Lookup(ctx, c, p.Entity, e.Source, e.ID)
			requireSuccess(t, err)
			if !sameEvent(e, v.Event) {
				t.Fatal("changed duplicate payload")
			}
		} else if err == nil {
			t.Fatal("dismissed", kind)
		}
	}
	for _, month := range []string{"2026-12", "2027-01", "2027-02"} {
		requireSuccess(t, closeForTest(ctx, c, p.Entity, p.Book, month))
	}
	if err := closeForTest(ctx, c, p.Entity, p.Book, "2027-03"); !errors.Is(err, ErrUnresolved) {
		t.Fatal(err)
	}
	sameID := receiptExample(t, "receipt-fee")
	sameID.Allocations[0].Amount = "8000.00"
	if _, err := post(ctx, c, sameID); err != nil {
		t.Fatal("the writing of an amount made another event", err)
	}
	sameID.Allocations[0].Amount = "7999"
	if _, err := post(ctx, c, sameID); !errors.Is(err, ErrConflictingEvent) {
		t.Fatal("same-ID payload conflict lost", err)
	}
}

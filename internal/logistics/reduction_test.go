package logistics

import (
	"github.com/6igtree/opensubledger/internal/ledger"
	"testing"
)

func FuzzReduction(f *testing.F) {
	f.Add(int64(20000), int64(19000), int64(2000))
	f.Add(int64(100), int64(100), int64(100))
	f.Add(int64(100), int64(0), int64(101))
	f.Add(int64(1<<63-1), int64(1<<63-1), int64(1<<63-1))
	f.Fuzz(func(t *testing.T, fare, paid, cut int64) {
		if fare <= 0 || paid < 0 || paid > fare || cut <= 0 {
			return
		}
		i := Item{Shipper: "s", FareDate: "2026-12-15", Fare: fare, Receivable: fare - paid}
		e := Event{Type: "fare.reduced", Shipper: "s", Date: "2027-01-01"}
		var entries []ledger.Entry
		err := i.apply(e, cut, &entries)
		if cut > fare {
			if err == nil || len(entries) != 0 {
				t.Fatal("excessive reduction accepted")
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if i.Fare != fare-cut || i.Receivable != max(i.Fare-paid, 0) || i.RefundDue != max(paid-i.Fare, 0) {
			t.Fatal(i)
		}
		left := cut
		for _, row := range entries {
			if row.Yen <= 0 || row.Yen > left || row.Debit != "delivery_revenue" {
				t.Fatal(row)
			}
			left -= row.Yen
		}
		if left != 0 {
			t.Fatalf("unposted amount %d", left)
		}
	})
}

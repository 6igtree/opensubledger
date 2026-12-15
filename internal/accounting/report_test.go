package accounting

import (
	"bytes"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func itemFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../examples/open-items/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAllocationAmounts(t *testing.T) {
	p, err := Parse(itemFile(t, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := DecodeEvent(itemFile(t, "receipt.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range [][]Allocation{nil, {{"a", "b", 0}}, {{"a", "b", 11999}}, {{"a", "b", 12001}}, {{"a", "b", 10000}, {"a", "b", 2000}}} {
		e.Allocations = a
		if _, err := p.Evaluate(e); err == nil {
			t.Fatal(a)
		}
	}
}

func TestMonthEnd(t *testing.T) {
	ctx, c, c2 := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p, err := Parse(itemFile(t, "policy.yaml"))
	must(err)
	must(Apply(ctx, c, p))
	read := func(name string) Event {
		e, err := DecodeEvent(itemFile(t, name+".json"))
		must(err)
		return e
	}
	post := func(e Event) { t.Helper(); _, err := Post(ctx, c, e); must(err) }
	report := func(month string) Report {
		t.Helper()
		r, err := MonthEnd(ctx, c, p.Entity, p.Book, month)
		must(err)
		return r
	}
	closeMonth := func(month string) { must(closeForTest(ctx, c, p.Entity, p.Book, month)) }
	delivery := read("delivery")
	post(delivery)
	early := read("receipt")
	early.Date = "2026-11-30"
	if _, err := Post(ctx, c, early); err == nil {
		t.Fatal("allocated before recognition")
	}
	closeMonth("2026-12")
	dec := report("2026-12")
	if !dec.Closed || len(dec.Items) != 2 || dec.Items[0].Remaining != 15000 || dec.Items[1].Remaining != 20000 {
		t.Fatal(dec)
	}
	payment := read("payment")
	post(payment)
	post(payment)
	for _, change := range []func(*Event){
		func(e *Event) { e.Attributes["customer"] = "other" },
		func(e *Event) { e.Allocations[0].Purpose = "outsourcing" },

		func(e *Event) {
			e.Allocations = []Allocation{{"order:1", "service", 11000}, {"missing", "service", 1000}}
		},
	} {
		bad := read("receipt")
		change(&bad)
		if _, err := Post(ctx, c, bad); err == nil {
			t.Fatal(bad)
		}
		if _, err := Lookup(ctx, c, bad); err == nil {
			t.Fatal("partially committed")
		}
	}
	errs := make(chan error, 2)
	for n, db := range []*pgx.Conn{c, c2} {
		e := read("receipt")
		if n == 1 {
			e.ID = "alt"
			e.Subject = "deposit:alt"
		}
		go func() { _, err := Post(ctx, db, e); errs <- err }()
	}
	a, b := <-errs, <-errs
	if (a == nil) == (b == nil) {
		t.Fatalf("expected one winner: %v %v", a, b)
	}
	jan := report("2027-01")
	if jan.Closed || len(jan.Items) != 1 || jan.Items[0].Remaining != 8000 {
		t.Fatal(jan)
	}
	want := []Balance{{"ap", "15000", "15000", "0"}, {"ar", "20000", "12000", "8000"}, {"bank", "12000", "15000", "-3000"}, {"expense", "15000", "0", "15000"}, {"revenue", "0", "20000", "-20000"}}
	if !reflect.DeepEqual(jan.Balances, want) {
		t.Fatal(jan)
	}
	var before bytes.Buffer
	must(JournalCSV(ctx, c, p.Entity, p.Book, "2027-01", &before))
	closeMonth("2027-01")
	if _, err := c.Exec(ctx, "DELETE FROM accounting_snapshots"); err == nil {
		t.Fatal("deleted immutable snapshots")
	}
	closeMonth("2026-12")
	if !reflect.DeepEqual(dec, report("2026-12")) {
		t.Fatal("closed snapshot changed")
	}
	var csv bytes.Buffer
	must(JournalCSV(ctx, c, p.Entity, p.Book, "2027-01", &csv))
	if !bytes.Equal(before.Bytes(), csv.Bytes()) {
		t.Fatal("CSV changed on close")
	}
	if strings.Count(csv.String(), "\n") != 5 || !strings.Contains(csv.String(), "transfer-1,transfer:1,payment,payout,1,ap,debit,15000,carrier:1") {
		t.Fatal(csv.String())
	}
	delivery.ID = "second"
	delivery.Subject = "order:2"
	delivery.Date = "2027-02-01"
	post(delivery)
	final := read("receipt")
	final.Subject = "deposit:final"
	final.ID = "final"
	final.Date = "2027-02-02"
	final.Allocations = []Allocation{{"order:1", "service", 8000}, {"order:2", "service", 4000}}
	post(final)
	post(final)
	if _, err := Replay(ctx, c, final); err != nil {
		t.Fatal(err)
	}
	feb := report("2027-02")
	if len(feb.Items) != 2 || feb.Items[1].Subject != "order:2" || feb.Items[1].Remaining != 16000 {
		t.Fatal(feb)
	}
	if report("2027-01").Items[0].Remaining != 8000 {
		t.Fatal("changed January")
	}
}

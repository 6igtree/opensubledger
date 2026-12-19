package accounting

import (
	"bytes"
	"fmt"
	"os"
	"reflect"
	"slices"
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
	for _, a := range [][]Allocation{nil, {{"a", "b", "0"}}, {{"a", "b", "11999"}}, {{"a", "b", "12001"}}, {{"a", "b", "10000"}, {"a", "b", "2000"}}, {{"a", "b", "12000.5"}}} {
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
	mustPost := func(e Event) { t.Helper(); _, err := post(ctx, c, e); must(err) }
	report := func(month string) Report {
		t.Helper()
		r, err := MonthEnd(ctx, c, p.Entity, p.Book, month)
		must(err)
		return r
	}
	closeMonth := func(month string) { must(closeForTest(ctx, c, p.Entity, p.Book, month)) }
	delivery := read("delivery")
	mustPost(delivery)
	early := read("receipt")
	early.ID, early.OccurredAt = "early", "2026-12-14T10:00:00+09:00"
	early.Coverage = &Coverage{Items: []string{"deposit:early"}}
	if s, err := post(ctx, c, early); err != nil || only(t, s).Status != StatusFailed {
		t.Fatal("allocated before recognition", s, err)
	}
	dismissAttempt(t, ctx, c, p, early.Source, early.ID, 1)
	closeMonth("2026-12")
	dec := report("2026-12")
	if !dec.Closed || len(dec.Items) != 2 || dec.Items[0].Remaining != "20000" || dec.Items[1].Remaining != "15000" {
		t.Fatal(dec)
	}
	payment := read("payment")
	mustPost(payment)
	mustPost(payment)
	for n, change := range []func(*Event){
		func(e *Event) { e.Parties[0].ID = "other" },
		func(e *Event) { e.Allocations[0].Purpose = "outsourcing" },

		func(e *Event) {
			e.Allocations = []Allocation{{"order:1", "service", "11000"}, {"missing", "service", "1000"}}
		},
	} {
		bad := read("receipt")
		change(&bad)
		bad.ID = fmt.Sprintf("bad%d", n)
		bad.Coverage = &Coverage{Items: []string{"deposit:" + bad.ID}}
		s, err := post(ctx, c, bad)
		want := StatusFailed
		if n == 2 {
			want = StatusWaiting
		}
		if b := only(t, s); err != nil || b.Status != want || b.Decision != nil {
			t.Fatal("partially committed", bad, s, err)
		}
	}
	// Two receipts race for the same remainder: one posts, the other fails
	// in the book under the database's remainder check.
	statuses := make(chan string, 2)
	for n, db := range []*pgx.Conn{c, c2} {
		e := read("receipt")
		if n == 1 {
			e.ID = "alt"
			e.Coverage = &Coverage{Items: []string{"deposit:alt"}}
		}
		go func() {
			s, err := post(ctx, db, e)
			if err != nil {
				statuses <- err.Error()
				return
			}
			statuses <- s.Books[0].Status
		}()
	}
	if got := []string{<-statuses, <-statuses}; !slices.Contains(got, StatusCompleted) || !slices.Contains(got, StatusFailed) {
		t.Fatalf("expected one winner: %v", got)
	}
	jan := report("2027-01")
	if jan.Closed || len(jan.Items) != 1 || jan.Items[0].Remaining != "8000" {
		t.Fatal(jan)
	}
	want := []Balance{{"ap", "15000", "15000", "0"}, {"ar", "20000", "12000", "8000"}, {"bank", "12000", "15000", "-3000"}, {"expense", "15000", "0", "15000"}, {"revenue", "0", "20000", "-20000"}}
	if !reflect.DeepEqual(jan.Balances, want) {
		t.Fatal(jan)
	}
	var before bytes.Buffer
	must(JournalCSV(ctx, c, p.Entity, p.Book, "2027-01", &before))
	failed, err := Held(ctx, c, p.Entity, p.Book, "2027-01")
	must(err)
	if len(failed) != 4 {
		t.Fatal(failed)
	}
	for _, s := range failed {
		dismissAttempt(t, ctx, c, p, s.Event.Source, s.Event.ID, 1)
	}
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
	if strings.Count(csv.String(), "\n") != 5 || !strings.Contains(csv.String(), "2027-01-20,bank,transfer-1,payment,payout,1,ap,debit,15000,JPY,carrier:1") {
		t.Fatal(csv.String())
	}
	delivery.ID = "second"
	delivery.Coverage = &Coverage{Items: []string{"order:2"}}
	delivery.OccurredAt = "2027-02-01T10:00:00+09:00"
	mustPost(delivery)
	final := read("receipt")
	final.Coverage = &Coverage{Items: []string{"deposit:final"}}
	final.ID = "final"
	final.OccurredAt = "2027-02-02T10:00:00+09:00"
	final.Allocations = []Allocation{{"order:1", "service", "8000"}, {"order:2", "service", "4000"}}
	mustPost(final)
	mustPost(final)
	if _, err := Replay(ctx, c, final.Entity, p.Book, final.Source, final.ID); err != nil {
		t.Fatal(err)
	}
	feb := report("2027-02")
	if len(feb.Items) != 2 || feb.Items[0].Keys[0] != "order:2" || feb.Items[0].Remaining != "16000" || feb.Items[1].Account != "ap" {
		t.Fatal(feb)
	}
	if report("2027-01").Items[0].Remaining != "8000" {
		t.Fatal("changed January")
	}
}

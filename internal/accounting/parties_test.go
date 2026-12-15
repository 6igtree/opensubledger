package accounting

import (
	"bytes"
	"strings"
	"testing"
)

func TestPartyLedger(t *testing.T) {
	ctx, c, _ := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	data := itemFile(t, "parties.yaml")
	p, err := Parse(itemFile(t, "strict.yaml"))
	must(err)
	must(Apply(ctx, c, p))
	delivery, err := DecodeEvent(itemFile(t, "delivery.json"))
	setParty := func(role, id string) {
		parties := []PartyRole{}
		for _, x := range delivery.Parties {
			if x.Role != role {
				parties = append(parties, x)
			}
		}
		delivery.Parties = append(parties, PartyRole{role, id})
	}
	must(err)
	if _, err = post(ctx, c, delivery); err == nil {
		t.Fatal("posted unregistered party")
	}
	must(ImportParties(ctx, c, bytes.Replace(data, []byte("entity: example"), []byte("entity: other"), 1)))
	if _, err = post(ctx, c, delivery); err == nil {
		t.Fatal("cross-entity party")
	}
	must(ImportParties(ctx, c, data))
	must(ImportParties(ctx, c, data))
	for _, change := range [][2]string{{"00101", "other"}, {"青空商事", "other"}, {"00702", "00701"}} {
		if ImportParties(ctx, c, []byte(strings.Replace(string(data), change[0], change[1], 1))) == nil {
			t.Fatal(change)
		}
	}
	setParty("customer", "carrier:1")
	if _, err = post(ctx, c, delivery); err == nil {
		t.Fatal("supplier used as customer")
	}
	setParty("customer", "buyer:1")
	_, err = post(ctx, c, delivery)
	must(err)
	must(closeForTest(ctx, c, p.Entity, p.Book, "2026-12"))
	for _, file := range []string{"receipt.json", "payment.json"} {
		e, err := DecodeEvent(itemFile(t, file))
		must(err)
		_, err = post(ctx, c, e)
		must(err)
	}
	r, err := PartyBalances(ctx, c, p.Entity, p.Book, "2026-12")
	must(err)
	if !r.Closed || len(r.Rows) != 2 || r.Rows[0].Name != "青空商事" || r.Rows[0].AccountName != "売掛金" || r.Rows[0].Remaining != "20000" || r.Rows[1].Remaining != "15000" {
		t.Fatal(r)
	}
	r, err = PartyBalances(ctx, c, p.Entity, p.Book, "2027-01")
	must(err)
	if r.Closed || len(r.Rows) != 1 || r.Rows[0].Remaining != "8000" {
		t.Fatal(r)
	}
	delivery.OccurredAt, delivery.ID, delivery.Coverage = "2027-01-31T10:00:00+09:00", "delivery-2", &Coverage{Items: []string{"order:2"}}
	setParty("supplier", "buyer:1")
	_, err = post(ctx, c, delivery)
	must(err)
	r, err = PartyBalances(ctx, c, p.Entity, p.Book, "2027-01")
	must(err)
	if len(r.Rows) != 2 || r.Rows[0].Party != "buyer:1" || r.Rows[0].Remaining != "15000" || r.Rows[1].Remaining != "28000" || len(r.Rows[1].Items) != 2 {
		t.Fatal(r)
	}
	p.Rules[0].Postings[0].Item = ""
	if p.Validate() == nil {
		t.Fatal("missing open item")
	}
	p.Accounts[0].OpenItemManagement = false
	must(p.Validate())
	p.Rules[0].Postings[0].Party = ""
	if p.Validate() == nil {
		t.Fatal("missing party")
	}
}

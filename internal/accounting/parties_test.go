package accounting

import (
	"bytes"
	"slices"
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
	failed := func(s Submission, err error, why string) {
		t.Helper()
		if err != nil || only(t, s).Status != StatusFailed {
			t.Fatal(why, s, err)
		}
	}
	s, err := post(ctx, c, delivery)
	failed(s, err, "posted unregistered party")
	must(ImportParties(ctx, c, bytes.Replace(data, []byte("entity: example"), []byte("entity: other"), 1)))
	retried, err := Retry(ctx, c, delivery.Entity, p.Book, delivery.Source, delivery.ID, "after-other-entity", 0)
	if err != nil || retried.Result.Status != StatusFailed {
		t.Fatal("cross-entity party", retried, err)
	}
	must(ImportParties(ctx, c, data))
	must(ImportParties(ctx, c, data))
	for _, change := range [][2]string{{"00101", "other"}, {"青空商事", "other"}, {"00702", "00701"}} {
		if ImportParties(ctx, c, []byte(strings.Replace(string(data), change[0], change[1], 1))) == nil {
			t.Fatal(change)
		}
	}
	original := delivery
	delivery.ID, delivery.Coverage = "wrong-role", &Coverage{Items: []string{"order:wrong"}}
	delivery.Parties = slices.Clone(original.Parties)
	setParty("customer", "carrier:1")
	s, err = post(ctx, c, delivery)
	failed(s, err, "supplier used as customer")
	// The master data is fixed: the original event now posts on retry.
	delivery = original
	retried, err = Retry(ctx, c, delivery.Entity, p.Book, delivery.Source, delivery.ID, "after-directory", 0)
	if err != nil || retried.Result.Status != StatusCompleted || len(retried.Result.Earlier) != 2 {
		t.Fatal(retried, err)
	}
	dismissAttempt(t, ctx, c, p, delivery.Source, "wrong-role", 1)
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

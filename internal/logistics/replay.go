// Package logistics replays one ordered, single-book JPY event stream.
package logistics

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"time"

	"github.com/6igtree/opensubledger/internal/ledger"
)

type Event struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Date      string `json:"date"`
	Delivery  string `json:"delivery"`
	Shipper   string `json:"shipper"`
	Carrier   string `json:"carrier"`
	Reference string `json:"reference"`
	Fare      int64  `json:"fare"`
	Cost      int64  `json:"cost"`
	Amount    int64  `json:"amount"`
}

type Item struct {
	Shipper, Carrier, Invoice, Completed string
	Fare, Receivable, Payable            int64
}

type Snapshot struct {
	Entries []ledger.Entry
	Items   map[string]Item
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// Replay validates the entire stream, returning the requested closed month's
// activity and cumulative open items. Later events cannot alter that snapshot.
func Replay(r io.Reader, month string) (Snapshot, error) {
	var result Snapshot
	items := map[string]Item{}
	seen := map[string]Event{}
	refs := map[string]bool{}
	var current string
	var entries []ledger.Entry
	scanner := bufio.NewScanner(r)
	for line := 1; scanner.Scan(); line++ {
		fail := func(msg string) (Snapshot, error) { return Snapshot{}, fmt.Errorf("line %d: %s", line, msg) }
		var e Event
		dec := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			return fail(err.Error())
		}
		if dec.Decode(new(any)) != io.EOF {
			return fail("expected one event per line")
		}
		if !identifier.MatchString(e.ID) {
			return fail("invalid event id")
		}
		if old, ok := seen[e.ID]; ok {
			if old != e {
				return fail("event id reused with changed data")
			}
			continue
		}
		seen[e.ID] = e
		date, err := time.Parse("2006-01-02", e.Date)
		if err != nil {
			return fail("invalid date")
		}
		period := e.Date[:7]
		if current == "" {
			current = period
		}
		if period != current {
			return fail("expected open month " + current)
		}
		if e.Type == "period.closed" {
			if date.AddDate(0, 0, 1).Day() != 1 || e != (Event{ID: e.ID, Type: e.Type, Date: e.Date}) {
				return fail("expected a month-end close without transaction fields")
			}
			if current == month {
				result = Snapshot{entries, make(map[string]Item, len(items))}
				for k, v := range items {
					result.Items[k] = v
				}
			}
			entries = nil
			current = date.AddDate(0, 0, 1).Format("2006-01")
			continue
		}
		if !identifier.MatchString(e.Delivery) {
			return fail("invalid delivery id")
		}
		item, exists := items[e.Delivery]
		post := func(party, debit, credit string, yen int64) {
			entries = append(entries, ledger.Entry{Date: e.Date, Event: e.ID, Subject: e.Delivery, Party: party, Reference: e.Reference, Debit: debit, Credit: credit, Yen: yen})
		}
		if e.Type == "delivery.completed" {
			if exists {
				return fail("delivery already recognized")
			}
			if !identifier.MatchString(e.Shipper) || !identifier.MatchString(e.Carrier) || e.Fare <= 0 || e.Cost <= 0 || e.Amount != 0 || e.Reference != "" {
				return fail("expected confirmed fare, cost and both parties")
			}
			items[e.Delivery] = Item{Completed: e.Date, Fare: e.Fare, Shipper: e.Shipper, Carrier: e.Carrier, Receivable: e.Fare, Payable: e.Cost}
			post(e.Shipper, "accounts_receivable", "delivery_revenue", e.Fare)
			post(e.Carrier, "outsourcing_expense", "accounts_payable", e.Cost)
			continue
		}
		if !exists || e.Date < item.Completed {
			return fail("missing or later delivery")
		}
		if !identifier.MatchString(e.Reference) || e.Amount <= 0 || e.Fare != 0 || e.Cost != 0 {
			return fail("expected reference and positive amount")
		}
		key := "bank/" + e.Reference
		if e.Type == "invoice.issued" {
			key = "invoice/" + e.Reference
		}
		if refs[key] {
			return fail("duplicate external reference")
		}
		refs[key] = true
		switch e.Type {
		case "invoice.issued":
			if e.Shipper != item.Shipper || e.Carrier != "" || item.Invoice != "" || e.Amount != item.Fare {
				return fail("expected a single full invoice")
			}
			item.Invoice = e.Reference
		case "bank.received":
			if e.Shipper != item.Shipper || e.Carrier != "" || e.Amount > item.Receivable {
				return fail("unmatched or excessive receipt")
			}
			item.Receivable -= e.Amount
			post(e.Shipper, "bank", "accounts_receivable", e.Amount)
		case "bank.paid":
			if e.Carrier != item.Carrier || e.Shipper != "" || e.Amount > item.Payable {
				return fail("unmatched or excessive payment")
			}
			item.Payable -= e.Amount
			post(e.Carrier, "accounts_payable", "bank", e.Amount)
		default:
			return fail("unsupported event type")
		}
		items[e.Delivery] = item
	}
	if err := scanner.Err(); err != nil {
		return Snapshot{}, err
	}
	if result.Items == nil {
		return Snapshot{}, fmt.Errorf("no close for %s", month)
	}
	return result, nil
}

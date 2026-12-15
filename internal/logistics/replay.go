// Package logistics processes one ordered, single-book JPY event stream.
package logistics

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"reflect"
	"regexp"
	"time"

	"github.com/6igtree/opensubledger/internal/ledger"
)

type Allocation struct {
	Delivery string `json:"delivery"`
	Amount   int64  `json:"amount"`
}

type Event struct {
	ID          string       `json:"id"`
	Type        string       `json:"type"`
	Date        string       `json:"date"`
	Delivery    string       `json:"delivery"`
	Shipper     string       `json:"shipper"`
	Carrier     string       `json:"carrier"`
	Reference   string       `json:"reference"`
	Fare        *int64       `json:"fare,omitempty"`
	Cost        *int64       `json:"cost,omitempty"`
	Amount      int64        `json:"amount"`
	Allocations []Allocation `json:"allocations,omitempty"`
}

type Item struct {
	Shipper, Carrier, Invoice, Completed string
	FareDate, CostDate                   string
	Fare, Receivable, Payable, RefundDue int64
}

type Snapshot struct {
	Entries []ledger.Entry
	Items   map[string]Item
}

// State is checkpointed only at month-end. Discard it on any import error.
type State struct {
	Next       string
	Items      map[string]Item
	Seen       map[string]Event
	References map[string]bool
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func Replay(r io.Reader, month string) (Snapshot, error) {
	var result Snapshot
	var state State
	err := state.Import(r, func(m string, entries []ledger.Entry) error {
		if month == m {
			result = Snapshot{entries, maps.Clone(state.Items)}
		}
		return nil
	})
	if err != nil {
		return Snapshot{}, err
	}
	if result.Items == nil {
		return Snapshot{}, fmt.Errorf("no close for %s", month)
	}
	return result, nil
}

// Import calls closeMonth for each completed period. Callers must commit all
// results atomically only if the entire input validates.
func (s *State) Import(r io.Reader, closeMonth func(string, []ledger.Entry) error) error {
	if s.Items == nil {
		s.Items = map[string]Item{}
		s.Seen = map[string]Event{}
		s.References = map[string]bool{}
	}
	var entries []ledger.Entry
	open := false
	scanner := bufio.NewScanner(r)
	for line := 1; scanner.Scan(); line++ {
		fail := func(msg string) error { return fmt.Errorf("line %d: %s", line, msg) }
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
		if old, ok := s.Seen[e.ID]; ok {
			if !reflect.DeepEqual(old, e) {
				return fail("event id reused with changed data")
			}
			continue
		}
		s.Seen[e.ID] = e
		date, err := time.Parse("2006-01-02", e.Date)
		if err != nil {
			return fail("invalid date")
		}
		period := e.Date[:7]
		if s.Next == "" {
			s.Next = period
		}
		if period != s.Next {
			return fail("expected open month " + s.Next)
		}
		if e.Type == "period.closed" {
			if date.AddDate(0, 0, 1).Day() != 1 || !reflect.DeepEqual(e, Event{ID: e.ID, Type: e.Type, Date: e.Date}) {
				return fail("expected a month-end close without transaction fields")
			}
			for id, item := range s.Items {
				if item.FareDate == "" || item.CostDate == "" {
					return fail("unconfirmed amount for " + id)
				}
			}
			s.Next = date.AddDate(0, 0, 1).Format("2006-01")
			if err := closeMonth(period, entries); err != nil {
				return err
			}
			entries = nil
			open = false
			continue
		}
		open = true
		if err := s.apply(e, &entries); err != nil {
			return fail(err.Error())
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if open {
		return fmt.Errorf("missing close for %s", s.Next)
	}
	return nil
}

func (s *State) apply(e Event, entries *[]ledger.Entry) error {
	if e.Type == "delivery.completed" {
		if !identifier.MatchString(e.Delivery) || !identifier.MatchString(e.Shipper) || !identifier.MatchString(e.Carrier) || e.Reference != "" || e.Amount != 0 || e.Allocations != nil {
			return fmt.Errorf("invalid delivery")
		}
		if _, ok := s.Items[e.Delivery]; ok {
			return fmt.Errorf("delivery already recognized")
		}
		item := Item{Completed: e.Date, Shipper: e.Shipper, Carrier: e.Carrier}
		if e.Fare != nil {
			if *e.Fare <= 0 {
				return fmt.Errorf("invalid fare")
			}
			item.recognize(e, *e.Fare, true, entries)
		}
		if e.Cost != nil {
			if *e.Cost <= 0 {
				return fmt.Errorf("invalid cost")
			}
			item.recognize(e, *e.Cost, false, entries)
		}
		s.Items[e.Delivery] = item
		return nil
	}
	if !identifier.MatchString(e.Reference) || e.Amount <= 0 || e.Fare != nil || e.Cost != nil {
		return fmt.Errorf("expected reference and positive amount")
	}
	namespace := e.Type
	if e.Type == "bank.received" || e.Type == "bank.paid" {
		namespace = "bank"
	}
	key := namespace + "/" + e.Reference
	if s.References[key] {
		return fmt.Errorf("duplicate external reference")
	}
	s.References[key] = true
	parts := e.Allocations
	if parts == nil {
		parts = []Allocation{{e.Delivery, e.Amount}}
	} else if e.Delivery != "" || (e.Type != "invoice.issued" && e.Type != "bank.received" && e.Type != "bank.paid") {
		return fmt.Errorf("unexpected allocations")
	}
	remaining := e.Amount
	used := map[string]bool{}
	for _, a := range parts {
		item, ok := s.Items[a.Delivery]
		if !ok || item.Completed > e.Date || used[a.Delivery] || a.Amount <= 0 || a.Amount > remaining {
			return fmt.Errorf("invalid allocation for %q", a.Delivery)
		}
		used[a.Delivery] = true
		remaining -= a.Amount
		e.Delivery = a.Delivery
		if err := item.apply(e, a.Amount, entries); err != nil {
			return err
		}
		s.Items[a.Delivery] = item
	}
	if remaining != 0 {
		return fmt.Errorf("unallocated amount %d", remaining)
	}
	return nil
}

func (e Event) post(entries *[]ledger.Entry, party, debit, credit string, amount int64) {
	*entries = append(*entries, ledger.Entry{Date: e.Date, Event: e.ID, Subject: e.Delivery, Party: party, Reference: e.Reference, Debit: debit, Credit: credit, Yen: amount})
}

func (i *Item) recognize(e Event, n int64, fare bool, entries *[]ledger.Entry) {
	if fare {
		i.FareDate = e.Date
		i.Fare = n
		i.Receivable = n
		e.post(entries, i.Shipper, "accounts_receivable", "delivery_revenue", n)
	} else {
		i.CostDate = e.Date
		i.Payable = n
		e.post(entries, i.Carrier, "outsourcing_expense", "accounts_payable", n)
	}
}

func (i *Item) apply(e Event, n int64, entries *[]ledger.Entry) error {
	if e.Type == "bank.paid" || e.Type == "cost.finalized" {
		if e.Shipper != "" || e.Carrier != i.Carrier {
			return fmt.Errorf("carrier mismatch")
		}
		if e.Type == "cost.finalized" {
			if i.CostDate != "" {
				return fmt.Errorf("cost already recognized")
			}
			i.recognize(e, n, false, entries)
			return nil
		}
		if i.CostDate == "" || e.Date < i.CostDate || n > i.Payable {
			return fmt.Errorf("unmatched or excessive payment")
		}
		i.Payable -= n
		e.post(entries, i.Carrier, "accounts_payable", "bank", n)
		return nil
	}
	if e.Shipper != i.Shipper || e.Carrier != "" {
		return fmt.Errorf("shipper mismatch")
	}
	if e.Type == "fare.finalized" {
		if i.FareDate != "" {
			return fmt.Errorf("fare already recognized")
		}
		i.recognize(e, n, true, entries)
		return nil
	}
	if i.FareDate == "" || e.Date < i.FareDate {
		return fmt.Errorf("fare not yet recognized")
	}
	switch e.Type {
	case "invoice.issued":
		if i.Invoice != "" || n != i.Fare {
			return fmt.Errorf("expected one full invoice per delivery")
		}
		i.Invoice = e.Reference
	case "bank.received":
		if n > i.Receivable {
			return fmt.Errorf("excessive receipt")
		}
		i.Receivable -= n
		e.post(entries, i.Shipper, "bank", "accounts_receivable", n)
	case "fare.reduced":
		if n > i.Fare {
			return fmt.Errorf("excessive reduction")
		}
		i.Fare -= n
		offset := min(n, i.Receivable)
		if offset > 0 {
			i.Receivable -= offset
			e.post(entries, i.Shipper, "delivery_revenue", "accounts_receivable", offset)
		}
		if n > offset {
			i.RefundDue += n - offset
			e.post(entries, i.Shipper, "delivery_revenue", "refund_due", n-offset)
		}
	case "bank.refunded":
		if n > i.RefundDue {
			return fmt.Errorf("excessive refund")
		}
		i.RefundDue -= n
		e.post(entries, i.Shipper, "refund_due", "bank", n)
	default:
		return fmt.Errorf("unsupported event type")
	}
	return nil
}

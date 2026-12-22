package opensubledger

import (
	"time"

	"github.com/6igtree/opensubledger/internal/accounting"
)

// Status is what a book made of an event.
type Status string

const (
	// Completed: the book decided. Entries is empty if nothing had to be
	// posted, and Reason says why.
	Completed Status = accounting.StatusCompleted
	// Held: a person must look, for example at a closed month.
	Held Status = accounting.StatusHeld
	// Waiting: an earlier event has not arrived. The worker retries.
	Waiting Status = accounting.StatusWaiting
	// Failed: the policy or master data must be fixed, then retried.
	Failed Status = accounting.StatusFailed
)

// Result is a registered event and its latest result in each book that
// handles it.
type Result struct {
	Entity        string       `json:"entity"`
	Source        string       `json:"source"`
	ID            string       `json:"id"`
	Type          string       `json:"type"`
	TransactionID string       `json:"transaction_id,omitempty"`
	OccurredAt    time.Time    `json:"occurred_at"`
	ReceivedAt    time.Time    `json:"received_at"`
	Books         []BookResult `json:"books"`
}

// Completed reports whether every book that handles the event decided.
func (r Result) Completed() bool {
	for _, b := range r.Books {
		if b.Status != Completed {
			return false
		}
	}
	return true
}

type BookResult struct {
	Book           string `json:"book"`
	Status         Status `json:"status"`
	AccountingDate string `json:"accounting_date"` // YYYY-MM-DD
	PolicyVersion  int    `json:"policy_version"`
	// Reason is a code such as CLOSED_PERIOD if held or waiting, a message
	// if failed, and the policy's reason if nothing had to be posted.
	Reason  string  `json:"reason,omitempty"`
	Entries []Entry `json:"entries,omitempty"`
}

// Entry is one balanced journal entry.
type Entry struct {
	Purpose  string `json:"purpose"`
	Rule     string `json:"rule"`
	Currency string `json:"currency"`
	Lines    []Line `json:"lines"`
}

type Line struct {
	Account     string            `json:"account"`
	Side        string            `json:"side"` // debit or credit
	Amount      string            `json:"amount"`
	Party       string            `json:"party,omitempty"`
	Allocations []Allocation      `json:"allocations,omitempty"`
	Dimensions  map[string]string `json:"dimensions,omitempty"`
}

// Balances is the state of a book at the end of a month.
type Balances struct {
	Entity    string     `json:"entity"`
	Book      string     `json:"book"`
	Month     string     `json:"month"`
	Currency  string     `json:"currency"`
	Closed    bool       `json:"closed"`
	Accounts  []Balance  `json:"accounts"`
	OpenItems []OpenItem `json:"open_items"`
}

// Balance holds an account's totals to date. Net is debit minus credit.
type Balance struct {
	Account string `json:"account"`
	Debit   string `json:"debit"`
	Credit  string `json:"credit"`
	Net     string `json:"net"`
}

// OpenItem is an amount not fully settled. Settle it with an Allocation of
// one of its Keys and its Purpose.
type OpenItem struct {
	Source    string   `json:"source"`
	EventID   string   `json:"event_id"`
	Purpose   string   `json:"purpose"`
	Keys      []string `json:"keys"`
	Account   string   `json:"account"`
	Party     string   `json:"party"`
	Side      string   `json:"side"`
	Original  string   `json:"original"`
	Remaining string   `json:"remaining"`
}

func results(in []accounting.Submission, err error) ([]Result, error) {
	if err != nil {
		return nil, notFound(err)
	}
	out := make([]Result, len(in))
	for i, s := range in {
		out[i] = result(s)
	}
	return out, nil
}

func result(s accounting.Submission) Result {
	e := s.Event
	// The core accepted this instant when it stored the event.
	at, _ := time.Parse(time.RFC3339Nano, e.OccurredAt)
	r := Result{Entity: e.Entity, Source: e.Source, ID: e.ID, Type: e.Type, TransactionID: e.TransactionID,
		OccurredAt: at, ReceivedAt: s.ReceivedAt, Books: make([]BookResult, len(s.Books))}
	for i, b := range s.Books {
		r.Books[i] = bookResult(b)
	}
	return r
}

func bookResult(b accounting.BookResult) BookResult {
	r := BookResult{Book: b.Book, Status: Status(b.Status), AccountingDate: b.AccountingDate, PolicyVersion: b.PolicyVersion}
	switch {
	case b.Hold != nil:
		r.Reason = b.Hold.Reason
	case b.Failure != nil:
		r.Reason = b.Failure.Message
	case b.Decision != nil:
		r.Reason = b.Decision.Reason
		for _, x := range b.Decision.Recognitions {
			entry := Entry{Purpose: x.Purpose, Rule: x.Rule, Currency: x.Currency}
			for _, l := range x.Lines {
				line := Line{Account: l.Account, Side: l.Side, Amount: l.Amount, Party: l.Party, Dimensions: l.Dimensions}
				for _, a := range l.Allocations {
					line.Allocations = append(line.Allocations, Allocation(a))
				}
				entry.Lines = append(entry.Lines, line)
			}
			r.Entries = append(r.Entries, entry)
		}
	}
	return r
}

func balances(r accounting.Report) Balances {
	b := Balances{Entity: r.Entity, Book: r.Book, Month: r.Month, Currency: r.Currency, Closed: r.Closed,
		Accounts: make([]Balance, len(r.Balances)), OpenItems: make([]OpenItem, len(r.Items))}
	for i, a := range r.Balances {
		b.Accounts[i] = Balance(a)
	}
	for i, o := range r.Items {
		b.OpenItems[i] = OpenItem(o)
	}
	return b
}

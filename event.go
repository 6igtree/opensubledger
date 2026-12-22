package opensubledger

import (
	"encoding/json"
	"fmt"
	"time"
)

// Event is one economic fact, as in spec/accounting-event.v1.schema.json.
// It names no book, account or accounting date: policies decide those.
//
// Entity, Source and ID identify the event. Resend a fact with the same
// values and content. Amounts are decimal strings, never floats.
type Event struct {
	Entity string `json:"entity"` // legal entity
	Source string `json:"source"` // issuing system
	ID     string `json:"id"`
	Type   string `json:"type"` // matched by policies, for example delivery.completed

	// OccurredAt is when the fact happened, stored in UTC with microseconds.
	OccurredAt time.Time `json:"occurred_at"`
	// SourcePeriod is the interval an aggregate covers.
	SourcePeriod *Period `json:"source_period,omitempty"`

	Currency string            `json:"currency,omitempty"` // ISO 4217, for every amount
	Amounts  map[string]Amount `json:"amounts,omitempty"`  // named by the policies' postings
	Taxes    []Tax             `json:"taxes,omitempty"`
	Parties  []Party           `json:"parties,omitempty"`

	// Coverage names what the event recognizes, so it counts only once.
	Coverage *Coverage `json:"coverage,omitempty"`
	// Allocations name the open items a payment or reduction settles.
	Allocations []Allocation `json:"allocations,omitempty"`
	References  []Reference  `json:"references,omitempty"`

	Attributes    map[string]string `json:"attributes,omitempty"` // matched by policy conditions
	Dimensions    map[string]string `json:"dimensions,omitempty"` // copied to journal lines
	TransactionID string            `json:"transaction_id,omitempty"`
}

// Period is the interval from From up to but not including To.
type Period struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

type Amount struct {
	Value string `json:"value"` // for example "20000"
	// TaxInclusion is inclusive, exclusive, not_applicable, or empty if unknown.
	TaxInclusion string `json:"tax_inclusion,omitempty"`
}

// Tax is a breakdown calculated elsewhere. AppliesTo and TaxAmount name
// entries of Event.Amounts. Status is final or provisional.
type Tax struct {
	AppliesTo    string `json:"applies_to"`
	TaxAmount    string `json:"tax_amount,omitempty"`
	TaxableBase  string `json:"taxable_base,omitempty"`
	Rate         string `json:"rate,omitempty"`
	Code         string `json:"code,omitempty"`
	Category     string `json:"category,omitempty"`
	CalculatedBy string `json:"calculated_by"`
	Status       string `json:"status"`
	Evidence     string `json:"evidence,omitempty"`
}

type Party struct {
	Role string `json:"role"` // for example customer
	ID   string `json:"id"`
}

// Coverage has either Items, or Scope with the Count and Total of what an
// aggregate contains.
type Coverage struct {
	Items []string          `json:"items,omitempty"`
	Scope map[string]string `json:"scope,omitempty"`
	Count int64             `json:"count,omitempty"`
	Total string            `json:"total,omitempty"`
}

// Allocation settles part of the open item recognized for Item and Purpose.
type Allocation struct {
	Item    string `json:"item"`
	Purpose string `json:"purpose"`
	Amount  string `json:"amount"`
}

// Reference links an event, document or external record. Relation is
// supports, corrects, reverses or relates_to.
type Reference struct {
	Relation string `json:"relation"`
	Type     string `json:"type"`
	Source   string `json:"source,omitempty"` // only for events
	ID       string `json:"id"`
	Digest   string `json:"digest,omitempty"`
}

// encode returns the wire form. One instant always has one form, so resending
// a time read back in another zone or precision is not a conflict.
func (e Event) encode() (json.RawMessage, error) {
	if e.OccurredAt.IsZero() {
		return nil, fmt.Errorf("%w: OccurredAt is required", ErrInvalidEvent)
	}
	e.OccurredAt = instant(e.OccurredAt)
	if e.SourcePeriod != nil {
		e.SourcePeriod = &Period{instant(e.SourcePeriod.From), instant(e.SourcePeriod.To)}
	}
	raw, err := json.Marshal(struct {
		Schema string `json:"schema"`
		Event
	}{"opensubledger.accounting-event.v1", e})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEvent, err)
	}
	return raw, nil
}

func instant(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

func encode(events []Event) ([]json.RawMessage, error) {
	if len(events) == 0 {
		return nil, fmt.Errorf("%w: no events", ErrInvalidEvent)
	}
	raws := make([]json.RawMessage, len(events))
	for i, e := range events {
		var err error
		if raws[i], err = e.encode(); err != nil {
			return nil, err
		}
	}
	return raws, nil
}

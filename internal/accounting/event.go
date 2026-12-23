package accounting

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/6igtree/opensubledger/internal/money"
	"github.com/6igtree/opensubledger/spec"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Event is Accounting Event Schema v1. It holds upstream facts only: books,
// accounting dates, accounts and journals are decided by each book's policy.
type Event struct {
	Schema        string                `json:"schema"`
	Entity        string                `json:"entity"`
	Source        string                `json:"source"`
	ID            string                `json:"id"`
	Type          string                `json:"type"`
	OccurredAt    string                `json:"occurred_at"`
	SourcePeriod  *Interval             `json:"source_period,omitempty"`
	Currency      string                `json:"currency,omitempty"`
	Amounts       map[string]AmountFact `json:"amounts,omitempty"`
	Taxes         []Tax                 `json:"taxes,omitempty"`
	Parties       []PartyRole           `json:"parties,omitempty"`
	Coverage      *Coverage             `json:"coverage,omitempty"`
	Allocations   []Allocation          `json:"allocations,omitempty"`
	References    []Reference           `json:"references,omitempty"`
	Attributes    map[string]string     `json:"attributes,omitempty"`
	Dimensions    map[string]string     `json:"dimensions,omitempty"`
	TransactionID string                `json:"transaction_id,omitempty"`
}

type Interval struct {
	From string `json:"from"`
	To   string `json:"to"`
}
type AmountFact struct {
	Value        string `json:"value"`
	TaxInclusion string `json:"tax_inclusion,omitempty"`
}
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
type PartyRole struct {
	Role string `json:"role"`
	ID   string `json:"id"`
}
type Coverage struct {
	Items []string          `json:"items,omitempty"`
	Scope map[string]string `json:"scope,omitempty"`
	Count int64             `json:"count,omitempty"`
	Total string            `json:"total,omitempty"`
}

// Allocation settles part of what Item opened. The policy's settlement line
// says for which purposes, as senders do not know how books recognize.
type Allocation struct {
	Item   string `json:"item"`
	Amount string `json:"amount"`
}
type Reference struct {
	Relation string `json:"relation"`
	Type     string `json:"type"`
	Source   string `json:"source,omitempty"`
	ID       string `json:"id"`
	Digest   string `json:"digest,omitempty"`
}

var token = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

var eventSchema = func() *jsonschema.Schema {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(spec.AccountingEventV1))
	if err != nil {
		panic(err)
	}
	c := jsonschema.NewCompiler()
	const url = "accounting-event.v1.schema.json"
	if err = c.AddResource(url, doc); err != nil {
		panic(err)
	}
	return c.MustCompile(url)
}()

// ErrSchema marks input that violates the published JSON Schema.
var ErrSchema = errors.New("accounting event v1 schema violation")

// DecodeEvent accepts exactly one JSON value that satisfies the public schema
// and the semantic checks the schema cannot express.
func DecodeEvent(raw []byte) (Event, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return Event{}, err
	}
	if err = eventSchema.Validate(doc); err != nil {
		return Event{}, fmt.Errorf("%w: %v", ErrSchema, err)
	}
	var e Event
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err = d.Decode(&e); err != nil {
		return Event{}, err
	}
	return e, e.Validate()
}

// DecodeEvents reads a stream of events, such as JSON Lines.
func DecodeEvents(data []byte) ([]Event, error) {
	raws, err := SplitEvents(data)
	if err != nil {
		return nil, err
	}
	events := make([]Event, len(raws))
	for i, raw := range raws {
		if events[i], err = DecodeEvent(raw); err != nil {
			return nil, fmt.Errorf("event %d: %w", i+1, err)
		}
	}
	return events, nil
}

func parseInstant(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) }

// sameEvent reports whether two events are the same fact. An event is
// identified by its normalized payload, the JSON stored with it, in which
// empty optional members are omitted: `"references": []` and no references
// are the same event. The quarantine preflight compares the same JSON in
// the database.
func sameEvent(a, b Event) bool {
	x, err := json.Marshal(a)
	if err != nil {
		return false
	}
	y, err := json.Marshal(b)
	return err == nil && bytes.Equal(x, y)
}

// Validate re-checks the schema's structural rules on values built in Go and
// adds the semantic rules JSON Schema cannot express.
func (e Event) Validate() error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	if err = eventSchema.Validate(doc); err != nil {
		return fmt.Errorf("%w: %v", ErrSchema, err)
	}
	if _, err = parseInstant(e.OccurredAt); err != nil {
		return fmt.Errorf("occurred_at: %w", err)
	}
	if p := e.SourcePeriod; p != nil {
		from, err1 := parseInstant(p.From)
		to, err2 := parseInstant(p.To)
		if err := errors.Join(err1, err2); err != nil || !from.Before(to) {
			return fmt.Errorf("source_period must be a valid non-empty interval")
		}
	}
	var cur money.Currency
	if e.Currency != "" {
		if cur, err = money.Lookup(e.Currency); err != nil {
			return err
		}
	}
	for name, a := range e.Amounts {
		if _, err := money.Parse(cur, a.Value); err != nil {
			return fmt.Errorf("amount %s: %w", name, err)
		}
	}
	for i, t := range e.Taxes {
		if _, ok := e.Amounts[t.AppliesTo]; !ok {
			return fmt.Errorf("tax %d refers to unknown amount %q", i+1, t.AppliesTo)
		}
		if _, ok := e.Amounts[t.TaxAmount]; t.TaxAmount != "" && !ok {
			return fmt.Errorf("tax %d refers to unknown tax amount %q", i+1, t.TaxAmount)
		}
		if t.TaxableBase != "" {
			if _, err := money.Parse(cur, t.TaxableBase); err != nil {
				return fmt.Errorf("tax %d taxable_base: %w", i+1, err)
			}
		}
	}
	roles := map[string]bool{}
	for _, p := range e.Parties {
		if roles[p.Role] {
			return fmt.Errorf("duplicate party role %q", p.Role)
		}
		roles[p.Role] = true
	}
	if c := e.Coverage; c != nil && c.Scope != nil {
		if _, err := money.Parse(cur, c.Total); err != nil {
			return fmt.Errorf("coverage total: %w", err)
		}
	}
	seen := map[string]bool{}
	for _, a := range e.Allocations {
		n, err := money.Parse(cur, a.Amount)
		if err != nil || n.Minor == 0 || seen[a.Item] {
			return fmt.Errorf("invalid or duplicate allocation %s", a.Item)
		}
		seen[a.Item] = true
	}
	return nil
}

func (e Event) party(role string) string {
	for _, p := range e.Parties {
		if p.Role == role {
			return p.ID
		}
	}
	return ""
}

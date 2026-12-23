package accounting

import (
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"github.com/6igtree/opensubledger/internal/contract"
	"github.com/6igtree/opensubledger/internal/money"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Event is an accounting event as the core works with it. The contract is
// the Protobuf message AccountingEvent: JSON of an Event, in the database and
// in output, is the normalized form of that message.
type Event struct {
	Entity        string
	Source        string
	ID            string
	Type          string
	OccurredAt    string // RFC 3339
	SourcePeriod  *Interval
	Currency      string
	Amounts       map[string]AmountFact
	Taxes         []Tax
	Parties       []PartyRole
	Coverage      *Coverage
	Allocations   []Allocation
	References    []Reference
	Attributes    map[string]string
	Dimensions    map[string]string
	TransactionID string
}

// Interval is the period a fact is about, up to but not including To.
type Interval struct {
	From string
	To   string
}
type AmountFact struct {
	Value        string
	TaxInclusion string
}
type Tax struct {
	AppliesTo    string
	TaxAmount    string
	TaxableBase  string
	Rate         string
	Code         string
	Category     string
	CalculatedBy string
	Status       string
	Evidence     string
}
type PartyRole struct {
	Role string
	ID   string
}

// Coverage has Items, or Scope for the event's SourcePeriod.
type Coverage struct {
	Items []string
	Scope map[string]string
	Count int64
	Total string
}

// Allocation settles part of what Item opened. The policy's settlement line
// says for which purposes, as senders do not know how books recognize. Item
// is a coverage key, or adjustment/<source>/<id> for an adjusting event.
type Allocation struct {
	Item   string `json:"item"`
	Amount string `json:"amount"`
}
type Reference struct {
	Relation string
	Type     string // event, document or external
	Source   string
	ID       string
	Digest   string // sha256:<hex>
}

var token = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

const adjustmentItem = "adjustment/"

// The core's names of enum values are the contract's without their prefix.
func enumName(prefix, value string) string {
	if value = strings.TrimPrefix(value, prefix); value == "UNSPECIFIED" {
		return ""
	}
	return strings.ToLower(value)
}

func enumValue(values map[string]int32, prefix, name string) (int32, error) {
	if name == "" {
		return 0, nil
	}
	v, ok := values[prefix+strings.ToUpper(name)]
	if !ok {
		return 0, fmt.Errorf("unknown value %q", name)
	}
	return v, nil
}

// fromProto reads a message that passed the contract's checks.
func fromProto(m *pb.AccountingEvent) Event {
	e := Event{Entity: m.GetEntity(), Source: m.GetSource(), ID: m.GetEventId(), Type: m.GetType(),
		OccurredAt: formatInstant(m.GetOccurredAt()), Currency: m.GetCurrency(),
		Attributes: m.GetAttributes(), Dimensions: m.GetDimensions(), TransactionID: m.GetTransactionId()}
	if p := m.GetPeriod(); p != nil {
		e.SourcePeriod = &Interval{formatInstant(p.GetStart()), formatInstant(p.GetEnd())}
	}
	for name, a := range m.GetAmounts() {
		if e.Amounts == nil {
			e.Amounts = map[string]AmountFact{}
		}
		e.Amounts[name] = AmountFact{a.GetValue(), enumName("TAX_INCLUSION_", a.GetTaxInclusion().String())}
	}
	for _, t := range m.GetTaxes() {
		e.Taxes = append(e.Taxes, Tax{t.GetAppliesTo(), t.GetTaxAmount(), t.GetTaxableBase(), t.GetRate(), t.GetCode(),
			t.GetCategory(), t.GetCalculatedBy(), enumName("TAX_STATUS_", t.GetStatus().String()), t.GetEvidence()})
	}
	for _, p := range m.GetParties() {
		e.Parties = append(e.Parties, PartyRole{p.GetRole(), p.GetPartyId()})
	}
	if items := m.GetCoverage().GetItems(); items != nil {
		e.Coverage = &Coverage{Items: items.GetKeys()}
	}
	if a := m.GetCoverage().GetAggregate(); a != nil {
		e.Coverage = &Coverage{Scope: a.GetScope(), Count: a.GetCount(), Total: a.GetTotal()}
	}
	for _, s := range m.GetSettlements() {
		item := s.GetItemKey()
		if a := s.GetAdjustment(); a != nil {
			item = adjustmentItem + a.GetSource() + "/" + a.GetEventId()
		}
		e.Allocations = append(e.Allocations, Allocation{item, s.GetAmount()})
	}
	for _, r := range m.GetReferences() {
		out := Reference{Relation: enumName("RELATION_", r.GetRelation().String())}
		record := r.GetDocument()
		switch {
		case r.GetEvent() != nil:
			out.Type, out.Source, out.ID = "event", r.GetEvent().GetSource(), r.GetEvent().GetEventId()
		case record != nil:
			out.Type = "document"
		default:
			out.Type, record = "external", r.GetExternal()
		}
		if record != nil {
			out.ID = record.GetRecordId()
			if len(record.GetSha256()) > 0 {
				out.Digest = "sha256:" + hex.EncodeToString(record.GetSha256())
			}
		}
		e.References = append(e.References, out)
	}
	return e
}

// Proto returns the event as the contract's message. It fails on values that
// the message cannot express and does not check the contract's rules.
func (e Event) Proto() (*pb.AccountingEvent, error) {
	at, err := parseTimestamp(e.OccurredAt)
	if err != nil {
		return nil, fmt.Errorf("occurred_at: %w", err)
	}
	m := &pb.AccountingEvent{Entity: e.Entity, Source: e.Source, EventId: e.ID, Type: e.Type, OccurredAt: at, Currency: e.Currency,
		Attributes: e.Attributes, Dimensions: e.Dimensions, TransactionId: e.TransactionID}
	for name, a := range e.Amounts {
		if m.Amounts == nil {
			m.Amounts = map[string]*pb.Amount{}
		}
		inclusion, err := enumValue(pb.TaxInclusion_value, "TAX_INCLUSION_", a.TaxInclusion)
		if err != nil {
			return nil, fmt.Errorf("amount %s: tax inclusion: %w", name, err)
		}
		m.Amounts[name] = &pb.Amount{Value: a.Value, TaxInclusion: pb.TaxInclusion(inclusion)}
	}
	for _, t := range e.Taxes {
		status, err := enumValue(pb.TaxStatus_value, "TAX_STATUS_", t.Status)
		if err != nil {
			return nil, fmt.Errorf("tax status: %w", err)
		}
		m.Taxes = append(m.Taxes, &pb.Tax{AppliesTo: t.AppliesTo, TaxAmount: t.TaxAmount, TaxableBase: t.TaxableBase, Rate: t.Rate,
			Code: t.Code, Category: t.Category, CalculatedBy: t.CalculatedBy, Status: pb.TaxStatus(status), Evidence: t.Evidence})
	}
	for _, p := range e.Parties {
		m.Parties = append(m.Parties, &pb.Party{Role: p.Role, PartyId: p.ID})
	}
	if p := e.SourcePeriod; p != nil {
		start, err1 := parseTimestamp(p.From)
		end, err2 := parseTimestamp(p.To)
		if err := errors.Join(err1, err2); err != nil {
			return nil, fmt.Errorf("source period: %w", err)
		}
		m.Period = &pb.Period{Start: start, End: end}
	}
	switch c := e.Coverage; {
	case c == nil:
	case c.Scope != nil && c.Items != nil:
		return nil, errors.New("coverage has either items or a scope")
	case c.Scope != nil:
		m.Coverage = &pb.Coverage{Covered: &pb.Coverage_Aggregate{Aggregate: &pb.Aggregate{Scope: c.Scope, Count: c.Count, Total: c.Total}}}
	default:
		m.Coverage = &pb.Coverage{Covered: &pb.Coverage_Items{Items: &pb.Items{Keys: c.Items}}}
	}
	for _, a := range e.Allocations {
		s := &pb.Settlement{Amount: a.Amount}
		if rest, ok := strings.CutPrefix(a.Item, adjustmentItem); ok {
			source, id, ok := strings.Cut(rest, "/")
			if !ok {
				return nil, fmt.Errorf("allocation %q names no adjusting event", a.Item)
			}
			s.Target = &pb.Settlement_Adjustment{Adjustment: &pb.EventReference{Source: source, EventId: id}}
		} else {
			s.Target = &pb.Settlement_ItemKey{ItemKey: a.Item}
		}
		m.Settlements = append(m.Settlements, s)
	}
	for _, r := range e.References {
		relation, err := enumValue(pb.Relation_value, "RELATION_", r.Relation)
		if err != nil {
			return nil, fmt.Errorf("reference relation: %w", err)
		}
		out := &pb.Reference{Relation: pb.Relation(relation)}
		record := &pb.RecordReference{RecordId: r.ID}
		if r.Digest != "" {
			if record.Sha256, err = hex.DecodeString(strings.TrimPrefix(r.Digest, "sha256:")); err != nil {
				return nil, fmt.Errorf("reference digest: %w", err)
			}
		}
		switch r.Type {
		case "event":
			out.Target = &pb.Reference_Event{Event: &pb.EventReference{Source: r.Source, EventId: r.ID}}
		case "document":
			out.Target = &pb.Reference_Document{Document: record}
		case "external":
			out.Target = &pb.Reference_External{External: record}
		default:
			return nil, fmt.Errorf("unknown reference type %q", r.Type)
		}
		m.References = append(m.References, out)
	}
	return m, nil
}

// MarshalJSON writes the normalized form.
func (e Event) MarshalJSON() ([]byte, error) {
	m, err := e.Proto()
	if err != nil {
		return nil, err
	}
	n, err := contract.Normalize(m)
	return n.JSON, err
}

// UnmarshalJSON reads what MarshalJSON wrote. Use DecodeEvent for input.
func (e *Event) UnmarshalJSON(raw []byte) error {
	m, err := contract.FromJSON(raw)
	if err != nil {
		return err
	}
	*e = fromProto(m)
	return nil
}

// newEvent checks a message and returns its normalized event. Rejections are
// final: the same message can never be registered.
func newEvent(m *pb.AccountingEvent) (Event, error) {
	problems, err := contract.Check(m)
	if err != nil {
		return Event{}, err
	}
	if len(problems) > 0 {
		return Event{}, invalid(problems...)
	}
	n, err := contract.Normalize(m)
	if err != nil {
		return Event{}, err
	}
	var e Event
	if err := e.UnmarshalJSON(n.JSON); err != nil {
		return Event{}, fmt.Errorf("read the normalized event: %w", err)
	}
	if problems := e.checkMoney(); len(problems) > 0 {
		return Event{}, invalid(problems...)
	}
	return e, nil
}

// normalize checks an event built in Go and returns its normalized form.
func (e Event) normalize() (Event, error) {
	m, err := e.Proto()
	if err != nil {
		return Event{}, invalid(contract.Violation{Message: err.Error()})
	}
	return newEvent(m)
}

// DecodeEvent reads one event in the Protobuf JSON mapping and checks it.
func DecodeEvent(raw []byte) (Event, error) {
	m, err := contract.FromJSON(raw)
	if err != nil {
		return Event{}, invalidJSON(err)
	}
	return newEvent(m)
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

func parseTimestamp(s string) (*timestamppb.Timestamp, error) {
	t, err := parseInstant(s)
	if err != nil {
		return nil, err
	}
	return timestamppb.New(t), nil
}

func formatInstant(t *timestamppb.Timestamp) string { return t.AsTime().Format(time.RFC3339Nano) }

// checkMoney applies the rules of the event's currency, which the contract
// cannot express: this build knows it, and no amount is too precise.
func (e Event) checkMoney() (found []contract.Violation) {
	if e.Currency == "" {
		return nil
	}
	cur, err := money.Lookup(e.Currency)
	if err != nil {
		return []contract.Violation{{Field: "currency", Rule: "currency.supported", Message: err.Error()}}
	}
	check := func(field, value string) {
		if _, err := money.Parse(cur, value); value != "" && err != nil {
			found = append(found, contract.Violation{Field: field, Rule: "currency.amount", Message: err.Error()})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(e.Amounts)) {
		check(fmt.Sprintf("amounts[%q].value", name), e.Amounts[name].Value)
	}
	for i, t := range e.Taxes {
		check(fmt.Sprintf("taxes[%d].taxable_base", i), t.TaxableBase)
	}
	if e.Coverage != nil {
		check("coverage.aggregate.total", e.Coverage.Total)
	}
	seen := map[string]bool{}
	for i, a := range e.Allocations {
		check(fmt.Sprintf("settlements[%d].amount", i), a.Amount)
		if seen[a.Item] {
			found = append(found, contract.Violation{Field: fmt.Sprintf("settlements[%d]", i), Rule: "settlements.unique", Message: "settles the same item twice"})
		}
		seen[a.Item] = true
	}
	return found
}

func (e Event) party(role string) string {
	for _, p := range e.Parties {
		if p.Role == role {
			return p.ID
		}
	}
	return ""
}

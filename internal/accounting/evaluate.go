package accounting

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/6igtree/opensubledger/internal/money"
)

// Decision is one book's judgement about one event, with the versions that
// produced it. A NO_POSTING_REQUIRED decision has no recognitions.
type Decision struct {
	DateBasis      string        `json:"date_basis"`
	DateReason     string        `json:"date_reason,omitempty"`
	Outcome        string        `json:"outcome"`
	PolicyVersion  int           `json:"policy_version"`
	Evaluator      string        `json:"evaluator"`
	AccountingDate string        `json:"accounting_date"`
	Rule           string        `json:"rule,omitempty"`
	Reason         string        `json:"reason,omitempty"`
	Recognitions   []Recognition `json:"recognitions"`
}

// Recognition fixes what was recognized, for which purpose and amount. Its
// journal entry is balanced and measurement excludes unrelated accounts.
type Recognition struct {
	Kind     string        `json:"kind"`
	Effect   string        `json:"effect"`
	Origin   *Origin       `json:"origin,omitempty"`
	Purpose  string        `json:"purpose"`
	Rule     string        `json:"rule"`
	Currency string        `json:"currency"`
	Coverage Covered       `json:"coverage"`
	Amount   string        `json:"amount"`
	Lines    []JournalLine `json:"lines"`
}

// Covered lists the registry keys a recognition claims within its purpose.
type Covered struct {
	Mode      string   `json:"mode"`
	Namespace string   `json:"namespace"`
	Keys      []string `json:"keys,omitempty"`
	Count     int64    `json:"count,omitempty"`
	Total     string   `json:"total,omitempty"`
}

type JournalLine struct {
	Account     string            `json:"account"`
	Side        string            `json:"side"`
	Amount      string            `json:"amount"`
	Field       string            `json:"field"`
	Party       string            `json:"party,omitempty"`
	Item        string            `json:"item,omitempty"`
	Allocations []Allocation      `json:"allocations,omitempty"`
	Dimensions  map[string]string `json:"dimensions,omitempty"`
}

func (p Policy) basis(e Event) string {
	if p.DateBasis == "source_period_end" && e.SourcePeriod != nil {
		return p.DateBasis
	}
	return "occurrence"
}

// AccountingDate uses the last instant of a half-open source period when configured.
func (p Policy) AccountingDate(e Event) (string, error) {
	loc, err := p.location()
	if err != nil {
		return "", err
	}
	t, err := parseInstant(e.OccurredAt)
	if err != nil {
		return "", err
	}
	if p.basis(e) == "source_period_end" {
		end, err := parseInstant(e.SourcePeriod.To)
		if err != nil {
			return "", err
		}
		t = end.Add(-time.Nanosecond)
	}
	return t.In(loc).Format(time.DateOnly), nil
}

// Evaluate is pure: it reads no database state and performs no writes.
func (p Policy) Evaluate(e Event) (Decision, error) {
	if err := p.Validate(); err != nil {
		return Decision{}, err
	}
	e, err := e.normalize()
	if err != nil {
		return Decision{}, err
	}
	date, err := p.AccountingDate(e)
	if err != nil {
		return Decision{}, err
	}
	return p.evaluateAt(e, date, nil)
}

func (p Policy) evaluateAt(e Event, date string, remaining balanceLookup) (Decision, error) {
	var err error
	if p.Entity != e.Entity || p.EffectiveFrom > date {
		return Decision{}, fmt.Errorf("policy does not cover this entity or date")
	}
	if e.Currency != "" && e.Currency != p.Currency {
		return Decision{}, fmt.Errorf("book currency is %s, event uses %s", p.Currency, e.Currency)
	}
	cur, _ := money.Lookup(p.Currency)
	out := Decision{DateBasis: p.basis(e), Outcome: OutcomeRecognize, PolicyVersion: p.Version, Evaluator: Evaluator, AccountingDate: date, Recognitions: []Recognition{}}
	settled, ignored := false, true
	for _, r := range p.Rules {
		if !r.matches(e) {
			continue
		}
		if r.Outcome == OutcomeNoPosting {
			if e.Allocations != nil && r.Allocations != AllocationsIgnore {
				return Decision{}, fmt.Errorf("%s cannot consume allocations: rule %s must state allocations: ignore", OutcomeNoPosting, r.ID)
			}
			out.Outcome, out.Rule, out.Reason = OutcomeNoPosting, r.ID, r.Reason
			return out, nil
		}
		ignored = ignored && r.Allocations == AllocationsIgnore
		rp, _ := p.recognizing(r.Purpose)
		covered := Covered{Mode: rp.Coverage, Namespace: rp.Namespace}
		if r.Series == nil {
			covered, err = p.cover(rp, e)
		} else if e.Coverage != nil {
			return Decision{}, fmt.Errorf("%s: series operation cannot claim new coverage", r.ID)
		}
		if err != nil {
			return Decision{}, fmt.Errorf("%s: %w", r.ID, err)
		}
		// An omitted reversal amount belongs to this purpose only. Never
		// inject it into the source event or another matching rule.
		input := e
		if r.Series != nil && r.Series.Op == "reverse" && len(e.Amounts) == 0 {
			for _, line := range r.Postings {
				if line.Amount != r.Series.Amount {
					return Decision{}, fmt.Errorf("%s: reversal requires explicit amounts for multiple fields (%s, %s)", r.ID, r.Series.Amount, line.Amount)
				}
			}
			if remaining == nil {
				return Decision{}, fmt.Errorf("%s: preview requires an explicit reversal amount", r.ID)
			}
			value, err := remaining(r.Purpose)
			if err != nil {
				return Decision{}, err
			}
			input.Amounts = map[string]AmountFact{r.Series.Amount: {Value: value}}
		}
		rec := Recognition{Purpose: r.Purpose, Rule: r.ID, Currency: p.Currency, Coverage: covered}
		sums := map[string]money.Amount{"debit": {Currency: cur.Code}, "credit": {Currency: cur.Code}}
		var settlement, allocated money.Amount
		for _, l := range r.Postings {
			fact, ok := input.Amounts[l.Amount]
			if !ok {
				return Decision{}, fmt.Errorf("%s: missing amount %s", r.ID, l.Amount)
			}
			n, err := money.Parse(cur, fact.Value)
			if err != nil || n.Minor == 0 {
				return Decision{}, fmt.Errorf("%s: amount %s must be positive", r.ID, l.Amount)
			}
			if sums[l.Side], err = money.Add(sums[l.Side], n); err != nil {
				return Decision{}, fmt.Errorf("%s: %w", r.ID, err)
			}
			line := JournalLine{Account: l.Account, Side: l.Side, Amount: n.String(), Field: l.Amount, Item: l.Item, Dimensions: e.Dimensions}
			if l.Party != "" {
				if line.Party = e.party(l.Party); line.Party == "" {
					return Decision{}, fmt.Errorf("%s: missing party role %s", r.ID, l.Party)
				}
			}
			if l.Item == "settle" {
				if settled {
					return Decision{}, fmt.Errorf("multiple settlement lines for one event")
				}
				settlement = n
				line.Allocations, allocated, err = allocate(cur, e.Allocations)
				if err != nil {
					return Decision{}, err
				}
				settled = true
			}
			rec.Lines = append(rec.Lines, line)
		}
		if settlement.Minor > 0 && (allocated != settlement || sums["debit"] != sums["credit"]) {
			return Decision{}, &SettlementDifference{
				Rule: r.ID, Currency: cur.Code, Settlement: settlement.String(), Allocated: allocated.String(),
				Debit: sums["debit"].String(), Credit: sums["credit"].String(),
			}
		}
		if sums["debit"] != sums["credit"] {
			return Decision{}, fmt.Errorf("%s: unbalanced journal", r.ID)
		}
		if err := rec.measure(cur, rp, r.Series, input, sums["debit"]); err != nil {
			return Decision{}, fmt.Errorf("%s: %w", r.ID, err)
		}
		out.Recognitions = append(out.Recognitions, rec)
	}
	if len(out.Recognitions) == 0 {
		return Decision{}, fmt.Errorf("no matching rule for %s", e.Type)
	}
	if !settled && !ignored && e.Allocations != nil {
		return Decision{}, fmt.Errorf("allocations without settlement: settle them or state allocations: ignore in every matching rule")
	}
	return out, nil
}

// settles returns the purposes whose open items the decision settles, or
// nil if it does not consume the event's allocations.
func (p Policy) settles(d Decision) []string {
	for _, r := range d.Recognitions {
		for _, rule := range p.Rules {
			if rule.ID != r.Rule {
				continue
			}
			for _, l := range rule.Postings {
				if l.Item == "settle" {
					return l.Settles
				}
			}
		}
	}
	return nil
}

// cover derives registry keys from the event's declared coverage. Scope keys
// are the full set of dimension values plus the calendar month in the book's
// timezone, so batch IDs, accounting dates and versions never change them.
func (p Policy) cover(rp Recognizing, e Event) (Covered, error) {
	c := Covered{Mode: rp.Coverage, Namespace: rp.Namespace}
	if e.Coverage == nil {
		return c, fmt.Errorf("purpose %s requires coverage", rp.Purpose)
	}
	if rp.Coverage == CoverageItem {
		if len(e.Coverage.Items) == 0 {
			return c, fmt.Errorf("purpose %s requires coverage items", rp.Purpose)
		}
		c.Keys = slices.Sorted(slices.Values(e.Coverage.Items))
		return c, nil
	}
	scope := e.Coverage.Scope
	if len(scope) != len(rp.Dimensions) || e.SourcePeriod == nil {
		return c, fmt.Errorf("purpose %s requires scope %v and source_period", rp.Purpose, rp.Dimensions)
	}
	loc, _ := p.location()
	from, _ := parseInstant(e.SourcePeriod.From)
	to, _ := parseInstant(e.SourcePeriod.To)
	from, to = from.In(loc), to.In(loc)
	start := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, loc)
	if !from.Equal(start) || !to.Equal(start.AddDate(0, 1, 0)) {
		return c, fmt.Errorf("source_period must be one whole month in %s", p.Timezone)
	}
	parts := make([]string, 0, len(rp.Dimensions)+1)
	for _, d := range rp.Dimensions {
		v, ok := scope[d]
		if !ok {
			return c, fmt.Errorf("purpose %s: missing scope dimension %s", rp.Purpose, d)
		}
		parts = append(parts, d+"="+v)
	}
	parts = append(parts, "period="+start.Format("2006-01"))
	cur, _ := money.Lookup(p.Currency)
	total, _ := money.Parse(cur, e.Coverage.Total)
	c.Keys, c.Count, c.Total = []string{strings.Join(parts, "|")}, e.Coverage.Count, total.String()
	return c, nil
}

// SettlementDifference records the amounts compared before any posting.
// A partial payment is valid when its own journal and allocations agree.
type SettlementDifference struct {
	Rule       string `json:"rule"`
	Currency   string `json:"currency"`
	Settlement string `json:"settlement"`
	Allocated  string `json:"allocated"`
	Debit      string `json:"debit"`
	Credit     string `json:"credit"`
}

func (d *SettlementDifference) Error() string {
	return fmt.Sprintf("%s: settlement difference (%s): settlement %s, allocated %s, debit %s, credit %s", d.Rule, d.Currency, d.Settlement, d.Allocated, d.Debit, d.Credit)
}

func allocate(cur money.Currency, parts []Allocation) ([]Allocation, money.Amount, error) {
	sum := money.Amount{Currency: cur.Code}
	if len(parts) == 0 {
		return nil, sum, fmt.Errorf("settlement requires allocations")
	}
	// Keep the original event intact while matching the journal's decimal format.
	normalized := slices.Clone(parts)
	for i, a := range parts {
		n, err := money.Parse(cur, a.Amount)
		if err == nil {
			sum, err = money.Add(sum, n)
		}
		if err != nil {
			return nil, sum, fmt.Errorf("invalid allocation for %s: %w", a.Item, err)
		}
		normalized[i].Amount = n.String()
	}
	return normalized, sum, nil
}

func (r Rule) matches(e Event) bool {
	if r.Event != e.Type {
		return false
	}
	for key, value := range r.Conditions {
		if e.Attributes[key] != value {
			return false
		}
	}
	return true
}

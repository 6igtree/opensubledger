// Package accounting evaluates versioned, industry-independent book policies
// against Accounting Event Schema v1 and records decisions, recognitions and
// normalized journals.
package accounting

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/6igtree/opensubledger/internal/money"
	"go.yaml.in/yaml/v3"
)

// Evaluator identifies the code that turns a policy and an event into a
// decision. Change it whenever the same inputs could produce another result.
const Evaluator = "opensubledger-evaluator/10"

// A policy is a complete, immutable chart, recognition policy and rule set
// for one book.
type Policy struct {
	FirstPeriod   string        `yaml:"firstPeriod,omitempty" json:"firstPeriod,omitempty"`
	DateBasis     string        `yaml:"dateBasis,omitempty" json:"dateBasis,omitempty"`
	Entity        string        `yaml:"entity" json:"entity"`
	Book          string        `yaml:"book" json:"book"`
	Version       int           `yaml:"version" json:"version"`
	EffectiveFrom string        `yaml:"effectiveFrom" json:"effectiveFrom"`
	Timezone      string        `yaml:"timezone" json:"timezone"`
	Currency      string        `yaml:"currency" json:"currency"`
	Accounts      []Account     `yaml:"accounts" json:"accounts"`
	Recognition   []Recognizing `yaml:"recognition" json:"recognition"`
	Rules         []Rule        `yaml:"rules" json:"rules"`
}
type Account struct {
	Code               string                   `yaml:"code" json:"code"`
	Name               string                   `yaml:"name" json:"name"`
	Type               string                   `yaml:"type" json:"type"`
	Counterparty       *CounterpartyRequirement `yaml:"counterparty" json:"counterparty,omitempty"`
	OpenItemManagement bool                     `yaml:"openItemManagement" json:"openItemManagement,omitempty"`
}
type CounterpartyRequirement struct {
	Required bool   `yaml:"required" json:"required"`
	Role     string `yaml:"role" json:"role,omitempty"`
}

// Recognizing fixes how a purpose is protected against double recognition.
// It cannot change once a version that declares it exists.
// Recognizing declares how a purpose claims objects in the Registry.
// Purpose is the immutable accounting identifier: once a version uses it,
// later versions keep it, with the same coverage, or retire it. Name is a
// display label and may change.
type Recognizing struct {
	Measure    *Measure `yaml:"measure" json:"measure,omitempty"`
	Purpose    string   `yaml:"purpose" json:"purpose"`
	Name       string   `yaml:"name" json:"name,omitempty"`
	Status     string   `yaml:"status" json:"status,omitempty"`
	Coverage   string   `yaml:"coverage" json:"coverage"`
	Namespace  string   `yaml:"namespace" json:"namespace"`
	Dimensions []string `yaml:"dimensions" json:"dimensions,omitempty"`
	Period     string   `yaml:"period" json:"period,omitempty"`
}

const (
	CoverageItem  = "item"
	CoverageScope = "scope"

	// PurposeRetired stops new recognitions for a purpose. Its Registry
	// claims and history stay, and it cannot become active again.
	PurposeRetired = "retired"
)

func (r Recognizing) retired() bool { return r.Status == PurposeRetired }

// identity is what may never change for a used purpose.
func (r Recognizing) identity() Recognizing {
	r.Name, r.Status = "", ""
	return r
}

type Rule struct {
	Series     *SeriesOperation  `yaml:"series" json:"series,omitempty"`
	ID         string            `yaml:"id" json:"id"`
	Event      string            `yaml:"event" json:"event"`
	Purpose    string            `yaml:"purpose" json:"purpose"`
	Outcome    string            `yaml:"outcome" json:"outcome,omitempty"`
	Reason     string            `yaml:"reason" json:"reason,omitempty"`
	Conditions map[string]string `yaml:"conditions" json:"conditions,omitempty"`
	Postings   []Posting         `yaml:"postings" json:"postings,omitempty"`
	// Allocations set to "ignore" states that this book does not settle
	// the items an event allocates to. Without it, an event whose
	// allocations no rule consumes fails rather than losing them silently.
	Allocations string `yaml:"allocations" json:"allocations,omitempty"`
}

// AllocationsIgnore is the only value of Rule.Allocations.
const AllocationsIgnore = "ignore"

// Posting is a line template. Amount names an event amount and Party a party
// role on the event.
type Posting struct {
	Account string `yaml:"account" json:"account"`
	Side    string `yaml:"side" json:"side"`
	Amount  string `yaml:"amount" json:"amount"`
	Item    string `yaml:"item" json:"item,omitempty"`
	Party   string `yaml:"party" json:"party,omitempty"`
	// Settles lists the purposes whose open items a settle line closes. The
	// event names only the items.
	Settles []string `yaml:"settles" json:"settles,omitempty"`
}

const (
	OutcomeRecognize = "RECOGNIZE"
	OutcomeNoPosting = "NO_POSTING_REQUIRED"
)

func validDate(s string) bool {
	t, err := time.Parse(time.DateOnly, s)
	return err == nil && t.Year() > 0
}

func Parse(data []byte) (Policy, error) {
	var p Policy
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if err := d.Decode(&p); err != nil {
		return Policy{}, err
	}
	if d.Decode(new(any)) != io.EOF {
		return Policy{}, fmt.Errorf("expected a single YAML document")
	}
	return p, p.Validate()
}

// Digest identifies the exact definition a decision was made with.
func (p Policy) Digest() string {
	b, _ := json.Marshal(p)
	return fmt.Sprintf("sha256:%x", sha256.Sum256(b))
}

func (p Policy) location() (*time.Location, error) {
	if p.Timezone == "" || p.Timezone == "Local" {
		return nil, fmt.Errorf("timezone must name an IANA zone")
	}
	return time.LoadLocation(p.Timezone)
}

func (p Policy) recognizing(purpose string) (Recognizing, bool) {
	i := slices.IndexFunc(p.Recognition, func(r Recognizing) bool { return r.Purpose == purpose })
	if i < 0 {
		return Recognizing{}, false
	}
	return p.Recognition[i], true
}

func (p Policy) handles(eventType string) bool {
	return slices.ContainsFunc(p.Rules, func(r Rule) bool { return r.Event == eventType })
}

func (r Recognizing) validate() error {
	if !token.MatchString(r.Purpose) || !token.MatchString(r.Namespace) {
		return fmt.Errorf("recognition %q: expected purpose and namespace", r.Purpose)
	}
	if r.Status != "" && r.Status != PurposeRetired {
		return fmt.Errorf("recognition %s: status is empty or %s", r.Purpose, PurposeRetired)
	}
	switch r.Coverage {
	case CoverageItem:
		if len(r.Dimensions) != 0 || r.Period != "" {
			return fmt.Errorf("recognition %s: item coverage takes no dimensions or period", r.Purpose)
		}
	case CoverageScope:
		if len(r.Dimensions) == 0 || r.Period != "month" {
			return fmt.Errorf("recognition %s: scope coverage requires dimensions and period: month", r.Purpose)
		}
		seen := map[string]bool{}
		for _, d := range r.Dimensions {
			if !token.MatchString(d) || seen[d] {
				return fmt.Errorf("recognition %s: invalid or duplicate dimension %q", r.Purpose, d)
			}
			seen[d] = true
		}
	default:
		return fmt.Errorf("recognition %s: coverage must be item or scope", r.Purpose)
	}
	return nil
}

func (p Policy) Validate() error {
	if p.FirstPeriod != "" && !validDate(p.FirstPeriod+"-01") {
		return fmt.Errorf("expected firstPeriod in YYYY-MM format")
	}
	if p.DateBasis != "" && p.DateBasis != "occurrence" && p.DateBasis != "source_period_end" {
		return fmt.Errorf("unsupported dateBasis %q", p.DateBasis)
	}
	if !token.MatchString(p.Entity) || !token.MatchString(p.Book) || p.Version < 1 || !validDate(p.EffectiveFrom) || len(p.Rules) == 0 {
		return fmt.Errorf("expected entity, book, positive version, effectiveFrom and rules")
	}
	if _, err := p.location(); err != nil {
		return err
	}
	if _, err := money.Lookup(p.Currency); err != nil {
		return err
	}
	accounts := map[string]Account{}
	for _, a := range p.Accounts {
		if !token.MatchString(a.Code) || accounts[a.Code].Code != "" || strings.TrimSpace(a.Name) == "" {
			return fmt.Errorf("invalid or duplicate account %q", a.Code)
		}
		switch a.Type {
		case "asset", "liability", "equity", "revenue", "expense":
		default:
			return fmt.Errorf("invalid account type %q", a.Type)
		}
		if cp := a.Counterparty; cp != nil && cp.Role != "" && (!cp.Required || !token.MatchString(cp.Role)) {
			return fmt.Errorf("%s: role requires a mandatory counterparty", a.Code)
		}
		accounts[a.Code] = a
	}
	purposes := map[string]bool{}
	for _, r := range p.Recognition {
		if err := r.validate(); err != nil {
			return err
		}
		if err := r.Measure.validate(accounts); err != nil {
			return fmt.Errorf("%s: %w", r.Purpose, err)
		}
		if purposes[r.Purpose] {
			return fmt.Errorf("one coverage mode per purpose: %s", r.Purpose)
		}
		purposes[r.Purpose] = true
	}
	ids := map[string]bool{}
	for i, r := range p.Rules {
		if !token.MatchString(r.ID) || ids[r.ID] || !token.MatchString(r.Event) || !token.MatchString(r.Purpose) {
			return fmt.Errorf("invalid or duplicate rule %q", r.ID)
		}
		ids[r.ID] = true
		for k, v := range r.Conditions {
			if !token.MatchString(k) || v == "" {
				return fmt.Errorf("%s: invalid condition", r.ID)
			}
		}
		for _, prior := range p.Rules[:i] {
			exclusive := prior.Outcome == OutcomeNoPosting || r.Outcome == OutcomeNoPosting || prior.Purpose == r.Purpose
			if prior.Event == r.Event && exclusive && overlap(prior.Conditions, r.Conditions) {
				return fmt.Errorf("ambiguous decision: %s and %s", prior.ID, r.ID)
			}
		}
		if r.Allocations != "" && r.Allocations != AllocationsIgnore {
			return fmt.Errorf("%s: allocations must be %q or omitted", r.ID, AllocationsIgnore)
		}
		switch r.Outcome {
		case OutcomeNoPosting:
			if r.Series != nil || len(r.Postings) != 0 || strings.TrimSpace(r.Reason) == "" {
				return fmt.Errorf("%s: %s requires a reason and no postings", r.ID, OutcomeNoPosting)
			}
			continue
		case "", OutcomeRecognize:
			if r.Reason != "" {
				return fmt.Errorf("%s: reason requires %s", r.ID, OutcomeNoPosting)
			}
		default:
			return fmt.Errorf("%s: unknown outcome %q", r.ID, r.Outcome)
		}
		if !purposes[r.Purpose] {
			return fmt.Errorf("%s: purpose %s has no recognition coverage", r.ID, r.Purpose)
		}
		if c, _ := p.recognizing(r.Purpose); c.retired() {
			return fmt.Errorf("%s: purpose %s is retired", r.ID, r.Purpose)
		}
		rp, _ := p.recognizing(r.Purpose)
		if err := r.Series.validate(r, rp); err != nil {
			return err
		}
		var debit, credit bool
		tracked := map[string]bool{}
		for _, l := range r.Postings {
			a := accounts[l.Account]
			if a.Code == "" || !token.MatchString(l.Amount) {
				return fmt.Errorf("%s: unknown account or invalid amount field %q/%q", r.ID, l.Account, l.Amount)
			}
			if a.OpenItemManagement && l.Item == "" {
				return fmt.Errorf("%s: %s requires open or settle", r.ID, l.Account)
			}
			if a.Counterparty != nil && a.Counterparty.Required && l.Party == "" {
				return fmt.Errorf("%s: %s requires party", r.ID, l.Account)
			}
			if l.Party != "" && !token.MatchString(l.Party) {
				return fmt.Errorf("%s: invalid party role", r.ID)
			}
			if l.Item != "" {
				if (l.Item != "open" && l.Item != "settle") || l.Party == "" || tracked[l.Account] {
					return fmt.Errorf("%s: invalid item, party or duplicate tracked account", r.ID)
				}
				if l.Item == "settle" && r.Allocations == AllocationsIgnore {
					return fmt.Errorf("%s: a rule that settles cannot ignore allocations", r.ID)
				}
				tracked[l.Account] = true
			}
			if err := r.validateSettles(l, purposes); err != nil {
				return err
			}
			switch l.Side {
			case "debit":
				debit = true
			case "credit":
				credit = true
			default:
				return fmt.Errorf("%s: invalid side", r.ID)
			}
		}
		if !debit || !credit {
			return fmt.Errorf("%s: both debit and credit required", r.ID)
		}
	}
	return nil
}

// Two sets of equality conditions overlap unless they disagree on a shared key.
// validateSettles checks the purposes of a line. Retired ones are allowed, as
// their items may still be open. A series operation settles its own series.
func (r Rule) validateSettles(l Posting, purposes map[string]bool) error {
	if (l.Item == "settle") != (len(l.Settles) > 0) {
		return fmt.Errorf("%s: %s: item: settle and settles go together", r.ID, l.Account)
	}
	for i, purpose := range l.Settles {
		if !purposes[purpose] || slices.Contains(l.Settles[:i], purpose) {
			return fmt.Errorf("%s: settles unknown or repeated purpose %q", r.ID, purpose)
		}
		if r.Series != nil && purpose != r.Purpose {
			return fmt.Errorf("%s: a series operation settles only %s", r.ID, r.Purpose)
		}
	}
	return nil
}

func overlap(a, b map[string]string) bool {
	for k, v := range a {
		if w, ok := b[k]; ok && v != w {
			return false
		}
	}
	return true
}

// Package accounting evaluates versioned, industry-independent JPY policies.
package accounting

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// A policy is a complete, immutable chart and rule set for one book.
type Policy struct {
	Entity        string
	Book          string
	Version       int
	EffectiveFrom string `yaml:"effectiveFrom"`
	Accounts      []Account
	Rules         []Rule
}
type Account struct {
	Code, Name, Type   string
	Counterparty       *CounterpartyRequirement `json:"counterparty,omitempty"`
	OpenItemManagement bool                     `yaml:"openItemManagement" json:"openItemManagement,omitempty"`
}
type CounterpartyRequirement struct {
	Required bool   `json:"required"`
	Role     string `json:"role,omitempty"`
}
type Rule struct {
	ID, Event, Purpose string
	Action             string `json:"Action,omitempty"`
	Reason             string `json:"Reason,omitempty"`
	Conditions         map[string]string
	Postings           []Line
}
type Line struct {
	Account, Side, Amount string
	Item                  string `json:"Item,omitempty"`
	Party                 string `json:"Party,omitempty"`
}

type Allocation struct {
	Subject string `json:"subject"`
	Purpose string `json:"purpose"`
	Yen     int64  `json:"yen"`
}

type Event struct {
	TransactionID string            `json:"transaction_id,omitempty"`
	Allocations   []Allocation      `json:"allocations,omitempty"`
	Entity        string            `json:"entity"`
	Book          string            `json:"book"`
	Source        string            `json:"source"`
	ID            string            `json:"id"`
	Type          string            `json:"type"`
	Subject       string            `json:"subject"`
	Date          string            `json:"date"`
	Currency      string            `json:"currency"`
	Attributes    map[string]string `json:"attributes"`
	Amounts       map[string]int64  `json:"amounts"`
}
type Posting struct {
	Item        string       `json:"item,omitempty"`
	Party       string       `json:"party,omitempty"`
	Allocations []Allocation `json:"allocations,omitempty"`
	Account     string       `json:"account"`
	Side        string       `json:"side"`
	Field       string       `json:"field"`
	Yen         int64        `json:"yen"`
}
type Entry struct {
	Rule     string    `json:"rule"`
	Purpose  string    `json:"purpose"`
	Postings []Posting `json:"postings"`
}

const (
	ActionPost = "POST"
	ActionSkip = "NO_POSTING"
)

type Result struct {
	Action       string  `json:"action"`
	DecisionRule string  `json:"decision_rule,omitempty"`
	Reason       string  `json:"reason,omitempty"`
	Event        Event   `json:"event"`
	Version      int     `json:"policy_version"`
	Entries      []Entry `json:"entries"`
}

var token = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

func validDate(s string) bool {
	t, err := time.Parse("2006-01-02", s)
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

func (p Policy) Validate() error {
	if !token.MatchString(p.Entity) || !token.MatchString(p.Book) || p.Version < 1 || !validDate(p.EffectiveFrom) || len(p.Rules) == 0 {
		return fmt.Errorf("expected entity, book, positive version, effectiveFrom and rules")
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
			exclusive := prior.Action == ActionSkip || r.Action == ActionSkip || prior.Purpose == r.Purpose
			if prior.Event == r.Event && exclusive && overlap(prior.Conditions, r.Conditions) {
				return fmt.Errorf("ambiguous recognition: %s and %s", prior.ID, r.ID)
			}
		}
		switch r.Action {
		case ActionSkip:
			if len(r.Postings) != 0 || strings.TrimSpace(r.Reason) == "" {
				return fmt.Errorf("%s: NO_POSTING requires a reason and no postings", r.ID)
			}
			continue
		case "", ActionPost:
			if r.Reason != "" {
				return fmt.Errorf("%s: reason requires NO_POSTING", r.ID)
			}
		default:
			return fmt.Errorf("%s: unknown action %q", r.ID, r.Action)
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
				return fmt.Errorf("%s: invalid party field", r.ID)
			}
			if l.Item != "" {
				if (l.Item != "open" && l.Item != "settle") || !token.MatchString(l.Party) || tracked[l.Account] {
					return fmt.Errorf("%s: invalid item, party or duplicate tracked account", r.ID)
				}
				tracked[l.Account] = true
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
func overlap(a, b map[string]string) bool {
	for k, v := range a {
		if w, ok := b[k]; ok && v != w {
			return false
		}
	}
	return true
}

func (e Event) Validate() error {
	for _, id := range []string{e.Entity, e.Book, e.Source, e.ID, e.Type, e.Subject} {
		if !token.MatchString(id) {
			return fmt.Errorf("invalid or missing identifier %q", id)
		}
	}
	if e.TransactionID != "" && !token.MatchString(e.TransactionID) {
		return fmt.Errorf("invalid transaction_id")
	}
	if !validDate(e.Date) || e.Currency != "JPY" {
		return fmt.Errorf("expected YYYY-MM-DD and JPY")
	}
	for k, n := range e.Amounts {
		if !token.MatchString(k) || n <= 0 {
			return fmt.Errorf("invalid amount %q", k)
		}
	}
	return nil
}

func (p Policy) Evaluate(e Event) (Result, error) {
	if err := p.Validate(); err != nil {
		return Result{}, err
	}
	if err := e.Validate(); err != nil {
		return Result{}, err
	}
	if p.Entity != e.Entity || p.Book != e.Book || p.EffectiveFrom > e.Date {
		return Result{}, fmt.Errorf("policy does not cover this entity, book or date")
	}
	out := Result{Event: e, Version: p.Version, Action: ActionPost, Entries: []Entry{}}
	settled := false
rules:
	for _, r := range p.Rules {
		if r.Event != e.Type {
			continue
		}
		for key, value := range r.Conditions {
			if e.Attributes[key] != value {
				continue rules
			}
		}
		if r.Action == ActionSkip {
			if e.Allocations != nil {
				return Result{}, fmt.Errorf("NO_POSTING cannot consume allocations")
			}
			out.Action, out.DecisionRule, out.Reason = ActionSkip, r.ID, r.Reason
			return out, nil
		}
		entry := Entry{Rule: r.ID, Purpose: r.Purpose}
		sums := map[string]int64{}
		for _, l := range r.Postings {
			n, ok := e.Amounts[l.Amount]
			if !ok || n > math.MaxInt64-sums[l.Side] {
				return Result{}, fmt.Errorf("%s: missing amount or overflow at %s", r.ID, l.Amount)
			}
			sums[l.Side] += n
			line := Posting{Account: l.Account, Side: l.Side, Field: l.Amount, Yen: n, Item: l.Item}
			if l.Party != "" {
				line.Party = e.Attributes[l.Party]
				if !token.MatchString(line.Party) {
					return Result{}, fmt.Errorf("%s: missing or invalid party %s", r.ID, l.Party)
				}
			}
			if l.Item == "settle" {
				if settled {
					return Result{}, fmt.Errorf("multiple settlement lines for one event")
				}
				if err := validateAllocations(e.Allocations, n); err != nil {
					return Result{}, err
				}
				line.Allocations = e.Allocations
				settled = true
			}
			entry.Postings = append(entry.Postings, line)
		}
		if sums["debit"] != sums["credit"] {
			return Result{}, fmt.Errorf("%s: unbalanced journal", r.ID)
		}
		out.Entries = append(out.Entries, entry)
	}
	if len(out.Entries) == 0 {
		return Result{}, fmt.Errorf("no matching rule for %s", e.Type)
	}
	if !settled && e.Allocations != nil {
		return Result{}, fmt.Errorf("allocations without settlement")
	}
	return out, nil
}

func DecodeEvent(data []byte) (Event, error) {
	var e Event
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&e); err != nil {
		return Event{}, err
	}
	if d.Decode(new(any)) != io.EOF {
		return Event{}, fmt.Errorf("expected one JSON event")
	}
	return e, e.Validate()
}

func validateAllocations(parts []Allocation, remaining int64) error {
	seen := map[[2]string]bool{}
	for _, a := range parts {
		key := [2]string{a.Subject, a.Purpose}
		if !token.MatchString(a.Subject) || !token.MatchString(a.Purpose) || seen[key] || a.Yen <= 0 || a.Yen > remaining {
			return fmt.Errorf("invalid allocation for %s/%s", a.Subject, a.Purpose)
		}
		seen[key] = true
		remaining -= a.Yen
	}
	if remaining != 0 {
		return fmt.Errorf("unallocated amount: %d JPY", remaining)
	}
	return nil
}

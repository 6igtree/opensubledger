package contract

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"google.golang.org/protobuf/proto"
)

// Rules of a Violation for an event that does not fit its registered type.
const (
	RuleTypeUndeclared = "event_type.undeclared"
	RuleTypeRequired   = "event_type.required"
	RuleTypeForbidden  = "event_type.forbidden"
	RuleTypeValue      = "event_type.allowed_values"
)

// CheckType returns every way the declaration of an event type is invalid.
func CheckType(t *pb.EventType) ([]Violation, error) {
	if t == nil {
		t = &pb.EventType{}
	}
	return checkMessage(t)
}

// SortType returns the type with its lists sorted. Their order means nothing.
func SortType(t *pb.EventType) *pb.EventType {
	t = proto.CloneOf(t)
	byName := func(a, b *pb.Name) int { return strings.Compare(a.GetName(), b.GetName()) }
	slices.SortFunc(t.Amounts, byName)
	slices.SortFunc(t.PartyRoles, byName)
	slices.SortFunc(t.Dimensions, byName)
	slices.SortFunc(t.Attributes, func(a, b *pb.Attribute) int { return strings.Compare(a.GetName(), b.GetName()) })
	for _, a := range t.Attributes {
		slices.Sort(a.AllowedValues)
	}
	return t
}

// Extends checks that every event valid under prior stays valid under next,
// and that next only adds to prior. It returns all incompatible changes.
func Extends(prior, next *pb.EventType) error {
	var errs []error
	refuse := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if prior.GetCoverage() != next.GetCoverage() {
		refuse("coverage cannot change")
	}
	if prior.GetSettlements() != next.GetSettlements() {
		refuse("settlements cannot change")
	}
	if prior.GetOrigin() != next.GetOrigin() {
		refuse("origin cannot change")
	}
	if prior.GetPeriod() != next.GetPeriod() {
		refuse("period cannot change")
	}
	names := func(kind string, old, new map[string]bool) {
		for _, name := range slices.Sorted(maps.Keys(old)) {
			if required, ok := new[name]; !ok {
				refuse("%s %q cannot be removed", kind, name)
			} else if required != old[name] {
				refuse("%s %q cannot change between required and optional", kind, name)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(new)) {
			if _, ok := old[name]; !ok && new[name] {
				refuse("new %s %q must be optional", kind, name)
			}
		}
	}
	names("amount", declared(prior.GetAmounts()), declared(next.GetAmounts()))
	names("party role", declared(prior.GetPartyRoles()), declared(next.GetPartyRoles()))
	names("dimension", declared(prior.GetDimensions()), declared(next.GetDimensions()))
	names("attribute", declared(prior.GetAttributes()), declared(next.GetAttributes()))
	for _, a := range prior.GetAttributes() {
		i := slices.IndexFunc(next.GetAttributes(), func(b *pb.Attribute) bool { return a.GetName() == b.GetName() })
		if i < 0 {
			continue
		}
		allowed := next.GetAttributes()[i].GetAllowedValues()
		if (len(a.GetAllowedValues()) == 0) != (len(allowed) == 0) {
			refuse("attribute %q cannot gain or lose its list of allowed values", a.GetName())
			continue
		}
		for _, v := range a.GetAllowedValues() {
			if !slices.Contains(allowed, v) {
				refuse("attribute %q: allowed value %q cannot be removed", a.GetName(), v)
			}
		}
	}
	return errors.Join(errs...)
}

// declared maps each name to whether it is required.
func declared[N interface {
	GetName() string
	GetRequired() bool
}](list []N) map[string]bool {
	m := make(map[string]bool, len(list))
	for _, n := range list {
		m[n.GetName()] = n.GetRequired()
	}
	return m
}

// CheckAgainst returns every way an event that passed Check does not fit the
// registered declaration of its type.
func CheckAgainst(t *pb.EventType, e *pb.AccountingEvent) []Violation {
	var found []Violation
	add := func(field, rule, format string, args ...any) {
		found = append(found, Violation{Field: field, Rule: rule, Message: fmt.Sprintf(format, args...)})
	}
	names := func(field, kind string, declared map[string]bool, has []string) {
		for _, name := range has {
			if _, ok := declared[name]; !ok {
				add(fmt.Sprintf("%s[%q]", field, name), RuleTypeUndeclared, "%s does not declare the %s %q", t.GetType(), kind, name)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(declared)) {
			if declared[name] && !slices.Contains(has, name) {
				add(field, RuleTypeRequired, "%s requires the %s %q", t.GetType(), kind, name)
			}
		}
	}
	names("amounts", "amount", declared(t.GetAmounts()), slices.Sorted(maps.Keys(e.GetAmounts())))
	names("attributes", "attribute", declared(t.GetAttributes()), slices.Sorted(maps.Keys(e.GetAttributes())))
	names("dimensions", "dimension", declared(t.GetDimensions()), slices.Sorted(maps.Keys(e.GetDimensions())))
	var roles []string
	for _, p := range e.GetParties() {
		roles = append(roles, p.GetRole())
	}
	names("parties", "party role", declared(t.GetPartyRoles()), roles)
	for _, a := range t.GetAttributes() {
		v, ok := e.GetAttributes()[a.GetName()]
		if ok && len(a.GetAllowedValues()) > 0 && !slices.Contains(a.GetAllowedValues(), v) {
			add(fmt.Sprintf("attributes[%q]", a.GetName()), RuleTypeValue, "%s allows only %s", t.GetType(), strings.Join(a.GetAllowedValues(), ", "))
		}
	}

	coverage := pb.CoverageKind_COVERAGE_KIND_NONE
	switch {
	case e.GetCoverage().GetItems() != nil:
		coverage = pb.CoverageKind_COVERAGE_KIND_ITEMS
	case e.GetCoverage().GetAggregate() != nil:
		coverage = pb.CoverageKind_COVERAGE_KIND_AGGREGATE
	}
	if coverage != t.GetCoverage() {
		rule := RuleTypeRequired
		if t.GetCoverage() == pb.CoverageKind_COVERAGE_KIND_NONE {
			rule = RuleTypeForbidden
		}
		add("coverage", rule, "%s has %s, not %s", t.GetType(), t.GetCoverage(), coverage)
	}
	presence := func(field string, want pb.Presence, has bool) {
		if has && want == pb.Presence_PRESENCE_FORBIDDEN {
			add(field, RuleTypeForbidden, "%s must not have %s", t.GetType(), field)
		}
		if !has && want == pb.Presence_PRESENCE_REQUIRED {
			add(field, RuleTypeRequired, "%s requires %s", t.GetType(), field)
		}
	}
	presence("settlements", t.GetSettlements(), len(e.GetSettlements()) > 0)
	presence("period", t.GetPeriod(), e.GetPeriod() != nil)

	origins := 0
	for i, r := range e.GetReferences() {
		if r.GetRelation() != pb.Relation_RELATION_CORRECTS && r.GetRelation() != pb.Relation_RELATION_REVERSES {
			continue
		}
		if r.GetRelation() != t.GetOrigin() {
			add(fmt.Sprintf("references[%d]", i), RuleTypeForbidden, "%s must not have %s", t.GetType(), r.GetRelation())
			continue
		}
		origins++
	}
	if t.GetOrigin() != pb.Relation_RELATION_UNSPECIFIED && origins != 1 {
		add("references", RuleTypeRequired, "%s requires exactly one reference with %s", t.GetType(), t.GetOrigin())
	}
	return found
}

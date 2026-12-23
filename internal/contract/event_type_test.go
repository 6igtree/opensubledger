package contract

import (
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func reduced() *pb.EventType {
	return &pb.EventType{Type: "sale.reduced", Description: "A sale was reduced.",
		Coverage: pb.CoverageKind_COVERAGE_KIND_NONE, Settlements: pb.Presence_PRESENCE_REQUIRED,
		Period: pb.Presence_PRESENCE_FORBIDDEN, Origin: pb.Relation_RELATION_CORRECTS,
		Amounts:    []*pb.Name{{Name: "net", Required: true}, {Name: "tax"}},
		PartyRoles: []*pb.Name{{Name: "customer", Required: true}},
		Dimensions: []*pb.Name{{Name: "branch"}},
		Attributes: []*pb.Attribute{{Name: "reason_code", Required: true, AllowedValues: []string{"damage", "delay"}}, {Name: "note"}}}
}

func reduction() *pb.AccountingEvent {
	target := &pb.EventReference{Source: "shop", EventId: "1"}
	return &pb.AccountingEvent{Entity: "e", Source: "shop", EventId: "2", Type: "sale.reduced", Currency: "JPY",
		OccurredAt: timestamppb.New(time.Unix(1, 0)), Amounts: map[string]*pb.Amount{"net": {Value: "1"}},
		Parties: []*pb.Party{{Role: "customer", PartyId: "c"}}, Attributes: map[string]string{"reason_code": "delay"},
		Settlements: []*pb.Settlement{{Target: &pb.Settlement_ItemKey{ItemKey: "k"}, Amount: "1"}},
		References:  []*pb.Reference{{Relation: pb.Relation_RELATION_CORRECTS, Target: &pb.Reference_Event{Event: target}}}}
}

func TestCheckAgainst(t *testing.T) {
	period := &pb.Period{Start: timestamppb.New(time.Unix(0, 0)), End: timestamppb.New(time.Unix(1, 0))}
	related := &pb.Reference{Relation: pb.Relation_RELATION_RELATES_TO, Target: reduction().References[0].Target}
	reverses := &pb.Reference{Relation: pb.Relation_RELATION_REVERSES, Target: reduction().References[0].Target}
	for name, c := range map[string]struct {
		change func(*pb.EventType, *pb.AccountingEvent)
		want   []string // field and rule
	}{
		"valid": {func(*pb.EventType, *pb.AccountingEvent) {}, nil},
		"optional names and other relations": {func(_ *pb.EventType, e *pb.AccountingEvent) {
			e.Amounts["tax"], e.Attributes["note"], e.Dimensions = &pb.Amount{Value: "1"}, "x", map[string]string{"branch": "b"}
			e.References = append(e.References, related)
		}, nil},
		"undeclared names": {func(_ *pb.EventType, e *pb.AccountingEvent) {
			e.Amounts["nett"], e.Attributes["why"], e.Dimensions = &pb.Amount{Value: "1"}, "x", map[string]string{"area": "b"}
			e.Parties = append(e.Parties, &pb.Party{Role: "payer", PartyId: "p"})
		}, []string{`amounts["nett"] undeclared`, `attributes["why"] undeclared`, `dimensions["area"] undeclared`, `parties["payer"] undeclared`}},
		"missing names": {func(_ *pb.EventType, e *pb.AccountingEvent) { e.Amounts, e.Attributes, e.Parties = nil, nil, nil },
			[]string{"amounts required", "attributes required", "parties required"}},
		"value":              {func(_ *pb.EventType, e *pb.AccountingEvent) { e.Attributes["reason_code"] = "x" }, []string{`attributes["reason_code"] allowed_values`}},
		"unexpected items":   {func(_ *pb.EventType, e *pb.AccountingEvent) { e.Coverage = items() }, []string{"coverage forbidden"}},
		"missing items":      {func(p *pb.EventType, _ *pb.AccountingEvent) { p.Coverage = pb.CoverageKind_COVERAGE_KIND_ITEMS }, []string{"coverage required"}},
		"items for total":    {func(p *pb.EventType, e *pb.AccountingEvent) { p.Coverage, e.Coverage = 3, items() }, []string{"coverage required"}},
		"missing settlement": {func(_ *pb.EventType, e *pb.AccountingEvent) { e.Settlements = nil }, []string{"settlements required"}},
		"settlement":         {func(p *pb.EventType, _ *pb.AccountingEvent) { p.Settlements = 1 }, []string{"settlements forbidden"}},
		"period":             {func(_ *pb.EventType, e *pb.AccountingEvent) { e.Period = period }, []string{"period forbidden"}},
		"missing period":     {func(p *pb.EventType, _ *pb.AccountingEvent) { p.Period = 3 }, []string{"period required"}},
		"missing origin":     {func(_ *pb.EventType, e *pb.AccountingEvent) { e.References = nil }, []string{"references required"}},
		"two origins":        {func(_ *pb.EventType, e *pb.AccountingEvent) { e.References = append(e.References, e.References[0]) }, []string{"references required"}},
		"wrong origin": {func(_ *pb.EventType, e *pb.AccountingEvent) { e.References = []*pb.Reference{reverses} },
			[]string{"references[0] forbidden", "references required"}},
		"unexpected origin": {func(p *pb.EventType, _ *pb.AccountingEvent) { p.Origin = 0 }, []string{"references[0] forbidden"}},
	} {
		declared, e := reduced(), reduction()
		c.change(declared, e)
		var got []string
		for _, v := range CheckAgainst(declared, e) {
			got = append(got, v.Field+" "+strings.TrimPrefix(v.Rule, "event_type."))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
	}
}

func items() *pb.Coverage {
	return &pb.Coverage{Covered: &pb.Coverage_Items{Items: &pb.Items{Keys: []string{"i"}}}}
}

func TestCheckType(t *testing.T) {
	if v, err := CheckType(reduced()); err != nil || len(v) > 0 {
		t.Fatal(v, err)
	}
	for name, change := range map[string]func(*pb.EventType){
		"no description": func(p *pb.EventType) { p.Description = "" },
		"no coverage":    func(p *pb.EventType) { p.Coverage = 0 },
		"no settlements": func(p *pb.EventType) { p.Settlements = 0 },
		"no period":      func(p *pb.EventType) { p.Period = 0 },
		"origin":         func(p *pb.EventType) { p.Origin = pb.Relation_RELATION_SUPPORTS },
		"name":           func(p *pb.EventType) { p.Amounts[0].Name = "a b" },
		"amounts":        func(p *pb.EventType) { p.Amounts[1].Name = "net" },
		"attributes":     func(p *pb.EventType) { p.Attributes[1].Name = "reason_code" },
		"values":         func(p *pb.EventType) { p.Attributes[0].AllowedValues[1] = "damage" },
		"total":          func(p *pb.EventType) { p.Coverage = pb.CoverageKind_COVERAGE_KIND_AGGREGATE },
	} {
		p := reduced()
		change(p)
		if v, err := CheckType(p); err != nil || len(v) != 1 {
			t.Error(name, v, err)
		}
	}
	if v, err := CheckType(nil); err != nil || len(v) == 0 {
		t.Error("accepted no type", v, err)
	}
}

func TestExtends(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*pb.EventType)
		want   string
	}{
		"same": {func(*pb.EventType) {}, ""},
		"additions": {func(p *pb.EventType) {
			p.Description, p.Amounts[0].Description = "Better.", "Better."
			p.Amounts = append(p.Amounts, &pb.Name{Name: "fee"})
			p.Attributes = append(p.Attributes, &pb.Attribute{Name: "kind", AllowedValues: []string{"a"}})
			p.Attributes[0].AllowedValues = append(p.Attributes[0].AllowedValues, "loss")
		}, ""},
		"removed":          {func(p *pb.EventType) { p.Dimensions = nil }, `dimension "branch" cannot be removed`},
		"new required":     {func(p *pb.EventType) { p.Amounts = append(p.Amounts, &pb.Name{Name: "fee", Required: true}) }, `new amount "fee" must be optional`},
		"becomes required": {func(p *pb.EventType) { p.Amounts[1].Required = true }, `amount "tax" cannot change`},
		"becomes optional": {func(p *pb.EventType) { p.PartyRoles[0].Required = false }, `party role "customer" cannot change`},
		"value removed":    {func(p *pb.EventType) { p.Attributes[0].AllowedValues = []string{"damage", "x"} }, `allowed value "delay" cannot be removed`},
		"values added":     {func(p *pb.EventType) { p.Attributes[1].AllowedValues = []string{"x"} }, `attribute "note" cannot gain or lose`},
		"values dropped":   {func(p *pb.EventType) { p.Attributes[0].AllowedValues = nil }, `attribute "reason_code" cannot gain or lose`},
		"coverage":         {func(p *pb.EventType) { p.Coverage = 2 }, "coverage cannot change"},
		"settlements":      {func(p *pb.EventType) { p.Settlements = 2 }, "settlements cannot change"},
		"origin":           {func(p *pb.EventType) { p.Origin = 0 }, "origin cannot change"},
		"period":           {func(p *pb.EventType) { p.Period = 2 }, "period cannot change"},
	} {
		next := reduced()
		c.change(next)
		err := Extends(reduced(), next)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
	}
}

// Every field of a type has to be compared when it changes: a new field
// must not slip past Extends, CheckAgainst and SortType.
func TestEventTypeFieldsAreKnown(t *testing.T) {
	for m, want := range map[proto.Message]int{&pb.EventType{}: 10, &pb.Name{}: 3, &pb.Attribute{}: 4} {
		if n := m.ProtoReflect().Descriptor().Fields().Len(); n != want {
			t.Errorf("%s has %d fields, the checks cover %d", m.ProtoReflect().Descriptor().Name(), n, want)
		}
	}
}

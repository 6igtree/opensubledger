package accounting

import (
	"errors"
	"strings"
	"testing"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"google.golang.org/protobuf/proto"
)

func TestEventTypeRegistration(t *testing.T) {
	ctx, c, c2 := testDB(t)
	revisions := func() (n int) {
		requireSuccess(t, c.QueryRow(ctx, "SELECT count(*) FROM event_types WHERE type='x.done'").Scan(&n))
		return n
	}
	x := &pb.EventType{Type: "x.done", Description: "X is done.", Coverage: pb.CoverageKind_COVERAGE_KIND_ITEMS,
		Settlements: pb.Presence_PRESENCE_FORBIDDEN, Period: pb.Presence_PRESENCE_FORBIDDEN, Amounts: []*pb.Name{{Name: "b"}, {Name: "a"}}}
	requireSuccess(t, ApplyEventTypes(ctx, c, x))
	reordered := proto.CloneOf(x)
	reordered.Amounts[0], reordered.Amounts[1] = reordered.Amounts[1], reordered.Amounts[0]
	requireSuccess(t, ApplyEventTypes(ctx, c, reordered))
	if n := revisions(); n != 1 {
		t.Fatal("the same type was registered again", n)
	}

	// Concurrent extensions of the same revision both succeed or the one
	// that would drop the other's name is refused.
	errs := make(chan error, 2)
	for i, db := range []DB{c, c2} {
		go func() {
			next := proto.CloneOf(x)
			next.Amounts = append(next.Amounts, &pb.Name{Name: []string{"c", "d"}[i]})
			errs <- ApplyEventTypes(ctx, db, next)
		}()
	}
	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrTypeChanged) || revisions() != 2 {
		t.Fatal(first, second, revisions())
	}

	// One incompatible type leaves all of the call unregistered.
	other := proto.CloneOf(x)
	other.Type = "another"
	broken := proto.CloneOf(x)
	broken.Amounts = nil
	if err := ApplyEventTypes(ctx, c, other, broken); !errors.Is(err, ErrTypeChanged) {
		t.Fatal(err)
	}
	types, err := EventTypes(ctx, c)
	requireSuccess(t, err)
	found := 0
	for i, e := range types {
		if i > 0 && types[i-1].GetType() >= e.GetType() || e.GetType() == "another" {
			t.Fatal("unexpected", e.GetType())
		}
		if e.GetType() == "x.done" {
			found = len(e.GetAmounts())
		}
	}
	if found != 3 {
		t.Fatal("not the current revision", found)
	}
	for _, sql := range []string{
		"INSERT INTO event_types(type,revision,definition) SELECT type,9,definition FROM event_types WHERE type='x.done' LIMIT 1",
		"INSERT INTO event_types(type,revision,definition) SELECT 'y',1,definition FROM event_types WHERE type='x.done' LIMIT 1",
		"UPDATE event_types SET definition='{}'",
		"DELETE FROM event_types",
	} {
		if _, err := c.Exec(ctx, sql); err == nil {
			t.Error("accepted", sql)
		}
	}
}

func TestParseEventTypes(t *testing.T) {
	const x = "- {type: x, description: X., coverage: COVERAGE_KIND_NONE, settlements: PRESENCE_FORBIDDEN, period: PRESENCE_FORBIDDEN}\n"
	if types, err := ParseEventTypes([]byte(x)); err != nil || len(types) != 1 {
		t.Fatal(types, err)
	}
	for data, want := range map[string]string{
		"":                                     "event types",
		"[]":                                   "no event types",
		x + x:                                  "appears twice",
		x + "---\n" + x:                        "single YAML document",
		strings.Replace(x, "type", "typ", 1):   "typ",
		strings.Replace(x, "_NONE", "_ALL", 1): "COVERAGE_KIND_ALL",
		strings.Replace(x, "X.", `""`, 1):      "description",
		"- {type: x, type: y}":                 "already defined",
	} {
		if _, err := ParseEventTypes([]byte(data)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want %q, got %v", data, want, err)
		}
	}
}

// A policy that no event of the registered types can satisfy is refused with
// every reason, and nothing of it is stored.
func TestPolicyFitsEventTypes(t *testing.T) {
	ctx, c, _ := testDB(t)
	base, _ := seriesExample(t)
	rule := func(p *Policy, id string) *Rule {
		for i := range p.Rules {
			if p.Rules[i].ID == id {
				return &p.Rules[i]
			}
		}
		t.Fatal(id)
		return nil
	}
	requireSuccess(t, base.CheckTypes(testTypes(t)))
	for want, change := range map[string]func(*Policy){
		`"nope" is not registered`:                               func(p *Policy) { rule(p, "consulting").Event = "nope" },
		`consulting.accepted does not declare the amount "typo"`: func(p *Policy) { rule(p, "consulting").Postings[0].Amount = "typo" },
		`party role "payer"`:                                     func(p *Policy) { rule(p, "consulting").Postings[0].Party = "payer" },
		`attribute "typo"`:                                       func(p *Policy) { rule(p, "marketplace").Conditions = map[string]string{"typo": "x"} },
		`does not allow "agent"`:                                 func(p *Policy) { rule(p, "marketplace").Conditions = map[string]string{"model": "agent"} },
		"never has settlements":                                  func(p *Policy) { rule(p, "consulting").Postings[1].Item = "settle" },
		"needs COVERAGE_KIND_AGGREGATE":                          func(p *Policy) { p.Recognition[0].Coverage = CoverageScope },
		"needs RELATION_CORRECTS":                                func(p *Policy) { rule(p, "adjust").Event = "fee.reverse" },
		`attribute "reason_code"`: func(p *Policy) {
			rule(p, "adjust").Series.Direction = "increase"
			rule(p, "adjust").Event = "fee.reverse"
		},
	} {
		p, _ := seriesExample(t)
		change(&p)
		if err := p.CheckTypes(testTypes(t)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	two, _ := seriesExample(t)
	rule(&two, "consulting").Postings[0].Amount = "typo"
	rule(&two, "marketplace").Event = "nope"
	err := Apply(ctx, c, two)
	if err == nil || !strings.Contains(err.Error(), "typo") || !strings.Contains(err.Error(), "nope") {
		t.Fatal(err)
	}
	var n int
	requireSuccess(t, c.QueryRow(ctx, "SELECT count(*) FROM accounting_entities").Scan(&n))
	if n != 0 {
		t.Fatal("stored part of a refused policy")
	}
}

package accounting

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// A purpose is an immutable accounting identifier: later versions keep or
// retire it, never drop, reactivate or silently replace it.
func TestPurposeIdentity(t *testing.T) {
	ctx, c, _ := testDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	refused := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal("expected", want, "got", err)
		}
	}
	// Sales and costs of one delivery share a namespace and an event type:
	// legitimate, and nothing was used before, so nothing to acknowledge.
	v1 := policy(t)
	must(Apply(ctx, c, v1))

	version := func(n int, change func(*Policy)) Policy {
		p := policy(t)
		p.Version, p.EffectiveFrom = n, "2026-0"+string(rune('0'+n))+"-01"
		change(&p)
		return p
	}
	recognition := func(p *Policy, purpose string) *Recognizing {
		return &p.Recognition[slices.IndexFunc(p.Recognition, func(r Recognizing) bool { return r.Purpose == purpose })]
	}
	dropRules := func(p *Policy, purpose string) {
		p.Rules = slices.DeleteFunc(p.Rules, func(r Rule) bool { return r.Purpose == purpose })
	}

	refused(Apply(ctx, c, version(2, func(p *Policy) {
		dropRules(p, "agency_sale")
		p.Recognition = slices.DeleteFunc(p.Recognition, func(r Recognizing) bool { return r.Purpose == "agency_sale" })
	})), "retire it instead of removing it")
	// The display name may change.
	must(Apply(ctx, c, version(2, func(p *Policy) { recognition(p, "service_revenue").Name = "役務売上" })))

	refused(Apply(ctx, c, version(3, func(p *Policy) { recognition(p, "agency_sale").Status = PurposeRetired })), "is retired")
	must(Apply(ctx, c, version(3, func(p *Policy) {
		dropRules(p, "agency_sale")
		recognition(p, "agency_sale").Status = PurposeRetired
	})))
	refused(Apply(ctx, c, version(4, func(p *Policy) {})), "cannot become active again")

	// Renaming service_revenue to revenue would let the same delivery be
	// recognized twice. It is refused until the new purpose is acknowledged.
	renamed := version(4, func(p *Policy) {
		dropRules(p, "agency_sale")
		recognition(p, "agency_sale").Status = PurposeRetired
		recognition(p, "service_revenue").Status = PurposeRetired
		p.Recognition = append(p.Recognition, Recognizing{Purpose: "revenue", Name: "売上", Coverage: CoverageItem, Namespace: "orders"})
		for i := range p.Rules {
			if p.Rules[i].Purpose == "service_revenue" {
				p.Rules[i].Purpose = "revenue"
			}
		}
	})
	err := Apply(ctx, c, renamed)
	var overlap *OverlapError
	if !errors.As(err, &overlap) || len(overlap.Overlaps) != 2 {
		t.Fatalf("%#v", err)
	}
	if o := overlap.Overlaps; o[0].With != "service_revenue" || !slices.Equal(o[0].Events, []string{"consulting.accepted", "delivery.completed"}) ||
		o[1].With != "subcontracting_cost" || !slices.Equal(o[1].Events, []string{"delivery.completed"}) {
		t.Fatalf("%+v", o)
	}
	if !errors.As(Apply(ctx, c, renamed, "other"), &overlap) {
		t.Fatal("accepted an acknowledgment of another purpose")
	}
	must(Apply(ctx, c, renamed, "revenue"))
	var acknowledged int
	must(c.QueryRow(ctx, "SELECT jsonb_array_length(acknowledged) FROM accounting_policies WHERE version=4").Scan(&acknowledged))
	if acknowledged != 2 {
		t.Fatal("acknowledgment not recorded", acknowledged)
	}
	next := renamed
	next.Version, next.EffectiveFrom = 5, "2026-05-01"
	refused(Apply(ctx, c, next, "revenue"), "nothing to acknowledge")
	must(Apply(ctx, c, next))

	// A purpose registered without rules gains nothing; adding its rules
	// later is checked like a new purpose.
	later := func(n int, month string, change func(*Policy)) Policy {
		p := next
		p.Version, p.EffectiveFrom = n, "2026-"+month+"-01"
		p.Recognition = slices.Clone(next.Recognition)
		p.Rules = slices.Clone(next.Rules)
		change(&p)
		return p
	}
	idle := Recognizing{Purpose: "bonus", Coverage: CoverageItem, Namespace: "orders"}
	v6 := later(6, "07", func(p *Policy) { p.Recognition = append(p.Recognition, idle) })
	must(Apply(ctx, c, v6))
	v7 := later(7, "08", func(p *Policy) {
		p.Recognition = append(p.Recognition, idle)
		p.Rules = append(p.Rules, Rule{ID: "delivery-bonus", Event: "delivery.completed", Purpose: "bonus",
			Postings: []Posting{{Account: "ar", Side: "debit", Amount: "fare"}, {Account: "revenue", Side: "credit", Amount: "fare"}}})
	})
	// Retired service_revenue once handled deliveries too.
	if err := Apply(ctx, c, v7); !errors.As(err, &overlap) || len(overlap.Overlaps) != 3 || overlap.Overlaps[0].Purpose != "bonus" ||
		overlap.Overlaps[1].With != "service_revenue" {
		t.Fatal("added an overlapping rule to a used purpose", err)
	}
	must(Apply(ctx, c, v7, "bonus"))

	// The database refuses a recognition under a retired purpose, whatever
	// the writer.
	err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO accounting_events(entity,source,event_id,event_type,occurred_at,payload,raw,digest)
 VALUES('demo','direct','x','delivery.completed','2026-06-01T00:00:00Z','{}','','');
INSERT INTO event_processing(entity,source,event_id,book,attempt,status,accounting_date,policy_version) VALUES('demo','direct','x','primary',1,'COMPLETED','2026-06-01',5);
INSERT INTO accounting_decisions(entity,book,source,event_id,policy_version,evaluator,outcome,attempt,accounting_date,plan,created_xact)
 VALUES('demo','primary','direct','x',5,'sql','RECOGNIZE',1,'2026-06-01','[]','0');
INSERT INTO accounting_recognitions(entity,book,source,event_id,ordinal,purpose,rule_id,coverage_mode,namespace,currency,amount)
 VALUES('demo','primary','direct','x',0,'service_revenue','r','item','orders','JPY',1)`)
		return err
	})
	refused(err, "not active")
}

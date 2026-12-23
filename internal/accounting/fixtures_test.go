package accounting

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"

	"github.com/6igtree/opensubledger/internal/contract"
	"github.com/jackc/pgx/v5/pgconn"
)

// insertFact stores an event with SQL, as a writer that skips the
// application would.
func insertFact(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, e Event) error {
	normalized, err := e.MarshalJSON()
	if err != nil {
		return err
	}
	_, err = db.Exec(ctx, "INSERT INTO accounting_events(entity,source,event_id,normalized,normalization) VALUES($1,$2,$3,$4,$5)",
		e.Entity, e.Source, e.ID, normalized, contract.NormalizationVersion)
	return err
}

// strayDeposit is a deposit for a capture that never arrives.
func strayDeposit(id, at string) Event {
	return Event{Entity: "services", Source: "bank", ID: id, Type: "bank.deposit_confirmed", OccurredAt: at, Currency: "JPY",
		Amounts: amounts("gross", "100", "net", "100", "fee", "0"), Parties: []PartyRole{{"processor", "psp:1"}},
		Coverage: &Coverage{Items: []string{"deposit:" + id}}, Allocations: []Allocation{{"capture:unknown", "100"}}, TransactionID: "order:42"}
}

func exampleTypes(t *testing.T) []*pb.EventType {
	t.Helper()
	data, err := os.ReadFile("../../examples/event-types.yaml")
	requireSuccess(t, err)
	types, err := ParseEventTypes(data)
	requireSuccess(t, err)
	return types
}

// testTypes adds what the tests need: more optional names on the types of
// the samples, and types that only tests use.
func testTypes(t *testing.T) []*pb.EventType {
	t.Helper()
	types := exampleTypes(t)
	extend := func(name string, amounts, attributes, roles string) {
		i := slices.IndexFunc(types, func(e *pb.EventType) bool { return e.GetType() == name })
		types[i].Amounts = append(types[i].Amounts, optionalNames(amounts)...)
		types[i].PartyRoles = append(types[i].PartyRoles, optionalNames(roles)...)
		for _, n := range optionalNames(attributes) {
			types[i].Attributes = append(types[i].Attributes, &pb.Attribute{Name: n.Name})
		}
	}
	extend("delivery.completed", "other_fare other_cost net_fare", "", "")
	extend("consulting.accepted", "missing", "", "customer")
	extend("bank.received_with_fee", "other", "", "")
	extend("fee.reverse", "tax gross total other", "", "customer")
	add := func(name string, coverage pb.CoverageKind, origin pb.Relation, amounts, attributes, roles string) {
		period := pb.Presence_PRESENCE_OPTIONAL
		if coverage == pb.CoverageKind_COVERAGE_KIND_AGGREGATE {
			period = pb.Presence_PRESENCE_REQUIRED
		}
		types = append(types, &pb.EventType{Type: name, Description: "Only for tests.", Coverage: coverage, Origin: origin, Period: period,
			Settlements: pb.Presence_PRESENCE_OPTIONAL})
		extend(name, amounts, attributes, roles)
	}
	const items, none = pb.CoverageKind_COVERAGE_KIND_ITEMS, pb.CoverageKind_COVERAGE_KIND_NONE
	const corrects, reverses, no = pb.Relation_RELATION_CORRECTS, pb.Relation_RELATION_REVERSES, pb.Relation_RELATION_UNSPECIFIED
	add("rebate.confirmed", pb.CoverageKind_COVERAGE_KIND_AGGREGATE, no, "total", "", "beneficiary")
	add("rebate.lines_confirmed", items, no, "total", "", "")
	add("amount.reduced", items, corrects, "fee", "", "")
	add("fee.adjust", none, corrects, "fee", "reason_code terms", "customer")
	add("secondary.reinstate", none, corrects, "fee", "reason_code", "")
	add("subscription.reduced", none, corrects, "reduction", "reason_code", "customer")
	add("fee.raise", none, corrects, "fee", "reason_code", "customer")
	add("refund.paid", items, no, "fee", "terms", "customer")
	add("subscription.invoiced", items, no, "total", "", "customer")
	add("subscription.month_earned", items, no, "earned", "", "customer")
	add("delivery.canceled", none, reverses, "", "fare_status cost_status", "")
	add("order.shipped", items, no, "goods shipping", "shipping", "customer")
	add("payment.received", items, no, "received", "", "customer")
	return types
}

func optionalNames(list string) (names []*pb.Name) {
	for _, name := range strings.Fields(list) {
		names = append(names, &pb.Name{Name: name})
	}
	return names
}

// submitRaw submits JSON and returns the first rejection as the error.
func submitRaw(ctx context.Context, db DB, raws ...json.RawMessage) ([]Submission, error) {
	outcomes, err := SubmitJSON(ctx, db, raws...)
	if err != nil {
		return nil, err
	}
	return accepted(outcomes)
}

func accepted(outcomes []Outcome) ([]Submission, error) {
	list := make([]Submission, len(outcomes))
	for i, o := range outcomes {
		if o.Rejected != nil {
			return nil, o.Rejected
		}
		list[i] = *o.Accepted
	}
	return list, nil
}

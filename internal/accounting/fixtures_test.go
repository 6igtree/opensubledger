package accounting

import (
	"context"
	"encoding/json"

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

package accounting

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/6igtree/opensubledger/internal/money"
	"github.com/jackc/pgx/v5"
)

type Measure struct {
	Accounts []string `yaml:"accounts" json:"accounts"`
	Side     string   `yaml:"side" json:"side"`
}

type SeriesOperation struct {
	Op        string `yaml:"op" json:"op"`
	Target    string `yaml:"target" json:"target"`
	Amount    string `yaml:"amount" json:"amount"`
	Direction string `yaml:"direction" json:"direction"`
}

func (m *Measure) validate(accounts map[string]Account) error {
	if m == nil {
		return nil
	}
	if len(m.Accounts) == 0 || m.Side != "credit" && m.Side != "debit" {
		return fmt.Errorf("measure requires accounts and a debit or credit side")
	}
	for i, a := range m.Accounts {
		if accounts[a].Code == "" || slices.Contains(m.Accounts[:i], a) {
			return fmt.Errorf("unknown or repeated measurement account %q", a)
		}
	}
	return nil
}

func (s *SeriesOperation) validate(r Rule, rp Recognizing) error {
	if s == nil {
		return nil
	}
	if rp.Measure == nil || s.Target != r.Purpose || !token.MatchString(s.Amount) ||
		!((s.Op == "adjust" && (s.Direction == "increase" || s.Direction == "decrease")) || (s.Op == "reverse" && s.Direction == "decrease") || (s.Op == "re_recognize" && s.Direction == "increase")) {
		return fmt.Errorf("%s: invalid series operation, target, measurement or direction", r.ID)
	}
	for _, l := range r.Postings {
		if s.Op == "re_recognize" && l.Item != "" {
			return fmt.Errorf("%s: reinstatement cannot manage open items", r.ID)
		}
		if s.Op == "reverse" && l.Item == "open" {
			return fmt.Errorf("%s: reversals cannot create a new open item", r.ID)
		}
	}
	return nil
}

// The journal has already balanced within int64. Each measured side is
// a subset of that side, so the signed net fits in the same range.
func (r *Recognition) measure(cur money.Currency, rp Recognizing, op *SeriesOperation, e Event, debit money.Amount) error {
	r.Kind = "initial"
	net := debit.Minor
	if m := rp.Measure; m != nil {
		net = 0
		for _, l := range r.Lines {
			if !slices.Contains(m.Accounts, l.Account) {
				continue
			}
			n, err := money.Parse(cur, l.Amount)
			if err != nil {
				return err
			}
			if l.Side == m.Side {
				net += n.Minor
			} else {
				net -= n.Minor
			}
		}
	}
	if net == 0 || op == nil && net < 0 {
		return fmt.Errorf("invalid recognition amount")
	}
	if op != nil {
		relation := "corrects"
		r.Kind = "adjustment"
		if op.Op == "re_recognize" {
			r.Kind = "re_recognition"
			if e.Source != reinstatementSource || !slices.ContainsFunc(e.References, func(ref Reference) bool {
				return ref.Relation == "supports" && (ref.Type == "document" || ref.Type == "external") && ref.ID != ""
			}) {
				return fmt.Errorf("manual re-recognition requires supporting evidence")
			}
		}
		if op.Op == "reverse" {
			relation = "reverses"
			r.Kind = "reversal"
		}
		if op.Direction == "increase" && strings.TrimSpace(e.Attributes["reason_code"]) == "" {
			return fmt.Errorf("increase requires reason_code")
		}
		n, err := money.Parse(cur, e.Amounts[op.Amount].Value)
		if err != nil {
			return fmt.Errorf("series amount %s: %w", op.Amount, err)
		}
		signed := n.Minor
		if op.Direction == "decrease" {
			signed = -signed
		}
		if signed != net {
			return fmt.Errorf("series amount does not match measured journal effect")
		}
		for _, ref := range e.References {
			if ref.Relation != "corrects" && ref.Relation != "reverses" {
				continue
			}
			if r.Origin != nil || ref.Relation != relation || ref.Type != "event" || ref.Source == "" {
				return fmt.Errorf("expected one %s event reference", relation)
			}
			r.Origin = &Origin{ref.Source, ref.ID}
		}
		if r.Origin == nil {
			return fmt.Errorf("missing %s event reference", relation)
		}
	}
	r.Effect = money.FormatMinor(cur, fmt.Sprint(net))
	r.Amount = strings.TrimPrefix(r.Effect, "-")
	return nil
}

type Origin struct {
	Source string `json:"source"`
	ID     string `json:"id"`
}

type SeriesEntry struct {
	ID       int64  `json:"id"`
	SeriesID int64  `json:"series_id"`
	Source   string `json:"source"`
	EventID  string `json:"event_id"`
	Date     string `json:"accounting_date"`
	Kind     string `json:"kind"`
	Currency string `json:"currency"`
	Effect   string `json:"effect"`
	Balance  string `json:"balance"`
}

// Series shows balances in registration order, including later corrections.
func Series(ctx context.Context, db DB, entity, book, source, id, purpose string) ([]SeriesEntry, error) {
	var out []SeriesEntry
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id,r.series_id,r.source,r.event_id,to_char(d.accounting_date,'YYYY-MM-DD'),r.kind,r.currency,
 osl_amount(r.effect,r.currency),osl_amount(sum(r.effect) OVER (ORDER BY r.id),r.currency)
 FROM accounting_recognitions a JOIN accounting_recognitions r ON r.series_id=a.series_id
 JOIN accounting_decisions d ON (d.entity,d.book,d.source,d.event_id)=(r.entity,r.book,r.source,r.event_id)
 WHERE (a.entity,a.book,a.source,a.event_id,a.purpose)=($1,$2,$3,$4,$5) ORDER BY r.id`, entity, book, source, id, purpose)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[SeriesEntry])
		if err == nil && len(out) == 0 {
			return pgx.ErrNoRows
		}
		return err
	})
	return out, err
}

type balanceLookup func(purpose string) (string, error)
type balanceReadError struct{ err error }

func (e balanceReadError) Error() string { return e.err.Error() }

var errEmptySeries = errors.New("series already reversed")
var errMissingOrigin = errors.New("missing series origin")
var errNoRecognition = errors.New("missing original recognition")

// Posting holds the entity lock. Replay uses the position of the recorded
// reversal, including when a later reinstatement has changed the balance.
func reversalBalance(ctx context.Context, tx pgx.Tx, p Policy, e Event, replay bool) balanceLookup {
	return func(purpose string) (string, error) {
		var origin *Reference
		for i := range e.References {
			ref := &e.References[i]
			if ref.Relation != "reverses" && ref.Relation != "corrects" {
				continue
			}
			if origin != nil || ref.Relation != "reverses" || ref.Type != "event" {
				return "", errors.New("expected one reverses event reference")
			}
			origin = ref
		}
		if origin == nil {
			return "", errors.New("missing reverses event reference")
		}
		var amount *string
		err := tx.QueryRow(ctx, `SELECT osl_amount(sum(r.effect),root.currency)
 FROM accounting_events f
 LEFT JOIN accounting_recognitions root ON (root.entity,root.source,root.event_id)=(f.entity,f.source,f.event_id)
  AND root.book=$2 AND root.purpose=$5 AND root.kind='initial'
 LEFT JOIN accounting_recognitions r ON r.series_id=root.id AND (NOT $6 OR r.id<(
  SELECT id FROM accounting_recognitions WHERE entity=$1 AND book=$2 AND purpose=$5 AND source=$7 AND event_id=$8 AND kind='reversal'))
 WHERE (f.entity,f.source,f.event_id)=($1,$3,$4) GROUP BY root.currency`, e.Entity, p.Book, origin.Source, origin.ID, purpose, replay, e.Source, e.ID).Scan(&amount)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errMissingOrigin
		}
		if err != nil {
			return "", balanceReadError{err}
		}
		if amount == nil {
			var pending bool
			if err := tx.QueryRow(ctx, "SELECT osl_origin_pending($1,$2,$3,$4,$5)", e.Entity, p.Book, origin.Source, origin.ID, purpose).Scan(&pending); err != nil {
				return "", balanceReadError{err}
			}
			if pending {
				return "", errMissingOrigin
			}
			return "", errNoRecognition
		}
		if *amount == "0" {
			return "", errEmptySeries
		}
		return *amount, nil
	}
}

package accounting

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/6igtree/opensubledger/internal/money"
	"github.com/jackc/pgx/v5"
)

// Deferral is an expectation for a single item, not an instruction to post.
type Deferral struct {
	Entity  string `json:"entity"`
	Book    string `json:"book"`
	ID      string `json:"schedule_id"`
	DueDate string `json:"due_date"`
	Purpose string `json:"purpose"`
	Item    string `json:"item"`
	Amount  string `json:"amount"`
}

type DeferralStatus struct {
	Deferral
	PriorStatus    string     `json:"prior_status,omitempty"`
	RecognitionID  *int64     `json:"recognition_id,omitempty"`
	Currency       string     `json:"currency"`
	Status         string     `json:"status"`
	Source         string     `json:"source,omitempty"`
	EventID        string     `json:"event_id,omitempty"`
	AccountingDate string     `json:"accounting_date,omitempty"`
	ActualAmount   string     `json:"actual_amount,omitempty"`
	Reviewer       string     `json:"reviewer,omitempty"`
	Reason         string     `json:"reason,omitempty"`
	CreatedBy      string     `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	DecidedAt      *time.Time `json:"decided_at,omitempty"`
	DecidedBy      string     `json:"decided_by,omitempty"`
}

const deferralQuery = `SELECT entity,book,schedule_id,to_char(due_date,'YYYY-MM-DD'),purpose,item,
 osl_amount(amount,currency),currency,status,coalesce(source,''),coalesce(event_id,''),
 coalesce(to_char(accounting_date,'YYYY-MM-DD'),''),coalesce(osl_amount(actual_amount,currency),''),
 coalesce(reviewer,''),coalesce(reason,''),coalesce(decided_by,''),created_by,created_at,decided_at,coalesce(prior_status,''),recognition_id
 FROM osl_deferrals WHERE entity=$1 AND book=$2`

func scanDeferral(row pgx.CollectableRow) (DeferralStatus, error) {
	var d DeferralStatus
	err := row.Scan(&d.Entity, &d.Book, &d.ID, &d.DueDate, &d.Purpose, &d.Item, &d.Amount, &d.Currency, &d.Status,
		&d.Source, &d.EventID, &d.AccountingDate, &d.ActualAmount, &d.Reviewer, &d.Reason, &d.DecidedBy, &d.CreatedBy, &d.CreatedAt, &d.DecidedAt, &d.PriorStatus, &d.RecognitionID)
	return d, err
}

func (d Deferral) Schedule(ctx context.Context, db DB) (DeferralStatus, error) {
	if !token.MatchString(d.Entity) || !token.MatchString(d.Book) || !token.MatchString(d.ID) || !validDate(d.DueDate) || !token.MatchString(d.Purpose) || !token.MatchString(d.Item) {
		return DeferralStatus{}, errors.New("expected entity, book, schedule ID, YYYY-MM-DD, purpose and item")
	}
	var out DeferralStatus
	err := writeTx(ctx, db, func(tx pgx.Tx) error {
		if err := lock(ctx, tx, d.Entity, d.Book); err != nil {
			return err
		}
		var code string
		if err := tx.QueryRow(ctx, "SELECT currency FROM accounting_books WHERE entity=$1 AND book=$2", d.Entity, d.Book).Scan(&code); err != nil {
			return err
		}
		cur, err := money.Lookup(code)
		if err != nil {
			return err
		}
		n, err := money.Parse(cur, d.Amount)
		if err != nil || n.Minor == 0 {
			return errors.New("invalid deferral amount")
		}
		d.Amount = n.String()
		// Replays must still work after a close, recognition or dismissal.
		_, err = tx.Exec(ctx, `INSERT INTO deferrals(entity,book,schedule_id,due_date,purpose,item,amount)
 SELECT $1,$2,$3,$4::text::date,$5,$6,$7 WHERE NOT EXISTS(
 SELECT FROM deferrals WHERE (entity,book,schedule_id)=($1,$2,$3))`, d.Entity, d.Book, d.ID, d.DueDate, d.Purpose, d.Item, n.Minor)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, deferralQuery+" AND schedule_id=$3", d.Entity, d.Book, d.ID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectExactlyOneRow(rows, scanDeferral)
		if err == nil && out.Deferral != d {
			return ErrOperationUsed
		}
		return err
	})
	if err != nil {
		return DeferralStatus{}, err
	}
	return out, nil
}

func Deferrals(ctx context.Context, db DB, entity, book string) ([]DeferralStatus, error) {
	var out []DeferralStatus
	err := pgx.BeginTxFunc(ctx, db, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, deferralQuery+" ORDER BY due_date,schedule_id", entity, book)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, scanDeferral)
		return err
	})
	return out, err
}

func DismissDeferral(ctx context.Context, db DB, entity, book, id, reviewer, reason string) (string, error) {
	if !token.MatchString(id) || !ValidReviewer(reviewer) || strings.TrimSpace(reason) == "" {
		return "", errors.New("invalid deferral review")
	}
	var status string
	err := call(ctx, db, &status, "SELECT osl_dismiss_deferral($1,$2,$3,$4,$5)", entity, book, id, reviewer, reason)
	return status, err
}

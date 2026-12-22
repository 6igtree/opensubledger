package accounting

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Backfill selects a closed interval of book-local accounting dates.
type Backfill struct {
	Entity      string `json:"entity"`
	Book        string `json:"book"`
	OperationID string `json:"operation_id"`
	From        string `json:"from"`
	Through     string `json:"through"`
	EventType   string `json:"event_type"`
	Version     int    `json:"policy_version"`
}

type BackfillStatus struct {
	Backfill
	Total     int64 `json:"total"`
	Pending   int64 `json:"pending"`
	Completed int64 `json:"completed"`
	Failed    int64 `json:"failed"`
	Held      int64 `json:"held"`
	Waiting   int64 `json:"waiting"`
}

// Request freezes the original event keys once. Repeating the same request
// reports current progress, without extending its scope to later arrivals.
func (b Backfill) Request(ctx context.Context, db DB) (BackfillStatus, error) {
	var out BackfillStatus
	if !token.MatchString(b.Entity) || !token.MatchString(b.Book) || !token.MatchString(b.OperationID) || !token.MatchString(b.EventType) || b.Version <= 0 || !validDate(b.From) || !validDate(b.Through) || b.From > b.Through {
		return out, errors.New("expected entity, book, operation ID, ordered YYYY-MM-DD dates, event type and positive policy version")
	}
	err := writeTx(ctx, db, func(tx pgx.Tx) error {
		if err := lock(ctx, tx, b.Entity, b.Book); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO backfill_requests(entity,book,operation_id,date_from,date_through,event_type,policy_version)
 VALUES($1,$2,$3,$4::text::date,$5::text::date,$6,$7) ON CONFLICT(entity,operation_id) DO NOTHING`, b.Entity, b.Book, b.OperationID, b.From, b.Through, b.EventType, b.Version)
		if err != nil {
			return err
		}
		out, err = readBackfill(ctx, tx, b.Entity, b.OperationID)
		if err == nil && out.Backfill != b {
			return ErrOperationUsed
		}
		return err
	})
	if err != nil {
		return BackfillStatus{}, err
	}
	return out, nil
}

func GetBackfill(ctx context.Context, db DB, entity, id string) (BackfillStatus, error) {
	var out BackfillStatus
	err := writeTx(ctx, db, func(tx pgx.Tx) error {
		var err error
		out, err = readBackfill(ctx, tx, entity, id)
		return err
	})
	return out, err
}

func readBackfill(ctx context.Context, tx pgx.Tx, entity, id string) (BackfillStatus, error) {
	var b BackfillStatus
	err := tx.QueryRow(ctx, `SELECT q.entity,q.book,q.operation_id,to_char(q.date_from,'YYYY-MM-DD'),to_char(q.date_through,'YYYY-MM-DD'),
 q.event_type,q.policy_version,count(t.event_id),count(t.event_id)-count(p.status),
 count(*) FILTER(WHERE p.status='COMPLETED'),count(*) FILTER(WHERE p.status='FAILED'),
 count(*) FILTER(WHERE p.status='HELD'),count(*) FILTER(WHERE p.status='WAITING_DEPENDENCY')
 FROM backfill_requests q LEFT JOIN backfill_targets t USING(entity,book,operation_id)
 LEFT JOIN osl_processing p ON (p.entity,p.book,p.source,p.event_id)=(t.entity,t.book,t.source,t.event_id)
 WHERE q.entity=$1 AND q.operation_id=$2 GROUP BY q.entity,q.operation_id`, entity, id).Scan(&b.Entity, &b.Book, &b.OperationID, &b.From, &b.Through, &b.EventType, &b.Version, &b.Total, &b.Pending, &b.Completed, &b.Failed, &b.Held, &b.Waiting)
	return b, err
}

// Called under the entity lock. A stale scan cannot start another first attempt.
func processBackfill(ctx context.Context, tx pgx.Tx, w dependency) (bool, error) {
	var e Event
	var p Policy
	var requested int
	a := attempt{book: w.Book, number: 1}
	err := tx.QueryRow(ctx, `SELECT e.payload,p.definition,to_char(t.accounting_date,'YYYY-MM-DD'),p.version,t.policy_version
 FROM osl_pending_backfill t JOIN accounting_events e USING(entity,source,event_id)
 JOIN accounting_policies p ON (p.entity,p.book,p.version)=(t.entity,t.book,osl_policy_in_force(t.entity,t.book,t.accounting_date))
 WHERE (t.entity,t.book,t.source,t.event_id)=($1,$2,$3,$4)`, w.Entity, w.Book, w.Source, w.ID).Scan(&e, &p, &a.date, &a.version, &requested)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if requested != a.version {
		return true, a.insert(ctx, tx, e, StatusFailed, nil, &Failure{Stage: "backfill", Code: "POLICY_VERSION_MISMATCH", Message: fmt.Sprintf("requested v%d, in force v%d", requested, a.version)})
	}
	return true, decide(ctx, tx, w.Book, p, a.date, e, a)
}

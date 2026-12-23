package accounting

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/6igtree/opensubledger/internal/contract"
	"github.com/jackc/pgx/v5"
)

// quarantine records content that differs from the registered event of the
// same identity, once for each content.
func quarantine(ctx context.Context, tx pgx.Tx, e Event) error {
	normalized, err := e.MarshalJSON()
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO event_quarantine(entity,source,event_id,normalized,normalization) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
		e.Entity, e.Source, e.ID, normalized, contract.NormalizationVersion)
	return err
}

type QuarantinedEvent struct {
	Original       Event      `json:"original"`
	Incoming       Event      `json:"incoming"`
	OriginalDigest string     `json:"original_digest"`
	Digest         string     `json:"digest"` // of the incoming event
	ReceivedAt     time.Time  `json:"received_at"`
	Reason         string     `json:"dismissal_reason,omitempty"`
	Reviewer       string     `json:"reviewer,omitempty"`
	DecidedBy      string     `json:"decided_by,omitempty"`
	DecidedAt      *time.Time `json:"decided_at,omitempty"`
}

// Quarantine includes earlier conflicts that could affect this close.
func Quarantine(ctx context.Context, db DB, entity, book, month string) ([]QuarantinedEvent, error) {
	if err := ValidatePeriod(entity, book, month); err != nil {
		return nil, err
	}
	var list []QuarantinedEvent
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var one int
		if err := tx.QueryRow(ctx, "SELECT 1 FROM accounting_books WHERE entity=$1 AND book=$2", entity, book).Scan(&one); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT e.payload,q.payload,e.digest,q.digest,q.received_at,
 coalesce(d.reason,''),coalesce(d.reviewer,''),coalesce(d.decided_by,''),d.decided_at
 FROM osl_quarantine_scope($1,$2,$3::text::date) s
 JOIN event_quarantine q USING(entity,source,event_id,digest)
 JOIN accounting_events e USING(entity,source,event_id)
 LEFT JOIN quarantine_dismissals d ON (d.entity,d.source,d.event_id,d.digest)=(q.entity,q.source,q.event_id,q.digest)
 ORDER BY q.received_at,q.digest`, entity, book, month+"-01")
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, pgx.RowToStructByPos[QuarantinedEvent])
		return err
	})
	return list, err
}

// DismissConflict keeps the original fact across all books. It never
// substitutes the incoming payload or creates a correction.
func DismissConflict(ctx context.Context, db DB, entity, source, id, digest, reviewer, reason string) (string, error) {
	if !ValidReviewer(reviewer) || strings.TrimSpace(reason) == "" {
		return "", fmt.Errorf("reviewer and reason required")
	}
	var result string
	err := call(ctx, db, &result, "SELECT osl_dismiss_conflict($1,$2,$3,$4,$5,$6)", entity, source, id, digest, reviewer, reason)
	return result, err
}

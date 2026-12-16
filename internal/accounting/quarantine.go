package accounting

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Preflight the entire batch under the entity lock. Only conflicts with
// committed facts belong in quarantine. Do not create any new facts when
// the batch is rejected, even if a valid event precedes the conflict.
func quarantineConflicts(ctx context.Context, tx pgx.Tx, events []Event, raws []json.RawMessage) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT i.ordinality-1 FROM jsonb_array_elements($2::jsonb) WITH ORDINALITY AS i(payload,ordinality)
 JOIN accounting_events e ON e.entity=$1 AND e.source=i.payload->>'source' AND e.event_id=i.payload->>'id'
 WHERE e.payload<>i.payload`, events[0].Entity, events)
	if err != nil {
		return false, err
	}
	indexes, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return false, err
	}
	for _, i := range indexes {
		e := events[i]
		// Deduplicate by normalized content, retaining the first wire representation.
		normalized, err := json.Marshal(e)
		if err != nil {
			return false, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO event_quarantine(entity,source,event_id,digest,occurred_at,payload,raw,raw_digest)
 VALUES($1,$2,$3,$4,$5::text::timestamptz,$6,$7,$8) ON CONFLICT DO NOTHING`,
			e.Entity, e.Source, e.ID, fmt.Sprintf("sha256:%x", sha256.Sum256(normalized)), e.OccurredAt, normalized, []byte(raws[i]), fmt.Sprintf("sha256:%x", sha256.Sum256(raws[i])))
		if err != nil {
			return false, err
		}
	}
	return len(indexes) > 0, nil
}

type QuarantinedEvent struct {
	Original          Event      `json:"original"`
	Incoming          Event      `json:"incoming"`
	OriginalRawDigest string     `json:"original_raw_digest"`
	IncomingRawDigest string     `json:"incoming_raw_digest"`
	Digest            string     `json:"digest"`
	ReceivedAt        time.Time  `json:"received_at"`
	Reason            string     `json:"dismissal_reason,omitempty"`
	Reviewer          string     `json:"reviewer,omitempty"`
	DecidedBy         string     `json:"decided_by,omitempty"`
	DecidedAt         *time.Time `json:"decided_at,omitempty"`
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
		rows, err := tx.Query(ctx, `SELECT e.payload,q.payload,e.digest,q.raw_digest,q.digest,q.received_at,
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

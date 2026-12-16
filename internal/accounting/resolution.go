package accounting

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Resolve approves a dated retry or records a final no-posting disposition.
func Resolve(ctx context.Context, db DB, entity, book, source, id string, number int, op, date string, version int, reviewer, reason string) (string, error) {
	if !ValidReviewer(reviewer) || strings.TrimSpace(reason) == "" || !token.MatchString(op) || number < 1 {
		return "", errors.New("invalid review")
	}
	if date != "" {
		if _, err := time.Parse(time.DateOnly, date); err != nil || version <= 0 {
			return "", errors.New("expected posting date and policy version")
		}
	} else if version != 0 {
		return "", errors.New("dismissal cannot specify a version")
	}
	var status string
	err := call(ctx, db, &status, "SELECT osl_resolve($1,$2,$3,$4,$5,$6,nullif($7::text,'')::date,nullif($8::bigint,0),$9,$10)", entity, book, source, id, number, op, date, version, reviewer, reason)
	return status, err
}

// Unresolved includes older attempts still blocking the requested month.
func Unresolved(ctx context.Context, db DB, entity, book, month string) ([]Submission, error) {
	if err := ValidatePeriod(entity, book, month); err != nil {
		return nil, err
	}
	return listEvents(ctx, db, book, `SELECT entity,source,event_id FROM osl_unresolved
 WHERE entity=$1 AND book=$2 AND accounting_date<$3::text::date+interval '1 month'
 ORDER BY accounting_date,source,event_id`, entity, book, month+"-01")
}

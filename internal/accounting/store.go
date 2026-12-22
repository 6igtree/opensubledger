package accounting

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/6igtree/opensubledger/internal/money"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed schema.sql
var schema string

// DB is satisfied by *pgx.Conn and *pgxpool.Pool. Every operation in this
// package runs in its own transaction, so the CLI, the close worker and a
// future API share the same application service. SubmitTx is the exception:
// it registers events in a transaction of the caller.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

var (
	ErrConflictingEvent = errors.New("event id already received with different contents")
	ErrReplayMismatch   = errors.New("replay differs from the recorded decision")
	ErrInvalidEvent     = errors.New("invalid accounting event")
	ErrUnknownEntity    = errors.New("unknown entity")
	ErrUnhandledEvent   = errors.New("no book handles the event")
	ErrIsolation        = errors.New("accounting writes need a READ COMMITTED transaction")
)

// Roles of the accounting database besides osl_owner. Init creates all
// three without login when they are missing; deployments grant them to
// login roles or enable login.
const (
	RoleApp      = "osl_app"
	RoleApprover = "osl_approver"
)

// Init creates the schema in the current schema of an empty database and
// does nothing once it exists. It needs an administrator that can create
// roles and act as osl_owner, which then owns every object. Before the first
// release a schema change means recreating the development database: there
// are no migrations and no compatibility checks.
func Init(ctx context.Context, db DB) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(7413)"); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass('accounting_entities') IS NOT NULL").Scan(&exists); err != nil || exists {
			return err
		}
		_, err := tx.Exec(ctx, `DO $$
DECLARE r text;
BEGIN
 FOREACH r IN ARRAY ARRAY['osl_owner','osl_app','osl_approver'] LOOP
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname=r) THEN EXECUTE format('CREATE ROLE %I NOLOGIN', r); END IF;
 END LOOP;
 IF current_schema() IS NULL THEN RAISE EXCEPTION 'no schema to create the accounting core in'; END IF;
 EXECUTE format('GRANT USAGE, CREATE ON SCHEMA %I TO osl_owner', current_schema());
 EXECUTE format('GRANT USAGE ON SCHEMA %I TO osl_app, osl_approver', current_schema());
 PERFORM set_config('search_path', format('%I, pg_temp', current_schema()), true);
END $$;
SET LOCAL ROLE osl_owner`)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, schema); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "RESET ROLE")
		return err
	})
}

// writeTx runs fn in a READ COMMITTED transaction. Checks made after the
// entity lock must see what earlier holders committed, so the database
// refuses other isolation levels (osl_lock_entity). Naming the level here
// keeps writes working whatever default the database or login role sets.
func writeTx(ctx context.Context, db DB, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

// lock serializes all accounting writes of the entity after checking the book.
func lock(ctx context.Context, tx pgx.Tx, entity, book string) error {
	var one int
	if err := tx.QueryRow(ctx, "SELECT 1 FROM accounting_books WHERE entity=$1 AND book=$2", entity, book).Scan(&one); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "SELECT osl_lock_entity($1)", entity)
	return err
}

// Overlap is a purpose that starts handling an event type in this version
// while another purpose of the same namespace, active or retired, handles
// it too, so both could recognize the same object. Sales and costs of one
// delivery are a legitimate overlap; a renamed purpose is not. A person
// decides. The check is a safeguard for configuration changes: it cannot
// prove that different purposes never count one economic event twice, for
// example under different namespaces or identifiers.
type Overlap struct {
	Purpose   string   `json:"purpose"`
	With      string   `json:"with"`
	Namespace string   `json:"namespace"`
	Events    []string `json:"events"`
}

// OverlapError stops a policy until the purposes that gained overlaps are
// acknowledged by name.
type OverlapError struct{ Overlaps []Overlap }

func (e *OverlapError) Error() string {
	var b strings.Builder
	b.WriteString("possible double recognition, acknowledge the purposes to apply:")
	for _, o := range e.Overlaps {
		fmt.Fprintf(&b, " %s shares %s and %s with %s;", o.Purpose, o.Namespace, strings.Join(o.Events, ","), o.With)
	}
	return strings.TrimSuffix(b.String(), ";")
}

// purposeEvents maps each recognizing purpose of the policies to the event
// types its rules handle.
func purposeEvents(policies ...Policy) map[string][]string {
	m := map[string][]string{}
	for _, p := range policies {
		for _, r := range p.Rules {
			if r.Outcome != OutcomeNoPosting && !slices.Contains(m[r.Purpose], r.Event) {
				m[r.Purpose] = append(m[r.Purpose], r.Event)
			}
		}
	}
	return m
}

// checkPurposes enforces purpose identity against every earlier version and
// lists the new purposes that overlap a used one.
func checkPurposes(prior []Policy, p Policy) ([]Overlap, error) {
	used := map[string]Recognizing{}
	for _, old := range prior {
		for _, was := range old.Recognition {
			if before, ok := used[was.Purpose]; !ok || was.retired() && !before.retired() {
				used[was.Purpose] = was
			}
		}
	}
	for purpose, was := range used {
		now, ok := p.recognizing(purpose)
		switch {
		case !ok:
			return nil, fmt.Errorf("purpose %s was used before: retire it instead of removing it", purpose)
		case !reflect.DeepEqual(now.identity(), was.identity()):
			return nil, fmt.Errorf("recognition coverage of %s cannot change", purpose)
		case was.retired() && !now.retired():
			return nil, fmt.Errorf("purpose %s is retired and cannot become active again", purpose)
		}
	}
	if len(prior) == 0 {
		return nil, nil
	}
	// An overlap arises when a purpose, new or used, starts handling an event
	// type that another purpose of the namespace handles, in any version.
	oldEvents, newEvents := purposeEvents(prior...), purposeEvents(p)
	namespace := map[string]string{}
	for _, r := range p.Recognition {
		namespace[r.Purpose] = r.Namespace
	}
	var overlaps []Overlap
	for _, r := range p.Recognition {
		var gained []string
		for _, ev := range newEvents[r.Purpose] {
			if !slices.Contains(oldEvents[r.Purpose], ev) {
				gained = append(gained, ev)
			}
		}
		for _, other := range slices.Sorted(maps.Keys(namespace)) {
			if other == r.Purpose || namespace[other] != r.Namespace {
				continue
			}
			var shared []string
			for _, ev := range gained {
				if slices.Contains(oldEvents[other], ev) || slices.Contains(newEvents[other], ev) {
					shared = append(shared, ev)
				}
			}
			if len(shared) > 0 {
				slices.Sort(shared)
				overlaps = append(overlaps, Overlap{r.Purpose, other, r.Namespace, shared})
			}
		}
	}
	return overlaps, nil
}

// Apply registers a policy version. A version in which purposes gain
// overlaps is refused with an OverlapError unless acknowledge names exactly
// those purposes; the acknowledged overlaps are stored with the version.
func Apply(ctx context.Context, db DB, p Policy, acknowledge ...string) error {
	if err := p.Validate(); err != nil {
		return err
	}
	return writeTx(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO accounting_entities VALUES($1) ON CONFLICT DO NOTHING", p.Entity); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO accounting_books(entity,book,timezone,currency,first_period) VALUES($1,$2,$3,$4,(nullif($5::text,'')||'-01')::date) ON CONFLICT DO NOTHING", p.Entity, p.Book, p.Timezone, p.Currency, p.FirstPeriod); err != nil {
			return err
		}
		if err := lock(ctx, tx, p.Entity, p.Book); err != nil {
			return err
		}
		var tz, cur, first string
		if err := tx.QueryRow(ctx, "SELECT timezone,currency,coalesce(to_char(first_period,'YYYY-MM'),'') FROM accounting_books WHERE entity=$1 AND book=$2", p.Entity, p.Book).Scan(&tz, &cur, &first); err != nil {
			return err
		}
		if first != p.FirstPeriod {
			return errors.New("book firstPeriod is fixed")
		}
		if tz != p.Timezone || cur != p.Currency {
			return fmt.Errorf("book timezone and currency are fixed: %s, %s", tz, cur)
		}
		var same bool
		err := tx.QueryRow(ctx, "SELECT definition=$4::jsonb FROM accounting_policies WHERE entity=$1 AND book=$2 AND version=$3", p.Entity, p.Book, p.Version, p).Scan(&same)
		if err == nil {
			if same {
				return nil
			}
			return fmt.Errorf("policy version already exists with different contents")
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		rows, err := tx.Query(ctx, "SELECT definition FROM accounting_policies WHERE entity=$1 AND book=$2", p.Entity, p.Book)
		if err != nil {
			return err
		}
		prior, err := pgx.CollectRows(rows, pgx.RowTo[Policy])
		if err != nil {
			return err
		}
		if len(prior) == 0 && first != "" && first < p.EffectiveFrom[:7] {
			return errors.New("firstPeriod precedes the first policy")
		}
		overlaps, err := checkPurposes(prior, p)
		if err != nil {
			return err
		}
		var pending []string
		for _, o := range overlaps {
			if !slices.Contains(pending, o.Purpose) {
				pending = append(pending, o.Purpose)
			}
		}
		slices.Sort(pending)
		if !slices.Equal(pending, slices.Sorted(slices.Values(acknowledge))) {
			if len(overlaps) == 0 {
				return fmt.Errorf("nothing to acknowledge: no purpose gains an overlap")
			}
			return &OverlapError{overlaps}
		}
		if overlaps == nil {
			overlaps = []Overlap{}
		}
		// The database refuses versions that do not advance or would change
		// decided or closed history (osl_check_policy).
		_, err = tx.Exec(ctx, `INSERT INTO accounting_policies(entity,book,version,effective_from,definition,digest,acknowledged)
 VALUES($1,$2,$3,$4::text::date,$5::jsonb,$6,$7)`, p.Entity, p.Book, p.Version, p.EffectiveFrom, p, p.Digest(), overlaps)
		if pg, ok := errors.AsType[*pgconn.PgError](err); ok && pg.Code == "P0001" {
			return errors.New(pg.Message)
		}
		return err
	})
}

func ValidatePeriod(entity, book, month string) error {
	if !token.MatchString(entity) || !token.MatchString(book) || !validDate(month+"-01") {
		return fmt.Errorf("expected entity, book and YYYY-MM")
	}
	return nil
}

// Submission is the stored outcome of one event: the fact and, per book that
// handles its type, the processing status and decision.
type Submission struct {
	Event      Event        `json:"event"`
	ReceivedAt time.Time    `json:"received_at"`
	Books      []BookResult `json:"books"`
}

// BookResult is a book's latest processing attempt for the event, with the
// earlier attempts it replaced.
type BookResult struct {
	Resolutions    []json.RawMessage `json:"resolutions,omitempty"`
	Book           string            `json:"book"`
	Status         string            `json:"status"`
	Attempt        int               `json:"attempt"`
	AccountingDate string            `json:"accounting_date"`
	PolicyVersion  int               `json:"policy_version"`
	Hold           *Hold             `json:"hold,omitempty"`
	Failure        *Failure          `json:"failure,omitempty"`
	Decision       *Decision         `json:"decision,omitempty"`
	Earlier        []Attempt         `json:"earlier_attempts,omitempty"`
}

// Attempt is a superseded processing attempt, kept for audit.
type Attempt struct {
	AccountingDate string    `json:"accounting_date"`
	Hold           *Hold     `json:"hold,omitempty"`
	Attempt        int       `json:"attempt"`
	Status         string    `json:"status"`
	PolicyVersion  int       `json:"policy_version"`
	Failure        *Failure  `json:"failure,omitempty"`
	OperationID    string    `json:"operation_id,omitempty"`
	ProcessedAt    time.Time `json:"processed_at"`
}

// Failure records why one book could not decide. Other books are unaffected.
// Stage is backfill (policy mismatch), evaluate (the policy cannot decide the event) or record (the
// database refused the decision).
type Failure struct {
	Stage   string `json:"stage"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

const (
	StatusCompleted = "COMPLETED"
	StatusHeld      = "HELD"
	StatusFailed    = "FAILED"
	StatusWaiting   = "WAITING_DEPENDENCY"

	HoldSettlementDifference = "SETTLEMENT_DIFFERENCE"
	HoldClosedPeriod         = "CLOSED_PERIOD"
	HoldCoverageConflict     = "COVERAGE_CONFLICT"
)

// Hold explains why a person must look at an event before a book decides.
type Hold struct {
	Difference     *SettlementDifference `json:"difference,omitempty"`
	SeriesPurposes []string              `json:"series_purposes,omitempty"`
	Expected       []Recognition         `json:"expected,omitempty"`
	Reason         string                `json:"reason"`
	ClosedThrough  string                `json:"closed_through,omitempty"`
	Conflicts      []Conflict            `json:"conflicts,omitempty"`
}
type Conflict struct {
	Purpose string `json:"purpose"`
	Key     string `json:"key"`
	Source  string `json:"source"`
	EventID string `json:"event_id"`
}

func (s Submission) Book(book string) *BookResult {
	for i := range s.Books {
		if s.Books[i].Book == book {
			return &s.Books[i]
		}
	}
	return nil
}

func load(ctx context.Context, tx pgx.Tx, entity, source, id string) (Submission, error) {
	var s Submission
	err := tx.QueryRow(ctx, "SELECT payload,received_at FROM accounting_events WHERE entity=$1 AND source=$2 AND event_id=$3", entity, source, id).Scan(&s.Event, &s.ReceivedAt)
	if err != nil {
		return Submission{}, err
	}
	s.Books, err = bookResults(ctx, tx, "osl_processing p", "", entity, source, id)
	return s, err
}

// bookResults reads processing attempts with their decisions. from is the
// current-state view or the attempt table, narrowed by extra conditions.
func bookResults(ctx context.Context, tx pgx.Tx, from, where string, args ...any) ([]BookResult, error) {
	// Lookup includes subsequent reviews. A retry response stops at the
	// preceding attempt, including the approval used to produce this one.
	filter := ""
	if from == "event_processing p" {
		filter = " AND x.attempt<p.attempt"
	}
	rows, err := tx.Query(ctx, `SELECT p.book,p.status,p.attempt,to_char(p.accounting_date,'YYYY-MM-DD'),p.policy_version,p.hold,p.failure,
 CASE WHEN a.posting_date IS NOT NULL THEN 'approved' WHEN policy.definition->>'dateBasis'='source_period_end'
 AND event.payload->'source_period' IS NOT NULL THEN 'source_period_end' ELSE 'occurrence' END,coalesce(a.reason,''),
 (SELECT coalesce(jsonb_agg(to_jsonb(x) ORDER BY x.revision),'[]') FROM event_resolutions x
 WHERE (x.entity,x.book,x.source,x.event_id)=(p.entity,p.book,p.source,p.event_id)`+filter+`),
 d.outcome,coalesce(d.policy_version,0),coalesce(d.evaluator,''),coalesce(d.rule_id,''),coalesce(d.reason,''),
 (SELECT coalesce(jsonb_agg(osl_recognition_json(r.id) ORDER BY r.ordinal),'[]') FROM accounting_recognitions r
  WHERE d.outcome IS NOT NULL AND (r.entity,r.book,r.source,r.event_id)=(p.entity,p.book,p.source,p.event_id)),
 (SELECT coalesce(jsonb_agg(jsonb_strip_nulls(jsonb_build_object('attempt',x.attempt,'status',x.status,'policy_version',x.policy_version,
   'accounting_date',x.accounting_date,'hold',x.hold,'failure',x.failure,'operation_id',x.operation_id,'processed_at',x.processed_at)) ORDER BY x.attempt),'[]')
  FROM event_processing x WHERE (x.entity,x.source,x.event_id,x.book)=(p.entity,p.source,p.event_id,p.book) AND x.attempt<p.attempt)
 FROM `+from+` JOIN accounting_events event ON (event.entity,event.source,event.event_id)=(p.entity,p.source,p.event_id)
 JOIN accounting_policies policy ON (policy.entity,policy.book,policy.version)=(p.entity,p.book,p.policy_version)
 LEFT JOIN event_resolutions a ON (a.entity,a.operation_id)=(p.entity,p.operation_id)
 LEFT JOIN accounting_decisions d ON (d.entity,d.book,d.source,d.event_id,d.attempt)=(p.entity,p.book,p.source,p.event_id,p.attempt)
 WHERE p.entity=$1 AND p.source=$2 AND p.event_id=$3 `+where+` ORDER BY p.book`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (BookResult, error) {
		var b BookResult
		var outcome *string
		var d Decision
		err := row.Scan(&b.Book, &b.Status, &b.Attempt, &b.AccountingDate, &b.PolicyVersion, &b.Hold, &b.Failure,
			&d.DateBasis, &d.DateReason, &b.Resolutions, &outcome, &d.PolicyVersion, &d.Evaluator, &d.Rule, &d.Reason, &d.Recognitions, &b.Earlier)
		if outcome != nil {
			d.Outcome, d.AccountingDate = *outcome, b.AccountingDate
			b.Decision = &d
		}
		if len(b.Earlier) == 0 {
			b.Earlier = nil
		}
		return b, err
	})
}

// Lookup returns a received event with every book's status and decision.
func Lookup(ctx context.Context, db DB, entity, source, id string) (Submission, error) {
	var out Submission
	err := pgx.BeginTxFunc(ctx, db, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		out, err = load(ctx, tx, entity, source, id)
		return err
	})
	return out, err
}

// SplitEvents reads a JSON value stream, such as JSON Lines, keeping the
// bytes of each value as received.
func SplitEvents(data []byte) ([]json.RawMessage, error) {
	var raws []json.RawMessage
	d := json.NewDecoder(bytes.NewReader(data))
	for d.More() {
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil {
			return nil, err
		}
		raws = append(raws, raw)
	}
	if len(raws) == 0 {
		return nil, errors.New("no events")
	}
	return raws, nil
}

// Submit receives a small batch of one entity atomically. Retries return the
// stored outcome. Explicit allocation targets within the batch, not source
// timestamps or transaction IDs, decide the processing order.
// ErrConflictingEvent rejects the entire batch. Conflicts with previously
// committed facts are durably quarantined before returning the error.
func Submit(ctx context.Context, db DB, raws ...json.RawMessage) ([]Submission, error) {
	b, err := decodeBatch(raws)
	if err != nil {
		return nil, err
	}
	var results []Submission
	var quarantined bool
	err = writeTx(ctx, db, func(tx pgx.Tx) error {
		results, quarantined, err = b.submit(ctx, tx)
		return err
	})
	return b.outcome(results, quarantined, err)
}

// SubmitTx is Submit inside the caller's transaction: the events, decisions
// and journals become permanent when the caller commits, together with its
// own changes, and disappear when it rolls back.
//
// The entity stays locked until the caller's transaction ends, so other
// accounting work of the entity waits. Submit last, commit promptly, and
// submit several entities in a fixed order. The transaction must be READ
// COMMITTED; any other level returns ErrIsolation.
//
// After an error the caller's transaction is still usable and holds none of
// the batch. A batch rejected with ErrConflictingEvent has recorded its
// conflicts in the transaction. A caller that rolls back loses that record
// and must store it with RecordConflicts afterwards.
func SubmitTx(ctx context.Context, tx pgx.Tx, raws ...json.RawMessage) ([]Submission, error) {
	b, err := decodeBatch(raws)
	if err != nil {
		return nil, err
	}
	var level string
	if err := tx.QueryRow(ctx, "SELECT current_setting('transaction_isolation')").Scan(&level); err != nil {
		return nil, err
	}
	if level != string(pgx.ReadCommitted) {
		return nil, fmt.Errorf("%w, not %s", ErrIsolation, level)
	}
	var results []Submission
	var quarantined bool
	// Begin on a transaction sets a savepoint.
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		results, quarantined, err = b.submit(ctx, sp)
		return err
	})
	return b.outcome(results, quarantined, err)
}

// RecordConflicts quarantines the events of a batch that differ from
// committed ones, in its own transaction, and reports whether there were
// any. It never registers an event. Call it after rolling back a
// transaction in which SubmitTx returned ErrConflictingEvent: until then
// that transaction holds the entity lock this function waits for.
func RecordConflicts(ctx context.Context, db DB, raws ...json.RawMessage) (bool, error) {
	b, err := decodeBatch(raws)
	if err != nil {
		return false, err
	}
	var found bool
	err = writeTx(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT osl_lock_entity($1)", b.entity); err != nil {
			return err
		}
		found, err = quarantineConflicts(ctx, tx, b.events, b.raws)
		return err
	})
	return found && err == nil, err
}

// batch is a decoded submission: events of one entity with their wire form.
type batch struct {
	entity string
	events []Event
	raws   []json.RawMessage
}

func decodeBatch(raws []json.RawMessage) (batch, error) {
	if len(raws) == 0 {
		return batch{}, errors.New("no events")
	}
	events := make([]Event, len(raws))
	for i, raw := range raws {
		e, err := DecodeEvent(raw)
		if err != nil {
			return batch{}, fmt.Errorf("event %d: %w: %w", i+1, ErrInvalidEvent, err)
		}
		if e.Source == reinstatementSource {
			return batch{}, fmt.Errorf("event %d: %w: use request-reinstatement for manual re-recognition", i+1, ErrInvalidEvent)
		}
		if e.Entity != events[0].Entity && i > 0 {
			return batch{}, fmt.Errorf("event %d: %w: mixed entities", i+1, ErrInvalidEvent)
		}
		events[i] = e
	}
	return batch{events[0].Entity, events, raws}, nil
}

// submit writes the batch in tx, or only its conflicts if it has any.
func (b batch) submit(ctx context.Context, tx pgx.Tx) (results []Submission, quarantined bool, err error) {
	entity := b.entity
	results = make([]Submission, len(b.events))
	pending := make([]int, len(b.events))
	for i := range pending {
		pending[i] = i
	}
	var known bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM accounting_entities WHERE entity=$1)", entity).Scan(&known); err != nil {
		return nil, false, err
	}
	if !known {
		return nil, false, fmt.Errorf("%w %q: apply a policy first", ErrUnknownEntity, entity)
	}
	if _, err := tx.Exec(ctx, "SELECT osl_lock_entity($1)", entity); err != nil {
		return nil, false, err
	}
	quarantined, err = quarantineConflicts(ctx, tx, b.events, b.raws)
	if err != nil || quarantined {
		return nil, quarantined, err
	}
	books, err := loadBooks(ctx, tx, entity)
	if err != nil {
		return nil, false, err
	}
	for len(pending) > 0 {
		var next []int
		for _, i := range pending {
			e := b.events[i]
			if len(b.events) > 1 && len(e.Allocations) > 0 {
				var waiting bool
				err := tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM accounting_events WHERE entity=$1 AND source=$2 AND event_id=$3)
 AND EXISTS (SELECT FROM jsonb_to_recordset($4::jsonb) a(item text,purpose text) WHERE NOT EXISTS (
  SELECT FROM osl_allocation_keys c WHERE c.entity=$1 AND c.purpose=a.purpose AND c.key=a.item))`, entity, e.Source, e.ID, e.Allocations).Scan(&waiting)
				if err != nil {
					return nil, false, err
				}
				if waiting {
					next = append(next, i)
					continue
				}
			}
			s, err := receive(ctx, tx, books, e, b.raws[i])
			if err != nil {
				return nil, false, fmt.Errorf("%s/%s: %w", e.Source, e.ID, err)
			}
			results[i] = s
		}
		if len(next) == len(pending) {
			// No more targets in this batch. Persist unresolved work per book.
			for _, i := range next {
				s, err := receive(ctx, tx, books, b.events[i], b.raws[i])
				if err != nil {
					return nil, false, err
				}
				results[i] = s
			}
			break
		}
		pending = next
	}
	return results, false, nil
}

func (b batch) outcome(results []Submission, quarantined bool, err error) ([]Submission, error) {
	if err != nil {
		return nil, err
	}
	if quarantined {
		return nil, fmt.Errorf("%w: batch rejected, inspect quarantine for entity %s", ErrConflictingEvent, b.entity)
	}
	return results, nil
}

// book holds a book's policy versions, newest effective date first.
type book struct {
	name     string
	policies []Policy
}

func loadBooks(ctx context.Context, tx pgx.Tx, entity string) ([]book, error) {
	rows, err := tx.Query(ctx, "SELECT book,definition FROM accounting_policies WHERE entity=$1 ORDER BY book,effective_from DESC", entity)
	if err != nil {
		return nil, err
	}
	var books []book
	var name string
	var p Policy
	_, err = pgx.ForEachRow(rows, []any{&name, &p}, func() error {
		if len(books) == 0 || books[len(books)-1].name != name {
			books = append(books, book{name: name})
		}
		books[len(books)-1].policies = append(books[len(books)-1].policies, p)
		return nil
	})
	return books, err
}

// effective returns the policy in force on the event's book-local date, if
// the book handles the event type at all.
func (b book) effective(e Event) (Policy, string, bool, error) {
	date, err := b.policies[0].AccountingDate(e)
	if err != nil {
		return Policy{}, "", false, err
	}
	for _, p := range b.policies {
		if p.EffectiveFrom <= date {
			return p, date, p.handles(e.Type), nil
		}
	}
	return Policy{}, "", false, nil
}

func receive(ctx context.Context, tx pgx.Tx, books []book, e Event, raw json.RawMessage) (Submission, error) {
	old, err := load(ctx, tx, e.Entity, e.Source, e.ID)
	if err == nil {
		if !sameEvent(old.Event, e) {
			return Submission{}, ErrConflictingEvent
		}
		return old, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Submission{}, err
	}
	type target struct {
		book   string
		policy Policy
		date   string
	}
	var targets []target
	for _, b := range books {
		p, date, ok, err := b.effective(e)
		if err != nil {
			return Submission{}, err
		}
		if ok {
			targets = append(targets, target{b.name, p, date})
		}
	}
	if len(targets) == 0 {
		return Submission{}, fmt.Errorf("%w: %s, type %s at that date", ErrUnhandledEvent, e.Entity, e.Type)
	}
	// The database derives type, time, transaction and digest from these.
	_, err = tx.Exec(ctx, `INSERT INTO accounting_events(entity,source,event_id,payload,raw) VALUES($1,$2,$3,$4,$5)`,
		e.Entity, e.Source, e.ID, e, []byte(raw))
	if err != nil {
		return Submission{}, err
	}
	for i, r := range e.References {
		_, err = tx.Exec(ctx, `INSERT INTO event_references VALUES($1,$2,$3,$4,$5,$6,NULLIF($7,''),$8,NULLIF($9,''))`,
			e.Entity, e.Source, e.ID, i, r.Relation, r.Type, r.Source, r.ID, r.Digest)
		if err != nil {
			return Submission{}, err
		}
	}
	for _, t := range targets {
		if err := decide(ctx, tx, t.book, t.policy, t.date, e, attempt{number: 1}); err != nil {
			return Submission{}, fmt.Errorf("book %s: %w", t.book, err)
		}
	}
	return load(ctx, tx, e.Entity, e.Source, e.ID)
}

// attempt is one processing attempt of an event in a book.
type attempt struct {
	late      bool
	book      string
	date      string
	version   int
	number    int
	op        string
	requested int
}

func (a attempt) insert(ctx context.Context, tx pgx.Tx, e Event, status string, hold *Hold, failure *Failure) error {
	_, err := tx.Exec(ctx, `INSERT INTO event_processing(entity,source,event_id,book,attempt,status,hold,failure,accounting_date,policy_version,operation_id,requested_version)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::text::date,$10,NULLIF($11,''),NULLIF($12,0))`,
		e.Entity, e.Source, e.ID, a.book, a.number, status, hold, failure, a.date, a.version, a.op, a.requested)
	return err
}

// errBook marks a failure that depends on the book's policy or data, so it
// fails that book only.
type errBook struct{ err error }

func (e errBook) Error() string { return e.err.Error() }
func (e errBook) Unwrap() error { return e.err }

// bookFailure classifies an error raised while recording one book. Integrity
// and data errors, including those of our own checks, belong to the book.
// Anything else, such as a lost connection or a deadlock, aborts the request
// so the caller retries it as a whole.
func bookFailure(ctx context.Context, err error) *Failure {
	if ctx.Err() != nil {
		return nil
	}
	if e, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch {
		case e.Code == "P0001", e.Code[:2] == "23", e.Code[:2] == "22":
			return &Failure{Stage: "record", Code: e.Code, Message: e.Message}
		}
		return nil
	}
	if e, ok := errors.AsType[errBook](err); ok {
		return &Failure{Stage: "record", Message: e.Error()}
	}
	return nil
}

// decide runs under the entity lock. Closed periods and registry conflicts
// hold the event for the book. Evaluation and recording failures are kept
// as FAILED for this book only: the book's changes are rolled back to a
// savepoint, and its commit-time checks run before the next book starts.
func decide(ctx context.Context, tx pgx.Tx, bk string, p Policy, date string, e Event, a attempt) error {
	a.book, a.date, a.version = bk, date, p.Version
	var closed *string
	if err := tx.QueryRow(ctx, "SELECT to_char(osl_closed_through($1,$2),'YYYY-MM')", e.Entity, bk).Scan(&closed); err != nil {
		return err
	}
	if closed != nil && date[:7] <= *closed {
		return a.insert(ctx, tx, e, StatusHeld, &Hold{Reason: HoldClosedPeriod, ClosedThrough: *closed}, nil)
	}
	wait := func(reason string) error {
		if a.late {
			return fmt.Errorf("%w (%s)", ErrLateDependency, reason)
		}
		// Pin all matching series dependencies, including rules after the first missing target.
		h := &Hold{Reason: reason}
		for _, r := range p.Rules {
			if r.Series != nil && r.matches(e) {
				h.SeriesPurposes = append(h.SeriesPurposes, r.Purpose)
			}
		}
		return a.insert(ctx, tx, e, StatusWaiting, h, nil)
	}
	if len(e.References) > 0 {
		var order *string
		if err := tx.QueryRow(ctx, "SELECT osl_backfill_order($1,$2,$3,$4,$5::text::date)", e.Entity, bk, e.Source, e.ID, date).Scan(&order); err != nil {
			return err
		}
		if order != nil {
			if *order == "BACKFILL_PREDECESSOR_PENDING" {
				return wait(*order)
			}
			return a.insert(ctx, tx, e, StatusHeld, &Hold{Reason: *order}, nil)
		}
	}
	d, err := p.evaluateAt(e, date, reversalBalance(ctx, tx, p, e, false))
	if diff, ok := errors.AsType[*SettlementDifference](err); ok {
		if a.late {
			return diff
		}
		return a.insert(ctx, tx, e, StatusHeld, &Hold{Reason: HoldSettlementDifference, Difference: diff}, nil)
	}
	if errors.Is(err, errMissingOrigin) {
		return wait("SERIES_ORIGIN_PENDING")
	}
	if errors.Is(err, errEmptySeries) {
		return a.insert(ctx, tx, e, StatusHeld, &Hold{Reason: "SERIES_BALANCE_CONFLICT"}, nil)
	}
	if errors.Is(err, errNoRecognition) {
		return a.insert(ctx, tx, e, StatusHeld, &Hold{Reason: "SERIES_ORIGIN_MISSING"}, nil)
	}
	if dbErr, ok := errors.AsType[balanceReadError](err); ok {
		return dbErr.err
	}
	if err != nil {
		return a.insert(ctx, tx, e, StatusFailed, nil, &Failure{Stage: "evaluate", Message: err.Error()})
	}
	var purposes, keys []string
	for _, r := range d.Recognitions {
		for _, k := range r.Coverage.Keys {
			purposes, keys = append(purposes, r.Purpose), append(keys, k)
		}
	}
	rows, err := tx.Query(ctx, `SELECT c.purpose,c.key,r.source,r.event_id FROM recognition_coverage c
 JOIN accounting_recognitions r ON r.id=c.recognition_id
 JOIN unnest($3::text[],$4::text[]) AS w(purpose,key) ON (w.purpose,w.key)=(c.purpose,c.key)
 WHERE c.entity=$1 AND c.book=$2 ORDER BY c.purpose,c.key COLLATE "C"`, e.Entity, bk, purposes, keys)
	if err != nil {
		return err
	}
	conflicts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Conflict])
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return a.insert(ctx, tx, e, StatusHeld, &Hold{Reason: HoldCoverageConflict, Conflicts: conflicts, Expected: d.Recognitions}, nil)
	}
	if len(e.Allocations) > 0 {
		var missing bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM jsonb_to_recordset($3::jsonb) a(item text,purpose text)
 WHERE NOT EXISTS(SELECT FROM osl_allocation_keys c WHERE (c.entity,c.book,c.purpose,c.key)=($1,$2,a.purpose,a.item)))`, e.Entity, bk, e.Allocations).Scan(&missing)
		if err != nil {
			return err
		}
		if missing {
			return wait("ALLOCATION_TARGET_PENDING")
		}
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	err = record(ctx, sp, a, p, d, e)
	if err == nil {
		// Run this book's commit-time checks now, so a violation is the
		// book's failure rather than the whole commit's. The deferred
		// triggers still run at commit on the final state.
		_, err = sp.Exec(ctx, "SELECT osl_verify_decision($1,$2,$3,$4)", e.Entity, bk, e.Source, e.ID)
	}
	if err == nil {
		return sp.Commit(ctx)
	}
	if rb := sp.Rollback(ctx); rb != nil {
		return errors.Join(err, rb)
	}
	if pg, ok := errors.AsType[*pgconn.PgError](err); ok && pg.Code == "OSL11" {
		return wait("SERIES_ORIGIN_PENDING")
	}
	if pg, ok := errors.AsType[*pgconn.PgError](err); ok && pg.Code == "OSL07" {
		return a.insert(ctx, tx, e, StatusHeld, &Hold{Reason: pg.Message}, nil)
	}
	f := bookFailure(ctx, err)
	if f == nil {
		return err
	}
	return a.insert(ctx, tx, e, StatusFailed, nil, f)
}

func signedMinor(s string, minor func(string) int64) int64 {
	if n, neg := strings.CutPrefix(s, "-"); neg {
		return -minor(n)
	}
	return minor(s)
}

// record writes a decision and everything recognized under it.
func record(ctx context.Context, tx pgx.Tx, a attempt, p Policy, d Decision, e Event) error {
	bk, date := a.book, a.date
	if err := a.insert(ctx, tx, e, StatusCompleted, nil, nil); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO accounting_decisions(entity,book,source,event_id,policy_version,evaluator,outcome,rule_id,reason,attempt,accounting_date,plan)
 VALUES($1,$2,$3,$4,$5,$6,$7,NULLIF($8,''),NULLIF($9,''),$10,$11::text::date,$12)`, e.Entity, bk, e.Source, e.ID, d.PolicyVersion, d.Evaluator, d.Outcome, d.Rule, d.Reason, a.number, date, d.Recognitions)
	if err != nil {
		return err
	}
	cur, _ := money.Lookup(p.Currency)
	minor := func(s string) int64 { n, _ := money.Parse(cur, s); return n.Minor }
	for i, r := range d.Recognitions {
		var count, total *int64
		if r.Kind == "initial" && r.Coverage.Mode == CoverageScope {
			t := minor(r.Coverage.Total)
			count, total = &r.Coverage.Count, &t
		}
		var rid, entry int64
		err = tx.QueryRow(ctx, `INSERT INTO accounting_recognitions(entity,book,source,event_id,ordinal,purpose,rule_id,coverage_mode,namespace,coverage_count,coverage_total,currency,amount,kind,effect)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) RETURNING id`, e.Entity, bk, e.Source, e.ID, i, r.Purpose, r.Rule, r.Coverage.Mode, r.Coverage.Namespace, count, total, r.Currency, minor(r.Amount), r.Kind, signedMinor(r.Effect, minor)).Scan(&rid)
		if err != nil {
			return err
		}
		for _, k := range r.Coverage.Keys {
			if _, err = tx.Exec(ctx, "INSERT INTO recognition_coverage VALUES($1,$2,$3,$4,$5)", e.Entity, bk, r.Purpose, k, rid); err != nil {
				return err
			}
		}
		err = tx.QueryRow(ctx, "INSERT INTO journal_entries(recognition_id,entity,book,currency) VALUES($1,$2,$3,$4) RETURNING id", rid, e.Entity, bk, r.Currency).Scan(&entry)
		if err != nil {
			return err
		}
		for n, l := range r.Lines {
			var dims any
			if len(l.Dimensions) > 0 {
				dims = l.Dimensions
			}
			_, err = tx.Exec(ctx, `INSERT INTO journal_lines VALUES($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,''),NULLIF($10,''),$11)`,
				entry, n, e.Entity, bk, l.Account, l.Side, minor(l.Amount), l.Field, l.Party, l.Item, dims)
			if err != nil {
				return err
			}
			for k, a := range l.Allocations {
				tag, err := tx.Exec(ctx, `INSERT INTO allocations(entry_id,line_no,ordinal,item,purpose,target_entry_id,target_line_no,amount)
 SELECT $1,$2,$3,$4,$5,o.entry_id,o.line_no,$6 FROM osl_allocation_keys c
 JOIN journal_entries j ON j.recognition_id=c.recognition_id JOIN journal_lines o ON o.entry_id=j.id
 WHERE (c.entity,c.book,c.purpose,c.key)=($7,$8,$5,$4) AND o.item='open' AND o.account=$9`,
					entry, n, k, a.Item, a.Purpose, minor(a.Amount), e.Entity, bk, l.Account)
				if err != nil {
					return err
				}
				if tag.RowsAffected() != 1 {
					return errBook{fmt.Errorf("no open %s item for %s/%s", l.Account, a.Item, a.Purpose)}
				}
			}
		}
	}
	return nil
}

var (
	ErrNotRetryable   = errors.New("this processing attempt cannot be retried")
	ErrOperationUsed  = errors.New("operation ID already used with a different input")
	ErrLateDependency = errors.New("late posting dependency pending: retry manually with the valid approval ID and version after resolution")
	ErrVersionChange  = errors.New("pass the policy version in force to confirm it")
)

// RetryResult is the attempt one retry operation recorded. Replaying the
// operation returns the same attempt, even after later attempts; Lookup
// returns the event's current state.
type RetryResult struct {
	OperationID      string     `json:"operation_id"`
	Replayed         bool       `json:"replayed"`
	Source           string     `json:"source"`
	EventID          string     `json:"event_id"`
	RequestedVersion int        `json:"requested_version,omitempty"`
	Result           BookResult `json:"result"`
}

// Retry resumes a failed or waiting book, an escalated dependency, or an
// approved late posting. Other books are not touched.
//
// The operation ID, with the book, event and requested version, is the
// operation's input. Sending the same ID and input again returns what the
// operation recorded; the same ID with any other input is refused. A refused
// or failed request records nothing, leaving the ID unused.
//
// version 0 accepts only the version the failed attempt tried; any other
// version in force must be named, so a retry never switches silently.
func Retry(ctx context.Context, db DB, entity, bk, source, id, op string, version int) (RetryResult, error) {
	if !token.MatchString(op) {
		return RetryResult{}, errors.New("invalid operation ID")
	}
	out := RetryResult{OperationID: op, Source: source, EventID: id, RequestedVersion: version}
	err := writeTx(ctx, db, func(tx pgx.Tx) error {
		if err := lock(ctx, tx, entity, bk); err != nil {
			return err
		}
		var done RetryResult
		var doneBook string
		var number int
		err := tx.QueryRow(ctx, "SELECT book,source,event_id,coalesce(requested_version,0),attempt FROM event_processing WHERE entity=$1 AND operation_id=$2",
			entity, op).Scan(&doneBook, &done.Source, &done.EventID, &done.RequestedVersion, &number)
		if err == nil {
			if doneBook != bk || done.Source != source || done.EventID != id || done.RequestedVersion != version {
				return ErrOperationUsed
			}
			out.Replayed = true
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		} else {
			var status, holdReason, failureCode string
			var tried int
			var e Event
			err = tx.QueryRow(ctx, `SELECT p.status,p.attempt,coalesce(w.policy_version,p.policy_version),e.payload,coalesce(p.hold->>'reason',''),coalesce(p.failure->>'code','')
 FROM osl_processing p JOIN accounting_events e USING (entity,source,event_id)
 LEFT JOIN event_processing w ON (w.entity,w.book,w.source,w.event_id,w.attempt)=(p.entity,p.book,p.source,p.event_id,p.attempt-1)
 AND p.hold->>'reason' IN ('DEPENDENCY_POLICY_CHANGED','DEPENDENCY_TIMEOUT') AND w.status='WAITING_DEPENDENCY'
 WHERE p.entity=$1 AND p.book=$2 AND p.source=$3 AND p.event_id=$4`, entity, bk, source, id).Scan(&status, &number, &tried, &e, &holdReason, &failureCode)
			if err != nil {
				return err
			}
			var approvedDate string
			if status == StatusHeld && holdReason != "DEPENDENCY_TIMEOUT" && holdReason != "DEPENDENCY_POLICY_CHANGED" {
				err = tx.QueryRow(ctx, `SELECT to_char(posting_date,'YYYY-MM-DD') FROM osl_latest_resolution
 WHERE (entity,book,source,event_id,attempt,operation_id,version)=($1,$2,$3,$4,$5,$6,$7)`, entity, bk, source, id, number, op, version).Scan(&approvedDate)
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrNotRetryable
				}
				if err != nil {
					return err
				}
			} else if status != StatusFailed && status != StatusWaiting && status != StatusHeld {
				return ErrNotRetryable
			}
			books, err := loadBooks(ctx, tx, entity)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(books, func(b book) bool { return b.name == bk })
			p, date, ok, err := books[i].effective(e)
			if approvedDate != "" {
				date = approvedDate
				ok = false
				for _, candidate := range books[i].policies {
					if candidate.EffectiveFrom <= date {
						p = candidate
						ok = p.handles(e.Type)
						break
					}
				}
			}
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("policy version %d does not handle %s on %s", p.Version, e.Type, date)
			}
			if failureCode == "POLICY_VERSION_MISMATCH" && version != p.Version {
				return fmt.Errorf("%w: backfill version mismatch, in force v%d", ErrVersionChange, p.Version)
			}
			if version == 0 && (p.Version != tried || holdReason == "DEPENDENCY_POLICY_CHANGED") || version != 0 && version != p.Version {
				return fmt.Errorf("%w: tried v%d, in force v%d", ErrVersionChange, tried, p.Version)
			}
			number++
			if err := decide(ctx, tx, bk, p, date, e, attempt{number: number, op: op, requested: version, late: approvedDate != ""}); err != nil {
				return err
			}
		}
		results, err := bookResults(ctx, tx, "event_processing p", "AND p.book=$4 AND p.attempt=$5", entity, source, id, bk, number)
		if err == nil {
			out.Result = results[0]
		}
		return err
	})
	return out, err
}

// Replay re-evaluates a recorded decision with its pinned policy version and
// checks the result is identical. A decision recorded by another evaluator
// version cannot be replayed by this build and is reported as such.
func Replay(ctx context.Context, db DB, entity, bk, source, id string) (Decision, error) {
	s, err := Lookup(ctx, db, entity, source, id)
	if err != nil {
		return Decision{}, err
	}
	b := s.Book(bk)
	if b == nil || b.Decision == nil {
		return Decision{}, fmt.Errorf("no decision for %s/%s in book %s", source, id, bk)
	}
	if b.Decision.Evaluator != Evaluator {
		return Decision{}, fmt.Errorf("decided by %s; this build runs %s", b.Decision.Evaluator, Evaluator)
	}
	var p Policy
	var got Decision
	err = pgx.BeginTxFunc(ctx, db, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT definition FROM accounting_policies WHERE entity=$1 AND book=$2 AND version=$3", entity, bk, b.Decision.PolicyVersion).Scan(&p); err != nil {
			return err
		}
		var err error
		got, err = p.evaluateAt(s.Event, b.AccountingDate, reversalBalance(ctx, tx, p, s.Event, true))
		return err
	})
	if err != nil {
		return Decision{}, err
	}

	if b.Decision.DateBasis == "approved" {
		got.DateBasis = "approved"
		got.DateReason = b.Decision.DateReason
	}
	if !reflect.DeepEqual(got, *b.Decision) {
		return Decision{}, fmt.Errorf("%w: %s/%s", ErrReplayMismatch, source, id)
	}
	return got, nil
}

func listEvents(ctx context.Context, db DB, bk, query string, args ...any) ([]Submission, error) {
	var out []Submission
	err := pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		type key struct{ Entity, Source, ID string }
		keys, err := pgx.CollectRows(rows, pgx.RowToStructByPos[key])
		if err != nil {
			return err
		}
		out = make([]Submission, 0, len(keys))
		for _, k := range keys {
			s, err := load(ctx, tx, k.Entity, k.Source, k.ID)
			if err != nil {
				return err
			}
			s.Books = slices.DeleteFunc(s.Books, func(b BookResult) bool { return b.Book != bk })
			out = append(out, s)
		}
		return nil
	})
	return out, err
}

// Trace follows a correlation ID through one book, including events with no
// journal and events held for review.
func Trace(ctx context.Context, db DB, entity, bk, transaction string) ([]Submission, error) {
	if !token.MatchString(transaction) {
		return nil, fmt.Errorf("invalid transaction_id")
	}
	return listEvents(ctx, db, bk, `SELECT e.entity,e.source,e.event_id FROM accounting_events e
 JOIN osl_processing p ON (p.entity,p.source,p.event_id,p.book)=(e.entity,e.source,e.event_id,$2)
 WHERE e.entity=$1 AND e.transaction_id=$3 ORDER BY e.occurred_at,e.received_at,e.source,e.event_id`, entity, bk, transaction)
}

// Held lists events whose latest attempt in the book needs a person, held
// for review or failed, with a book-local date in the month.
func Held(ctx context.Context, db DB, entity, bk, month string) ([]Submission, error) {
	if err := ValidatePeriod(entity, bk, month); err != nil {
		return nil, err
	}
	return listEvents(ctx, db, bk, `SELECT p.entity,p.source,p.event_id FROM osl_processing p JOIN accounting_events e USING (entity,source,event_id)
 WHERE p.entity=$1 AND p.book=$2 AND p.status IN ('HELD','FAILED','WAITING_DEPENDENCY')
 AND p.accounting_date >= $3::text::date AND p.accounting_date < $3::text::date + interval '1 month'
 ORDER BY e.received_at,p.source,p.event_id`, entity, bk, month+"-01")
}

package accounting

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"github.com/6igtree/opensubledger/internal/contract"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// ErrTypeChanged reports a change that events or policies of a registered
// type may not survive. It needs a new type.
var ErrTypeChanged = errors.New("incompatible change of a registered event type")

// ParseEventTypes reads a YAML list of event types, written in the Protobuf
// JSON mapping of EventType, and checks each.
func ParseEventTypes(data []byte) ([]*pb.EventType, error) {
	d := yaml.NewDecoder(bytes.NewReader(data))
	var items []map[string]any
	if err := d.Decode(&items); err != nil {
		return nil, fmt.Errorf("expected a list of event types: %w", err)
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, errors.New("expected a single YAML document")
	}
	types := make([]*pb.EventType, len(items))
	for i, item := range items {
		raw, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("event type %d: %w", i+1, err)
		}
		types[i] = &pb.EventType{}
		if err := protojson.Unmarshal(raw, types[i]); err != nil {
			return nil, fmt.Errorf("event type %d: %w", i+1, err)
		}
	}
	return types, checkTypes(types)
}

func checkTypes(types []*pb.EventType) error {
	if len(types) == 0 {
		return errors.New("no event types")
	}
	seen := map[string]bool{}
	for i, t := range types {
		problems, err := contract.CheckType(t)
		if err != nil {
			return err
		}
		if len(problems) > 0 {
			return fmt.Errorf("event type %d %q: %w", i+1, t.GetType(), invalid(problems...))
		}
		if seen[t.GetType()] {
			return fmt.Errorf("event type %q appears twice", t.GetType())
		}
		seen[t.GetType()] = true
	}
	return nil
}

// ApplyEventTypes registers types, or new revisions of registered ones, all
// or none. Applying the same declaration again changes nothing. Types are
// shared by all entities.
func ApplyEventTypes(ctx context.Context, db DB, types ...*pb.EventType) error {
	if err := checkTypes(types); err != nil {
		return err
	}
	// A fixed order keeps concurrent calls from waiting for each other.
	types = slices.SortedFunc(slices.Values(types), func(a, b *pb.EventType) int { return strings.Compare(a.GetType(), b.GetType()) })
	// Each attempt compares with what a concurrent call has registered.
	var err error
	for range 3 {
		err = applyEventTypes(ctx, db, types)
		if pg, ok := errors.AsType[*pgconn.PgError](err); !ok || pg.Code != "23505" {
			break
		}
	}
	return err
}

func applyEventTypes(ctx context.Context, db DB, types []*pb.EventType) error {
	return writeTx(ctx, db, func(tx pgx.Tx) error {
		for _, t := range types {
			t = contract.SortType(t)
			prior, revision, err := eventType(ctx, tx, t.GetType())
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil {
				if proto.Equal(prior, t) {
					continue
				}
				if err := contract.Extends(prior, t); err != nil {
					return fmt.Errorf("%w: %s: %w", ErrTypeChanged, t.GetType(), err)
				}
			}
			definition, err := protojson.Marshal(t)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO event_types(type,revision,definition) VALUES($1,$2,$3)", t.GetType(), revision+1, definition); err != nil {
				return err
			}
		}
		return nil
	})
}

// EventTypes returns the current revision of every type, by name.
func EventTypes(ctx context.Context, db DB) ([]*pb.EventType, error) {
	var types []*pb.EventType
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT DISTINCT ON (type COLLATE "C") definition FROM event_types ORDER BY type COLLATE "C",revision DESC`)
		if err != nil {
			return err
		}
		types, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*pb.EventType, error) {
			var definition []byte
			if err := row.Scan(&definition); err != nil {
				return nil, err
			}
			return readType(definition)
		})
		return err
	})
	return types, err
}

// eventType returns pgx.ErrNoRows for an unregistered type.
func eventType(ctx context.Context, tx pgx.Tx, name string) (*pb.EventType, int, error) {
	var definition []byte
	var revision int
	err := tx.QueryRow(ctx, "SELECT definition,revision FROM event_types WHERE type=$1 ORDER BY revision DESC LIMIT 1", name).Scan(&definition, &revision)
	if err != nil {
		return nil, 0, err
	}
	t, err := readType(definition)
	return t, revision, err
}

func readType(definition []byte) (*pb.EventType, error) {
	t := &pb.EventType{}
	if err := protojson.Unmarshal(definition, t); err != nil {
		return nil, fmt.Errorf("read a registered event type: %w", err)
	}
	return t, nil
}

// checkType rejects an event whose type is not registered or does not
// declare what the event contains.
func checkType(ctx context.Context, tx pgx.Tx, e Event) error {
	t, _, err := eventType(ctx, tx, e.Type)
	if errors.Is(err, pgx.ErrNoRows) {
		return &Rejection{Reason: RejectedUnknownType, Message: fmt.Sprintf("event type %q is not registered", e.Type)}
	}
	if err != nil {
		return err
	}
	m, err := e.Proto()
	if err != nil {
		return err
	}
	if problems := contract.CheckAgainst(t, m); len(problems) > 0 {
		return &Rejection{Reason: RejectedInvalid, Message: "the event does not fit its registered type", Violations: problems}
	}
	return nil
}

// CheckTypes returns every name or requirement of the policy that no event of
// the declared types can meet.
func (p Policy) CheckTypes(types []*pb.EventType) error {
	var errs []error
	for _, r := range p.Rules {
		i := slices.IndexFunc(types, func(t *pb.EventType) bool { return t.GetType() == r.Event })
		if i < 0 {
			errs = append(errs, fmt.Errorf("%s: event type %q is not registered", r.ID, r.Event))
			continue
		}
		for _, err := range p.checkRule(r, types[i]) {
			errs = append(errs, fmt.Errorf("%s: %s %w", r.ID, r.Event, err))
		}
	}
	return errors.Join(errs...)
}

func (p Policy) checkRule(r Rule, t *pb.EventType) (errs []error) {
	refuse := func(format string, args ...any) {
		// Several lines often use one name.
		if err := fmt.Errorf(format, args...); !slices.ContainsFunc(errs, func(e error) bool { return e.Error() == err.Error() }) {
			errs = append(errs, err)
		}
	}
	attribute := func(name string) (*pb.Attribute, bool) {
		i := slices.IndexFunc(t.GetAttributes(), func(a *pb.Attribute) bool { return a.GetName() == name })
		if i < 0 {
			refuse("does not declare the attribute %q", name)
			return nil, false
		}
		return t.GetAttributes()[i], true
	}
	for _, name := range slices.Sorted(maps.Keys(r.Conditions)) {
		if a, ok := attribute(name); ok && len(a.GetAllowedValues()) > 0 && !slices.Contains(a.GetAllowedValues(), r.Conditions[name]) {
			refuse("does not allow %q for the attribute %q", r.Conditions[name], name)
		}
	}
	if r.Outcome == OutcomeNoPosting {
		return errs
	}
	coverage, origin := pb.CoverageKind_COVERAGE_KIND_NONE, pb.Relation_RELATION_UNSPECIFIED
	rp, _ := p.recognizing(r.Purpose)
	switch {
	case r.Series != nil:
		if origin = pb.Relation_RELATION_CORRECTS; r.Series.Op == "reverse" {
			origin = pb.Relation_RELATION_REVERSES
		}
		if t.GetOrigin() != origin {
			refuse("has origin %s, but the rule needs %s", t.GetOrigin(), origin)
		}
		if r.Series.Direction == "increase" {
			attribute("reason_code")
		}
	case rp.Coverage == CoverageItem:
		coverage = pb.CoverageKind_COVERAGE_KIND_ITEMS
	default:
		coverage = pb.CoverageKind_COVERAGE_KIND_AGGREGATE
	}
	if t.GetCoverage() != coverage {
		refuse("has %s, but the rule needs %s", t.GetCoverage(), coverage)
	}
	declares := func(list []*pb.Name, name string) bool {
		return slices.ContainsFunc(list, func(n *pb.Name) bool { return n.GetName() == name })
	}
	// A reversal without amounts takes what is left of the original under
	// the name the rule uses.
	remainder := r.Series != nil && r.Series.Op == "reverse" && len(t.GetAmounts()) == 0
	for _, l := range r.Postings {
		if !remainder && !declares(t.GetAmounts(), l.Amount) {
			refuse("does not declare the amount %q", l.Amount)
		}
		if l.Party != "" && !declares(t.GetPartyRoles(), l.Party) {
			refuse("does not declare the party role %q", l.Party)
		}
		if l.Item == "settle" && t.GetSettlements() == pb.Presence_PRESENCE_FORBIDDEN {
			refuse("never has settlements, but the rule settles")
		}
	}
	if r.Series != nil && !remainder && !declares(t.GetAmounts(), r.Series.Amount) {
		refuse("does not declare the amount %q", r.Series.Amount)
	}
	return errs
}

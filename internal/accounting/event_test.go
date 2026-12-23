package accounting

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"github.com/6igtree/opensubledger/internal/contract"
)

// Every sample event meets the contract and its registered type, and every sample
// policy parses. The logistics prototype keeps its own input format.
func TestExamplesMeetContract(t *testing.T) {
	types := exampleTypes(t)
	var files []string
	for _, pattern := range []string{"accounting/*.json", "open-items/*.json", "payment-events/*.jsonl", "scenarios/*.jsonl", "*/patterns/events.jsonl"} {
		m, err := filepath.Glob("../../examples/" + pattern)
		if err != nil || len(m) == 0 {
			t.Fatal(pattern, err)
		}
		files = append(files, m...)
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		events, err := DecodeEvents(data)
		if err != nil {
			t.Errorf("%s: %v", f, err)
		}
		for _, e := range events {
			i := slices.IndexFunc(types, func(x *pb.EventType) bool { return x.GetType() == e.Type })
			if i < 0 {
				t.Errorf("%s: %s is not in event-types.yaml", f, e.Type)
				continue
			}
			m, err := e.Proto()
			requireSuccess(t, err)
			for _, v := range contract.CheckAgainst(types[i], m) {
				t.Errorf("%s: %s: %+v", f, e.ID, v)
			}
		}
	}
	policies, _ := filepath.Glob("../../examples/*/policy.yaml")
	more, _ := filepath.Glob("../../examples/*/*/policy.yaml")
	for _, f := range append(append(policies, more...), "../../examples/open-items/strict.yaml") {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		p, err := Parse(data)
		if err == nil {
			err = p.CheckTypes(types)
		}
		if err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

// Input problems are rejections that say where and why. The contract's own
// rules are tested in internal/contract.
func TestDecodeEventRejects(t *testing.T) {
	const valid = `{"entity":"demo","source":"s","eventId":"1","type":"t","occurredAt":"2026-12-01T00:00:00+09:00"`
	if _, err := DecodeEvent([]byte(valid + "}")); err != nil {
		t.Fatal(err)
	}
	for tail, want := range map[string]string{
		`,"book":"primary"}`: "book", // books are decided, not supplied
		`,"currency":"JPY","amounts":{"a":{"value":20000}}}`:                                           "value", // amounts are decimal strings
		`,"currency":"JPY","amounts":{"a":{"value":"1e3"}}}`:                                           `amounts["a"].value`,
		`,"currency":"JPY","amounts":{"a":{"value":"0.5"}}}`:                                           `amounts["a"].value`, // JPY has no decimals
		`,"currency":"USD","amounts":{"a":{"value":"1"}}}`:                                             "currency",
		`,"currency":"JPY","settlements":[{"itemKey":"a","amount":"0.1"}]}`:                            "settlements[0].amount",
		`,"currency":"JPY","settlements":[{"itemKey":"a","amount":"1"},{"itemKey":"a","amount":"2"}]}`: "settles the same item twice",
		`,"entity":"other"}`: "duplicate",
		`} {}`:               "unexpected",
		``:                   "unexpected",
	} {
		_, err := DecodeEvent([]byte(valid + tail))
		if !errors.Is(err, ErrInvalidEvent) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", tail, want, err)
		}
	}
}

// The core's Event and the contract's message carry the same information.
func TestEventProtoRoundTrip(t *testing.T) {
	full := Event{Entity: "demo", Source: "s", ID: "1", Type: "t", OccurredAt: "2026-12-01T00:00:00.123456Z",
		SourcePeriod: &Interval{"2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z"}, Currency: "JPY",
		Amounts:       map[string]AmountFact{"a": {"1", "inclusive"}, "b": {"2", "exclusive"}, "c": {"3", "not_applicable"}, "d": {"4", ""}},
		Taxes:         []Tax{{"a", "b", "10", "0.1", "code", "category", "billing", "provisional", "invoice:1"}},
		Parties:       []PartyRole{{"customer", "c:1"}},
		Coverage:      &Coverage{Items: []string{"i:1", "i:2"}},
		Allocations:   []Allocation{{"adjustment/billing/x", "5"}, {"i:0", "6"}},
		References:    []Reference{{"corrects", "event", "s", "0", ""}, {"relates_to", "external", "", "e", ""}, {"supports", "document", "", "d", "sha256:" + strings.Repeat("ab", 32)}},
		Attributes:    map[string]string{"k": "v"},
		Dimensions:    map[string]string{"d": "v"},
		TransactionID: "tx"}
	aggregate := full
	aggregate.Coverage = &Coverage{Scope: map[string]string{"campaign": "w"}, Count: 10000, Total: "7"}
	for _, e := range []Event{full, aggregate} {
		v := reflect.ValueOf(e)
		for i := range v.NumField() {
			if v.Field(i).IsZero() {
				t.Fatal("the test leaves out", v.Type().Field(i).Name)
			}
		}
		m, err := e.Proto()
		requireSuccess(t, err)
		if got := fromProto(m); !reflect.DeepEqual(got, e) {
			t.Fatalf("message:\n got %+v\nwant %+v", got, e)
		}
		if problems, err := contract.Check(m); err != nil || len(problems) > 0 {
			t.Fatal(problems, err)
		}
		fields := m.ProtoReflect().Descriptor().Fields()
		for i := range fields.Len() {
			if !m.ProtoReflect().Has(fields.Get(i)) {
				t.Error("the core loses", fields.Get(i).Name())
			}
		}
		raw, err := json.Marshal(e)
		requireSuccess(t, err)
		var stored Event
		requireSuccess(t, json.Unmarshal(raw, &stored))
		if !sameEvent(stored, e) {
			t.Fatal("JSON changed the event")
		}
	}
}

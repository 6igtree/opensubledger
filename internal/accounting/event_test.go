package accounting

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every sample in the repository is a valid v1 event, and every sample
// policy parses. The logistics prototype keeps its own input format.
func TestSchemaExamples(t *testing.T) {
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
		if _, err := DecodeEvents(data); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	policies, _ := filepath.Glob("../../examples/*/policy.yaml")
	more, _ := filepath.Glob("../../examples/*/*/policy.yaml")
	for _, f := range append(append(policies, more...), "../../examples/open-items/strict.yaml") {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(data); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestSchemaRejects(t *testing.T) {
	const valid = `{"schema":"opensubledger.accounting-event.v1","entity":"demo","source":"s","id":"1","type":"t","occurred_at":"2026-12-01T00:00:00+09:00"`
	if _, err := DecodeEvent([]byte(valid + "}")); err != nil {
		t.Fatal(err)
	}
	for _, tail := range []string{
		`,"book":"primary"}`,                       // books are decided, not supplied
		`,"date":"2026-12-01"}`,                    // the v1 contract has no accounting date
		`,"currency":"JPY","amounts":{"a":20000}}`, // amounts are decimal strings
		`,"amounts":{"a":{"value":"1"}}}`,          // amounts need a currency
		`,"currency":"JPY","amounts":{"a":{"value":"1e3"}}}`,
		`,"currency":"JPY","amounts":{"a":{"value":"1","tax_inclusion":"maybe"}}}`,
		`,"currency":"JPY","amounts":{"a":{"value":"1"}},"taxes":[{"applies_to":"b","calculated_by":"x","status":"final"}]}`,
		`,"currency":"JPY","amounts":{"a":{"value":"1"}},"taxes":[{"applies_to":"a","calculated_by":"x"}]}`,
		`,"currency":"JPY","coverage":{"scope":{"a":"b"},"count":1,"total":"1"}}`,
		`,"coverage":{"items":[]}}`,
		`,"coverage":{"items":["a"],"scope":{"a":"b"}}}`,
		`,"references":[{"relation":"corrects","type":"event","id":"x"}]}`,
		`,"references":[{"relation":"corrects","type":"document","source":"s","id":"x"}]}`,
		`,"parties":[{"role":"customer","id":"a"},{"role":"customer","id":"b"}]}`,
		`,"currency":"JPY","allocations":[{"item":"a","purpose":"p","amount":"0"}]}`,
		`,"source_period":{"from":"2027-01-01T00:00:00Z","to":"2026-12-01T00:00:00Z"}}`,
		`,"source_period":{"from":"2026-12-01T00:00:00.0000001Z","to":"2027-01-01T00:00:00Z"}}`, // beyond microseconds
		`,"currency":"USD","amounts":{"a":{"value":"1"}}}`,
	} {
		if _, err := DecodeEvent([]byte(valid + tail)); err == nil {
			t.Errorf("accepted %s", tail)
		}
	}
	for _, change := range []string{`"occurred_at":"2026-12-01T00:00:00"`, `"occurred_at":"2026-12-01"`, `"occurred_at":"2026-12-01T00:00:00.1234567+09:00"`, `"schema":"v0"`} {
		doc := valid[:strings.Index(valid, `"occurred_at"`)] + change + "}"
		if strings.HasPrefix(change, `"schema"`) {
			doc = strings.Replace(valid, `"schema":"opensubledger.accounting-event.v1"`, change, 1) + "}"
		}
		if _, err := DecodeEvent([]byte(doc)); !errors.Is(err, ErrSchema) {
			t.Errorf("%s: %v", change, err)
		}
	}
}

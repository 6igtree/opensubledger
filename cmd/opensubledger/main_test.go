package main

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/6igtree/opensubledger/internal/accounting"
)

func TestOffline(t *testing.T) {
	t.Setenv("OPENSUBLEDGER_DATABASE_URL", "")
	const dir = "../../examples/accounting/"
	var buf bytes.Buffer
	if err := run(context.Background(), []string{"rules", "validate", dir + "policy.yaml"}, &buf); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := run(context.Background(), []string{"preview", dir + "policy.yaml", dir + "marketplace.json"}, &buf); err != nil {
		t.Fatal(err)
	}
	var r accounting.Result
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil || r.Version != 1 || len(r.Entries) != 1 || len(r.Entries[0].Postings) != 3 {
		t.Fatal(buf.String(), err)
	}
	if err := run(context.Background(), []string{"rules", "apply", dir + "policy.yaml"}, &buf); err == nil {
		t.Fatal("applied offline")
	}
}

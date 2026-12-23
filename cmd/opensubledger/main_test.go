package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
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
	const types = "../../examples/event-types.yaml"
	for _, args := range [][]string{{"types", "validate", types}, {"rules", "validate", dir + "policy.yaml", types}} {
		if err := run(context.Background(), args, &buf); err != nil {
			t.Fatal(args, err)
		}
	}
	for _, args := range [][]string{{"types"}, {"types", "x"}, {"types", "apply"}, {"types", "list", "x"}, {"types", "validate", types, "x"}} {
		if err := run(context.Background(), args, &buf); err == nil || !strings.HasPrefix(err.Error(), "usage") {
			t.Fatal("accepted", args, err)
		}
	}
	buf.Reset()
	if err := run(context.Background(), []string{"preview", dir + "policy.yaml", dir + "marketplace.json"}, &buf); err != nil {
		t.Fatal(err)
	}
	var r accounting.Decision
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil || r.PolicyVersion != 1 || len(r.Recognitions) != 1 || len(r.Recognitions[0].Lines) != 3 {
		t.Fatal(buf.String(), err)
	}
	for _, args := range [][]string{{"rules", "apply", dir + "policy.yaml"}, {"rules", "x", dir + "policy.yaml"}, {"submit"}, {"post", dir + "delivery.json"},
		{"backfill", "demo", "new", "op", "2026-01-01", "2026-12-31", "consulting.accepted"}, {"backfill-status", "demo"},
		{"retry", "demo", "primary", "dispatch", "e1"}, {"retry", "demo", "primary", "dispatch", "e1", "op", "2", "x"},
		{"rules", "apply", dir + "policy.yaml", "--acknowledge"}, {"rules", "validate", dir + "policy.yaml", "--acknowledge", "x"}} {
		err := run(context.Background(), args, &buf)
		if err == nil || !strings.HasPrefix(err.Error(), "usage") && len(args) != 3 {
			t.Fatal("accepted", args, err)
		}
	}
}

func TestBackfillInvalidInput(t *testing.T) {
	for _, args := range [][]string{
		{"backfill", "demo", "new", "op", "2026-12-31", "2026-12-01", "consulting.accepted", "1"},
		{"backfill", "demo", "new", "op", "2026-12-01", "2026-12-31", "consulting.accepted", "0"},
		{"backfill", "demo", "new", "op", "2026-12-01", "2026-12-31", "consulting.accepted", "latest"},
	} {
		if _, err := execute(context.Background(), nil, args, nil); err == nil {
			t.Fatal(args)
		}
	}
}

func TestDeferralCLI(t *testing.T) {
	t.Setenv("OPENSUBLEDGER_APPROVER_URL", "")
	t.Setenv("OPENSUBLEDGER_DATABASE_URL", "")
	for _, tc := range []struct{ args, env string }{
		{"schedule-deferral services primary jan 2027-01-20 service service:43 10000", "OPENSUBLEDGER_DATABASE_URL"},
		{"deferrals services primary", "OPENSUBLEDGER_DATABASE_URL"},
		{"dismiss-deferral services primary jan reviewer typo", "OPENSUBLEDGER_APPROVER_URL"},
		{"close-check services primary 2027-01", "OPENSUBLEDGER_DATABASE_URL"},
	} {
		args := strings.Fields(tc.args)
		var buf bytes.Buffer
		if err := run(context.Background(), args, &buf); err == nil || err.Error() != "set "+tc.env {
			t.Fatal(args, err)
		}
		if err := run(context.Background(), args[:len(args)-1], &buf); err == nil || !strings.HasPrefix(err.Error(), "usage") {
			t.Fatal(args, err)
		}
	}
}

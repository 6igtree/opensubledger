package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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

func TestPreviewTable(t *testing.T) {
	const dir = "../../examples/accounting/"
	args := []string{"preview", dir + "policy.yaml", dir + "delivery.json", "--format", "table"}
	var buf bytes.Buffer
	if err := run(t.Context(), args, &buf); err != nil {
		t.Fatal(err)
	}
	// The delivery has two recognitions with two lines each.
	const want = `account  side    amount
ar       debit   20000
revenue  credit  20000
expense  debit   15000
ap       credit  15000
`
	if buf.String() != want {
		t.Fatalf("preview table:\n%s\nwant:\n%s", buf.String(), want)
	}
	r, w := io.Pipe()
	r.Close()
	defer w.Close()
	if err := run(t.Context(), args, w); err != io.ErrClosedPipe {
		t.Fatalf("write error = %v", err)
	}
}

func TestPreviewWithoutPostings(t *testing.T) {
	const dir = "../../examples/scenarios/"
	args := []string{"preview", "--format", "table", dir + "policy.yaml", dir + "04-payment-failed.jsonl"}
	var buf bytes.Buffer
	if err := run(t.Context(), args, &buf); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "account  side  amount\n" {
		t.Fatalf("expected just a header, got %q", buf.String())
	}
}

func TestPreviewFormat(t *testing.T) {
	const dir = "../../examples/accounting/"
	args := []string{"preview", dir + "policy.yaml", dir + "marketplace.json"}
	var implicit, explicit bytes.Buffer
	if err := run(t.Context(), args, &implicit); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), append(args, "--format", "json"), &explicit); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(implicit.Bytes(), explicit.Bytes()) {
		t.Fatal("--format json changed the default output")
	}
	for _, flags := range [][]string{{"--format"}, {"--format", "csv"}, {"--format", "table", "--format", "json"}} {
		if err := run(t.Context(), append(args, flags...), io.Discard); err == nil || !strings.HasPrefix(err.Error(), "usage") {
			t.Fatalf("flags %q: expected a usage error, got %v", flags, err)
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

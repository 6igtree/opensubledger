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
	buf.Reset()
	if err := run(context.Background(), []string{"preview", dir + "policy.yaml", dir + "marketplace.json"}, &buf); err != nil {
		t.Fatal(err)
	}
	var r accounting.Decision
	if err := json.Unmarshal(buf.Bytes(), &r); err != nil || r.PolicyVersion != 1 || len(r.Recognitions) != 1 || len(r.Recognitions[0].Lines) != 3 {
		t.Fatal(buf.String(), err)
	}
	for _, args := range [][]string{{"rules", "apply", dir + "policy.yaml"}, {"rules", "x", dir + "policy.yaml"}, {"submit"}, {"post", dir + "delivery.json"},
		{"retry", "demo", "primary", "dispatch", "e1"}, {"retry", "demo", "primary", "dispatch", "e1", "op", "2", "x"},
		{"rules", "apply", dir + "policy.yaml", "--acknowledge"}, {"rules", "validate", dir + "policy.yaml", "--acknowledge", "x"}} {
		err := run(context.Background(), args, &buf)
		if err == nil || !strings.HasPrefix(err.Error(), "usage") && len(args) != 3 {
			t.Fatal("accepted", args, err)
		}
	}
}

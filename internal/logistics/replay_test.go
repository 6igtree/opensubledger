package logistics

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func sample(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile("../../examples/logistics/events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func TestClosedMonths(t *testing.T) {
	lines := sample(t)
	read := func(month string, events []string) Snapshot {
		t.Helper()
		s, err := Replay(strings.NewReader(strings.Join(events, "\n")), month)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	dec := read("2026-12", lines[:2])
	if !reflect.DeepEqual(dec, read("2026-12", lines)) {
		t.Fatal("December changed")
	}
	d := dec.Items["d1"]
	if d.Invoice != "" || d.Receivable != 20000 || d.Payable != 15000 || len(dec.Entries) != 2 {
		t.Fatal(dec)
	}
	jan := read("2027-01", lines)
	j := jan.Items["d1"]
	if j.Invoice != "inv1" || j.Receivable != 0 || j.Payable != 0 || len(jan.Entries) != 2 {
		t.Fatal(jan)
	}
	if !reflect.DeepEqual(jan, read("2027-01", append(lines, lines...))) {
		t.Fatal("duplicate changed results")
	}
	lines[4] = strings.Replace(lines[4], "20000", "8000", 1)
	lines[3] = strings.Replace(lines[3], "15000", "5000", 1)
	lines[2], lines[4] = lines[4], lines[2]
	partial := read("2027-01", lines).Items["d1"]
	if partial.Receivable != 12000 || partial.Payable != 10000 || partial.Invoice != "inv1" {
		t.Fatal(partial)
	}
}

func TestRejected(t *testing.T) {
	lines := sample(t)
	for name, bad := range map[string]string{
		"conflict":            strings.Replace(lines[0], "20000", "20001", 1),
		"late":                strings.Replace(lines[0], "e1", "late", 1),
		"duplicate delivery":  strings.NewReplacer("e1", "other", "2026-12", "2027-01").Replace(lines[0]),
		"overpayment":         strings.Replace(lines[3], "15000", "15001", 1),
		"overcollection":      strings.Replace(lines[4], "20000", "20001", 1),
		"wrong shipper":       strings.Replace(lines[4], "s1", "s2", 1),
		"wrong carrier":       strings.Replace(lines[3], "c1", "c2", 1),
		"bad invoice":         strings.Replace(lines[2], "20000", "21000", 1),
		"duplicate reference": strings.Replace(lines[4], "bank2", "bank1", 1),
		"bad date":            strings.Replace(lines[5], "01-31", "01-30", 1),
	} {
		t.Run(name, func(t *testing.T) {
			events := []string{lines[0], lines[1]}
			if name == "duplicate reference" {
				events = append(events, lines[3])
			}
			events = append(events, bad)
			if _, err := Replay(strings.NewReader(strings.Join(events, "\n")), "2026-12"); err == nil {
				t.Fatal("accepted invalid input")
			}
		})
	}
}

func TestInvalidAllocations(t *testing.T) {
	raw, err := os.ReadFile("../../examples/logistics/combined.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ from, to, reason string }{
		{`"amount":25000`, `"amount":25001`, "unallocated"},
		{`"amount":23000`, `"amount":22999`, "invalid allocation"},
		{`"delivery":"d2","amount":4000`, `"delivery":"d1","amount":4000`, "invalid allocation"},
		{`"reference":"b3","amount":1000`, `"reference":"b3","amount":1001`, "excessive refund"},
		{`"reference":"adj1","amount":2000`, `"reference":"adj1","amount":20001`, "excessive reduction"},
		{`"fare":20000`, `"fare":0`, "invalid fare"},
		{`"cost":3000`, `"cost":-1`, "invalid cost"},
		{`"cost":3000`, `"cost":null`, "unconfirmed amount"},
		{`"fare":20000`, `"fare":20000,"cost":15000`, "cost already recognized"},
	} {
		data := strings.Replace(string(raw), tc.from, tc.to, 1)
		if _, err := Replay(strings.NewReader(data), "2026-12"); err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("%s: got %v, want %s", tc.to, err, tc.reason)
		}
	}
}

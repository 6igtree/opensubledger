package contract

import (
	"encoding/hex"
	"encoding/json"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type vector struct {
	Name       string          `json:"name"`
	Event      json.RawMessage `json:"event"`
	Normalized string          `json:"normalized"`
	SHA256     string          `json:"sha256"`
}

// vectors are the published examples of normalization. Their results come
// from a separate implementation, not from this package.
func vectors(t testing.TB) (list []vector) {
	t.Helper()
	raw, err := os.ReadFile("testdata/normalization_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	return list
}

func event(t testing.TB, raw []byte) *pb.AccountingEvent {
	t.Helper()
	e := &pb.AccountingEvent{}
	if err := protojson.Unmarshal(raw, e); err != nil {
		t.Fatal(err)
	}
	return e
}

func check(t testing.TB, e *pb.AccountingEvent) []Violation {
	t.Helper()
	v, err := Check(e)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func normalize(t testing.TB, e *pb.AccountingEvent) Normalized {
	t.Helper()
	n, err := Normalize(e)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestNormalizationVectors(t *testing.T) {
	for _, v := range vectors(t) {
		e := event(t, v.Event)
		if problems := check(t, e); len(problems) != 0 {
			t.Errorf("%s: %+v", v.Name, problems)
		}
		before := proto.CloneOf(e)
		n := normalize(t, e)
		if string(n.JSON) != v.Normalized || hex.EncodeToString(n.SHA256[:]) != v.SHA256 {
			t.Errorf("%s:\n got %s\nwant %s", v.Name, n.JSON, v.Normalized)
		}
		if !proto.Equal(e, before) {
			t.Errorf("%s: Normalize changed its input", v.Name)
		}
		// The normalized form is itself an event, and stays as it is.
		again := event(t, n.JSON)
		if problems := check(t, again); len(problems) != 0 {
			t.Errorf("%s: normalized form: %+v", v.Name, problems)
		}
		if normalize(t, again).SHA256 != n.SHA256 {
			t.Errorf("%s: normalizing twice changed the digest", v.Name)
		}
	}
}

// The way a fact is written must not matter, and every part of it must.
func TestDigestIdentifiesTheFact(t *testing.T) {
	for _, v := range vectors(t) {
		e := event(t, v.Event)
		want := normalize(t, e).SHA256
		for range 20 {
			same := proto.CloneOf(e)
			rand.Shuffle(len(same.Parties), func(i, j int) { same.Parties[i], same.Parties[j] = same.Parties[j], same.Parties[i] })
			rand.Shuffle(len(same.Settlements), func(i, j int) {
				same.Settlements[i], same.Settlements[j] = same.Settlements[j], same.Settlements[i]
			})
			rand.Shuffle(len(same.References), func(i, j int) {
				same.References[i], same.References[j] = same.References[j], same.References[i]
			})
			if items := same.GetCoverage().GetItems(); items != nil {
				rand.Shuffle(len(items.Keys), func(i, j int) { items.Keys[i], items.Keys[j] = items.Keys[j], items.Keys[i] })
			}
			for _, a := range same.Amounts {
				if !strings.Contains(a.Value, ".") {
					a.Value += "."
				}
				a.Value += strings.Repeat("0", 1+rand.IntN(3))
			}
			// Through the wire, as a queue would carry it.
			wire, err := proto.Marshal(same)
			if err != nil {
				t.Fatal(err)
			}
			received, err := Decode(wire)
			if err != nil {
				t.Fatal(err)
			}
			if normalize(t, received).SHA256 != want {
				t.Fatalf("%s: rewriting changed the digest", v.Name)
			}
		}
	}
	base := event(t, vectors(t)[0].Event)
	seen := map[[32]byte]string{normalize(t, base).SHA256: "unchanged"}
	for name, change := range map[string]func(*pb.AccountingEvent){
		"amount":        func(e *pb.AccountingEvent) { e.Amounts["fare"].Value = "20001" },
		"amount name":   func(e *pb.AccountingEvent) { e.Amounts["toll"] = e.Amounts["fare"]; delete(e.Amounts, "fare") },
		"tax inclusion": func(e *pb.AccountingEvent) { e.Amounts["fare"].TaxInclusion = 0 },
		"instant":       func(e *pb.AccountingEvent) { e.OccurredAt.Nanos = 1000 },
		"currency":      func(e *pb.AccountingEvent) { e.Currency = "USD" },
		"party":         func(e *pb.AccountingEvent) { e.Parties[0].PartyId = "carrier:2" },
		"role swap": func(e *pb.AccountingEvent) {
			e.Parties[0].Role, e.Parties[1].Role = e.Parties[1].Role, e.Parties[0].Role
		},
		"key":         func(e *pb.AccountingEvent) { e.Coverage.GetItems().Keys[0] = "delivery:9" },
		"attribute":   func(e *pb.AccountingEvent) { e.Attributes["cost_status"] = "pending" },
		"dimension":   func(e *pb.AccountingEvent) { e.Dimensions = map[string]string{"cost_status": "finalized"} },
		"transaction": func(e *pb.AccountingEvent) { e.TransactionId = "" },
	} {
		e := proto.CloneOf(base)
		change(e)
		digest := normalize(t, e).SHA256
		if other, dup := seen[digest]; dup {
			t.Errorf("%s has the digest of %s", name, other)
		}
		seen[digest] = name
	}
}

func TestCheckRejects(t *testing.T) {
	for name, tc := range map[string]struct {
		field  string
		change func(*pb.AccountingEvent)
	}{
		"missing entity":     {"entity", func(e *pb.AccountingEvent) { e.Entity = "" }},
		"missing time":       {"occurred_at", func(e *pb.AccountingEvent) { e.OccurredAt = nil }},
		"nanoseconds":        {"occurred_at", func(e *pb.AccountingEvent) { e.OccurredAt.Nanos = 1001 }},
		"missing currency":   {"", func(e *pb.AccountingEvent) { e.Currency = "" }},
		"exponent":           {`amounts["fare"].value`, func(e *pb.AccountingEvent) { e.Amounts["fare"].Value = "2e4" }},
		"negative":           {`amounts["fare"].value`, func(e *pb.AccountingEvent) { e.Amounts["fare"].Value = "-1" }},
		"trailing newline":   {`amounts["fare"].value`, func(e *pb.AccountingEvent) { e.Amounts["fare"].Value = "1\n" }},
		"amount name":        {`amounts["運賃"]`, func(e *pb.AccountingEvent) { e.Amounts["運賃"] = e.Amounts["fare"] }},
		"unknown enum":       {`amounts["fare"].tax_inclusion`, func(e *pb.AccountingEvent) { e.Amounts["fare"].TaxInclusion = 9 }},
		"repeated role":      {"", func(e *pb.AccountingEvent) { e.Parties[1].Role = e.Parties[0].Role }},
		"empty coverage":     {"coverage.covered", func(e *pb.AccountingEvent) { e.Coverage = &pb.Coverage{} }},
		"repeated key":       {"coverage.items.keys", func(e *pb.AccountingEvent) { e.Coverage.GetItems().Keys = []string{"a", "a"} }},
		"dangling tax":       {"", func(e *pb.AccountingEvent) { e.Taxes = []*pb.Tax{{AppliesTo: "gone", CalculatedBy: "x", Status: 1}} }},
		"no target":          {"settlements[0].target", func(e *pb.AccountingEvent) { e.Settlements = []*pb.Settlement{{Amount: "1"}} }},
		"zero settlement":    {"settlements[0].amount", func(e *pb.AccountingEvent) { e.Settlements = []*pb.Settlement{settle("a", "0.00")} }},
		"reverses a record":  {"references[0]", func(e *pb.AccountingEvent) { e.References = []*pb.Reference{document(3, nil)} }},
		"short record hash":  {"references[0].document.sha256", func(e *pb.AccountingEvent) { e.References = []*pb.Reference{document(1, []byte{1})} }},
		"empty period":       {"coverage.aggregate.period", func(e *pb.AccountingEvent) { e.Coverage = aggregate(e.OccurredAt, e.OccurredAt) }},
		"newer event":        {"", func(e *pb.AccountingEvent) { e.ProtoReflect().SetUnknown(newer) }},
		"newer amount":       {`amounts["fare"]`, func(e *pb.AccountingEvent) { e.Amounts["fare"].ProtoReflect().SetUnknown(newer) }},
		"newer list element": {"parties[1]", func(e *pb.AccountingEvent) { e.Parties[1].ProtoReflect().SetUnknown(newer) }},
		"newer nested items": {"coverage.items", func(e *pb.AccountingEvent) { e.Coverage.GetItems().ProtoReflect().SetUnknown(newer) }},
	} {
		e := event(t, vectors(t)[0].Event)
		tc.change(e)
		problems := check(t, e)
		found := slices.ContainsFunc(problems, func(v Violation) bool {
			return v.Field == tc.field && v.Rule != "" && v.Message != "" && (v.Rule == RuleUnknownField) == strings.HasPrefix(name, "newer")
		})
		if !found {
			t.Errorf("%s: want a violation of %q, got %+v", name, tc.field, problems)
		}
	}
	if len(check(t, nil)) == 0 {
		t.Error("accepted no event at all")
	}
	if _, err := Decode([]byte{0xff}); err == nil {
		t.Error("decoded garbage")
	}
}

// newer is a field that a later version of the contract might add.
var newer = protowire.AppendString(protowire.AppendTag(nil, 1000, protowire.BytesType), "x")

func settle(key, amount string) *pb.Settlement {
	return &pb.Settlement{Target: &pb.Settlement_ItemKey{ItemKey: key}, Amount: amount}
}

func document(relation pb.Relation, hash []byte) *pb.Reference {
	return &pb.Reference{Relation: relation, Target: &pb.Reference_Document{Document: &pb.RecordReference{RecordId: "r", Sha256: hash}}}
}

func aggregate(start, end *timestamppb.Timestamp) *pb.Coverage {
	return &pb.Coverage{Covered: &pb.Coverage_Aggregate{Aggregate: &pb.Aggregate{
		Scope: map[string]string{"a": "b"}, Count: 1, Total: "1", Period: &pb.Period{Start: start, End: end}}}}
}

// Whatever arrives, the package must not panic, and an event it accepts must
// keep its digest through storage.
func FuzzEvent(f *testing.F) {
	for _, v := range vectors(f) {
		wire, err := proto.Marshal(event(f, v.Event))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(wire)
	}
	f.Fuzz(func(t *testing.T, wire []byte) {
		e, err := Decode(wire)
		if err != nil {
			return
		}
		if len(check(t, e)) != 0 {
			return
		}
		n := normalize(t, e)
		stored := event(t, n.JSON)
		if problems := check(t, stored); len(problems) != 0 {
			t.Fatalf("stored form is invalid: %+v\n%s", problems, n.JSON)
		}
		if normalize(t, stored).SHA256 != n.SHA256 {
			t.Fatalf("digest changed through storage\n%s", n.JSON)
		}
	})
}

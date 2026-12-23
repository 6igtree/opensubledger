package contract

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// NormalizationVersion identifies the rules of Normalize. It is stored with
// every digest. Changing any rule needs a new version.
const NormalizationVersion = 1

// Normalized is the stored form of an event. Two events state the same fact
// exactly if their JSON, and so their SHA256, is equal.
type Normalized struct {
	JSON   []byte
	SHA256 [sha256.Size]byte
}

// Normalize returns the normalized form of an event that passed Check:
//
//  1. Decimals lose trailing zeros after the point: "20000.00" is "20000".
//  2. The event is written in the Protobuf JSON mapping, which leaves out
//     empty fields and gives times in UTC.
//  3. The JSON is written as in RFC 8785: no spaces, members sorted by name.
//  4. Lists are sorted by the UTF-8 bytes of their elements written that way.
//     No list of an event has a meaningful order.
//
// Senders in any language can repeat this to compute the same digest.
func Normalize(e *pb.AccountingEvent) (Normalized, error) {
	e = proto.CloneOf(e)
	for _, a := range e.GetAmounts() {
		a.Value = trimDecimal(a.GetValue())
	}
	for _, t := range e.GetTaxes() {
		t.TaxableBase, t.Rate = trimDecimal(t.GetTaxableBase()), trimDecimal(t.GetRate())
	}
	for _, s := range e.GetSettlements() {
		s.Amount = trimDecimal(s.GetAmount())
	}
	if a := e.GetCoverage().GetAggregate(); a != nil {
		a.Total = trimDecimal(a.GetTotal())
	}
	mapped, err := protojson.Marshal(e)
	if err != nil {
		return Normalized{}, fmt.Errorf("map the event to JSON: %w", err)
	}
	var tree any
	if err := json.Unmarshal(mapped, &tree); err != nil {
		return Normalized{}, fmt.Errorf("read the mapped event: %w", err)
	}
	out, err := canonical(tree)
	if err != nil {
		return Normalized{}, err
	}
	return Normalized{JSON: []byte(out), SHA256: sha256.Sum256([]byte(out))}, nil
}

func trimDecimal(s string) string {
	if !strings.Contains(s, ".") {
		return s
	}
	return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
}

// canonical writes RFC 8785 JSON with sorted lists. The mapping of an event
// has only objects, lists and strings: int64 is a string in it. A new kind of
// value must not pass unnoticed, as RFC 8785 has rules for numbers.
func canonical(v any) (string, error) {
	switch v := v.(type) {
	case string:
		return quote(v), nil
	case []any:
		parts := make([]string, len(v))
		for i, x := range v {
			var err error
			if parts[i], err = canonical(x); err != nil {
				return "", err
			}
		}
		slices.Sort(parts)
		return "[" + strings.Join(parts, ",") + "]", nil
	case map[string]any:
		// Names are ASCII, so byte order is the UTF-16 order of RFC 8785.
		names := make([]string, 0, len(v))
		for name := range v {
			names = append(names, name)
		}
		slices.Sort(names)
		parts := make([]string, len(names))
		for i, name := range names {
			x, err := canonical(v[name])
			if err != nil {
				return "", err
			}
			parts[i] = quote(name) + ":" + x
		}
		return "{" + strings.Join(parts, ",") + "}", nil
	default:
		return "", fmt.Errorf("no normalization rule for %T", v)
	}
}

// quote escapes only what RFC 8785 escapes. encoding/json escapes more.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

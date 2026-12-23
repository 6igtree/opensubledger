// Package contract checks accounting events against the published contract
// and puts them in the normalized form that is stored and hashed. It needs no
// database and makes no accounting decisions. See docs/adr/0011.
package contract

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	"buf.build/go/protovalidate"
	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// RuleUnknownField is the rule of a Violation for a field this build does
// not know. All other rules are identifiers of protovalidate.
const RuleUnknownField = "unknown_field"

// Violation is one way an event breaks the contract.
type Violation struct {
	Field   string `json:"field,omitempty"` // path, for example amounts["fare"].value
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

var validator = sync.OnceValues(func() (protovalidate.Validator, error) {
	return protovalidate.New(protovalidate.WithMessages(&pb.AccountingEvent{}, &pb.EventType{}))
})

// Check returns every way the event breaks the contract, or none. The error
// reports a fault of the server, not of the event.
//
// Protobuf accepts unknown fields silently. Check does not: they mean that
// the sender uses a newer contract, and dropping them could lose an amount.
func Check(e *pb.AccountingEvent) ([]Violation, error) {
	if e == nil {
		e = &pb.AccountingEvent{}
	}
	return checkMessage(e)
}

func checkMessage(m proto.Message) ([]Violation, error) {
	violations := unknownFields(nil, "", m.ProtoReflect())
	v, err := validator()
	if err != nil {
		return nil, fmt.Errorf("load the contract rules: %w", err)
	}
	if err := v.Validate(m); err != nil {
		invalid, ok := errors.AsType[*protovalidate.ValidationError](err)
		if !ok {
			return nil, fmt.Errorf("check the contract rules: %w", err)
		}
		for _, x := range invalid.Violations {
			violations = append(violations, Violation{
				Field:   protovalidate.FieldPathString(x.Proto.GetField()),
				Rule:    x.Proto.GetRuleId(),
				Message: message(x.Proto),
			})
		}
	}
	return violations, nil
}

func message(v *validate.Violation) string {
	m := v.GetMessage()
	if m == "" {
		m = "breaks the rule " + v.GetRuleId()
	}
	if v.GetForKey() {
		m = "key: " + m
	}
	return m
}

// unknownFields finds messages, at any depth, that carry fields missing from
// this build's contract.
func unknownFields(found []Violation, path string, m protoreflect.Message) []Violation {
	if raw := m.GetUnknown(); len(raw) > 0 {
		found = append(found, Violation{Field: path, Rule: RuleUnknownField,
			Message: "has fields this server does not know; upgrade the server before the sender"})
	}
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		name := strings.TrimPrefix(path+"."+string(f.Name()), ".")
		switch {
		case f.IsMap():
			if f.MapValue().Message() != nil {
				v.Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
					found = unknownFields(found, fmt.Sprintf("%s[%q]", name, k.String()), v.Message())
					return true
				})
			}
		case f.Message() == nil:
		case f.IsList():
			for i := range v.List().Len() {
				found = unknownFields(found, fmt.Sprintf("%s[%d]", name, i), v.List().Get(i).Message())
			}
		default:
			found = unknownFields(found, name, v.Message())
		}
		return true
	})
	return found
}

// FromJSON reads an event in the Protobuf JSON mapping. Unknown members are
// errors, as unknown fields are in Check.
func FromJSON(raw []byte) (*pb.AccountingEvent, error) {
	e := &pb.AccountingEvent{}
	if err := protojson.Unmarshal(raw, e); err != nil {
		return nil, fmt.Errorf("not an AccountingEvent: %w", err)
	}
	return e, nil
}

// Decode reads an event from a queue message.
func Decode(wire []byte) (*pb.AccountingEvent, error) {
	e := &pb.AccountingEvent{}
	if err := proto.Unmarshal(wire, e); err != nil {
		return nil, fmt.Errorf("not an AccountingEvent: %w", err)
	}
	return e, nil
}

package money

import (
	"errors"
	"testing"
)

func TestParse(t *testing.T) {
	jpy, err := Lookup("JPY")
	if err != nil {
		t.Fatal(err)
	}
	usd := Currency{"USD", 2}
	for _, tc := range []struct {
		c    Currency
		in   string
		want int64
		ok   bool
	}{
		{jpy, "20000", 20000, true}, {jpy, "0", 0, true}, {jpy, "20000.00", 20000, true},
		{jpy, "1.5", 0, false}, {jpy, "-1", 0, false}, {jpy, "01", 0, false}, {jpy, "1e3", 0, false},
		{jpy, "", 0, false}, {jpy, "9223372036854775808", 0, false}, {jpy, "9223372036854775807", 1<<63 - 1, true},
		{usd, "12.3", 1230, true}, {usd, "0.05", 5, true}, {usd, "0.001", 0, false}, {usd, "0.010", 1, true},
	} {
		got, err := Parse(tc.c, tc.in)
		if (err == nil) != tc.ok || got.Minor != tc.want {
			t.Errorf("%s %q: %v %v", tc.c.Code, tc.in, got, err)
		}
	}
	if _, err := Lookup("USD"); !errors.Is(err, ErrUnsupported) {
		t.Fatal("posting currencies must be explicitly supported", err)
	}
}

func TestArithmetic(t *testing.T) {
	if _, err := Add(Amount{"JPY", 1}, Amount{"USD", 1}); err == nil {
		t.Fatal("mixed currencies")
	}
	if _, err := Add(Amount{"JPY", 1 << 62}, Amount{"JPY", 1 << 62}); err == nil {
		t.Fatal("overflow")
	}
	usd := Currency{"USD", 2}
	for in, want := range map[string]string{"5": "0.05", "-1230": "-12.30", "100": "1.00", "123456789012345678901234": "1234567890123456789012.34"} {
		if got := FormatMinor(usd, in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
	if got := (Amount{"JPY", 20000}).String(); got != "20000" {
		t.Fatal(got)
	}
}

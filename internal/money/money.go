// Package money represents exact amounts in a currency's minor units.
// Values never pass through floating point.
package money

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strings"
)

// Currency fixes the number of decimal places an amount may carry.
type Currency struct {
	Code     string
	Exponent int
}

// Only currencies listed here can be posted. Others are rejected rather than
// rounded. Add a currency only together with its conversion policy.
var supported = map[string]Currency{"JPY": {"JPY", 0}}

var ErrUnsupported = errors.New("unsupported currency")

func Lookup(code string) (Currency, error) {
	c, ok := supported[code]
	if !ok {
		return Currency{}, fmt.Errorf("%w %q", ErrUnsupported, code)
	}
	return c, nil
}

// Amount is a non-negative count of minor units in one currency. Direction is
// expressed by the debit or credit side, never by sign.
type Amount struct {
	Currency string
	Minor    int64
}

var decimal = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?$`)

// Parse reads a non-negative decimal string. Digits beyond the currency's
// precision are accepted only if they are zero.
func Parse(c Currency, s string) (Amount, error) {
	m := decimal.FindStringSubmatch(s)
	if m == nil {
		return Amount{}, fmt.Errorf("invalid decimal %q", s)
	}
	frac := strings.TrimRight(strings.TrimPrefix(m[2], "."), "0")
	if len(frac) > c.Exponent {
		return Amount{}, fmt.Errorf("%q exceeds %s precision", s, c.Code)
	}
	frac += strings.Repeat("0", c.Exponent-len(frac))
	n, ok := new(big.Int).SetString(m[1]+frac, 10)
	if !ok || !n.IsInt64() {
		return Amount{}, fmt.Errorf("%q is out of range", s)
	}
	return Amount{c.Code, n.Int64()}, nil
}

// Add returns a+b and rejects mixed currencies and overflow.
func Add(a, b Amount) (Amount, error) {
	if a.Currency != b.Currency {
		return Amount{}, fmt.Errorf("currency mismatch %s/%s", a.Currency, b.Currency)
	}
	if a.Minor > math.MaxInt64-b.Minor {
		return Amount{}, fmt.Errorf("%s amount overflow", a.Currency)
	}
	return Amount{a.Currency, a.Minor + b.Minor}, nil
}

func (a Amount) String() string {
	c, err := Lookup(a.Currency)
	if err != nil {
		return fmt.Sprintf("%d minor units of %s", a.Minor, a.Currency)
	}
	return FormatMinor(c, fmt.Sprint(a.Minor))
}

// FormatMinor renders an integer count of minor units, possibly larger than
// int64 such as a database sum, as a decimal string.
func FormatMinor(c Currency, minor string) string {
	sign := ""
	if strings.HasPrefix(minor, "-") {
		sign, minor = "-", minor[1:]
	}
	if c.Exponent == 0 {
		return sign + minor
	}
	if len(minor) <= c.Exponent {
		minor = strings.Repeat("0", c.Exponent-len(minor)+1) + minor
	}
	cut := len(minor) - c.Exponent
	return sign + minor[:cut] + "." + minor[cut:]
}

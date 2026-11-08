package attr

import (
	"bytes"
	"math/big"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func mustNumber(t testing.TB, s string) Number {
	t.Helper()
	n, err := ParseNumber(s)
	if err != nil {
		t.Fatalf("ParseNumber(%q): %v", s, err)
	}
	return n
}

func TestParseNumberNormalizes(t *testing.T) {
	for in, want := range map[string]string{
		"0": "0", "-0": "0", "000": "0", "0.000": "0", "0e5000": "0", ".0": "0",
		"1": "1", "+1": "1", "01": "1", "1.50": "1.5", "-2.5": "-2.5", ".5": "0.5", "5.": "5",
		"1e2": "100", "1E+2": "100", "12.5e1": "125", "1e-3": "0.001", "-1.25E-1": "-0.125",
		"123.456": "123.456", "100": "100", "0.0100": "0.01",
		"12345678901234567890123456789012345678": "12345678901234567890123456789012345678",
		"1e125":                                  "1" + strings.Repeat("0", 125),
		"1e-130":                                 "0." + strings.Repeat("0", 129) + "1",
	} {
		if got := mustNumber(t, in).String(); got != want {
			t.Errorf("ParseNumber(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestParseNumberRejects(t *testing.T) {
	for in, want := range map[string]error{
		"": errNotNumber, "-": errNotNumber, ".": errNotNumber, "abc": errNotNumber, "1.2.3": errNotNumber,
		"1e": errNotNumber, "e5": errNotNumber, "1e+": errNotNumber, "1x": errNotNumber, " 1": errNotNumber,
		"--1": errNotNumber, "1e2.5": errNotNumber, "NaN": errNotNumber, "Infinity": errNotNumber,
		"123456789012345678901234567890123456789": errDigits,
		"1e126": errOverflow, "1e5000": errOverflow, "-1e5000": errOverflow,
		"1e-131": errUnderflow, "1e-5000": errUnderflow,
	} {
		if _, err := ParseNumber(in); err != want {
			t.Errorf("ParseNumber(%q) = %v, want %v", in, err, want)
		}
	}
}

func TestNumberArithmetic(t *testing.T) {
	for _, tc := range []struct{ a, b, sum, diff string }{
		{"1", "2", "3", "-1"},
		{"0.1", "0.2", "0.3", "-0.1"},
		{"-5", "5", "0", "-10"},
		{"1e10", "1e-10", "10000000000.0000000001", "9999999999.9999999999"},
		{"0", "-7.5", "-7.5", "7.5"},
	} {
		a, b := mustNumber(t, tc.a), mustNumber(t, tc.b)
		if got, err := a.Add(b); err != nil || got.String() != tc.sum {
			t.Errorf("%s + %s = %s, %v, want %s", tc.a, tc.b, got, err, tc.sum)
		}
		if got, err := a.Sub(b); err != nil || got.String() != tc.diff {
			t.Errorf("%s - %s = %s, %v, want %s", tc.a, tc.b, got, err, tc.diff)
		}
	}
	big := mustNumber(t, "9e125")
	if _, err := big.Add(big); err != errOverflow {
		t.Errorf("overflowing sum: err = %v", err)
	}
	if _, err := mustNumber(t, "1e30").Add(mustNumber(t, "1e-10")); err != errDigits {
		t.Errorf("too many digits: err = %v", err)
	}
	if got := (Number{}).Neg(); got.String() != "0" || got.sign() != 0 {
		t.Errorf("-0 = %s", got)
	}
}

func TestNumberCmp(t *testing.T) {
	ordered := []string{"-1e125", "-101", "-100", "-10", "-2", "-1.5", "-1.1", "-1.01", "-1", "-0.123", "-0.12", "-1e-130", "0", "1e-130", "0.12", "0.123", "1", "1.01", "1.1", "1.5", "2", "10", "100", "101", "9.9e125"}
	for i, a := range ordered {
		for j, b := range ordered {
			want := cmpInt(i, j)
			if got := mustNumber(t, a).Cmp(mustNumber(t, b)); got != want {
				t.Errorf("Cmp(%s, %s) = %d, want %d", a, b, got, want)
			}
			if got := bytes.Compare(mustNumber(t, a).keyBytes(), mustNumber(t, b).keyBytes()); got != want {
				t.Errorf("key order of %s and %s = %d, want %d", a, b, got, want)
			}
		}
	}
}

// genNumber draws numbers across the whole supported range, with up to 38 digits.
func genNumber() *rapid.Generator[Number] {
	return rapid.Custom(func(t *rapid.T) Number {
		digits := rapid.StringMatching(`[0-9]{1,38}`).Draw(t, "digits")
		sign := rapid.SampledFrom([]string{"", "-"}).Draw(t, "sign")
		exp := rapid.IntRange(-160, 120).Draw(t, "exp")
		n, err := ParseNumber(sign + digits + "e" + big.NewInt(int64(exp)).String())
		if err != nil {
			t.Skip("out of range")
		}
		return n
	})
}

func rat(n Number) *big.Rat {
	r, _ := new(big.Rat).SetString(n.String())
	return r
}

func TestNumberProperties(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a, b := genNumber().Draw(t, "a"), genNumber().Draw(t, "b")
		if back, err := ParseNumber(a.String()); err != nil || back != a {
			t.Fatalf("%s doesn't round-trip: %+v, %v", a, back, err)
		}
		want := rat(a).Cmp(rat(b))
		if got := a.Cmp(b); got != want {
			t.Fatalf("Cmp(%s, %s) = %d, want %d", a, b, got, want)
		}
		if got := bytes.Compare(a.keyBytes(), b.keyBytes()); got != want {
			t.Fatalf("key order of %s and %s = %d, want %d", a, b, got, want)
		}
		if sum, err := a.Add(b); err == nil && rat(sum).Cmp(new(big.Rat).Add(rat(a), rat(b))) != 0 {
			t.Fatalf("%s + %s = %s", a, b, sum)
		}
	})
}

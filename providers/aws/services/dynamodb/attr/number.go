// Package attr implements DynamoDB attribute values: exact decimal numbers, validation,
// comparison, sizes and the byte encoding that keeps sort keys in order.
package attr

import (
	"errors"
	"math/big"
	"strconv"
	"strings"
)

const (
	maxDigits = 38
	// A number's magnitude must be at least 1e-130 and less than 1e126. With the value
	// written as 0.digits × 10^exp, that bounds exp.
	minExp = -129
	maxExp = 126
)

var (
	errNotNumber = errors.New("A value provided cannot be converted into a number")
	errDigits    = errors.New("Attempting to store more than 38 significant digits in a Number")
	errOverflow  = errors.New("Number overflow. Attempting to store a number with magnitude larger than supported range")
	errUnderflow = errors.New("Number underflow. Attempting to store a number with magnitude smaller than supported range")
)

// Number is an exact DynamoDB number. Its value is 0.digits × 10^exp, where digits has no
// leading or trailing zeros. Zero has no digits.
type Number struct {
	neg    bool
	digits string
	exp    int
}

// ParseNumber reads a number the way DynamoDB accepts it: an optional sign, digits with an
// optional decimal point, and an optional exponent.
func ParseNumber(s string) (Number, error) {
	var n Number
	rest := s
	if rest != "" && (rest[0] == '+' || rest[0] == '-') {
		n.neg = rest[0] == '-'
		rest = rest[1:]
	}
	mantissa, exponent, hasExp := strings.Cut(strings.ToLower(rest), "e")
	whole, frac, _ := strings.Cut(mantissa, ".")
	if whole+frac == "" || !allDigits(whole) || !allDigits(frac) {
		return Number{}, errNotNumber
	}
	shift := 0
	if hasExp {
		e, err := strconv.Atoi(exponent)
		if err != nil {
			return Number{}, errNotNumber
		}
		// Far outside the supported range either way; this also keeps the sums below small.
		if e > 1000 || e < -1000 {
			if strings.Trim(whole+frac, "0") == "" {
				return Number{}, nil
			}
			if e > 0 {
				return Number{}, errOverflow
			}
			return Number{}, errUnderflow
		}
		shift = e
	}
	return fromDigits(n.neg, whole+frac, len(whole)+shift)
}

func allDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// fromDigits builds a number from digits whose decimal point falls after the first point
// digits, then checks the limits.
func fromDigits(neg bool, digits string, point int) (Number, error) {
	trimmed := strings.TrimLeft(digits, "0")
	point -= len(digits) - len(trimmed)
	trimmed = strings.TrimRight(trimmed, "0")
	if trimmed == "" {
		return Number{}, nil
	}
	switch {
	case len(trimmed) > maxDigits:
		return Number{}, errDigits
	case point > maxExp:
		return Number{}, errOverflow
	case point < minExp:
		return Number{}, errUnderflow
	}
	return Number{neg: neg, digits: trimmed, exp: point}, nil
}

// String writes the number in plain notation, such as 100, 0.001 or -2.5.
func (n Number) String() string {
	if n.digits == "" {
		return "0"
	}
	var b strings.Builder
	if n.neg {
		b.WriteByte('-')
	}
	switch {
	case n.exp <= 0:
		b.WriteString("0." + strings.Repeat("0", -n.exp) + n.digits)
	case n.exp >= len(n.digits):
		b.WriteString(n.digits + strings.Repeat("0", n.exp-len(n.digits)))
	default:
		b.WriteString(n.digits[:n.exp] + "." + n.digits[n.exp:])
	}
	return b.String()
}

// sign returns -1, 0 or 1.
func (n Number) sign() int {
	switch {
	case n.digits == "":
		return 0
	case n.neg:
		return -1
	}
	return 1
}

// Cmp returns -1, 0 or 1 as n is less than, equal to or greater than m.
func (n Number) Cmp(m Number) int {
	if a, b := n.sign(), m.sign(); a != b || a == 0 {
		return cmpInt(a, b)
	}
	c := cmpMagnitude(n, m)
	if n.neg {
		return -c
	}
	return c
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpMagnitude(n, m Number) int {
	if n.exp != m.exp {
		return cmpInt(n.exp, m.exp)
	}
	return strings.Compare(n.digits, m.digits)
}

// scaled returns the number as an integer coefficient and a power of ten.
func (n Number) scaled() (*big.Int, int) {
	c, _ := new(big.Int).SetString("0"+n.digits, 10) // Digits only, so this can't fail.
	if n.neg {
		c.Neg(c)
	}
	return c, n.exp - len(n.digits)
}

// Add returns n + m exactly, or an error if the result is outside DynamoDB's limits.
func (n Number) Add(m Number) (Number, error) {
	a, ae := n.scaled()
	b, be := m.scaled()
	scale := min(ae, be)
	ten := big.NewInt(10)
	a.Mul(a, new(big.Int).Exp(ten, big.NewInt(int64(ae-scale)), nil))
	b.Mul(b, new(big.Int).Exp(ten, big.NewInt(int64(be-scale)), nil))
	sum := a.Add(a, b)
	digits := sum.String()
	neg := sum.Sign() < 0
	digits = strings.TrimPrefix(digits, "-")
	return fromDigits(neg, digits, len(digits)+scale)
}

// Neg returns -n.
func (n Number) Neg() Number {
	if n.digits != "" {
		n.neg = !n.neg
	}
	return n
}

// Sub returns n - m exactly, or an error if the result is outside DynamoDB's limits.
func (n Number) Sub(m Number) (Number, error) { return n.Add(m.Neg()) }

// keyBytes encodes the number so that comparing encodings byte by byte orders them as
// numbers. Zero sorts between the negatives and the positives. Positives store a biased
// exponent, then the digits. Negatives invert both, and end with 0xff so that a shorter
// run of digits, which is closer to zero, sorts after a longer one.
func (n Number) keyBytes() []byte {
	switch n.sign() {
	case 0:
		return []byte{0x80}
	case 1:
		out := []byte{0xc0, byte(n.exp - minExp)} // 0 to 255.
		for i := range len(n.digits) {
			out = append(out, n.digits[i]-'0'+1)
		}
		return out
	}
	out := []byte{0x40, byte(maxExp - n.exp)} // 0 to 255.
	for i := range len(n.digits) {
		out = append(out, byte(10-(n.digits[i]-'0')))
	}
	return append(out, 0xff)
}

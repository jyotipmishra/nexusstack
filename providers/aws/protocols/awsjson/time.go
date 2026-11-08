package awsjson

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"time"
)

// Time is a timestamp. The JSON protocols send it as seconds since the Unix epoch, with up
// to millisecond precision, such as 1767323045.123.
type Time struct{ time.Time }

// MarshalJSON writes whole seconds as an integer and anything finer with three decimals.
func (t Time) MarshalJSON() ([]byte, error) {
	ms := t.UnixMilli()
	if ms%1000 == 0 {
		return strconv.AppendInt(nil, ms/1000, 10), nil
	}
	return strconv.AppendFloat(nil, float64(ms)/1000, 'f', 3, 64), nil
}

// UnmarshalJSON reads epoch seconds, rounding to the millisecond. A null leaves t unchanged,
// as encoding/json expects.
func (t *Time) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		return nil
	}
	seconds, err := strconv.ParseFloat(string(b), 64)
	if err != nil || math.IsInf(seconds*1000, 0) {
		return errors.New("a timestamp must be a number of seconds since 1970")
	}
	t.Time = time.UnixMilli(int64(math.Round(seconds * 1000))).UTC()
	return nil
}

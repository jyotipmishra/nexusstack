package awserr

import (
	"strings"
	"testing"
)

func TestConstructors(t *testing.T) {
	for _, tc := range []struct {
		err  *Error
		text string
		code int
	}{
		{NotImplemented("SQS", "AddPermission"), "SQS AddPermission isn't implemented", 501},
		{Unsupported("FIFO queues"), "FIFO queues isn't implemented", 501},
		{MissingParameter("X"), "parameter X", 400},
		{InvalidParameter("bad value"), "bad value", 400},
	} {
		if tc.err.Status != tc.code || !strings.Contains(tc.err.Error(), tc.text) {
			t.Errorf("%+v, want %d and %q", tc.err, tc.code, tc.text)
		}
	}
}

func TestCode(t *testing.T) {
	for _, tc := range []struct {
		err  Error
		want string
	}{
		{Error{Type: "com.amazonaws.sts#ExpiredTokenException", QueryCode: "ExpiredTokenException"}, "ExpiredTokenException"},
		{Error{Type: "com.amazonaws.sts#Other"}, "Other"},
		{Error{Type: "MissingParameter"}, "MissingParameter"},
	} {
		if got := tc.err.Code(); got != tc.want {
			t.Errorf("Code() = %q, want %q", got, tc.want)
		}
	}
}

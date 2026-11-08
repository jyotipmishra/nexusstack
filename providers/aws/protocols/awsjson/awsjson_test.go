package awsjson

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type input struct {
	Name string
}

func (i *input) Validate() error {
	if i.Name == "" {
		return MissingParameter("Name")
	}
	return nil
}

type output struct{ Greeting string }

func hello(_ context.Context, in *input) (*output, error) {
	if in.Name == "fail" {
		return nil, &Error{Type: "Nope", Status: 400, Message: "no"}
	}
	return &output{Greeting: "hi " + in.Name}, nil
}

var ops = map[string]Operation{"Hello": Op(hello)}

func call(t *testing.T, method, target, body string) (*httptest.ResponseRecorder, map[string]string) {
	t.Helper()
	r := httptest.NewRequest(method, "/", strings.NewReader(body))
	r.Header.Set("X-Amz-Target", target)
	w := httptest.NewRecorder()
	Serve(w, r, "Svc", ops)
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("response isn't JSON: %s", w.Body)
	}
	return w, got
}

func TestServeSuccess(t *testing.T) {
	w, got := call(t, "POST", "Svc.Hello", `{"Name":"sam"}`)
	if w.Code != 200 || got["Greeting"] != "hi sam" {
		t.Fatalf("%d %v", w.Code, got)
	}
	if ct := w.Header().Get("Content-Type"); ct != contentType {
		t.Fatalf("Content-Type = %q", ct)
	}
}

func TestServeErrors(t *testing.T) {
	for _, tc := range []struct {
		name, method, target, body, wantType string
		wantStatus                           int
	}{
		{"wrong method", "GET", "Svc.Hello", "", "InvalidAction", 400},
		{"wrong prefix", "POST", "Other.Hello", "", "UnknownOperationException", 400},
		{"no target", "POST", "", "", "UnknownOperationException", 400},
		{"unknown operation", "POST", "Svc.Nope", "", "UnknownOperationException", 400},
		{"malformed body", "POST", "Svc.Hello", "{", "SerializationException", 400},
		{"empty body fails validation", "POST", "Svc.Hello", "", "MissingParameter", 400},
		{"handler error", "POST", "Svc.Hello", `{"Name":"fail"}`, "Nope", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, got := call(t, tc.method, tc.target, tc.body)
			if w.Code != tc.wantStatus || got["__type"] != tc.wantType {
				t.Fatalf("%d %v", w.Code, got)
			}
		})
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("too big") }

func TestServeReportsUnreadableBody(t *testing.T) {
	r := httptest.NewRequest("POST", "/", failingReader{})
	r.Header.Set("X-Amz-Target", "Svc.Hello")
	w := httptest.NewRecorder()
	Serve(w, r, "Svc", ops)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestWriteErrorHidesInternalDetails(t *testing.T) {
	w := httptest.NewRecorder()
	WriteError(w, errors.New("secret path /var/lib/nexus"))
	if w.Code != 500 || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestWriteErrorQueryCode(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{{400, "Code;Sender"}, {500, "Code;Receiver"}} {
		w := httptest.NewRecorder()
		WriteError(w, &Error{Type: "T", QueryCode: "Code", Status: tc.status})
		if got := w.Header().Get("x-amzn-query-error"); got != tc.want {
			t.Fatalf("header = %q, want %q", got, tc.want)
		}
	}
	w := httptest.NewRecorder()
	WriteError(w, &Error{Type: "T", Status: 400})
	if got := w.Header().Get("x-amzn-query-error"); got != "" {
		t.Fatalf("header = %q, want none", got)
	}
}

func TestWriteErrorSendsTheShapesOtherMembers(t *testing.T) {
	w := httptest.NewRecorder()
	// A field can't replace the type or message.
	WriteError(w, &Error{Type: "T", Status: 400, Message: "m", Fields: map[string]any{"Reasons": []string{"a"}, "message": "x", "__type": "y"}})
	if got := w.Body.String(); got != `{"Reasons":["a"],"__type":"T","message":"m"}` {
		t.Fatalf("body = %s", got)
	}
}

func TestErrorConstructors(t *testing.T) {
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

func FuzzServe(f *testing.F) {
	f.Add("Svc.Hello", `{"Name":"sam"}`)
	f.Add("Svc.Hello", `{`)
	f.Add("", "")
	f.Fuzz(func(t *testing.T, target, body string) {
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		r.Header["X-Amz-Target"] = []string{target}
		w := httptest.NewRecorder()
		Serve(w, r, "Svc", ops)
		if !json.Valid(w.Body.Bytes()) {
			t.Fatalf("response isn't valid JSON: %q", w.Body)
		}
		if w.Code >= 500 {
			t.Fatalf("server error %d for %q %q", w.Code, target, body)
		}
	})
}

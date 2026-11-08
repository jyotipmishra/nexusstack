// Package awsjson implements the AWS JSON 1.0 protocol: POST to /, with the operation
// named in the X-Amz-Target header and a JSON body.
package awsjson

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
)

const contentType = "application/x-amz-json-1.0"

// Error and its constructors live in awserr, so every protocol shares them.
type Error = awserr.Error

// Shared error constructors.
var (
	NotImplemented   = awserr.NotImplemented
	Unsupported      = awserr.Unsupported
	MissingParameter = awserr.MissingParameter
	InvalidParameter = awserr.InvalidParameter
)

// Operation decodes a request body, runs it and returns the output.
type Operation func(ctx context.Context, body []byte) (any, error)

// Op adapts a typed handler into an Operation, decoding and validating its input.
func Op[T any, PT interface {
	*T
	Validate() error
}, O any](fn func(context.Context, PT) (O, error)) Operation {
	return func(ctx context.Context, body []byte) (any, error) {
		in := PT(new(T))
		if err := Decode(body, in); err != nil {
			return nil, err
		}
		if err := in.Validate(); err != nil {
			return nil, err
		}
		out, err := fn(ctx, in)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
}

// Decode parses a request body. An empty body is treated as an empty object.
func Decode(body []byte, into any) error {
	if len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, into); err != nil {
		return &Error{Type: "SerializationException", Status: http.StatusBadRequest, Message: "The request body isn't valid: " + err.Error()}
	}
	return nil
}

// Serve runs the operation named by the request's X-Amz-Target header.
func Serve(w http.ResponseWriter, r *http.Request, targetPrefix string, ops map[string]Operation) {
	if r.Method != http.MethodPost {
		WriteError(w, &Error{Type: "InvalidAction", Status: http.StatusBadRequest, Message: "Requests must use POST"})
		return
	}
	name, ok := strings.CutPrefix(r.Header.Get("X-Amz-Target"), targetPrefix+".")
	op := ops[name]
	if !ok || op == nil {
		WriteError(w, &Error{Type: "UnknownOperationException", Status: http.StatusBadRequest, Message: "Unknown operation " + r.Header.Get("X-Amz-Target")})
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		WriteError(w, &Error{Type: "RequestEntityTooLarge", Status: http.StatusRequestEntityTooLarge, Message: "The request body couldn't be read: " + err.Error()})
		return
	}
	out, err := op(r.Context(), body)
	if err != nil {
		WriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// WriteError writes err as an AWS JSON error response. Errors that aren't an *Error
// are internal, so their details aren't exposed to the client.
func WriteError(w http.ResponseWriter, err error) {
	var e *Error
	if !errors.As(err, &e) {
		e = &Error{Type: "InternalFailure", Status: http.StatusInternalServerError, Message: "NexusStack hit an internal error. Check its logs."}
	}
	if e.QueryCode != "" {
		fault := "Sender"
		if e.Status >= http.StatusInternalServerError {
			fault = "Receiver"
		}
		w.Header().Set("x-amzn-query-error", e.QueryCode+";"+fault)
	}
	body := map[string]any{}
	for k, v := range e.Fields {
		body[k] = v
	}
	body["__type"], body["message"] = e.Type, e.Message
	writeJSON(w, e.Status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v) // Generated types contain only JSON-safe kinds.
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(b) // A failed write means the client has gone away.
}

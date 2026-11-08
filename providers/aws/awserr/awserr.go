// Package awserr defines errors in the shape AWS clients expect, shared by every protocol.
package awserr

import (
	"fmt"
	"net/http"
	"strings"
)

// Error is an error in the shape AWS clients expect.
type Error struct {
	Type      string // Full shape ID, such as com.amazonaws.sqs#QueueDoesNotExist.
	QueryCode string // Legacy code some clients map errors from. May be empty.
	Status    int
	Message   string
	// Fields are the error shape's other members, such as a cancelled transaction's
	// CancellationReasons. JSON protocols send them beside the message.
	Fields map[string]any
	// Headers are response headers the error carries, such as the region S3 names when a
	// bucket is addressed through the wrong one. Only REST protocols send them.
	Headers map[string]string
}

func (e *Error) Error() string { return e.Type + ": " + e.Message }

// NotImplemented is returned for operations NexusStack doesn't support. It never
// silently succeeds, because a fake success makes tests pass that fail on real AWS.
func NotImplemented(service, operation string) *Error {
	return &Error{
		Type:    "com.nexusstack#NotImplemented",
		Status:  http.StatusNotImplemented,
		Message: fmt.Sprintf("%s %s isn't implemented in NexusStack yet", service, operation),
	}
}

// Unsupported is returned for a parameter NexusStack can't honor yet.
func Unsupported(what string) *Error {
	return &Error{
		Type:    "com.nexusstack#NotImplemented",
		Status:  http.StatusNotImplemented,
		Message: what + " isn't implemented in NexusStack yet",
	}
}

// MissingParameter is returned when a required member is absent.
func MissingParameter(name string) *Error {
	return &Error{Type: "MissingParameter", Status: http.StatusBadRequest, Message: "The request must contain the parameter " + name}
}

// InvalidParameter is returned when a member has an unacceptable value.
func InvalidParameter(message string) *Error {
	return &Error{Type: "InvalidParameterValue", Status: http.StatusBadRequest, Message: message}
}

// Code returns the short code query-protocol clients expect: the legacy code if the model
// gives one, otherwise the shape name without its namespace.
func (e *Error) Code() string {
	if e.QueryCode != "" {
		return e.QueryCode
	}
	_, name, found := strings.Cut(e.Type, "#")
	if !found {
		return e.Type
	}
	return name
}

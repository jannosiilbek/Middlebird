package api

import (
	"errors"
	"fmt"
	"net/http"
)

// Kind classifies an error for clients: the HTTP API maps it to a status
// code and names it in the error body. MCP clients see only the message.
type Kind string

// Error kinds.
const (
	// KindInvalid: the input is wrong; the caller must change it.
	KindInvalid Kind = "invalid_argument"
	// KindNotFound: an ID or name in the input matches nothing.
	KindNotFound Kind = "not_found"
	// KindUnauthenticated: no valid token was presented.
	KindUnauthenticated Kind = "unauthenticated"
	// KindDenied: the caller's token lacks the scope.
	KindDenied Kind = "permission_denied"
	// KindConflict: the request clashes with the current state.
	KindConflict Kind = "conflict"
	// KindPrecondition: the user must act first (log in, grant access).
	KindPrecondition Kind = "failed_precondition"
	// KindUnavailable: a connector or outside service is not reachable
	// right now; retrying later may work.
	KindUnavailable Kind = "unavailable"
	// KindInternal: anything else.
	KindInternal Kind = "internal"
)

// Status is the HTTP status code of k.
func (k Kind) Status() int {
	switch k {
	case KindInvalid:
		return http.StatusBadRequest
	case KindNotFound:
		return http.StatusNotFound
	case KindUnauthenticated:
		return http.StatusUnauthorized
	case KindDenied:
		return http.StatusForbidden
	case KindConflict:
		return http.StatusConflict
	case KindPrecondition:
		return http.StatusPreconditionFailed
	case KindUnavailable:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// Error is an error with a Kind. Its message is what every client sees.
type Error struct {
	Kind Kind
	Err  error
}

func (e *Error) Error() string { return e.Err.Error() }

// Unwrap returns the underlying error.
func (e *Error) Unwrap() error { return e.Err }

// KindOf is the kind of err: that of the outermost *Error in its chain,
// else KindInternal.
func KindOf(err error) Kind {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Kind
	}
	return KindInternal
}

// Classify marks err as being of kind k; nil stays nil.
func Classify(k Kind, err error) error {
	if err == nil {
		return nil
	}
	return &Error{Kind: k, Err: err}
}

func newf(k Kind, format string, a ...any) error {
	return &Error{Kind: k, Err: fmt.Errorf(format, a...)}
}

// Invalid is a KindInvalid error, formatted as fmt.Errorf does.
func Invalid(format string, a ...any) error { return newf(KindInvalid, format, a...) }

// NotFound is a KindNotFound error, formatted as fmt.Errorf does.
func NotFound(format string, a ...any) error { return newf(KindNotFound, format, a...) }

// Conflict is a KindConflict error, formatted as fmt.Errorf does.
func Conflict(format string, a ...any) error { return newf(KindConflict, format, a...) }

// Precondition is a KindPrecondition error, formatted as fmt.Errorf does.
func Precondition(format string, a ...any) error { return newf(KindPrecondition, format, a...) }

// Unavailable is a KindUnavailable error, formatted as fmt.Errorf does.
func Unavailable(format string, a ...any) error { return newf(KindUnavailable, format, a...) }

// PermissionDenied is a KindDenied error, formatted as fmt.Errorf does.
func PermissionDenied(format string, a ...any) error { return newf(KindDenied, format, a...) }

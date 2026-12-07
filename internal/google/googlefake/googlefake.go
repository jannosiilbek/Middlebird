// Package googlefake is what Middlebird's fake Google APIs share (the Fake of
// connectors gmail, gtasks, gcal and gcontacts): one fault hook asked
// before every call, one write hook told after every write, and the errors
// Google answers with, so a fault drives the same error handling as the
// live API (see google.RateLimited, IsAuthError, IsScopeError, IsNotFound,
// Retryable).
package googlefake

import (
	"fmt"
	"net/http"
	"slices"

	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
)

// Hooks are the hooks of a fake Google API. Set them before the fake is
// used; they are not changed afterwards.
type Hooks struct {
	// Fault, if set, is asked before every call of the API (op is the
	// method's name, e.g. History, Insert) and fails it with the error it
	// returns.
	Fault func(op string) error
	// OnWrite, if set, is told about every write Middlebird makes, after it is
	// made and with the fake unlocked.
	OnWrite func(Write)
}

// Check is the error the call op fails with, if any (see Fault).
func (h *Hooks) Check(op string) error {
	if h.Fault == nil {
		return nil
	}
	return h.Fault(op)
}

// Wrote tells OnWrite about w.
func (h *Hooks) Wrote(w Write) {
	if h.OnWrite != nil {
		h.OnWrite(w)
	}
}

// Write is a change Middlebird made through a fake Google API.
type Write struct {
	// Kind is create, update, complete or delete for a task or an event;
	// send or label for mail.
	Kind string
	// ID is the item's ID: the task, the event, the message sent.
	ID string
	// Title is a task's or an event's title.
	Title string
	// Thread is a mail's thread.
	Thread string
	// To, Subject and Text are a sent mail's.
	To, Subject, Text string
	// Add and Remove are a label change's labels.
	Add, Remove []string
}

// The kinds of Write.
const (
	WriteCreate   = "create"
	WriteUpdate   = "update"
	WriteComplete = "complete"
	WriteDelete   = "delete"
	WriteSend     = "send"
	WriteLabel    = "label"
)

// The kinds of error a fault fails a call with (see Error).
const (
	// Unreachable is an error that is not Google's: the connection
	// failed. It is not retried.
	Unreachable = "unreachable"
	// Unavailable is a server error (503), which calls retry with
	// backoff.
	Unavailable = "unavailable"
	// RateLimited is Google throttling the user (429 with Retry-After).
	RateLimited = "rate_limited"
	// AuthRevoked is a refresh token Google no longer accepts
	// (invalid_grant): the account needs a new login.
	AuthRevoked = "auth_revoked"
	// ScopeMissing is a login without the API's scope (403).
	ScopeMissing = "scope_missing"
	// NotFound is a 404, e.g. Gmail's history that expired.
	NotFound = "not_found"
)

// Kinds are the kinds of error, Unreachable first (the default).
var Kinds = []string{Unreachable, Unavailable, RateLimited, AuthRevoked, ScopeMissing, NotFound}

// RetryAfter is the wait a RateLimited error asks for, in seconds.
const RetryAfter = 30

// Error is the error of kind (one of Kinds) with message, as Google's
// client returns it.
func Error(kind, message string) error {
	switch kind {
	case Unavailable:
		return &googleapi.Error{Code: http.StatusServiceUnavailable, Message: message, Errors: []googleapi.ErrorItem{{Reason: "backendError", Message: message}}}
	case RateLimited:
		h := http.Header{}
		h.Set("Retry-After", fmt.Sprint(RetryAfter))
		return &googleapi.Error{Code: http.StatusTooManyRequests, Message: message, Header: h, Errors: []googleapi.ErrorItem{{Reason: "rateLimitExceeded", Message: message}}}
	case AuthRevoked:
		return &oauth2.RetrieveError{ErrorCode: "invalid_grant", ErrorDescription: message}
	case ScopeMissing:
		return &googleapi.Error{Code: http.StatusForbidden, Message: "Request had insufficient authentication scopes. " + message, Errors: []googleapi.ErrorItem{{Reason: "insufficientPermissions", Message: message}}}
	case NotFound:
		return &googleapi.Error{Code: http.StatusNotFound, Message: message, Errors: []googleapi.ErrorItem{{Reason: "notFound", Message: message}}}
	}
	return fmt.Errorf("%s: connection refused", message)
}

// ErrNotFound is the 404 a fake answers for an item it does not have.
var ErrNotFound = &googleapi.Error{Code: http.StatusNotFound, Message: "Not Found", Errors: []googleapi.ErrorItem{{Reason: "notFound"}}}

// Ops are the methods of each fake Google API by source, as faults name
// them: sync (the calls that read), send and update (the calls that
// write).
var Ops = map[string]map[string]string{
	"gmail": {
		"Profile": "sync", "Labels": "sync", "ListMessages": "sync", "GetMessage": "sync", "Attachment": "sync", "History": "sync",
		"ListThreads": "sync", "GetThread": "sync", "ListDrafts": "sync", "SendAs": "sync",
		"Send": "send", "SendDraft": "send",
		"CreateDraft": "update", "UpdateDraft": "update", "DeleteDraft": "update", "ModifyMessage": "update", "ModifyThread": "update", "CreateLabel": "update",
	},
	"gtasks":    {"Lists": "sync", "Tasks": "sync", "Insert": "update", "Patch": "update", "Move": "update", "Delete": "update"},
	"gcal":      {"Calendars": "sync", "Events": "sync", "Get": "sync", "Insert": "update", "Patch": "update", "Move": "update", "Delete": "update"},
	"gcontacts": {"Contacts": "sync", "OtherContacts": "sync"},
}

// Op is what a fault calls method op of source's API: sync, send or
// update. It panics on a method Ops does not list, so a fake's new method
// cannot escape faults unnoticed.
func Op(source, method string) string {
	op, ok := Ops[source][method]
	if !ok {
		panic(fmt.Sprintf("googlefake: %s has no method %q in Ops", source, method))
	}
	return op
}

// OpsOf lists the fault ops source's API has (sync, send, update).
func OpsOf(source string) []string {
	var out []string
	for _, op := range Ops[source] {
		if !slices.Contains(out, op) {
			out = append(out, op)
		}
	}
	slices.Sort(out)
	return out
}

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/jannosiilbek/Middlebird/internal/audit"
)

// Transports, as recorded in the audit log.
const (
	TransportMCP  = "mcp"
	TransportHTTP = "http"
)

// ErrOutput marks a handler result that does not match the operation's
// output schema: a bug in Middlebird, not in the call.
var ErrOutput = errors.New("invalid operation output")

// Invoker calls operations for every transport: it checks the caller's
// scopes, validates the input against the operation's schema (applying
// defaults), runs the handler, validates the output and writes one audit
// entry per call.
type Invoker struct {
	// Audit receives one entry per call. Optional.
	Audit  *audit.Logger
	Logger *slog.Logger
}

// Call is one call of an operation.
type Call struct {
	Op *Operation
	// Owner is the ID of the connector that declares Op.
	Owner  string
	Caller Caller
	// Args is the input as a JSON object; empty means {}.
	Args json.RawMessage
	// Transport is TransportMCP, TransportHTTP or TransportAgent; Method
	// is what the transport called ("tools/call", the HTTP route, or
	// "call" in-process).
	Transport, Method string
}

// Invoke runs c and returns the operation's output as JSON, its text
// rendering (may be empty) and an error whose Kind says what went wrong.
func (iv *Invoker) Invoke(ctx context.Context, c Call) (out json.RawMessage, text string, err error) {
	e := audit.Entry{Client: c.Caller.Name, Connector: c.Owner, Transport: c.Transport, Method: c.Method, Tool: c.Op.Name, Args: c.Args, Run: RunOf(ctx)}
	start := time.Now()
	if !c.Op.Allows(c.Caller) {
		err := &Error{Kind: KindDenied, Err: errors.New(Denied(c.Caller, "tool", c.Op.Name, c.Op.Scope, c.Op.AnyOf))}
		iv.Record(e, start, audit.OutcomeDenied, err.Error())
		return nil, "", err
	}
	out, text, err = c.Op.invoke(WithCaller(ctx, c.Caller), c.Args)
	if err != nil {
		iv.Record(e, start, audit.OutcomeError, err.Error())
		return nil, "", err
	}
	iv.Record(e, start, audit.OutcomeOK, "")
	return out, text, nil
}

// invoke validates args, calls the handler and validates its output.
func (o *Operation) invoke(ctx context.Context, args json.RawMessage) (json.RawMessage, string, error) {
	args, err := applySchema(args, o.in, false)
	if err != nil {
		return nil, "", Invalid("validating \"arguments\": %v", err)
	}
	res, text, err := o.call(ctx, args)
	if err != nil {
		return nil, "", err
	}
	b, err := json.Marshal(res)
	if err != nil {
		return nil, "", fmt.Errorf("%w: marshaling output: %w", ErrOutput, err)
	}
	if o.IsFile() {
		return b, text, nil // a File is valid by its type; skip re-reading up to 50 MB of base64
	}
	if b, err = applySchema(b, o.out, true); err != nil {
		return nil, "", fmt.Errorf("%w: validating tool output: %w", ErrOutput, err)
	}
	return b, text, nil
}

// Record writes one audit entry that started at start.
func (iv *Invoker) Record(e audit.Entry, start time.Time, outcome, msg string) {
	e.Time, e.Outcome, e.DurationMS = start, outcome, time.Since(start).Milliseconds()
	e.Error = msg
	if err := iv.Audit.Log(e); err != nil && iv.Logger != nil {
		iv.Logger.Error("audit write failed", "err", err)
	}
}

// Denied is the permission error message for an item (kind "tool" or
// "resource", named name) that needs scope or any of anyOf.
func Denied(c Caller, kind, name, scope string, anyOf []string) string {
	msg := fmt.Sprintf("permission denied: token %q lacks scope %q required by %s %q", c.Name, scope, kind, name)
	if len(anyOf) > 0 {
		msg += " (or any of " + strings.Join(anyOf, ", ") + ")"
	}
	return msg
}

// applySchema validates data against resolved after applying the schema's
// defaults, and returns the JSON with the defaults. Input must be a JSON
// object (empty means {}); output may be any JSON value. It does what the
// MCP SDK does for typed tools, so validation reads the same on every
// transport.
func applySchema(data json.RawMessage, resolved *jsonschema.Resolved, forOutput bool) (json.RawMessage, error) {
	var v any
	if !forOutput {
		m := map[string]any{}
		if len(data) > 0 {
			if err := json.Unmarshal(data, &m); err != nil {
				return nil, fmt.Errorf("unmarshaling arguments: %w", err)
			}
		}
		v = m
	} else if len(data) > 0 {
		if err := json.Unmarshal(data, &v); err != nil {
			return nil, fmt.Errorf("unmarshaling output: %w", err)
		}
	}
	defaults := false
	if _, ok := v.(map[string]any); ok {
		if err := resolved.ApplyDefaults(&v); err != nil {
			return nil, fmt.Errorf("applying schema defaults:\n%w", err)
		}
		defaults = true
	}
	if err := resolved.Validate(&v); err != nil {
		return nil, err
	}
	if !defaults {
		return data, nil
	}
	return json.Marshal(v)
}

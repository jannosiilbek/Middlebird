package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/config"
)

// The REST API serves every operation at its route under /v1, and the
// OpenAPI document of the operations the caller may use at
// /v1/openapi.json. Path wildcards fill input fields of the same name; GET
// and DELETE take the other fields from the query string (arrays as
// repeated parameters), POST and PATCH from a JSON object body. A call
// answers 200 with the operation's output, the same JSON an MCP client gets
// as structuredContent, or an error status with ErrorBody.

// maxBody is the largest request body accepted. Inputs are small: files
// are passed by path.
const maxBody = 1 << 20

// ErrorBody is the JSON body of every REST API error.
type ErrorBody struct {
	Error ErrorInfo `json:"error" jsonschema:"What went wrong."`
}

// ErrorInfo describes a REST API error.
type ErrorInfo struct {
	Code    api.Kind `json:"code" jsonschema:"The kind of error: invalid_argument, not_found, permission_denied, conflict, failed_precondition, unavailable or internal."`
	Message string   `json:"message" jsonschema:"What went wrong and what to do about it, as MCP clients read it."`
}

// restHandler serves /v1. authenticate wraps handlers in bearer-token
// authentication; CORS preflight requests are answered before it, as
// browsers send them without credentials.
func (g *Gateway) restHandler(authenticate func(http.Handler) http.Handler) http.Handler {
	mux := http.NewServeMux()
	for _, r := range g.ops {
		mux.Handle(r.op.Route, g.operationHandler(r))
	}
	mux.HandleFunc("GET /v1/openapi.json", func(w http.ResponseWriter, req *http.Request) {
		writeJSON(w, http.StatusOK, g.OpenAPI(g.caller(sdkauth.TokenInfoFromContext(req.Context()))))
	})
	mux.HandleFunc("GET /v1/events", g.eventsHandler)
	mux.HandleFunc("POST /v1/file-grant", g.grantHandler)
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, req *http.Request) {
		writeError(w, &api.Error{Kind: api.KindNotFound, Err: fmt.Errorf("no operation at %s %s; see /v1/openapi.json", req.Method, req.URL.Path)})
	})
	protected := authenticate(mux)
	// What an app needs before it has a token (see apps.go).
	public := http.NewServeMux()
	public.HandleFunc("GET /v1/hello", g.helloHandler)
	public.HandleFunc("POST /v1/pair", g.pairHandler)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		jw := &jsonErrors{ResponseWriter: w}
		defer jw.finish()
		w = jw
		if !g.hostAllowed(req) {
			writeError(w, &api.Error{Kind: api.KindDenied, Err: fmt.Errorf("invalid Host header %q; add the name to public_url in config.yaml", req.Host)})
			return
		}
		if !g.cors(w, req) {
			return
		}
		if h, pattern := public.Handler(req); pattern != "" {
			h.ServeHTTP(w, req)
			return
		}
		protected.ServeHTTP(w, req)
	})
}

// operationHandler serves one operation.
func (g *Gateway) operationHandler(r route) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		args, err := bindArgs(r.op, req)
		if err != nil {
			writeError(w, err)
			return
		}
		out, _, err := g.invoker.Invoke(req.Context(), api.Call{
			Op: r.op, Owner: r.owner, Caller: g.caller(sdkauth.TokenInfoFromContext(req.Context())), Args: args,
			Transport: api.TransportHTTP, Method: r.op.Route,
		})
		if err != nil {
			writeError(w, err)
			return
		}
		if r.op.IsFile() {
			writeFile(w, out)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(append(out, '\n'))
	})
}

// writeFile serves an operation's File output as the file itself. Files
// are named and never sniffed, so a document cannot pass as a page.
func writeFile(w http.ResponseWriter, out json.RawMessage) {
	f, err := api.FileOf(out)
	if err != nil {
		writeError(w, fmt.Errorf("%w: %w", api.ErrOutput, err))
		return
	}
	h := w.Header()
	h.Set("Content-Type", f.MIMEType)
	h.Set("Content-Length", strconv.Itoa(len(f.Data)))
	h.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": f.Name}))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(f.Data)
}

// bindArgs builds an operation's input object from the request: path
// wildcards, then the query string (GET, DELETE) or the JSON body (POST,
// PATCH). Values are converted to the types the input schema declares;
// the invoker then validates the object as it does for MCP.
func bindArgs(op *api.Operation, req *http.Request) (json.RawMessage, error) {
	props := op.Input.Properties
	args := map[string]any{}
	switch req.Method {
	case http.MethodPost, http.MethodPatch:
		body, err := io.ReadAll(http.MaxBytesReader(nil, req.Body, maxBody))
		if err != nil {
			return nil, api.Invalid("reading the request body: %v", err)
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &args); err != nil {
				return nil, api.Invalid("the request body must be a JSON object: %v", err)
			}
		}
		if len(req.URL.Query()) > 0 {
			return nil, api.Invalid("%s takes its input in the JSON body, not the query string", op.Route)
		}
	default:
		for name, vals := range req.URL.Query() {
			if props[name] == nil {
				// Left for input validation to reject, in its words.
				args[name] = strings.Join(vals, ",")
				continue
			}
			v, err := queryValue(props[name], name, vals)
			if err != nil {
				return nil, err
			}
			args[name] = v
		}
	}
	for _, name := range op.PathParams() {
		v, err := queryValue(props[name], name, []string{req.PathValue(name)})
		if err != nil {
			return nil, err
		}
		if prev, ok := args[name]; ok && fmt.Sprint(prev) != fmt.Sprint(v) {
			return nil, api.Invalid("%s is %q in the path but %v in the input", name, req.PathValue(name), prev)
		}
		args[name] = v
	}
	return json.Marshal(args)
}

// queryValue converts the string values of one parameter to the type its
// schema declares.
func queryValue(s *jsonschema.Schema, name string, vals []string) (any, error) {
	if typeOf(s) == "array" {
		out := make([]any, len(vals))
		for i, v := range vals {
			x, err := scalar(s.Items, name, v)
			if err != nil {
				return nil, err
			}
			out[i] = x
		}
		return out, nil
	}
	if len(vals) != 1 {
		return nil, api.Invalid("parameter %q is given %d times; it takes one value", name, len(vals))
	}
	return scalar(s, name, vals[0])
}

func scalar(s *jsonschema.Schema, name, v string) (any, error) {
	var (
		x   any = v
		err error
	)
	switch typeOf(s) {
	case "integer":
		x, err = strconv.ParseInt(v, 10, 64)
	case "number":
		x, err = strconv.ParseFloat(v, 64)
	case "boolean":
		x, err = strconv.ParseBool(v)
	case "string", "":
	default:
		return nil, api.Invalid("parameter %q cannot be given in the query string", name)
	}
	if err != nil {
		return nil, api.Invalid("parameter %q: %q is not a valid %s", name, v, typeOf(s))
	}
	return x, nil
}

// typeOf is a schema's JSON type, ignoring "null" (optional pointers).
func typeOf(s *jsonschema.Schema) string {
	if s == nil {
		return ""
	}
	if s.Type != "" {
		return s.Type
	}
	for _, t := range s.Types {
		if t != "null" {
			return t
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	kind := api.KindOf(err)
	if errors.Is(err, api.ErrOutput) {
		kind = api.KindInternal
	}
	writeJSON(w, kind.Status(), ErrorBody{Error: ErrorInfo{Code: kind, Message: err.Error()}})
}

// hostAllowed rejects requests that reach a loopback listener under a
// name that is neither loopback nor one of Options.Hosts: a web page using
// DNS rebinding to talk to Middlebird. It guards every route but /healthz.
func (g *Gateway) hostAllowed(req *http.Request) bool {
	local, ok := req.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok || local == nil || !config.IsLoopback(local.String()) || config.IsLoopback(req.Host) {
		return true
	}
	host := req.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return slices.ContainsFunc(g.opts.Hosts, func(x string) bool { return strings.EqualFold(x, host) })
}

// requireHost answers 403 to requests hostAllowed rejects. The REST API
// checks inline instead, to answer in its JSON error shape.
func (g *Gateway) requireHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !g.hostAllowed(req) {
			http.Error(w, fmt.Sprintf("invalid Host header %q; add the name to public_url in config.yaml", req.Host), http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, req)
	})
}

func (g *Gateway) cors(w http.ResponseWriter, req *http.Request) bool {
	origin := req.Header.Get("Origin")
	allowed := origin != "" && slices.Contains(g.opts.CORSOrigins, origin)
	if allowed {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Add("Vary", "Origin")
	}
	if req.Method != http.MethodOptions || req.Header.Get("Access-Control-Request-Method") == "" {
		return true
	}
	if !allowed {
		writeError(w, &api.Error{Kind: api.KindDenied, Err: fmt.Errorf("origin %q may not call the Middlebird API; add it to cors_origins in config.yaml", origin)})
		return false
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Last-Event-ID")
	h.Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
	return false
}

// jsonErrors turns plain-text error responses written below it (those of
// bearer authentication) into ErrorBody JSON, so every /v1 error has the
// same shape.
type jsonErrors struct {
	http.ResponseWriter
	status int // set while holding back a plain-text error
	body   bytes.Buffer
}

func (w *jsonErrors) WriteHeader(code int) {
	if code >= 400 && strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		w.status = code
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *jsonErrors) Write(b []byte) (int, error) {
	if w.status != 0 {
		return w.body.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

func (w *jsonErrors) finish() {
	if w.status == 0 {
		return
	}
	kind := api.KindInternal
	switch w.status {
	case http.StatusBadRequest:
		kind = api.KindInvalid
	case http.StatusUnauthorized:
		kind = api.KindUnauthenticated
	case http.StatusForbidden:
		kind = api.KindDenied
	case http.StatusNotFound:
		kind = api.KindNotFound
	}
	w.Header().Del("X-Content-Type-Options")
	w.Header().Set("Content-Type", "application/json")
	w.ResponseWriter.WriteHeader(w.status)
	_ = json.NewEncoder(w.ResponseWriter).Encode(ErrorBody{Error: ErrorInfo{Code: kind, Message: strings.TrimSpace(w.body.String())}})
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *jsonErrors) Unwrap() http.ResponseWriter { return w.ResponseWriter }

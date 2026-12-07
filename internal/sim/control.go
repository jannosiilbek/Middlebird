package sim

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ControlPrefix is where the simulation's control API is served, beside
// the gateway, only by `middlebird serve --sim`.
const ControlPrefix = "/sim/v1/"

// Access is what the control API hands out for the gateway itself.
type Access struct {
	// Token mints a bearer token with every scope.
	Token func(name string) (string, error)
}

// Handler serves the control API under ControlPrefix:
//
//	GET  token         a bearer token with every scope: {"token"}
//	POST inbound       deliver Inbound: Arrived
//	POST faults        add Fault; GET faults lists them; DELETE faults
//	                   removes them (?target= only that target's)
//	GET  clock         {"now"}
//	POST settle        {"advance": "90s"} or {"to": RFC 3339}: move time on
//	                   and wait until Middlebird is quiet (see Settle): {"now"}
//	POST llm           script Answer, or a list of them
//	GET  llm/calls     the model calls so far ([]Call)
//	GET  llm/unused    the scripted answers not used up ([]string)
//	GET  outbox        what Middlebird did on the networks ([]Effect)
//
// Errors are {"error": "…"} with status 400 (bad request) or 500.
func (s *Sim) Handler(a Access) http.Handler {
	mux := http.NewServeMux()
	p := ControlPrefix
	mux.HandleFunc("GET "+p+"token", func(w http.ResponseWriter, r *http.Request) {
		tok, err := a.Token(r.URL.Query().Get("name"))
		writeJSON(w, map[string]string{"token": tok}, err)
	})
	mux.HandleFunc("POST "+p+"inbound", func(w http.ResponseWriter, r *http.Request) {
		var in Inbound
		if !read(w, r, &in) {
			return
		}
		out, err := s.Receive(r.Context(), in)
		writeJSON(w, out, badRequest(err))
	})
	mux.HandleFunc("POST "+p+"faults", func(w http.ResponseWriter, r *http.Request) {
		var f Fault
		if !read(w, r, &f) {
			return
		}
		writeJSON(w, map[string]bool{"ok": true}, badRequest(s.AddFault(f)))
	})
	mux.HandleFunc("GET "+p+"faults", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, s.Faults(), nil)
	})
	mux.HandleFunc("DELETE "+p+"faults", func(w http.ResponseWriter, r *http.Request) {
		s.ClearFaults(r.URL.Query().Get("target"))
		writeJSON(w, map[string]bool{"ok": true}, nil)
	})
	mux.HandleFunc("GET "+p+"clock", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, s.now(), nil)
	})
	mux.HandleFunc("POST "+p+"settle", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Advance string    `json:"advance"`
			To      time.Time `json:"to"`
		}
		if !read(w, r, &in) {
			return
		}
		until := s.Clock.Now()
		switch {
		case in.Advance != "" && !in.To.IsZero():
			writeJSON(w, nil, badRequest(errors.New("give advance or to, not both")))
			return
		case in.Advance != "":
			d, err := time.ParseDuration(in.Advance)
			if err != nil || d < 0 {
				writeJSON(w, nil, badRequest(fmt.Errorf("advance %q: want a duration such as 90s or 5m", in.Advance)))
				return
			}
			until = until.Add(d)
		case !in.To.IsZero():
			if in.To.Before(until) {
				writeJSON(w, nil, badRequest(fmt.Errorf("to %s is before now (%s); time only moves on", in.To.Format(time.RFC3339), until.Format(time.RFC3339))))
				return
			}
			until = in.To
		}
		err := s.Settle(r.Context(), until)
		writeJSON(w, s.now(), err)
	})
	mux.HandleFunc("POST "+p+"llm", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSON(w, nil, badRequest(err))
			return
		}
		var as []Answer
		if err := strict(b, &as, &Answer{}); err != nil {
			writeJSON(w, nil, badRequest(err))
			return
		}
		writeJSON(w, map[string]int{"added": len(as)}, badRequest(s.Model.Add(as...)))
	})
	mux.HandleFunc("GET "+p+"llm/calls", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, s.Model.Calls(), nil)
	})
	mux.HandleFunc("GET "+p+"llm/unused", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, s.Model.Unused(), nil)
	})
	mux.HandleFunc("GET "+p+"outbox", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, s.Effects(), nil)
	})
	return mux
}

func (s *Sim) now() map[string]string {
	return map[string]string{"now": s.Clock.Now().UTC().Format(time.RFC3339)}
}

type requestError struct{ error }

func badRequest(err error) error {
	if err == nil {
		return nil
	}
	return requestError{err}
}

// strict decodes b, a JSON list or one object, into list, rejecting
// unknown fields; one is the object's type.
func strict[T any](b []byte, list *[]T, one *T) error {
	dec := func(v any) error {
		d := json.NewDecoder(bytes.NewReader(b))
		d.DisallowUnknownFields()
		return d.Decode(v)
	}
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '[' {
		return dec(list)
	}
	if err := dec(one); err != nil {
		return err
	}
	*list = []T{*one}
	return nil
}

func read(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, nil, badRequest(err))
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code := http.StatusInternalServerError
		if errors.As(err, new(requestError)) {
			code = http.StatusBadRequest
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}

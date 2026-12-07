package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/audit"
)

type greetIn struct {
	Name  string `json:"name" jsonschema:"Who to greet."`
	Times int    `json:"times,omitempty" jsonschema:"How often."`
}

type greetOut struct {
	Greeting string   `json:"greeting" jsonschema:"The greeting."`
	Tags     []string `json:"tags" jsonschema:"Tags."`
}

func greet(fail error) api.Operation {
	return api.New(api.Spec{
		Name: "demo_greet", Route: "GET /v1/demo/greetings/{name}", Title: "Greet",
		Description: "  Greets someone.\n", Effect: api.Read(false), Scope: "demo:read",
		Input: api.Schema[greetIn](api.Refine(api.Required("name"), api.Default("times", 2))),
	}, func(ctx context.Context, in greetIn) (greetOut, string, error) {
		if fail != nil {
			return greetOut{}, "", fail
		}
		if !api.CallerAllows(ctx, "demo:read") {
			return greetOut{}, "", errors.New("caller missing from context")
		}
		return greetOut{Greeting: strings.Repeat("hi "+in.Name+" ", in.Times), Tags: []string{}}, "said hi", nil
	})
}

func TestOperation(t *testing.T) {
	op := greet(nil)
	if op.Method() != "GET" || op.Path() != "/v1/demo/greetings/{name}" || fmt.Sprint(op.PathParams()) != "[name]" {
		t.Errorf("route parts = %s %s %v", op.Method(), op.Path(), op.PathParams())
	}
	if op.Description != "Greets someone." {
		t.Errorf("description = %q", op.Description)
	}
	if !op.Effect.ReadOnly || !op.Effect.Idempotent || op.Effect.Destructive || op.Effect.OpenWorld {
		t.Errorf("effect = %+v", op.Effect)
	}
	if op.Output.Properties["tags"].Type != "array" {
		t.Errorf("output tags schema = %+v; slices must not be nullable", op.Output.Properties["tags"])
	}
	other := op.WithAnyOf("demo:admin")
	if !other.Allows(api.Caller{Scopes: []string{"demo:admin"}}) || op.Allows(api.Caller{Scopes: []string{"demo:admin"}}) {
		t.Error("WithAnyOf must widen a copy, not the original")
	}
}

func TestInvoke(t *testing.T) {
	dir := t.TempDir()
	log, err := audit.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	iv := &api.Invoker{Audit: log}
	reader := api.Caller{Name: "ui", Scopes: []string{"demo:read"}}
	op := greet(nil)
	call := func(op api.Operation, c api.Caller, args string) (string, string, error) {
		out, text, err := iv.Invoke(context.Background(), api.Call{Op: &op, Owner: "demo", Caller: c, Args: json.RawMessage(args), Transport: api.TransportHTTP, Method: op.Route})
		return string(out), text, err
	}

	out, text, err := call(op, reader, `{"name":"Ann"}`)
	if err != nil || out != `{"greeting":"hi Ann hi Ann ","tags":[]}` || text != "said hi" {
		t.Errorf("call = %s %q %v; want the default times", out, text, err)
	}
	for _, c := range []struct {
		op     api.Operation
		caller api.Caller
		args   string
		kind   api.Kind
		msg    string
	}{
		{op, api.Caller{Name: "x", Scopes: []string{"other:read"}}, `{"name":"Ann"}`, api.KindDenied, `token "x" lacks scope "demo:read" required by tool "demo_greet"`},
		{op, reader, `{}`, api.KindInvalid, `validating "arguments"`},
		{op, reader, `{"name":"Ann","extra":1}`, api.KindInvalid, `additional properties`},
		{op, reader, `[1]`, api.KindInvalid, `validating "arguments"`},
		{greet(api.NotFound("no %s", "Ann")), reader, `{"name":"Ann"}`, api.KindNotFound, "no Ann"},
		{greet(fmt.Errorf("context: %w", api.Conflict("taken"))), reader, `{"name":"Ann"}`, api.KindConflict, "context: taken"},
		{greet(errors.New("boom")), reader, `{"name":"Ann"}`, api.KindInternal, "boom"},
	} {
		_, _, err := call(c.op, c.caller, c.args)
		if api.KindOf(err) != c.kind || err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("call %s as %v = %v (%s), want %s ~%q", c.args, c.caller.Scopes, err, api.KindOf(err), c.kind, c.msg)
		}
	}

	f, err := os.Open(filepath.Join(dir, audit.FileName))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var outcomes []string
	for sc := bufio.NewScanner(f); sc.Scan(); {
		var e audit.Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		if e.Tool != "demo_greet" || e.Transport != api.TransportHTTP || e.Connector != "demo" {
			t.Errorf("audit entry = %+v", e)
		}
		outcomes = append(outcomes, e.Outcome)
	}
	if want := "[ok denied error error error error error error]"; fmt.Sprint(outcomes) != want {
		t.Errorf("audit outcomes = %v, want %s", outcomes, want)
	}
}

func TestKinds(t *testing.T) {
	for k, status := range map[api.Kind]int{
		api.KindInvalid: 400, api.KindUnauthenticated: 401, api.KindDenied: 403, api.KindNotFound: 404,
		api.KindConflict: 409, api.KindPrecondition: 412, api.KindInternal: 500, api.KindUnavailable: 503,
	} {
		if k.Status() != status {
			t.Errorf("%s.Status() = %d, want %d", k, k.Status(), status)
		}
	}
	if api.Classify(api.KindInvalid, nil) != nil {
		t.Error("Classify(nil) must stay nil")
	}
	if api.KindOf(nil) != api.KindInternal || api.KindOf(api.Unavailable("down")) != api.KindUnavailable {
		t.Error("KindOf")
	}
}

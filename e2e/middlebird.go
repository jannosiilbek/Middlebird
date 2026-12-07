// Package e2e is Middlebird's end-to-end suite: user stories in Gherkin
// (features/*.feature) run against `middlebird serve --sim`, one fresh process
// and Middlebird home per scenario, driven only through its public surfaces
// (the REST API) and the simulation's control API
// (/sim/v1). See README.md.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jannosiilbek/Middlebird/internal/sim"
)

// middlebird is one running `middlebird serve --sim`.
type middlebird struct {
	dir   string // the scenario's artifacts: world, logs
	cmd   *exec.Cmd
	base  string // http://127.0.0.1:port
	token string
	http  *http.Client
	// exited is closed when the process ended, with its error in exitErr.
	exited  chan struct{}
	exitErr error

	opsOnce sync.Once
	ops     map[string]route
	opsErr  error
}

// route is where the REST API serves an operation.
type route struct {
	method, path string
	pathParams   []string
}

// startMiddlebird writes w to dir and starts the binary on it, with a fresh
// Middlebird home, and waits for its ready line.
func startMiddlebird(ctx context.Context, bin, dir string, w *sim.World) (*middlebird, error) {
	b, err := yaml.Marshal(w)
	if err != nil {
		return nil, err
	}
	world := filepath.Join(dir, "world.yaml")
	if err := os.WriteFile(world, b, 0o600); err != nil {
		return nil, err
	}
	home := filepath.Join(dir, "home")
	logf, err := os.Create(filepath.Join(dir, "middlebird.log")) // #nosec G304 -- the scenario's own directory
	if err != nil {
		return nil, err
	}
	// Not CommandContext: the process outlives the step that starts it;
	// the scenario's end stops it (see stop).
	cmd := exec.Command(bin, "serve", "--sim", world) //nolint:noctx,gosec // the binary the suite built
	cmd.Env = append(os.Environ(), "MIDDLEBIRD_HOME="+home)
	cmd.Stderr = logf
	cmd.SysProcAttr = dieWithParent()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	g := &middlebird{dir: dir, cmd: cmd, http: &http.Client{Timeout: 2 * time.Minute}, exited: make(chan struct{})}
	ready := make(chan string, 1)
	// Stdout goes to the log too, after the ready line is read from it.
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if addr, ok := strings.CutPrefix(sc.Text(), "middlebird ready mode=sim addr="); ok {
				ready <- addr
			}
			_, _ = fmt.Fprintln(logf, sc.Text())
		}
	}()
	go func() {
		g.exitErr = cmd.Wait()
		_ = logf.Close()
		close(g.exited)
	}()
	select {
	case addr := <-ready:
		g.base = "http://" + addr
	case <-g.exited:
		return nil, fmt.Errorf("middlebird exited before it was ready (%w); see %s", g.exitErr, logf.Name())
	case <-time.After(60 * time.Second):
		g.stop()
		return nil, fmt.Errorf("middlebird was not ready within a minute; see %s", logf.Name())
	case <-ctx.Done():
		g.stop()
		return nil, ctx.Err()
	}
	var tok struct {
		Token string `json:"token"`
	}
	if err := g.sim(ctx, http.MethodGet, "token", nil, &tok); err != nil {
		g.stop()
		return nil, err
	}
	g.token = tok.Token
	return g, nil
}

// stop ends the process and waits for it.
func (g *middlebird) stop() {
	if g == nil || g.cmd.Process == nil {
		return
	}
	_ = g.cmd.Process.Signal(os.Interrupt)
	select {
	case <-g.exited:
	case <-time.After(15 * time.Second):
		_ = g.cmd.Process.Kill()
		<-g.exited
	}
}

// log is what the process wrote so far.
func (g *middlebird) log() (string, error) {
	b, err := os.ReadFile(filepath.Join(g.dir, "middlebird.log"))
	return string(b), err
}

// apiError is an error answer of Middlebird's API.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message) }

// sim calls the simulation's control API.
func (g *middlebird) sim(ctx context.Context, method, path string, in, out any) error {
	return g.do(ctx, method, g.base+sim.ControlPrefix+path, in, out, false)
}

// op calls operation name over the REST API with args, as its OpenAPI
// document describes: path wildcards from args, the other args in the
// query string (GET, DELETE) or the JSON body.
func (g *middlebird) op(ctx context.Context, name string, args map[string]any, out any) error {
	g.opsOnce.Do(func() { g.ops, g.opsErr = g.loadOps(ctx) })
	if g.opsErr != nil {
		return g.opsErr
	}
	r, ok := g.ops[name]
	if !ok {
		return fmt.Errorf("no operation %s in the OpenAPI document", name)
	}
	rest := map[string]any{}
	for k, v := range args {
		rest[k] = v
	}
	path := r.path
	for _, p := range r.pathParams {
		v, ok := rest[p]
		if !ok {
			return fmt.Errorf("%s needs %s", name, p)
		}
		path = strings.Replace(path, "{"+p+"}", url.PathEscape(fmt.Sprint(v)), 1)
		delete(rest, p)
	}
	u := g.base + path
	var body any
	if r.method == http.MethodGet || r.method == http.MethodDelete {
		q := url.Values{}
		for k, v := range rest {
			if list, ok := v.([]any); ok {
				for _, x := range list {
					q.Add(k, fmt.Sprint(x))
				}
				continue
			}
			if list, ok := v.([]string); ok {
				for _, x := range list {
					q.Add(k, x)
				}
				continue
			}
			q.Set(k, fmt.Sprint(v))
		}
		if len(q) > 0 {
			u += "?" + q.Encode()
		}
	} else {
		body = rest
	}
	return g.do(ctx, r.method, u, body, out, true)
}

func (g *middlebird) loadOps(ctx context.Context) (map[string]route, error) {
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
		} `json:"paths"`
	}
	if err := g.do(ctx, http.MethodGet, g.base+"/v1/openapi.json", nil, &doc, true); err != nil {
		return nil, err
	}
	params := regexp.MustCompile(`\{([^}]+)\}`)
	out := map[string]route{}
	for path, ms := range doc.Paths {
		for m, o := range ms {
			r := route{method: strings.ToUpper(m), path: path}
			for _, p := range params.FindAllStringSubmatch(path, -1) {
				r.pathParams = append(r.pathParams, p[1])
			}
			out[o.OperationID] = r
		}
	}
	return out, nil
}

func (g *middlebird) do(ctx context.Context, method, u string, in, out any, auth bool) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		e := &apiError{Status: resp.StatusCode}
		var gw struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		var ctl struct {
			Error string `json:"error"`
		}
		switch {
		case json.Unmarshal(b, &gw) == nil && gw.Error.Message != "":
			e.Code, e.Message = gw.Error.Code, gw.Error.Message
		case json.Unmarshal(b, &ctl) == nil && ctl.Error != "":
			e.Message = ctl.Error
		default:
			e.Message = strings.TrimSpace(string(b))
		}
		return fmt.Errorf("%s %s: %w", method, u, e)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// asAPIError returns err's API error, if it is one.
func asAPIError(err error) (*apiError, bool) {
	var e *apiError
	ok := errors.As(err, &e)
	return e, ok
}

// keep lists the files a failed scenario leaves for debugging.
var keep = []string{"world.yaml", "middlebird.log", "outbox.json", "llm-calls.json", "screen.png"}

// snapshot saves the simulation's outbox and model calls next to the log.
func (g *middlebird) snapshot(ctx context.Context) {
	for name, path := range map[string]string{"outbox.json": "outbox", "llm-calls.json": "llm/calls"} {
		var v any
		if err := g.sim(ctx, http.MethodGet, path, nil, &v); err == nil {
			b, _ := json.MarshalIndent(v, "", "  ")
			_ = os.WriteFile(filepath.Join(g.dir, name), b, 0o600)
		}
	}
}

// cleanup removes a scenario's directory, keeping the files in keep when
// it failed.
func cleanup(dir string, failed bool) {
	if !failed {
		_ = os.RemoveAll(dir)
		return
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !slices.Contains(keep, e.Name()) {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

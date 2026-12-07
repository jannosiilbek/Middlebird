package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/cucumber/godog"

	"github.com/jannosiilbek/Middlebird/internal/sim"
)

// suite is what every scenario shares: the middlebird binary under test, where
// scenarios leave their files, and the shared scripted answers.
type suite struct {
	root    string // the e2e directory
	bin     string
	out     string
	answers []sim.Answer
}

// newSuite builds middlebird into a temporary directory (never bin/middlebird, the
// binary a live service may run) and loads the shared fixtures.
func newSuite(ctx context.Context, root string) (*suite, func(), error) {
	tmp, err := os.MkdirTemp("", "middlebird-e2e-")
	if err != nil {
		return nil, nil, err
	}
	done := func() { _ = os.RemoveAll(tmp) }
	s := &suite{root: root, bin: filepath.Join(tmp, "middlebird"), out: filepath.Join(root, "out")}
	build := exec.CommandContext(ctx, "go", "build", "-o", s.bin, "./cmd/middlebird") // #nosec G204 -- fixed arguments
	build.Dir = filepath.Dir(root)
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		done()
		return nil, nil, fmt.Errorf("build middlebird: %w", err)
	}
	if err := os.MkdirAll(s.out, 0o700); err != nil {
		done()
		return nil, nil, err
	}
	if s.answers, err = sim.LoadAnswers(filepath.Join(root, "fixtures", "llm.yaml")); err != nil {
		done()
		return nil, nil, err
	}
	return s, done, nil
}

type scenarioKey struct{}

func current(ctx context.Context) *scenario { return ctx.Value(scenarioKey{}).(*scenario) }

// initScenario registers the steps and the per-scenario lifecycle: a
// fresh world before, and after it Middlebird stopped, strict-model and log
// checks, and the scenario's files removed (kept under out/ on failure).
func (s *suite) initScenario(sc *godog.ScenarioContext) {
	sc.Before(func(ctx context.Context, p *godog.Scenario) (context.Context, error) {
		st, err := newScenario(s, p.Name)
		if err != nil {
			return ctx, err
		}
		return context.WithValue(ctx, scenarioKey{}, st), nil
	})
	sc.After(func(ctx context.Context, _ *godog.Scenario, err error) (context.Context, error) {
		st, ok := ctx.Value(scenarioKey{}).(*scenario)
		if !ok { // Before failed
			return ctx, err
		}
		if st.g != nil {
			if err == nil {
				err = st.strict(ctx)
			}
			if err != nil {
				st.g.snapshot(ctx)
			}
			st.g.stop()
		}
		cleanup(st.dir, err != nil)
		return ctx, err
	})
	for _, add := range steps {
		add(sc)
	}
}

// stepper registers steps: godog's scenario context, or what TestSteps
// lists them with.
type stepper interface{ Step(expr, stepFunc any) }

// steps register every step, a file of them each.
var steps = []func(stepper){worldSteps, inboxSteps, agentSteps, appSteps}

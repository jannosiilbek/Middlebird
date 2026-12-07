package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"testing"

	gherkin "github.com/cucumber/gherkin/go/v42"
	"github.com/cucumber/godog"
	"github.com/cucumber/godog/colors"
	messages "github.com/cucumber/messages/go/v34"
	"github.com/spf13/pflag"

	"github.com/jannosiilbek/Middlebird/internal/sim"
)

// opts are the suite's defaults; --godog.* flags override them. Scenarios
// run in parallel, each with its own Middlebird, in random order.
var opts = godog.Options{Output: colors.Colored(os.Stdout), Format: "pretty", Paths: []string{"features"}, Strict: true, Randomize: -1,
	Concurrency: runtime.NumCPU(), Tags: "~@quarantine"}

func init() { godog.BindCommandLineFlags("godog.", &opts) }

// TestFeatures runs the features against `middlebird serve --sim`. It is slow
// (a build, then a Middlebird process per scenario), so it runs only with
// MIDDLEBIRD_E2E=1 (make e2e). --godog.tags=@inbox picks scenarios by tag.
func TestFeatures(t *testing.T) {
	if os.Getenv("MIDDLEBIRD_E2E") == "" {
		t.Skip("end-to-end features run with MIDDLEBIRD_E2E=1 (make e2e)")
	}
	root, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	s, done, err := newSuite(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	o := opts
	o.TestingT = t
	if junit := os.Getenv("MIDDLEBIRD_E2E_JUNIT"); junit != "" {
		o.Format = "pretty,junit:" + junit
	}
	status := godog.TestSuite{Name: "middlebird", ScenarioInitializer: s.initScenario, Options: &o}.Run()
	if status != 0 {
		t.Fail()
	}
}

// TestSteps keeps every step and shared answer in use: each step matches
// a step of some feature (outlines expanded), and each template in
// fixtures/llm.yaml is extended by a step or a feature. It is fast, so it
// runs with make test.
func TestSteps(t *testing.T) {
	var r recorder
	for _, add := range steps {
		add(&r)
	}
	files, err := filepath.Glob(filepath.Join("features", "*.feature"))
	if err != nil || len(files) == 0 {
		t.Fatalf("features: %v, %v", files, err)
	}
	var used []string // every step of every scenario
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- the suite's own features
		if err != nil {
			t.Fatal(err)
		}
		ids := (&messages.Incrementing{}).NewId
		doc, err := gherkin.ParseGherkinDocument(bytes.NewReader(b), ids)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, p := range gherkin.Pickles(*doc, f, ids) {
			for _, s := range p.Steps {
				used = append(used, s.Text)
			}
		}
	}
	for _, re := range r.steps {
		if !slices.ContainsFunc(used, re.MatchString) {
			t.Errorf("no feature uses the step %s", re)
		}
	}

	answers, err := sim.LoadAnswers(filepath.Join("fixtures", "llm.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	sources, err := filepath.Glob("steps_*.go")
	if err != nil {
		t.Fatal(err)
	}
	extended := map[string]bool{}
	extends := regexp.MustCompile(`(?i)\bextends:\s*"?([\w-]+)`)
	for _, f := range slices.Concat(sources, files) {
		b, err := os.ReadFile(f) // #nosec G304 -- the suite's own files
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range extends.FindAllSubmatch(b, -1) {
			extended[string(m[1])] = true
		}
	}
	for _, a := range answers {
		if a.Template && !extended[a.Name] {
			t.Errorf("no step or feature extends the answer %s of fixtures/llm.yaml", a.Name)
		}
	}
}

// recorder lists the steps registered with it, for TestSteps.
type recorder struct{ steps []*regexp.Regexp }

func (r *recorder) Step(expr, _ any) { r.steps = append(r.steps, regexp.MustCompile(expr.(string))) }

// TestMain reads the godog flags (--godog.tags, --godog.format, …) along
// with the test flags.
func TestMain(m *testing.M) {
	pflag.Parse()
	os.Exit(m.Run())
}

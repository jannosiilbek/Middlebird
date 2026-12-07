package audit

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogAppendsJSONL(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := l.Log(Entry{Client: "cli", Method: "tools/call", Tool: "echo", Args: json.RawMessage(`{"text":"hi"}`), Outcome: OutcomeOK, DurationMS: 3}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening appends rather than truncating.
	l, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Log(Entry{Client: "cli", Method: "tools/call", Tool: "echo", Outcome: OutcomeDenied}); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()

	f, err := os.Open(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var entries []Entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		entries = append(entries, e)
	}
	if len(entries) != 3 {
		t.Fatalf("got %d entries, want 3", len(entries))
	}
	if entries[0].Time.IsZero() || entries[0].Time.Location() != time.UTC {
		t.Errorf("time not set to UTC: %v", entries[0].Time)
	}
	if entries[2].Outcome != OutcomeDenied {
		t.Errorf("outcome = %q", entries[2].Outcome)
	}
}

func TestRedact(t *testing.T) {
	in := `{"text":"hi","api_key":"k","nested":{"Password":"p","list":[{"sessionToken":"s","ok":1}]}}`
	out := string(Redact(json.RawMessage(in)))
	for _, leaked := range []string{`"k"`, `"p"`, `"s"`} {
		if strings.Contains(out, leaked) {
			t.Errorf("redacted output %s still contains %s", out, leaked)
		}
	}
	if !strings.Contains(out, `"text":"hi"`) || !strings.Contains(out, `"ok":1`) {
		t.Errorf("redaction removed non-secret fields: %s", out)
	}
	if got := string(Redact(json.RawMessage(`not json`))); got != `"[UNPARSEABLE]"` {
		t.Errorf("Redact(invalid) = %s", got)
	}
}

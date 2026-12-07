// Package audit writes an append-only JSON Lines log of API calls (MCP and HTTP).
//
// Arguments are logged for traceability, but values under keys that look like
// credentials are replaced with "[REDACTED]" before writing.
package audit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// FileName is the audit log file inside the data directory.
const FileName = "audit.jsonl"

// Outcomes recorded in Entry.Outcome.
const (
	OutcomeOK     = "ok"
	OutcomeError  = "error"
	OutcomeDenied = "denied"
)

// Entry is one audit record.
type Entry struct {
	Time       time.Time       `json:"time"`
	Client     string          `json:"client"`
	Connector  string          `json:"connector,omitempty"`
	Transport  string          `json:"transport,omitempty"`
	Method     string          `json:"method"`
	Tool       string          `json:"tool,omitempty"`
	Resource   string          `json:"resource,omitempty"`
	Args       json.RawMessage `json:"args,omitempty"`
	Outcome    string          `json:"outcome"`
	Error      string          `json:"error,omitempty"`
	DurationMS int64           `json:"duration_ms"`
	// Run is the agent run that made the call, if an agent did.
	Run string `json:"run,omitempty"`
}

// Logger appends entries to the audit log. It is safe for concurrent use.
type Logger struct {
	mu sync.Mutex
	f  *os.File
}

// Open opens the audit log in dataDir for appending.
func Open(dataDir string) (*Logger, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dataDir, FileName), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) // #nosec G304 -- dataDir comes from local config
	if err != nil {
		return nil, fmt.Errorf("open audit log: %w", err)
	}
	return &Logger{f: f}, nil
}

// MaxError is the longest error message an entry keeps, in characters.
const MaxError = 500

// Log appends e, redacting secret-looking argument values and cutting the
// error message to MaxError characters.
func (l *Logger) Log(e Entry) error {
	if l == nil {
		return nil
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	e.Time = e.Time.UTC()
	e.Args = Redact(e.Args)
	if r := []rune(e.Error); len(r) > MaxError {
		e.Error = string(r[:MaxError]) + "…"
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err = l.f.Write(append(b, '\n'))
	return err
}

// Close closes the log file.
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	return l.f.Close()
}

var secretKey = regexp.MustCompile(`(?i)(pass(word)?|secret|token|api[_-]?key|authorization|cookie|credential|session|private[_-]?key)`)

// Redact replaces values of secret-looking keys anywhere in a JSON document.
// Input that is not valid JSON is dropped entirely rather than logged raw.
func Redact(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return json.RawMessage(`"[UNPARSEABLE]"`)
	}
	b, err := json.Marshal(redact(v))
	if err != nil {
		return nil
	}
	return b
}

func redact(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if secretKey.MatchString(k) {
				x[k] = "[REDACTED]"
			} else {
				x[k] = redact(val)
			}
		}
	case []any:
		for i := range x {
			x[i] = redact(x[i])
		}
	}
	return v
}

package agents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ErrNotFound is returned when an agent, rule, example or run does not
// exist.
var ErrNotFound = errors.New("not found")

// IndexFile is the agents database's file name.
const IndexFile = "agents.db"

const schema = sqlindex.MetaSchema + `
CREATE TABLE IF NOT EXISTS settings (
	agent      TEXT PRIMARY KEY,
	enabled    INTEGER NOT NULL,
	model      TEXT NOT NULL DEFAULT '',
	schedule   TEXT NOT NULL DEFAULT '',
	updated_ts INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS rules (
	id         TEXT PRIMARY KEY,
	agent      TEXT NOT NULL,
	title      TEXT NOT NULL,
	text       TEXT NOT NULL,
	enabled    INTEGER NOT NULL DEFAULT 1,
	position   INTEGER NOT NULL,
	created_ts INTEGER NOT NULL,
	updated_ts INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS rules_by_agent ON rules (agent, position);
CREATE TABLE IF NOT EXISTS examples (
	id      TEXT PRIMARY KEY,
	agent   TEXT NOT NULL,
	kind    TEXT NOT NULL,
	subject TEXT NOT NULL DEFAULT '',
	title   TEXT NOT NULL DEFAULT '',
	detail  TEXT NOT NULL DEFAULT '',
	at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS examples_by_agent ON examples (agent, at);
CREATE TABLE IF NOT EXISTS runs (
	id           TEXT PRIMARY KEY,
	agent        TEXT NOT NULL,
	trigger      TEXT NOT NULL,
	status       TEXT NOT NULL,
	started_ts   INTEGER NOT NULL,
	finished_ts  INTEGER NOT NULL DEFAULT 0,
	model        TEXT NOT NULL DEFAULT '',
	counts       TEXT NOT NULL DEFAULT '',
	summary      TEXT NOT NULL DEFAULT '',
	error        TEXT NOT NULL DEFAULT '',
	calls        INTEGER NOT NULL DEFAULT 0,
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
	cache_write_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd     REAL NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS runs_by_agent ON runs (agent, started_ts);
CREATE INDEX IF NOT EXISTS runs_by_start ON runs (started_ts);
`

var migrations = []string{
	schema,
	// 2: the user's own instructions for an agent ('' keeps its default).
	`ALTER TABLE settings ADD COLUMN instructions TEXT NOT NULL DEFAULT ''`,
	// 3: the attention agent replaces triage, and no agent runs on a
	// schedule. Triage's settings and rules move to attention; its own
	// instructions, written for triage's answers, are kept as a disabled
	// rule after them; its corrections and runs go.
	`INSERT INTO rules (id, agent, title, text, enabled, position, created_ts, updated_ts)
		SELECT 'r_' || lower(hex(randomblob(6))), 'attention', 'Instructions from triage', instructions, 0,
			(SELECT COUNT(*) FROM rules WHERE agent = 'triage'), updated_ts, updated_ts
		FROM settings WHERE agent = 'triage' AND instructions != '';
	UPDATE rules SET agent = 'attention' WHERE agent = 'triage';
	UPDATE settings SET agent = 'attention', instructions = '' WHERE agent = 'triage';
	DELETE FROM examples WHERE agent = 'triage';
	DELETE FROM runs WHERE agent = 'triage';
	ALTER TABLE settings DROP COLUMN schedule`,
	// 4: chats with on-request agents (see Chat).
	chatSchema,
	// 5: one harness for every agent: the user sets an agent's effort, and
	// a chat's agent turns keep their conversation with the model.
	`ALTER TABLE settings ADD COLUMN effort TEXT NOT NULL DEFAULT '';
	ALTER TABLE chat_turns ADD COLUMN messages TEXT NOT NULL DEFAULT ''`,
	// 6: one agent and one loop. Every conversation is a chat kept step by
	// step (chat_steps); the old turns and held calls become steps. The
	// reply, task and event agents fold into the assistant: their
	// instructions become its guides, the task agent's corrections and
	// every old run and chat theirs; their settings and rules go.
	`ALTER TABLE chats ADD COLUMN title TEXT NOT NULL DEFAULT '';
	UPDATE chats SET title = COALESCE((SELECT substr(text, 1, 120) FROM chat_turns t WHERE t.chat_id = chats.id AND t.role = 'user' ORDER BY t.seq LIMIT 1), '');` +
		chatSteps + `;` + migrateTurns + `
	DROP TABLE chat_calls;
	DROP TABLE chat_turns;
	CREATE TABLE guides (
		agent        TEXT NOT NULL,
		name         TEXT NOT NULL,
		instructions TEXT NOT NULL,
		updated_ts   INTEGER NOT NULL,
		PRIMARY KEY (agent, name)
	);
	INSERT INTO guides (agent, name, instructions, updated_ts)
		SELECT 'assistant', agent, instructions, updated_ts FROM settings WHERE agent IN ('reply', 'task', 'event') AND instructions != '';
	DELETE FROM settings WHERE agent IN ('reply', 'task', 'event');
	DELETE FROM rules WHERE agent IN ('reply', 'task', 'event');
	UPDATE examples SET agent = 'assistant' WHERE agent = 'task';
	UPDATE runs SET agent = 'assistant' WHERE agent IN ('reply', 'task', 'event');
	UPDATE chats SET agent = 'assistant' WHERE agent IN ('reply', 'task', 'event')`,
}

// migrateTurns makes the steps of the old chat turns (migration 6): a
// user turn is a user step, given its case from the agent turn after it;
// an agent turn's conversation (messages: the case, then replies and tool
// results) gives a reply step per reply, with its thinking, text and
// calls, and the calls their results; a held call keeps how it ended; an
// agent turn that kept no conversation is its text. Steps are numbered by
// turn, then message, then block, so they keep their order.
const migrateTurns = `
	INSERT INTO chat_steps (chat_id, seq, kind, text, at)
		SELECT chat_id, (seq + 1) * 100000, 'user', text, at FROM chat_turns WHERE role = 'user';
	UPDATE chat_steps SET input = c.input, run_id = c.run_id FROM (
		SELECT a.chat_id, a.seq * 100000 AS at_seq, a.run_id,
			CASE WHEN json_valid(json_extract(m.value, '$.text')) THEN json_extract(m.value, '$.text') ELSE json_quote(json_extract(m.value, '$.text')) END AS input
		FROM chat_turns a, json_each(a.messages) m
		WHERE a.role = 'agent' AND a.messages != '' AND json_valid(a.messages) AND m.key = 0
	) c WHERE chat_steps.chat_id = c.chat_id AND chat_steps.seq = c.at_seq AND chat_steps.kind = 'user';
	INSERT INTO chat_steps (chat_id, seq, run_id, kind, native, at)
		SELECT a.chat_id, a.seq * 100000 + m.key * 100, a.run_id, 'reply', json(json_extract(m.value, '$.reply.native')), a.at
		FROM chat_turns a, json_each(a.messages) m
		WHERE a.role = 'agent' AND a.messages != '' AND json_valid(a.messages) AND json_type(m.value, '$.reply') = 'object';
	INSERT INTO chat_steps (chat_id, seq, run_id, kind, text, at)
		SELECT a.chat_id, a.seq * 100000 + m.key * 100 + 1 + b.key, a.run_id, 'thinking', json_extract(b.value, '$.thinking'), a.at
		FROM chat_turns a, json_each(a.messages) m, json_each(json_extract(m.value, '$.reply.native'), '$.content') b
		WHERE a.role = 'agent' AND a.messages != '' AND json_valid(a.messages) AND json_type(m.value, '$.reply.native.content') = 'array'
			AND json_extract(b.value, '$.type') = 'thinking' AND COALESCE(json_extract(b.value, '$.thinking'), '') != '' AND b.key < 48;
	INSERT INTO chat_steps (chat_id, seq, run_id, kind, text, at)
		SELECT a.chat_id, a.seq * 100000 + m.key * 100 + 49, a.run_id, 'text',
			CASE WHEN json_valid(json_extract(m.value, '$.reply.text')) AND json_type(json_extract(m.value, '$.reply.text'), '$.answer') = 'text'
				THEN json_extract(json_extract(m.value, '$.reply.text'), '$.answer') ELSE json_extract(m.value, '$.reply.text') END, a.at
		FROM chat_turns a, json_each(a.messages) m
		WHERE a.role = 'agent' AND a.messages != '' AND json_valid(a.messages) AND COALESCE(json_extract(m.value, '$.reply.text'), '') != '';
	INSERT INTO chat_steps (chat_id, seq, run_id, kind, call_id, tool, input, output, is_error, status, at)
		SELECT a.chat_id, a.seq * 100000 + m.key * 100 + 50 + c.key, a.run_id, 'call', json_extract(c.value, '$.id'), json_extract(c.value, '$.name'),
			COALESCE(json(json_extract(c.value, '$.input')), '{}'), 'Not run: the conversation stopped before this call ran.', 1, 'not_run', a.at
		FROM chat_turns a, json_each(a.messages) m, json_each(json_extract(m.value, '$.reply.calls')) c
		WHERE a.role = 'agent' AND a.messages != '' AND json_valid(a.messages) AND json_type(m.value, '$.reply.calls') = 'array' AND c.key < 49;
	UPDATE chat_steps SET output = r.output, is_error = r.is_error, status = CASE WHEN r.is_error THEN 'failed' ELSE 'ran' END FROM (
		SELECT a.chat_id, json_extract(x.value, '$.call_id') AS call_id, COALESCE(json_extract(x.value, '$.output'), '') AS output,
			COALESCE(json_extract(x.value, '$.is_error'), 0) AS is_error
		FROM chat_turns a, json_each(a.messages) m, json_each(json_extract(m.value, '$.results')) x
		WHERE a.role = 'agent' AND a.messages != '' AND json_valid(a.messages) AND json_type(m.value, '$.results') = 'array'
	) r WHERE chat_steps.chat_id = r.chat_id AND chat_steps.call_id = r.call_id AND chat_steps.kind = 'call';
	UPDATE chat_steps SET held = 1, status = c.status, outcome = c.output, input = c.input FROM chat_calls c
		WHERE chat_steps.chat_id = c.chat_id AND chat_steps.call_id = c.id AND chat_steps.kind = 'call';
	INSERT INTO chat_steps (chat_id, seq, run_id, kind, text, at)
		SELECT chat_id, seq * 100000 + 49, run_id, 'text', text, at FROM chat_turns
		WHERE role = 'agent' AND (messages = '' OR NOT json_valid(messages)) AND text != '';`

// Settings are what the user can change about an agent; an agent the user
// never changed runs with its defaults (Info).
type Settings struct {
	Enabled bool
	// Model is the Claude model ID; "" means the agent's default.
	Model string
	// Instructions are the user's own instructions for the agent; "" means
	// its default (Info.Instructions).
	Instructions string
	// Effort is the user's effort for the agent, one of Efforts; "" means
	// its default (Info.Effort).
	Effort string
}

// Rule is one instruction the user gives an agent, in plain language. An
// agent follows its enabled rules in position order.
type Rule struct {
	ID, Agent, Title, Text string
	Enabled                bool
	Position               int
	Created, Updated       time.Time
}

// Example is a correction the user made to an agent's work (edited a
// task it drafted), shown to the agent with its rules so it learns from
// them.
type Example struct {
	ID, Agent string
	// Kind is the agent's name for the correction, e.g. "edited".
	Kind string
	// Subject is what it is about, e.g. a contact ID.
	Subject string
	Title   string
	// Detail is the agent's own JSON describing the case.
	Detail json.RawMessage
	At     time.Time
}

// Run statuses.
const (
	StatusRunning = "running"
	StatusOK      = "ok"
	StatusError   = "error"
)

// Run triggers.
const (
	// TriggerChange is a background agent's run because new data needed
	// it (Background.Pending).
	TriggerChange = "change"
	// TriggerManual is a background agent's run that someone started.
	TriggerManual = "manual"
	// TriggerRequest is an on-request agent's run for one client request.
	TriggerRequest = "request"
)

// RunRecord is one run of an agent as stored.
type RunRecord struct {
	ID, Agent, Trigger, Status string
	Started, Finished          time.Time
	Model                      string
	Counts                     map[string]int
	Summary, Error             string
	Usage                      Usage
}

// Usage is what model calls cost.
type Usage struct {
	Calls                             int
	InputTokens, OutputTokens         int64
	CacheReadTokens, CacheWriteTokens int64
	CostUSD                           float64
}

// Add adds u2 to u.
func (u *Usage) Add(u2 Usage) {
	u.Calls += u2.Calls
	u.InputTokens += u2.InputTokens
	u.OutputTokens += u2.OutputTokens
	u.CacheReadTokens += u2.CacheReadTokens
	u.CacheWriteTokens += u2.CacheWriteTokens
	u.CostUSD += u2.CostUSD
}

// Store is the agents database: settings, rules, examples and runs.
type Store struct {
	db  *sql.DB
	sh  *sqlindex.Shared
	now func() time.Time
}

// Open opens (creating if needed) the store at path.
func Open(ctx context.Context, path string) (*Store, error) {
	return wrap(sqlindex.OpenShared(ctx, path, migrations))
}

// OpenFor opens the agents database from a connector's data dir.
func OpenFor(ctx context.Context, connectorDir string) (*Store, error) {
	return Open(ctx, sqlindex.IndexPath(sqlindex.DataDirOf(connectorDir), IndexFile))
}

// OpenMemory opens a throwaway in-memory store, for tests.
func OpenMemory(ctx context.Context) (*Store, error) {
	return wrap(sqlindex.OpenSharedMemory(ctx, migrations))
}

func wrap(sh *sqlindex.Shared, err error) (*Store, error) {
	if err != nil {
		return nil, err
	}
	return &Store{db: sh.Read, sh: sh, now: clock.Now}, nil
}

// Close releases the store.
func (s *Store) Close() error { return s.sh.Close() }

// write runs fn in a write transaction that also advances the change
// sequence.
func (s *Store) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := sqlindex.NextChangeSeq(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

// ChangeSeq grows with every change to settings, guides, rules, examples, runs or chats.
func (s *Store) ChangeSeq(ctx context.Context) (int64, error) { return sqlindex.ChangeSeq(ctx, s.db) }

// newID is prefix followed by 12 random hex digits.
func newID(prefix string) string { return sqlindex.NewID(prefix, 6) }

// lastRunTick is the last microsecond newRunID handed out.
var lastRunTick atomic.Int64

// newRunID is a run ID that sorts by start, also between runs that start
// in the same millisecond (Runs orders by started_ts, then ID).
func newRunID(now time.Time) string {
	for {
		last := lastRunTick.Load()
		n := max(now.UnixMicro(), last+1)
		if lastRunTick.CompareAndSwap(last, n) {
			return fmt.Sprintf("run_%014x", n)
		}
	}
}

// --- settings ---

// Settings returns the user's settings of agent, or def when they never
// changed any.
func (s *Store) Settings(ctx context.Context, agent string, def Settings) (Settings, error) {
	var enabled int
	err := s.db.QueryRowContext(ctx, `SELECT enabled, model, instructions, effort FROM settings WHERE agent = ?`, agent).Scan(&enabled, &def.Model, &def.Instructions, &def.Effort)
	if errors.Is(err, sql.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return def, err
	}
	def.Enabled = enabled == 1
	return def, nil
}

// PutSettings stores the settings of agent.
func (s *Store) PutSettings(ctx context.Context, agent string, st Settings) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO settings (agent, enabled, model, instructions, effort, updated_ts) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (agent) DO UPDATE SET enabled = excluded.enabled, model = excluded.model,
				instructions = excluded.instructions, effort = excluded.effort, updated_ts = excluded.updated_ts`,
			agent, sqlindex.B2I(st.Enabled), st.Model, st.Instructions, st.Effort, sqlindex.MS(s.now()))
		return err
	})
}

// --- rules ---

const ruleCols = `id, agent, title, text, enabled, position, created_ts, updated_ts`

func scanRule(r sqlindex.Scanner) (Rule, error) {
	var x Rule
	var enabled int
	var created, updated int64
	err := r.Scan(&x.ID, &x.Agent, &x.Title, &x.Text, &enabled, &x.Position, &created, &updated)
	x.Enabled, x.Created, x.Updated = enabled == 1, sqlindex.FromMS(created), sqlindex.FromMS(updated)
	return x, err
}

// Rules lists agent's rules in position order; with enabledOnly, only the
// ones it follows.
func (s *Store) Rules(ctx context.Context, agent string, enabledOnly bool) ([]Rule, error) {
	q := `SELECT ` + ruleCols + ` FROM rules WHERE agent = ?`
	if enabledOnly {
		q += ` AND enabled = 1`
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY position, created_ts`, agent)
	return sqlindex.CollectAll(rows, err, scanRule)
}

// Rule returns one rule.
func (s *Store) Rule(ctx context.Context, id string) (Rule, error) {
	r, err := scanRule(s.db.QueryRowContext(ctx, `SELECT `+ruleCols+` FROM rules WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// RuleChange is a change to a rule; nil fields stay as they are.
type RuleChange struct {
	Title, Text *string
	Enabled     *bool
	// Position moves the rule to this index (0 is first) among the agent's
	// rules, shifting the others.
	Position *int
}

// CreateRule adds a rule to agent, at position (clamped; nil appends).
func (s *Store) CreateRule(ctx context.Context, agent, title, text string, enabled bool, position *int) (Rule, error) {
	now := sqlindex.MS(s.now())
	id := newID("r_")
	err := s.write(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM rules WHERE agent = ?`, agent).Scan(&n); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO rules (`+ruleCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id, agent, title, text, sqlindex.B2I(enabled), n, now, now); err != nil {
			return err
		}
		if position != nil {
			return sqlindex.Reorder(ctx, tx, "rules", "agent = ?", []any{agent}, id, *position)
		}
		return nil
	})
	if err != nil {
		return Rule{}, err
	}
	return s.Rule(ctx, id)
}

// UpdateRule changes a rule.
func (s *Store) UpdateRule(ctx context.Context, id string, c RuleChange) (Rule, error) {
	err := s.write(ctx, func(tx *sql.Tx) error {
		r, err := scanRule(tx.QueryRowContext(ctx, `SELECT `+ruleCols+` FROM rules WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if c.Title != nil {
			r.Title = *c.Title
		}
		if c.Text != nil {
			r.Text = *c.Text
		}
		if c.Enabled != nil {
			r.Enabled = *c.Enabled
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rules SET title = ?, text = ?, enabled = ?, updated_ts = ? WHERE id = ?`,
			r.Title, r.Text, sqlindex.B2I(r.Enabled), sqlindex.MS(s.now()), id); err != nil {
			return err
		}
		if c.Position != nil {
			return sqlindex.Reorder(ctx, tx, "rules", "agent = ?", []any{r.Agent}, id, *c.Position)
		}
		return nil
	})
	if err != nil {
		return Rule{}, err
	}
	return s.Rule(ctx, id)
}

// DeleteRule removes a rule.
func (s *Store) DeleteRule(ctx context.Context, id string) (Rule, error) {
	r, err := s.Rule(ctx, id)
	if err != nil {
		return r, err
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM rules WHERE id = ?`, id); err != nil {
			return err
		}
		return sqlindex.Reorder(ctx, tx, "rules", "agent = ?", []any{r.Agent}, "", 0)
	})
	return r, err
}

// --- examples ---

const exampleCols = `id, agent, kind, subject, title, detail, at`

func scanExample(r sqlindex.Scanner) (Example, error) {
	var x Example
	var detail string
	var at int64
	err := r.Scan(&x.ID, &x.Agent, &x.Kind, &x.Subject, &x.Title, &detail, &at)
	if detail != "" {
		x.Detail = json.RawMessage(detail)
	}
	x.At = sqlindex.FromMS(at)
	return x, err
}

// ExampleQuery filters Examples.
type ExampleQuery struct {
	Agent   string
	Kinds   []string
	Subject string
	Limit   int
	Cursor  string
}

// Examples lists examples, newest first.
func (s *Store) Examples(ctx context.Context, q ExampleQuery) ([]Example, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	limit := sqlindex.ClampLimit(q.Limit, 50, 200)
	where, args := []string{"agent = ?"}, []any{q.Agent}
	sqlindex.In(&where, &args, "kind", q.Kinds)
	if q.Subject != "" {
		where, args = append(where, "subject = ?"), append(args, q.Subject)
	}
	if cur.K != "" {
		where, args = append(where, "(at < ? OR (at = ? AND id < ?))"), append(args, cur.T, cur.T, cur.K)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+exampleCols+` FROM examples WHERE `+strings.Join(where, " AND ")+` ORDER BY at DESC, id DESC LIMIT ?`, append(args, limit+1)...) // #nosec G202 -- constant fragments
	out, err := sqlindex.CollectAll(rows, err, scanExample)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		l := out[limit-1]
		next = sqlindex.Cursor{T: sqlindex.MS(l.At), K: l.ID}.Encode()
	}
	return out, next, nil
}

// AddExample records an example. An example of the same agent, kind and
// subject replaces the older one, so repeated corrections stay one case.
func (s *Store) AddExample(ctx context.Context, x Example) (Example, error) {
	x.ID = newID("ex_")
	if x.At.IsZero() {
		x.At = s.now()
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if x.Subject != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM examples WHERE agent = ? AND kind = ? AND subject = ?`, x.Agent, x.Kind, x.Subject); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO examples (`+exampleCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			x.ID, x.Agent, x.Kind, x.Subject, x.Title, string(x.Detail), sqlindex.MS(x.At))
		return err
	})
	return x, err
}

// DeleteExamples removes the examples of agent with ids.
func (s *Store) DeleteExamples(ctx context.Context, agent string, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	var n int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM examples WHERE agent = ? AND id IN (`+sqlindex.Placeholders(len(ids))+`)`, // #nosec G202 -- placeholders only
			append([]any{agent}, sqlindex.Args(ids)...)...)
		if err == nil {
			n, err = res.RowsAffected()
		}
		return err
	})
	return int(n), err
}

// --- runs ---

const runCols = `id, agent, trigger, status, started_ts, finished_ts, model, counts, summary, error,
	calls, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cost_usd`

func scanRun(r sqlindex.Scanner) (RunRecord, error) {
	var x RunRecord
	var started, finished int64
	var counts string
	err := r.Scan(&x.ID, &x.Agent, &x.Trigger, &x.Status, &started, &finished, &x.Model, &counts, &x.Summary, &x.Error,
		&x.Usage.Calls, &x.Usage.InputTokens, &x.Usage.OutputTokens, &x.Usage.CacheReadTokens, &x.Usage.CacheWriteTokens, &x.Usage.CostUSD)
	x.Started, x.Finished = sqlindex.FromMS(started), sqlindex.FromMS(finished)
	x.Counts = map[string]int{}
	if counts != "" {
		_ = json.Unmarshal([]byte(counts), &x.Counts)
	}
	return x, err
}

// BeginRun records a run that starts now.
func (s *Store) BeginRun(ctx context.Context, agent, trigger, model string) (RunRecord, error) {
	now := s.now()
	r := RunRecord{ID: newRunID(now), Agent: agent, Trigger: trigger, Status: StatusRunning, Started: now, Model: model, Counts: map[string]int{}}
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO runs (id, agent, trigger, status, started_ts, model) VALUES (?, ?, ?, ?, ?, ?)`,
			r.ID, r.Agent, r.Trigger, r.Status, sqlindex.MS(r.Started), r.Model)
		return err
	})
	return r, err
}

// FinishRun stores the outcome of a run.
func (s *Store) FinishRun(ctx context.Context, r RunRecord) error {
	if r.Finished.IsZero() {
		r.Finished = s.now()
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE runs SET status = ?, finished_ts = ?, counts = ?, summary = ?, error = ?,
			calls = ?, input_tokens = ?, output_tokens = ?, cache_read_tokens = ?, cache_write_tokens = ?, cost_usd = ? WHERE id = ?`,
			r.Status, sqlindex.MS(r.Finished), sqlindex.JSON(r.Counts), r.Summary, r.Error,
			r.Usage.Calls, r.Usage.InputTokens, r.Usage.OutputTokens, r.Usage.CacheReadTokens, r.Usage.CacheWriteTokens, r.Usage.CostUSD, r.ID)
		return err
	})
}

// AbandonRuns marks runs still recorded as running (Middlebird stopped during
// them) as failed.
func (s *Store) AbandonRuns(ctx context.Context) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = 'interrupted: Middlebird stopped during the run', finished_ts = ? WHERE status = ?`,
			StatusError, sqlindex.MS(s.now()), StatusRunning)
		return err
	})
}

// GetRun returns one run.
func (s *Store) GetRun(ctx context.Context, id string) (RunRecord, error) {
	r, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// RunQuery filters Runs.
type RunQuery struct {
	Agents   []string
	Triggers []string
	Statuses []string
	Limit    int
	Cursor   string
}

// Runs lists runs, newest first.
func (s *Store) Runs(ctx context.Context, q RunQuery) ([]RunRecord, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	limit := sqlindex.ClampLimit(q.Limit, 20, 100)
	where, args := []string{"1 = 1"}, []any{}
	sqlindex.In(&where, &args, "agent", q.Agents)
	sqlindex.In(&where, &args, "trigger", q.Triggers)
	sqlindex.In(&where, &args, "status", q.Statuses)
	if cur.K != "" {
		where, args = append(where, "(started_ts < ? OR (started_ts = ? AND id < ?))"), append(args, cur.T, cur.T, cur.K)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+runCols+` FROM runs WHERE `+strings.Join(where, " AND ")+` ORDER BY started_ts DESC, id DESC LIMIT ?`, append(args, limit+1)...) // #nosec G202 -- constant fragments
	out, err := sqlindex.CollectAll(rows, err, scanRun)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		l := out[limit-1]
		next = sqlindex.Cursor{T: sqlindex.MS(l.Started), K: l.ID}.Encode()
	}
	return out, next, nil
}

// LastRun is agent's newest run with one of triggers (any when none), or
// false when there is none.
func (s *Store) LastRun(ctx context.Context, agent string, triggers ...string) (RunRecord, bool, error) {
	rs, _, err := s.Runs(ctx, RunQuery{Agents: []string{agent}, Triggers: triggers, Limit: 1})
	if err != nil || len(rs) == 0 {
		return RunRecord{}, false, err
	}
	return rs[0], true, nil
}

// --- guides ---

// Guides are the user's own instructions for agent's guides, by guide
// name; a guide the user never rewrote is missing (its default applies).
func (s *Store) Guides(ctx context.Context, agent string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, instructions FROM guides WHERE agent = ?`, agent)
	out := map[string]string{}
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var name, text string
		if err := r.Scan(&name, &text); err != nil {
			return err
		}
		out[name] = text
		return nil
	})
	return out, err
}

// PutGuide stores the user's instructions for agent's guide name; ""
// restores its default.
func (s *Store) PutGuide(ctx context.Context, agent, name, instructions string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if instructions == "" {
			_, err := tx.ExecContext(ctx, `DELETE FROM guides WHERE agent = ? AND name = ?`, agent, name)
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO guides (agent, name, instructions, updated_ts) VALUES (?, ?, ?, ?)
			ON CONFLICT (agent, name) DO UPDATE SET instructions = excluded.instructions, updated_ts = excluded.updated_ts`,
			agent, name, instructions, sqlindex.MS(s.now()))
		return err
	})
}

// chatSchema is migration 4: chats with on-request agents, as turns and
// held calls (migration 6 makes them steps).
const chatSchema = `
CREATE TABLE chats (
	id         TEXT PRIMARY KEY,
	agent      TEXT NOT NULL,
	subject    TEXT NOT NULL,
	created_ts INTEGER NOT NULL,
	updated_ts INTEGER NOT NULL
);
CREATE INDEX chats_by_subject ON chats (agent, subject, updated_ts);
CREATE TABLE chat_turns (
	chat_id TEXT NOT NULL REFERENCES chats (id) ON DELETE CASCADE,
	seq     INTEGER NOT NULL,
	role    TEXT NOT NULL,
	text    TEXT NOT NULL DEFAULT '',
	data    TEXT NOT NULL DEFAULT '',
	run_id  TEXT NOT NULL DEFAULT '',
	at      INTEGER NOT NULL,
	PRIMARY KEY (chat_id, seq)
);
CREATE TABLE chat_calls (
	chat_id TEXT NOT NULL REFERENCES chats (id) ON DELETE CASCADE,
	id      TEXT NOT NULL,
	seq     INTEGER NOT NULL,
	tool    TEXT NOT NULL,
	input   TEXT NOT NULL,
	status  TEXT NOT NULL,
	output  TEXT NOT NULL DEFAULT '',
	at      INTEGER NOT NULL,
	PRIMARY KEY (chat_id, id)
)`

package agents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// A chat is one conversation with the model, kept step by step as it
// happens: what the model was given (the user's words with the case),
// each of its replies with its reasoning and text, each tool call with
// what it returned, and a failure that ended a run. Every conversation is
// one: the user's chats with the assistant, which go on across asks, and
// each case a background agent works on. A chat's steps rebuild its
// conversation (Store.History), so the next ask continues it with what the
// model looked up and reasoned; the calls it held for the user wait there
// to be run or skipped.

// Step kinds.
const (
	// StepUser is what the model was given: Text is the user's own words
	// ("" for a case the agent's code made), Input the message the model
	// read (the case, as JSON).
	StepUser = "user"
	// StepReply is one reply of the model, its Native encoding (what goes
	// back to the model) with what it cost; the steps after it, up to the
	// next reply, are its parts.
	StepReply = "reply"
	// StepThinking is the model's reasoning in a reply (Text), as the API
	// summarizes it.
	StepThinking = "thinking"
	// StepText is what the model said in a reply (Text).
	StepText = "text"
	// StepCall is a tool call in a reply: Tool with Input, and Output, what
	// the model read back (IsError for an error), with its Status.
	StepCall = "call"
	// StepServer is a tool the API ran itself in a reply (tool search):
	// Tool with Input and its result as Output.
	StepServer = "server"
	// StepError is the error that ended a run (Text).
	StepError = "error"
)

// Call statuses. A call the model made ran, failed, was refused by the
// write policy or did not run (the conversation stopped first); a call
// held for the user is pending until the user runs it (ran, failed) or
// skips it.
const (
	CallRan     = "ran"
	CallFailed  = "failed"
	CallRefused = "refused"
	CallNotRun  = "not_run"
	CallPending = "pending"
	CallSkipped = "skipped"
)

// notRunResult is what the model reads for a call that never ran.
const notRunResult = "Not run: the conversation stopped before this call ran."

const chatSteps = `
CREATE TABLE chat_steps (
	chat_id  TEXT NOT NULL REFERENCES chats (id) ON DELETE CASCADE,
	seq      INTEGER NOT NULL,
	run_id   TEXT NOT NULL DEFAULT '',
	kind     TEXT NOT NULL,
	text     TEXT NOT NULL DEFAULT '',
	call_id  TEXT NOT NULL DEFAULT '',
	tool     TEXT NOT NULL DEFAULT '',
	input    TEXT NOT NULL DEFAULT '',
	output   TEXT NOT NULL DEFAULT '',
	is_error INTEGER NOT NULL DEFAULT 0,
	held     INTEGER NOT NULL DEFAULT 0,
	status   TEXT NOT NULL DEFAULT '',
	outcome  TEXT NOT NULL DEFAULT '',
	native   TEXT NOT NULL DEFAULT '',
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	at       INTEGER NOT NULL,
	PRIMARY KEY (chat_id, seq)
);
CREATE INDEX chat_steps_by_run ON chat_steps (run_id);
CREATE INDEX chat_steps_by_call ON chat_steps (chat_id, call_id)`

// Chat is a conversation with an agent about a subject.
type Chat struct {
	ID, Agent, Subject, Title string
	Created, Updated          time.Time
	Steps                     []Step
}

// Step is one step of a chat (see the Step kinds).
type Step struct {
	Seq   int
	RunID string
	Kind  string
	Text  string
	// CallID, Tool, Input and Output are a call's; Input is also what the
	// model read of a user step.
	CallID, Tool string
	Input        json.RawMessage
	Output       string
	IsError      bool
	// Held marks a call held for the user, Status how a call ended, and
	// Outcome what a held call returned once the user ran it, or its error.
	Held            bool
	Status, Outcome string
	// Native is a reply as the API returned it, and Usage what it cost.
	Native json.RawMessage
	Usage  Usage
	At     time.Time
}

// Held are the calls held for the user since the chat's last user step:
// what the agent proposed in its last answer.
func (c Chat) Held() []Step {
	var out []Step
	for _, s := range c.Steps {
		switch {
		case s.Kind == StepUser:
			out = nil
		case s.Kind == StepCall && s.Held:
			out = append(out, s)
		}
	}
	return out
}

// chatIDPattern is what a chat ID looks like: Middlebird's (newID) or one a
// client picked to follow a new chat as it starts.
var chatIDPattern = regexp.MustCompile(`^ch_[A-Za-z0-9_-]{8,64}$`)

// ValidChatID reports whether id can name a chat.
func ValidChatID(id string) bool { return chatIDPattern.MatchString(id) }

// StartChat starts chat id ("" for a new ID) with agent about subject.
func (s *Store) StartChat(ctx context.Context, id, agent, subject, title string) (Chat, error) {
	now := s.now()
	if id == "" {
		id = newID("ch_")
	}
	c := Chat{ID: id, Agent: agent, Subject: subject, Title: connector.ClipTrim(title, 120), Created: now, Updated: now, Steps: []Step{}}
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO chats (id, agent, subject, title, created_ts, updated_ts) VALUES (?, ?, ?, ?, ?, ?)`,
			c.ID, agent, subject, c.Title, sqlindex.MS(now), sqlindex.MS(now))
		return err
	})
	return c, err
}

// AddSteps appends steps to chat id, numbering them.
func (s *Store) AddSteps(ctx context.Context, id string, steps ...Step) error {
	now := s.now()
	return s.write(ctx, func(tx *sql.Tx) error {
		var seq int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM chat_steps WHERE chat_id = ?`, id).Scan(&seq); err != nil {
			return err
		}
		for _, x := range steps {
			seq++
			if _, err := tx.ExecContext(ctx, `INSERT INTO chat_steps (chat_id, seq, run_id, kind, text, call_id, tool, input, output, is_error, held, status, outcome,
				native, input_tokens, output_tokens, cost_usd, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				id, seq, x.RunID, x.Kind, x.Text, x.CallID, x.Tool, string(x.Input), x.Output, sqlindex.B2I(x.IsError), sqlindex.B2I(x.Held), x.Status, x.Outcome,
				string(x.Native), x.Usage.InputTokens, x.Usage.OutputTokens, x.Usage.CostUSD, sqlindex.MS(now)); err != nil {
				return err
			}
		}
		return touch(ctx, tx, id, now)
	})
}

// SetResults records what the model read back for calls of chat id, by
// call ID: their output and status, held when the user is asked first.
func (s *Store) SetResults(ctx context.Context, id string, results []Step) error {
	now := s.now()
	return s.write(ctx, func(tx *sql.Tx) error {
		for _, x := range results {
			if _, err := tx.ExecContext(ctx, `UPDATE chat_steps SET output = ?, is_error = ?, held = ?, status = ? WHERE chat_id = ? AND call_id = ? AND kind = ?`,
				x.Output, sqlindex.B2I(x.IsError), sqlindex.B2I(x.Held), x.Status, id, x.CallID, StepCall); err != nil {
				return err
			}
		}
		return touch(ctx, tx, id, now)
	})
}

func touch(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	res, err := tx.ExecContext(ctx, `UPDATE chats SET updated_ts = ? WHERE id = ?`, sqlindex.MS(now), id)
	return found(res, err)
}

// found is err, or ErrNotFound when res changed no row.
func found(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

const stepCols = `seq, run_id, kind, text, call_id, tool, input, output, is_error, held, status, outcome, native, input_tokens, output_tokens, cost_usd, at`

func scanStep(r sqlindex.Scanner) (Step, error) {
	var x Step
	var input, native string
	var isErr, held int
	var at int64
	err := r.Scan(&x.Seq, &x.RunID, &x.Kind, &x.Text, &x.CallID, &x.Tool, &input, &x.Output, &isErr, &held, &x.Status, &x.Outcome, &native,
		&x.Usage.InputTokens, &x.Usage.OutputTokens, &x.Usage.CostUSD, &at)
	if input != "" {
		x.Input = json.RawMessage(input)
	}
	if native != "" {
		x.Native = json.RawMessage(native)
	}
	x.IsError, x.Held, x.At = isErr == 1, held == 1, sqlindex.FromMS(at)
	return x, err
}

// Chat returns chat id with its steps.
func (s *Store) Chat(ctx context.Context, id string) (Chat, error) {
	var c Chat
	var created, updated int64
	err := s.db.QueryRowContext(ctx, `SELECT id, agent, subject, title, created_ts, updated_ts FROM chats WHERE id = ?`, id).
		Scan(&c.ID, &c.Agent, &c.Subject, &c.Title, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Chat{}, ErrNotFound
	}
	if err != nil {
		return Chat{}, err
	}
	c.Created, c.Updated = sqlindex.FromMS(created), sqlindex.FromMS(updated)
	rows, err := s.db.QueryContext(ctx, `SELECT `+stepCols+` FROM chat_steps WHERE chat_id = ? ORDER BY seq`, id)
	c.Steps, err = sqlindex.CollectAll(rows, err, scanStep)
	if c.Steps == nil {
		c.Steps = []Step{}
	}
	return c, err
}

// History is chat id's conversation as the model had it: each user step's
// message, each reply as it came, and the results of a reply's calls in
// the message after it.
func (s *Store) History(ctx context.Context, id string) ([]anthropic.BetaMessageParam, error) {
	c, err := s.Chat(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []anthropic.BetaMessageParam
	var user []anthropic.BetaContentBlockParamUnion
	flush := func() {
		if len(user) > 0 {
			out = append(out, anthropic.NewBetaUserMessage(user...))
			user = nil
		}
	}
	for _, x := range c.Steps {
		switch x.Kind {
		case StepUser:
			if len(x.Input) > 0 {
				text := string(x.Input)
				_ = json.Unmarshal(x.Input, &text) // a case that is not an object is kept as a JSON string
				user = append(user, anthropic.NewBetaTextBlock(text))
			}
		case StepReply:
			flush()
			var m anthropic.BetaMessageParam
			if err := json.Unmarshal(x.Native, &m); err != nil || m.OfAssistant == nil {
				return nil, errors.New("a chat holds a reply that did not come from the model")
			}
			out = append(out, m)
		case StepCall:
			user = append(user, anthropic.NewBetaToolResultBlock(x.CallID, x.Output, x.IsError))
		}
	}
	flush()
	return out, nil
}

// ChatSummary is a chat as lists show it: what it is about and how far
// it got, without its steps.
type ChatSummary struct {
	ID, Agent, Subject, Title string
	// Asks counts what the user asked, Calls the tool calls, Pending the
	// calls waiting for the user.
	Asks, Calls, Pending int
	Created, Updated     time.Time
}

// ChatQuery filters Chats.
type ChatQuery struct {
	// Agent keeps the chats with it ("" for any).
	Agent string
	// Subject keeps the chats about it ("" for any).
	Subject string
	// Run keeps the chats a run worked in.
	Run    string
	Limit  int
	Cursor string
}

// Chats lists chats, the one that changed last first.
func (s *Store) Chats(ctx context.Context, q ChatQuery) ([]ChatSummary, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	limit := sqlindex.ClampLimit(q.Limit, 50, 200)
	where, args := []string{"1 = 1"}, []any{}
	if q.Agent != "" {
		where, args = append(where, "agent = ?"), append(args, q.Agent)
	}
	if q.Subject != "" {
		where, args = append(where, "subject = ?"), append(args, q.Subject)
	}
	if q.Run != "" {
		where, args = append(where, "id IN (SELECT chat_id FROM chat_steps WHERE run_id = ?)"), append(args, q.Run)
	}
	if cur.K != "" {
		where, args = append(where, "(updated_ts < ? OR (updated_ts = ? AND id < ?))"), append(args, cur.T, cur.T, cur.K)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, agent, subject, title, created_ts, updated_ts,
		(SELECT COUNT(*) FROM chat_steps t WHERE t.chat_id = chats.id AND t.kind = 'user' AND t.text != ''),
		(SELECT COUNT(*) FROM chat_steps t WHERE t.chat_id = chats.id AND t.kind = 'call'),
		(SELECT COUNT(*) FROM chat_steps t WHERE t.chat_id = chats.id AND t.kind = 'call' AND t.held = 1 AND t.status = 'pending')
		FROM chats WHERE `+strings.Join(where, " AND ")+` ORDER BY updated_ts DESC, id DESC LIMIT ?`, append(args, limit+1)...) // #nosec G202 -- constant fragments
	out, err := sqlindex.CollectAll(rows, err, func(r sqlindex.Scanner) (ChatSummary, error) {
		var c ChatSummary
		var created, updated int64
		err := r.Scan(&c.ID, &c.Agent, &c.Subject, &c.Title, &created, &updated, &c.Asks, &c.Calls, &c.Pending)
		c.Created, c.Updated = sqlindex.FromMS(created), sqlindex.FromMS(updated)
		return c, err
	})
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		l := out[limit-1]
		next = sqlindex.Cursor{T: sqlindex.MS(l.Updated), K: l.ID}.Encode()
	}
	return out, next, nil
}

// DeleteChat removes chat id with its steps.
func (s *Store) DeleteChat(ctx context.Context, id string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM chat_steps WHERE chat_id = ?`, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM chats WHERE id = ?`, id)
		return found(res, err)
	})
}

// ClaimCall moves held call callID of chat id, pending or failed, to
// status (CallRan before it runs, or CallSkipped) and returns it; input,
// when given, replaces the call's input (the user edited it before running
// it). A failed call can so be tried again or dropped. It fails with
// ErrNotFound for no such call, and with api.Conflict once the call ran or
// was skipped, so a call that worked runs at most once; FinishCall records
// how a run ended.
func (s *Store) ClaimCall(ctx context.Context, id, callID, status string, input json.RawMessage) (Step, error) {
	now := s.now()
	var c Step
	err := s.write(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+stepCols+` FROM chat_steps WHERE chat_id = ? AND call_id = ? AND kind = ? AND held = 1`, id, callID, StepCall)
		var err error
		if c, err = scanStep(row); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if c.Status != CallPending && c.Status != CallFailed {
			return api.Conflict("call %s was already answered: %s", callID, c.Status)
		}
		if len(input) > 0 {
			c.Input = input
		}
		c.Status, c.At = status, now
		if _, err := tx.ExecContext(ctx, `UPDATE chat_steps SET status = ?, input = ?, at = ? WHERE chat_id = ? AND seq = ?`, status, string(c.Input), sqlindex.MS(now), id, c.Seq); err != nil {
			return err
		}
		return touch(ctx, tx, id, now)
	})
	return c, err
}

// FinishCall records how a held call ClaimCall took ended: status
// (CallRan or CallFailed) with the operation's output or error.
func (s *Store) FinishCall(ctx context.Context, id, callID, status, outcome string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE chat_steps SET status = ?, outcome = ? WHERE chat_id = ? AND call_id = ? AND kind = ? AND held = 1`, status, outcome, id, callID, StepCall)
		return found(res, err)
	})
}

// recorder keeps one conversation's steps in its chat as they happen.
type recorder struct {
	store     *Store
	chat, run string
	// open are the calls recorded without what the model read back yet.
	open map[string]bool
}

// user records what the model is given: the user's words and the case.
func (rec *recorder) user(ctx context.Context, text, input string) error {
	in, _ := json.Marshal(input)
	if json.Valid([]byte(input)) {
		in = json.RawMessage(input)
	}
	return rec.store.AddSteps(ctx, rec.chat, Step{RunID: rec.run, Kind: StepUser, Text: text, Input: in})
}

// reply records reply m with its reasoning, text and calls; its calls
// stay not run until their results come (results).
func (rec *recorder) reply(ctx context.Context, m *anthropic.BetaMessage) error {
	native, err := json.Marshal(m.ToParam())
	if err != nil {
		return err
	}
	steps := []Step{{RunID: rec.run, Kind: StepReply, Native: native, Usage: usageOf(m)}}
	for i, b := range m.Content {
		if i <= seam(m) {
			continue // an attempt that declined
		}
		switch b.Type {
		case "thinking":
			if t := strings.TrimSpace(b.Thinking); t != "" {
				steps = append(steps, Step{RunID: rec.run, Kind: StepThinking, Text: t})
			}
		case "text":
			if t := strings.TrimSpace(b.Text); t != "" {
				steps = append(steps, Step{RunID: rec.run, Kind: StepText, Text: t})
			}
		case "tool_use":
			if m.StopReason == anthropic.BetaStopReasonToolUse {
				steps = append(steps, Step{RunID: rec.run, Kind: StepCall, CallID: b.ID, Tool: b.Name, Input: json.RawMessage(b.JSON.Input.Raw()),
					Output: notRunResult, IsError: true, Status: CallNotRun})
				rec.open[b.ID] = true
			}
		case "server_tool_use":
			steps = append(steps, Step{RunID: rec.run, Kind: StepServer, CallID: b.ID, Tool: b.Name, Input: json.RawMessage(b.JSON.Input.Raw()), Status: CallRan})
		case "tool_search_tool_result":
			steps = append(steps, Step{RunID: rec.run, Kind: StepServer, CallID: b.ToolUseID, Tool: "tool_search_result", Output: b.RawJSON(), Status: CallRan})
		}
	}
	return rec.store.AddSteps(ctx, rec.chat, steps...)
}

// results records what the model read back for the open calls, from the
// conversation msgs.
func (rec *recorder) results(ctx context.Context, msgs []anthropic.BetaMessageParam) error {
	var done []Step
	for id, res := range resultsOf(msgs) {
		if !rec.open[id] {
			continue
		}
		delete(rec.open, id)
		x := Step{CallID: id, Output: res.Output, IsError: res.IsError, Status: CallRan}
		switch {
		case res.Output == heldResult:
			x.Held, x.Status = true, CallPending
		case strings.Contains(res.Output, refusedResult):
			x.Status = CallRefused
		case res.IsError:
			x.Status = CallFailed
		}
		done = append(done, x)
	}
	if len(done) == 0 {
		return nil
	}
	return rec.store.SetResults(ctx, rec.chat, done)
}

// fail records the error that ended the conversation.
func (rec *recorder) fail(ctx context.Context, err error) {
	_ = rec.store.AddSteps(ctx, rec.chat, Step{RunID: rec.run, Kind: StepError, Text: err.Error()}) // the run's record has the error too
}

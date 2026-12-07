package agents

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Schema step 3 moves the replaced triage agent's settings and rules to
// the attention agent, keeps its own instructions as a disabled rule
// after them, and drops its corrections, its runs and every schedule.
func TestMigrateToAttention(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), IndexFile)
	old, err := sqlindex.OpenShared(ctx, path, migrations[:2])
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO settings (agent, enabled, model, schedule, instructions, updated_ts) VALUES
			('triage', 0, 'claude-sonnet-5-5', '07:48,17:48', 'Judge every topic.', 1000),
			('reply', 1, '', '', 'Write short.', 2000)`,
		`INSERT INTO rules (id, agent, title, text, enabled, position, created_ts, updated_ts) VALUES
			('r_1', 'triage', 'Bills', 'Bills need me.', 1, 0, 10, 10),
			('r_2', 'triage', 'Kids', 'School mail needs me.', 0, 1, 20, 20),
			('r_3', 'reply', 'Tone', 'Warm.', 1, 0, 30, 30)`,
		`INSERT INTO examples (id, agent, kind, subject, title, detail, at) VALUES
			('ex_1', 'triage', 'mute', 'p_1', 'Muted', '', 1), ('ex_2', 'task', 'edited', 'c', 'Edited', '{}', 2)`,
		`INSERT INTO runs (id, agent, trigger, status, started_ts) VALUES
			('run_1', 'triage', 'schedule', 'ok', 1), ('run_2', 'task', 'request', 'ok', 2)`,
	} {
		if _, err := old.Write.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	st, err := s.Settings(ctx, "attention", Settings{Enabled: true})
	if err != nil || st.Enabled || st.Model != "claude-sonnet-5-5" || st.Instructions != "" {
		t.Fatalf("attention settings = %+v, %v", st, err)
	}
	// Schema step 6 folds reply into the assistant: its instructions become
	// the assistant's reply guide; its settings and rules go.
	if st, _ := s.Settings(ctx, "reply", Settings{}); st.Enabled || st.Instructions != "" {
		t.Fatalf("reply settings = %+v", st)
	}
	if g, err := s.Guides(ctx, "assistant"); err != nil || len(g) != 1 || g["reply"] != "Write short." {
		t.Fatalf("assistant guides = %v, %v", g, err)
	}
	rs, err := s.Rules(ctx, "attention", false)
	if err != nil || len(rs) != 3 {
		t.Fatalf("attention rules = %+v, %v", rs, err)
	}
	if rs[0].ID != "r_1" || !rs[0].Enabled || rs[1].ID != "r_2" || rs[1].Enabled {
		t.Fatalf("moved rules = %+v", rs[:2])
	}
	if kept := rs[2]; kept.Title != "Instructions from triage" || kept.Text != "Judge every topic." || kept.Enabled || kept.Position != 2 || len(kept.ID) != len("r_")+12 {
		t.Fatalf("the kept instructions = %+v", kept)
	}
	if rs, _ := s.Rules(ctx, "reply", false); len(rs) != 0 {
		t.Fatalf("reply rules = %+v", rs)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM settings WHERE agent = 'triage') + (SELECT COUNT(*) FROM rules WHERE agent = 'triage')
		+ (SELECT COUNT(*) FROM examples WHERE agent = 'triage') + (SELECT COUNT(*) FROM runs WHERE agent = 'triage')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d triage rows left, %v", n, err)
	}
	if xs, _, _ := s.Examples(ctx, ExampleQuery{Agent: "assistant"}); len(xs) != 1 || xs[0].ID != "ex_2" {
		t.Fatalf("the task examples, now the assistant's = %+v", xs)
	}
	if last, found, _ := s.LastRun(ctx, "assistant"); !found || last.ID != "run_2" {
		t.Fatal("the task run is not the assistant's")
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('settings') WHERE name = 'schedule'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("settings still has a schedule column: %d, %v", n, err)
	}
	if _, err := os.Stat(fmt.Sprintf("%s.pre-v%d", path, len(migrations))); err != nil {
		t.Fatalf("no snapshot to roll back to: %v", err)
	}
}

// Schema step 6 turns the old chat turns and held calls into steps, which
// rebuild the conversation as the model had it.
func TestMigrateChats(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), IndexFile)
	old, err := sqlindex.OpenShared(ctx, path, migrations[:5])
	if err != nil {
		t.Fatal(err)
	}
	native := `{"role":"assistant","content":[{"type":"thinking","thinking":"Check the day.","signature":"sig"},{"type":"tool_use","id":"t1","name":"calendar_list_events","input":{"day":"mon"}},{"type":"tool_use","id":"w1","name":"inbox_reply","input":{"text":"Yes"}}]}`
	final := `{"role":"assistant","content":[{"type":"text","text":"{\"answer\":\"Free on Monday.\"}"}]}`
	messages := `[{"text":"{\"user_text\":\"Am I free?\"}"},
		{"reply":{"calls":[{"id":"t1","name":"calendar_list_events","input":{"day":"mon"}},{"id":"w1","name":"inbox_reply","input":{"text":"Yes"}}],"native":` + native + `}},
		{"results":[{"call_id":"t1","output":"[]"},{"call_id":"w1","output":"held"}]},
		{"reply":{"text":"{\"answer\":\"Free on Monday.\"}","native":` + final + `}}]`
	for _, q := range []string{
		`INSERT INTO chats (id, agent, subject, created_ts, updated_ts) VALUES ('ch_1', 'task', 'task:t1', 1, 2), ('ch_2', 'reply', 'new:', 1, 2)`,
		`INSERT INTO chat_turns (chat_id, seq, role, text, run_id, at, messages) VALUES
			('ch_1', 1, 'user', 'Am I free?', '', 1, ''), ('ch_1', 2, 'agent', 'Free on Monday.', 'run_1', 2, '` + messages + `'),
			('ch_2', 1, 'user', 'Hi', '', 1, ''), ('ch_2', 2, 'agent', 'Hello.', 'run_2', 2, '')`,
		`INSERT INTO chat_calls (chat_id, id, seq, tool, input, status, output, at) VALUES ('ch_1', 'w1', 2, 'inbox_reply', '{"text":"Yes!"}', 'ran', 'sent', 3)`,
	} {
		if _, err := old.Write.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	c, err := s.Chat(ctx, "ch_1")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, x := range c.Steps {
		kinds = append(kinds, x.Kind)
	}
	want := []string{StepUser, StepReply, StepThinking, StepCall, StepCall, StepReply, StepText}
	if fmt.Sprint(kinds) != fmt.Sprint(want) || c.Agent != "assistant" || c.Title != "Am I free?" || c.Steps[0].Text != "Am I free?" || string(c.Steps[0].Input) != `{"user_text":"Am I free?"}` ||
		c.Steps[2].Text != "Check the day." || c.Steps[3].Status != CallRan || c.Steps[3].Output != "[]" ||
		!c.Steps[4].Held || c.Steps[4].Status != CallRan || c.Steps[4].Outcome != "sent" || string(c.Steps[4].Input) != `{"text":"Yes!"}` || c.Steps[6].Text != "Free on Monday." {
		t.Fatalf("steps = %v: %+v", kinds, c.Steps)
	}
	if h, err := s.History(ctx, "ch_1"); err != nil || len(h) != 4 {
		t.Fatalf("history = %+v, %v", h, err)
	}
	if c, _ := s.Chat(ctx, "ch_2"); len(c.Steps) != 2 || c.Steps[1].Kind != StepText || c.Steps[1].Text != "Hello." || c.Agent != "assistant" {
		t.Fatalf("a turn without its conversation = %+v", c.Steps)
	}
}

package attention

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	attn "github.com/jannosiilbek/Middlebird/connectors/attention"
	"github.com/jannosiilbek/Middlebird/connectors/calendar"
	"github.com/jannosiilbek/Middlebird/connectors/contacts"
	"github.com/jannosiilbek/Middlebird/connectors/inbox"
	"github.com/jannosiilbek/Middlebird/connectors/todo"
	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

var t0 = time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)

// script is a model that replies as scripted, turn by turn, or fails a
// turn with its error.
type script struct {
	replies []agents.Reply
	errs    map[int]error
	turns   []agents.Turn
}

func (m *script) Ready(string) (bool, string) { return true, "" }

func (m *script) Next(_ context.Context, t agents.Turn) (agents.Reply, agents.Usage, error) {
	m.turns = append(m.turns, t)
	i := len(m.turns) - 1
	if err := m.errs[i]; err != nil {
		return agents.Reply{}, agents.Usage{Calls: 1}, err
	}
	if i >= len(m.replies) {
		return agents.Reply{}, agents.Usage{}, fmt.Errorf("unscripted turn %d", i)
	}
	return m.replies[i], agents.Usage{Calls: 1}, nil
}

func call(id, name string, in any) agents.Call {
	b, _ := json.Marshal(in)
	return agents.Call{ID: id, Name: name, Input: b}
}

// world answers the agent's calls as the operations would, from canned
// outputs of their own wire types, after checking each input against the
// operation's schema; it records the calls and what the reviews became.
type world struct {
	t        *testing.T
	ops      map[string]api.Operation
	claims   []attn.ClaimReviewsOutput
	since    inbox.GetMessagesOutput
	pages    map[string]inbox.GetMessagesOutput // since's further pages, by cursor
	earlier  inbox.GetMessagesOutput
	byConv   []attn.AttentionInfo
	byPerson []attn.AttentionInfo
	queued   []attn.ReviewInfo
	fail     map[string]error
	calls    []called
	status   map[string]string
}

type called struct {
	name string
	in   map[string]any
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, ops: map[string]api.Operation{}, fail: map[string]error{}, status: map[string]string{}}
	for _, op := range slices.Concat(attn.New().Operations(), inbox.New().Operations(), contacts.New().Operations(), calendar.New().Operations(),
		todo.New().Operations()) {
		w.ops[op.Name] = op
	}
	return w
}

// run is a run of the agent on w with model m.
func (w *world) run(m agents.Responder) *agents.Run {
	cat := make([]api.Operation, 0, len(w.ops))
	for _, op := range w.ops {
		cat = append(cat, op)
	}
	slices.SortFunc(cat, func(a, b api.Operation) int { return strings.Compare(a.Name, b.Name) })
	ops := &api.Ops{}
	ops.Bind(w.dispatch, cat)
	a := New()
	store, err := agents.OpenMemory(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = store.Close() })
	r := agents.NewRun(ops, agents.Simulated(m), store, a, nil)
	r.Started = clock.Now()
	return r
}

func (w *world) dispatch(_ context.Context, c api.Caller, name string, args json.RawMessage) (json.RawMessage, error) {
	op, ok := w.ops[name]
	if !ok {
		return nil, fmt.Errorf("no operation %s", name)
	}
	if c.Name != "agent:"+Name || !op.Allows(c) {
		return nil, fmt.Errorf("%s may not call %s", c.Name, name)
	}
	var in map[string]any
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	if op.Input != nil {
		res, err := op.Input.Resolve(&jsonschema.ResolveOptions{})
		if err != nil {
			return nil, err
		}
		if err := res.Validate(in); err != nil {
			w.t.Errorf("%s: input %v: %v", name, in, err)
			return nil, api.Invalid("%v", err)
		}
	}
	w.calls = append(w.calls, called{name, in})
	if err := w.fail[name]; err != nil {
		return nil, err
	}
	var out any
	switch name {
	case "attention_claim_reviews":
		out = attn.ClaimReviewsOutput{Reviews: []attn.ReviewInfo{}}
		if len(w.claims) > 0 {
			out, w.claims = w.claims[0], w.claims[1:]
		}
	case "attention_list_reviews":
		out = attn.ListReviewsOutput{Reviews: w.queued, Counts: map[string]int{}}
	case "inbox_get_messages":
		out = w.earlier
		if in["after"] != nil {
			out = w.since
		}
		if c, ok := in["cursor"].(string); ok {
			out = w.pages[c]
		}
	case "attention_list_attentions":
		if err := w.fail["contact"]; err != nil && in["contact"] != nil {
			return nil, err
		}
		as := w.byConv
		if in["contact"] != nil {
			as = w.byPerson
		}
		out = attn.ListAttentionsOutput{Attentions: as}
	case "attention_create_attention":
		w.link(in["message_ids"])
		out = attn.CreateAttentionOutput{Attention: attn.AttentionInfo{ID: "at_new"}, Created: true}
	case "attention_update_attention":
		w.link(in["add_message_ids"])
		out = attn.AttentionOutput{Attention: attn.AttentionInfo{ID: in["attention_id"].(string)}}
	case "attention_update_reviews":
		var rs []attn.ReviewInfo
		for _, id := range in["message_ids"].([]any) {
			id := id.(string)
			st := w.status[id]
			switch {
			case st == "attention":
			case in["action"] == "release":
				st = "queued"
			default:
				st = in["action"].(string)
			}
			w.status[id] = st
			rs = append(rs, attn.ReviewInfo{MessageID: id, Status: st, Reason: fmt.Sprint(in["reason"])})
		}
		out = attn.ReviewsOutput{Reviews: rs}
	default:
		return nil, fmt.Errorf("unexpected call of %s", name)
	}
	return json.Marshal(out)
}

func (w *world) link(ids any) {
	list, _ := ids.([]any)
	for _, id := range list {
		w.status[id.(string)] = "attention"
	}
}

// named are the inputs of the calls of name, in order.
func (w *world) named(name string) []map[string]any {
	var out []map[string]any
	for _, c := range w.calls {
		if c.name == name {
			out = append(out, c.in)
		}
	}
	return out
}

func msg(id, sender string, at time.Time, text string) messaging.MessageInfo {
	return messaging.MessageInfo{ID: id, ConversationID: "telegram:grp", SenderID: sender, SenderName: strings.TrimPrefix(sender, "telegram:"),
		FromMe: sender == "telegram:me", Time: at.Format(time.RFC3339), Kind: "text", Text: text}
}

func ref(m messaging.MessageInfo) attn.ReviewInfo {
	return attn.ReviewInfo{MessageID: m.ID, ConversationID: m.ConversationID, Time: m.Time, FromMe: m.FromMe, Status: "reviewing", Message: &m}
}

// group is a world with one batch in a group: Ann's ask and the user's
// reply, in a conversation with earlier talk, a deleted message after the
// batch and attentions there and of Ann elsewhere.
func group(t *testing.T) (*world, []string) {
	w := newWorld(t)
	m1 := msg("telegram:grp/1", "telegram:ann", t0.Add(-2*time.Hour), "Hi all")
	m2 := msg("telegram:grp/2", "telegram:bob", t0.Add(-time.Hour), "Who has the keys?")
	ask := msg("telegram:grp/3", "telegram:ann", t0, "Casey, can you sign the lease by Friday? And bring the keys")
	mine := msg("telegram:grp/4", "telegram:me", t0.Add(time.Minute), "I'll bring the keys at six")
	gone := msg("telegram:grp/5", "telegram:bob", t0.Add(2*time.Minute), "")
	gone.Deleted = true
	conv := &messaging.ConversationInfo{ID: "telegram:grp", Network: "telegram", Type: "group", Name: "Flat"}
	w.since = inbox.GetMessagesOutput{Conversation: conv, Participants: []messaging.ParticipantInfo{{ID: "telegram:ann", Name: "Ann"}, {ID: "telegram:bob"}},
		Messages: []messaging.MessageInfo{gone, mine, ask}}
	w.earlier = inbox.GetMessagesOutput{Conversation: conv, Messages: []messaging.MessageInfo{m2, m1}}
	w.claims = []attn.ClaimReviewsOutput{{ConversationID: "telegram:grp", Reviews: []attn.ReviewInfo{ref(ask), ref(mine)}, Decided: 1}}
	day := 24 * time.Hour
	keys := attn.AttentionInfo{ID: "at_keys", Kind: "reply", Title: "Bob: who has the keys", Urgency: 1, Status: "open", Messages: []attn.LinkInfo{{ID: m2.ID}},
		UpdatedAt: t0.Format(time.RFC3339)}
	w.byConv = []attn.AttentionInfo{keys,
		{ID: "at_old", Kind: "info", Title: "Old news", Status: "done", Messages: []attn.LinkInfo{}, UpdatedAt: t0.Add(-20 * day).Format(time.RFC3339)},
		{ID: "at_rent", Kind: "act", Title: "Pay the rent", Status: "done", Note: "Paid", Messages: []attn.LinkInfo{}, UpdatedAt: t0.Add(-2 * day).Format(time.RFC3339)}}
	w.byPerson = []attn.AttentionInfo{keys, {ID: "at_dinner", Kind: "reply", Title: "Ann: dinner", Status: "snoozed", Person: &messaging.ContactRef{Name: "Ann Example"},
		Messages: []attn.LinkInfo{{ID: "whatsapp:ann/9"}}, UpdatedAt: t0.Format(time.RFC3339)}}
	return w, []string{ask.ID, mine.ID}
}

// The agent claims a batch, shows the model the conversation around it
// (drafts and deleted messages left out, each message with its ID) and
// the attentions there and of its senders, lets it decide with tools, and
// records its words as the reason for what it did not link.
func TestRun(t *testing.T) {
	clock.Use(clock.NewManual(t0.Add(5 * time.Minute)))
	t.Cleanup(func() { clock.Use(clock.System{}) })
	w, ids := group(t)
	m := &script{replies: []agents.Reply{
		{Calls: []agents.Call{
			call("c1", "attention_update_attention", map[string]any{"attention_id": "at_keys", "status": "done", "note": "Casey brings them at six",
				"add_message_ids": []string{ids[1]}}),
			call("c2", "attention_create_attention", map[string]any{"kind": "act", "title": "Ann: sign the lease by Friday", "message_ids": []string{ids[0]}}),
		}},
		{Text: `{"reasons":[]}`},
	}}
	r := w.run(m)
	rep, err := New().Run(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts["batches"] != 1 || rep.Counts["linked"] != 2 || rep.Counts["no_attention"] != 0 || rep.Counts["skipped"] != 1 ||
		rep.Summary != "Reviewed 2 messages in 1 conversation: 2 linked to attentions, 0 needed nothing; the filter skipped 1 more." {
		t.Fatalf("report = %+v", rep)
	}

	var ev struct {
		evidence
		Now string `json:"now"`
	}
	if err := json.Unmarshal([]byte(m.turns[0].Messages[0].Text), &ev); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range ev.Messages {
		got = append(got, x.ID+" "+x.Who)
	}
	if want := []string{"telegram:grp/1 ann", "telegram:grp/2 bob", "telegram:grp/3 ann", "telegram:grp/4 me"}; !slices.Equal(got, want) {
		t.Fatalf("messages = %v", got)
	}
	if !slices.Equal(ev.Decide, ids) || ev.Conversation.ID != "telegram:grp" || ev.Conversation.Type != "group" ||
		!slices.Equal(ev.Conversation.Members, []string{"Ann", "telegram:bob"}) || ev.Now == "" {
		t.Fatalf("case = %+v", ev)
	}
	got = nil
	for _, a := range ev.Attentions {
		got = append(got, a.ID)
	}
	if !slices.Equal(got, []string{"at_keys", "at_dinner", "at_rent"}) || ev.Attentions[1].Person != "Ann Example" || ev.Attentions[0].MessageIDs[0] != "telegram:grp/2" {
		t.Fatalf("attentions = %+v", ev.Attentions)
	}

	gets := w.named("inbox_get_messages")
	if len(gets) != 2 || gets[0]["after"] != "2026-11-02T08:59:59.999Z" || gets[0]["limit"] != float64(batchMessages) ||
		gets[1]["before"] != "2026-11-02T09:00:00Z" || gets[1]["limit"] != float64(before) {
		t.Fatalf("reads = %v", gets)
	}
	lists := w.named("attention_list_attentions")
	if len(lists) != 2 || lists[0]["conversation_id"] != "telegram:grp" || lists[1]["contact"] != "telegram:ann" || len(lists[1]["statuses"].([]any)) != 4 {
		t.Fatalf("attention lists = %v", lists)
	}
	ups := w.named("attention_update_reviews")
	if len(ups) != 1 || ups[0]["action"] != "no_attention" || ups[0]["reason"] != noReason {
		t.Fatalf("outcome = %v", ups)
	}
	if len(w.named("attention_claim_reviews")) != 2 {
		t.Fatalf("claims = %v", w.calls)
	}

	sys := m.turns[0].System
	if len(sys) != 3 || !strings.HasPrefix(sys[0], "# Middlebird") || sys[1] != strings.TrimSpace(instructions) || sys[2] != strings.TrimSpace(contract) {
		t.Fatalf("system = %q", sys)
	}
	var tools []string
	for _, x := range m.turns[0].Tools {
		tools = append(tools, x.Name)
	}
	var want []string
	for _, op := range w.ops {
		if !op.NoAgent {
			want = append(want, op.Name)
		}
	}
	slices.Sort(want)
	if !slices.Equal(tools, want) || !slices.Contains(tools, "calendar_list_events") {
		t.Fatalf("tools = %v", tools)
	}
	if res := m.turns[1].Messages[2].Results; len(res) != 2 || res[0].IsError || res[1].IsError {
		t.Fatalf("tool results = %+v", res)
	}
}

// A batch that cannot be reviewed is marked failed and the run goes on;
// when no batch can be (the model is unavailable or rejects every request,
// an operation is unavailable) the batch is queued again and the run ends.
func TestRunFails(t *testing.T) {
	for name, tc := range map[string]struct {
		model    *script
		fail     map[string]error
		action   string
		runError bool
	}{
		"refused":       {&script{errs: map[int]error{0: agents.ErrRefused}}, nil, "failed", false},
		"turns":         {&script{errs: map[int]error{0: agents.ErrTurnLimit}}, nil, "failed", false},
		"overloaded":    {&script{errs: map[int]error{0: agents.ErrUnavailable(errors.New("529"))}}, nil, "release", true},
		"key":           {&script{errs: map[int]error{0: agents.ErrKeyRejected(401)}}, nil, "release", true},
		"no credit":     {&script{errs: map[int]error{0: agents.ErrRejected(402, "Your credit balance is too low")}}, nil, "release", true},
		"rejected":      {&script{errs: map[int]error{0: agents.ErrRequestRejected("Output blocked by content filtering policy")}}, nil, "failed", false},
		"network off":   {&script{}, map[string]error{"inbox_get_messages": api.Unavailable("the linkedin connector is not running")}, "failed", false},
		"gone":          {&script{}, map[string]error{"inbox_get_messages": api.NotFound("no conversation")}, "failed", false},
		"attention off": {&script{}, map[string]error{"attention_list_attentions": api.Unavailable("the attention connector is not running")}, "release", true},
		"empty answer":  {&script{replies: []agents.Reply{{Text: `{"reasons":[]}`}}}, nil, "no_attention", false},
		"not json":      {&script{replies: []agents.Reply{{Text: "Small talk."}}}, nil, "failed", false},
		"unlinked from": {&script{replies: []agents.Reply{{Text: `{"reasons":[{"message_ids":["telegram:grp/3","telegram:grp/4"],"reason":"Small talk."}]}`}}}, map[string]error{"contact": api.NotFound("no person")}, "no_attention", false},
	} {
		t.Run(name, func(t *testing.T) {
			w, _ := group(t)
			maps(w.fail, tc.fail)
			_, err := New().Run(t.Context(), w.run(tc.model))
			if (err != nil) != tc.runError {
				t.Fatalf("run error = %v", err)
			}
			ups := w.named("attention_update_reviews")
			if len(ups) != 1 || ups[0]["action"] != tc.action {
				t.Fatalf("outcome = %v", ups)
			}
			reason, _ := ups[0]["reason"].(string)
			switch tc.action {
			case "failed":
				if !strings.HasPrefix(reason, "The attention agent could not review this: ") {
					t.Fatalf("reason = %q", reason)
				}
			case "no_attention":
				if reason == "" {
					t.Fatal("no reason")
				}
			}
			if claims := len(w.named("attention_claim_reviews")); claims != map[bool]int{true: 1, false: 2}[tc.runError] {
				t.Fatalf("claims = %d", claims)
			}
		})
	}
}

// In a busy conversation the case reads back to the batch's oldest
// message and shows batchMessages from there; the batch's messages past
// that are queued again for the next case. One more than readMessages back
// cannot be read, so its batch fails.
func TestRunBusy(t *testing.T) {
	w := newWorld(t)
	conv := &messaging.ConversationInfo{ID: "telegram:grp", Network: "telegram", Type: "group", Name: "Flat"}
	var all []messaging.MessageInfo // newest first
	for i := 250; i >= 0; i-- {
		all = append(all, msg(fmt.Sprintf("telegram:grp/%d", i), "telegram:bob", t0.Add(time.Duration(i)*time.Minute), "chatter"))
	}
	ask, late := all[250], all[10]
	w.since = inbox.GetMessagesOutput{Conversation: conv, Messages: all[:200], NextPage: connector.NextPage{NextCursor: "p2"}}
	w.pages = map[string]inbox.GetMessagesOutput{"p2": {Conversation: conv, Messages: all[200:]}}
	w.earlier = inbox.GetMessagesOutput{Conversation: conv, Messages: []messaging.MessageInfo{}}
	w.claims = []attn.ClaimReviewsOutput{{ConversationID: conv.ID, Reviews: []attn.ReviewInfo{ref(ask), ref(late)}}}
	m := &script{replies: []agents.Reply{{Text: `{"reasons":[{"message_ids":["telegram:grp/0"],"reason":"Chatter."}]}`}}}
	if _, err := New().Run(t.Context(), w.run(m)); err != nil {
		t.Fatal(err)
	}
	var ev evidence
	if err := json.Unmarshal([]byte(m.turns[0].Messages[0].Text), &ev); err != nil {
		t.Fatal(err)
	}
	if len(ev.Messages) != batchMessages || ev.Messages[0].ID != ask.ID || !slices.Equal(ev.Decide, []string{ask.ID}) {
		t.Fatalf("case shows %d messages from %s, decides %v", len(ev.Messages), ev.Messages[0].ID, ev.Decide)
	}
	ups := w.named("attention_update_reviews")
	if len(ups) != 2 || ups[0]["action"] != "release" || ups[0]["message_ids"].([]any)[0] != late.ID ||
		ups[1]["action"] != "no_attention" || len(ups[1]["message_ids"].([]any)) != 1 {
		t.Fatalf("outcome = %v", ups)
	}

	w = newWorld(t)
	w.since = inbox.GetMessagesOutput{Conversation: conv, Messages: all[:200], NextPage: connector.NextPage{NextCursor: "p2"}}
	w.pages = map[string]inbox.GetMessagesOutput{"p2": w.since} // never ends
	w.claims = []attn.ClaimReviewsOutput{{ConversationID: conv.ID, Reviews: []attn.ReviewInfo{ref(ask)}}}
	if _, err := New().Run(t.Context(), w.run(&script{})); err != nil {
		t.Fatal(err)
	}
	ups = w.named("attention_update_reviews")
	if reason, _ := ups[0]["reason"].(string); len(ups) != 1 || ups[0]["action"] != "failed" || !strings.HasSuffix(reason, "more than 5000 messages back in the conversation") {
		t.Fatalf("outcome = %v", ups)
	}
	if reads := len(w.named("inbox_get_messages")); reads != readMessages/batchMessages {
		t.Fatalf("%d reads", reads)
	}
}

func maps(dst, src map[string]error) {
	for k, v := range src {
		dst[k] = v
	}
}

// A run claims nothing once Work is up; Pending says whether messages
// wait.
func TestWorkAndPending(t *testing.T) {
	w, _ := group(t)
	r := w.run(&script{})
	r.Started = clock.Now().Add(-Work)
	if _, err := New().Run(t.Context(), r); err != nil || len(w.calls) != 0 {
		t.Fatalf("run after Work: %v, %v", err, w.calls)
	}
	if ok, err := New().Pending(t.Context(), r); ok || err != nil {
		t.Fatalf("pending with nothing queued = %v, %v", ok, err)
	}
	w.queued = []attn.ReviewInfo{{MessageID: "telegram:grp/3", Status: "queued"}}
	if ok, err := New().Pending(t.Context(), r); !ok || err != nil {
		t.Fatalf("pending = %v, %v", ok, err)
	}
	if in := w.named("attention_list_reviews")[0]; in["limit"] != float64(1) || in["statuses"].([]any)[0] != "queued" {
		t.Fatalf("pending asked %v", in)
	}
}

// Each message the model leaves unlinked keeps the reason the answer gives
// it; messages sharing a reason are recorded together, one it names twice
// keeps its first reason, and one it gives none gets noReason.
func TestReasonsOf(t *testing.T) {
	got := reasonsOf(`{"reasons":[{"message_ids":["a","c"],"reason":" Small talk. "},{"message_ids":["c","d"],"reason":"A code he asked for."},{"message_ids":["e"],"reason":""}]}`,
		[]string{"a", "b", "c", "d", "e"})
	want := []outcome{
		{action: "no_attention", reason: "Small talk.", ids: []string{"a", "c"}},
		{action: "no_attention", reason: noReason, ids: []string{"b", "e"}},
		{action: "no_attention", reason: "A code he asked for.", ids: []string{"d"}},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("outcomes = %+v, want %+v", got, want)
	}
}

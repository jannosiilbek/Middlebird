// Package attention is the attention agent. It drains the review queue
// of the attention connector, one conversation's batch of new messages at
// a time: it reads the conversation around them and the attentions already
// there, and decides in a tool loop by calling the attention operations,
// creating an attention per ask, updating the ones a message continues and
// closing those the user's own reply settled. What it links ends as
// attention; its answer gives each of the rest the reason it needs nothing.
package attention

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// Name is the attention agent's name.
const Name = "attention"

//go:embed instructions.md
var instructions string

//go:embed contract.md
var contract string

// What a run does and what the model sees of a batch.
const (
	// Work is how long a run claims batches; the runtime stops it at
	// agents.MaxRun, before any claim of it runs out.
	Work = 25 * time.Minute
	// before is how many messages before the batch the case shows; the
	// batch and what came after it are shown up to batchMessages, of at
	// most readMessages read back to the batch's oldest message.
	before        = 10
	batchMessages = 200
	readMessages  = 5000
	textChars     = 4000
	bodyChars     = 6000
	// people bounds the senders whose attentions elsewhere the case reads;
	// maxAttentions the attentions it shows, of which closed ones only
	// when closed within closedWithin.
	people        = 3
	maxAttentions = 10
	closedWithin  = 14 * 24 * time.Hour
	// maxReason bounds a recorded reason (attention_update_reviews).
	maxReason = 2000
)

// Agent is the attention agent.
type Agent struct{}

// New returns the attention agent.
func New() *Agent { return &Agent{} }

// Info implements agents.Agent.
func (a *Agent) Info() agents.Info {
	return agents.Info{
		Name:  Name,
		Title: "Attention",
		Description: "Reads each new message the attention filter lets through, one conversation at a time, and decides what needs you: " +
			"it creates an attention per ask, updates the ones a message continues, and closes them with a note when your own reply settles them. " +
			"Its instructions say what needs you; your rules and corrections steer it.",
		Watch:        time.Minute,
		Model:        agents.DefaultModel,
		Instructions: instructions,
		Contract:     contract,
		Corrections: []agents.Correction{
			{Kind: "dismissed", About: "the user dismissed an attention you made: it did not need them. Its detail has the attention's kind, title, summary and why, " +
				"and the messages that carried it."},
			{Kind: "missed", About: "the user said a message that became no attention needs them. Its detail has the message, who passed it over " +
				"(by: agent for you, filter for a filter rule) and why, and the kind of attention the user made of it."},
		},
	}
}

// --- what the agent reads (the operations' output, as much as it needs) ---

type review struct {
	MessageID string `json:"message_id"`
	Time      string `json:"time"`
	FromMe    bool   `json:"from_me"`
	Status    string `json:"status"`
	Message   *struct {
		SenderID string `json:"sender_id"`
	} `json:"message"`
}

type batch struct {
	ConversationID string   `json:"conversation_id"`
	Reviews        []review `json:"reviews"`
	Decided        int      `json:"decided"`
}

type thread struct {
	Conversation *messaging.ConversationInfo `json:"conversation"`
	Participants []messaging.ParticipantInfo `json:"participants"`
	Messages     []messaging.MessageInfo     `json:"messages"`
	NextCursor   string                      `json:"next_cursor"`
}

type attentionInfo struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Why     string `json:"why"`
	Urgency int    `json:"urgency"`
	Due     string `json:"due"`
	Status  string `json:"status"`
	Note    string `json:"note"`
	Person  *struct {
		Name string `json:"name"`
	} `json:"person"`
	Messages []struct {
		ID string `json:"id"`
	} `json:"messages"`
	UpdatedAt string `json:"updated_at"`
}

// --- what the model sees ---

type evidence struct {
	Conversation evConv        `json:"conversation"`
	Messages     []agents.Msg  `json:"messages"`
	Decide       []string      `json:"decide"`
	Attentions   []evAttention `json:"attentions"`
}

type evConv struct {
	ID      string   `json:"id"`
	Network string   `json:"network"`
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Members []string `json:"members,omitempty"`
}

type evAttention struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Title      string   `json:"title"`
	Summary    string   `json:"summary,omitempty"`
	Why        string   `json:"why,omitempty"`
	Urgency    int      `json:"urgency"`
	Due        string   `json:"due,omitempty"`
	Status     string   `json:"status"`
	Note       string   `json:"note,omitempty"`
	Person     string   `json:"person,omitempty"`
	MessageIDs []string `json:"message_ids"`
	UpdatedAt  string   `json:"updated_at"`
}

// --- the run ---

// Pending implements agents.Background: messages wait in the queue.
func (a *Agent) Pending(ctx context.Context, r *agents.Run) (bool, error) {
	var out struct {
		Reviews []struct{} `json:"reviews"`
	}
	err := r.Call(ctx, "attention_list_reviews", map[string]any{"statuses": []string{"queued"}, "limit": 1}, &out)
	return len(out.Reviews) > 0, err
}

// tally is what a run did.
type tally struct {
	batches, linked, none, failed, skipped int
	convs                                  map[string]bool
}

// Run implements agents.Background: it reviews batch after batch until
// the queue is empty or Work is up. A batch that cannot be reviewed (the
// model refused it or ran out of turns or tokens, or its conversation
// cannot be read now) is marked failed with why, and the run goes on; when
// no batch can be reviewed (the model is unavailable, or the user must act
// first: the key, billing, the model) or the run is stopped, the batch is
// queued again and the run ends with the error.
func (a *Agent) Run(ctx context.Context, r *agents.Run) (agents.Report, error) {
	t := tally{convs: map[string]bool{}}
	for clock.Since(r.Started) < Work {
		var b batch
		if err := r.Call(ctx, "attention_claim_reviews", map[string]any{}, &b); err != nil {
			return t.report(), err
		}
		t.skipped += b.Decided
		if len(b.Reviews) == 0 {
			break
		}
		if err := a.review(ctx, r, b, &t); err != nil {
			return t.report(), err
		}
	}
	return t.report(), nil
}

// review has the model decide batch b, and records the outcome.
func (a *Agent) review(ctx context.Context, r *agents.Run, b batch, t *tally) error {
	ids := make([]string, len(b.Reviews))
	for i, x := range b.Reviews {
		ids[i] = x.MessageID
	}
	t.batches++
	t.convs[b.ConversationID] = true
	release := func(ids []string) error {
		in := map[string]any{"message_ids": ids, "action": "release"}
		return r.Call(context.WithoutCancel(ctx), "attention_update_reviews", in, &struct{}{})
	}
	c, later, err := caseOf(ctx, r, b)
	if err == nil && len(later) > 0 {
		if err := release(later); err != nil {
			return err
		}
		if ids = slices.DeleteFunc(ids, func(id string) bool { return slices.Contains(later, id) }); len(ids) == 0 {
			return nil
		}
	}
	var groups []outcome
	if err == nil {
		var a agents.Answer
		if a, err = r.Converse(ctx, agents.Ask{
			Subject: agents.Subject{ConversationID: b.ConversationID}.Key(), Title: reviewTitle(c, len(ids)),
			Case: c, Schema: answerSchema, Writes: agents.WritesLocal,
		}); err == nil {
			groups = reasonsOf(a.Text, ids)
		}
	}
	switch {
	case transient(err):
		return errors.Join(err, release(ids))
	case err != nil:
		groups = []outcome{{action: "failed", reason: "The attention agent could not review this: " + err.Error(), ids: ids}}
	}
	for _, g := range groups {
		var out struct {
			Reviews []review `json:"reviews"`
		}
		in := map[string]any{"message_ids": g.ids, "action": g.action, "reason": connector.ClipTrim(g.reason, maxReason-1)}
		if err := r.Call(ctx, "attention_update_reviews", in, &out); err != nil {
			return err
		}
		for _, x := range out.Reviews {
			switch x.Status {
			case "attention":
				t.linked++
			case "no_attention":
				t.none++
			case "failed":
				t.failed++
			}
		}
	}
	return nil
}

// outcome is what becomes of some of a batch's messages: no_attention or
// failed, with the reason recorded on each of them that no attention links.
type outcome struct {
	action, reason string
	ids            []string
}

// answer is the model's final answer: why each message it left unlinked
// needs nothing, so every message keeps its own reason.
type answer struct {
	Reasons []struct {
		MessageIDs []string `json:"message_ids" jsonschema:"IDs from decide that share this reason."`
		Reason     string   `json:"reason" jsonschema:"Why these messages need nothing, in one short sentence about them alone."`
	} `json:"reasons" jsonschema:"One entry per reason, covering every message in decide that no attention links."`
}

var answerSchema = agents.AnswerSchema[answer]()

// noReason is the reason of a message the answer gives none.
const noReason = "Nothing here needs the user."

// reasonsOf groups ids by the reason the answer gives each, in the order
// of ids; one it names twice keeps its first reason, one it does not name
// gets noReason.
func reasonsOf(text string, ids []string) []outcome {
	var a answer
	_ = json.Unmarshal([]byte(text), &a) // Converse checked it is JSON; a mismatch gives every message noReason
	reasonOf := map[string]string{}
	for _, x := range a.Reasons {
		for _, id := range x.MessageIDs {
			if _, ok := reasonOf[id]; !ok {
				reasonOf[id] = strings.TrimSpace(x.Reason)
			}
		}
	}
	var out []outcome
	for _, id := range ids {
		reason := cmp.Or(reasonOf[id], noReason)
		if i := slices.IndexFunc(out, func(o outcome) bool { return o.reason == reason }); i >= 0 {
			out[i].ids = append(out[i].ids, id)
		} else {
			out = append(out, outcome{action: "no_attention", reason: reason, ids: []string{id}})
		}
	}
	return out
}

// transient reports whether err holds for every batch for now, so a later
// run may pass: the model or an operation is unavailable, the user must
// act first, or the run was stopped.
func transient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	k := api.KindOf(err)
	return k == api.KindUnavailable || k == api.KindPrecondition
}

func (t tally) report() agents.Report {
	counts := map[string]int{"batches": t.batches, "linked": t.linked, "no_attention": t.none, "failed": t.failed, "skipped": t.skipped}
	s := fmt.Sprintf("Reviewed %s in %s: %d linked to attentions, %d needed nothing", count(t.linked+t.none+t.failed, "message"),
		count(len(t.convs), "conversation"), t.linked, t.none)
	if t.failed > 0 {
		s += fmt.Sprintf(", %d failed", t.failed)
	}
	if t.skipped > 0 {
		s += fmt.Sprintf("; the filter skipped %d more", t.skipped)
	}
	return agents.Report{Counts: counts, Summary: s + "."}
}

// count is n of thing, in words.
func count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

// --- the case ---

// caseOf is the case of batch b, and the batch's messages it
// leaves for a later case. The case shows the conversation from before
// messages before the batch's oldest message on, at most batchMessages
// from that message (so through the conversation's newest message, unless
// more came since), and the attentions of the conversation and of the
// batch's senders. It decides the batch's messages it shows; the rest are
// left for the next case, which starts where this one ends.
func caseOf(ctx context.Context, r *agents.Run, b batch) (*evidence, []string, error) {
	// The batch's oldest message is sent within the second its time names.
	oldest := b.Reviews[0].Time
	read := func(in map[string]any) (thread, error) {
		var out thread
		in["conversation_id"], in["max_body_chars"] = b.ConversationID, bodyChars
		return out, r.Call(ctx, "inbox_get_messages", in, &out)
	}
	// Pages come newest first: read back to the batch's oldest message and
	// keep the oldest batchMessages from there.
	var since thread
	after := connector.ParseUTC(oldest).Add(-time.Millisecond).Format(time.RFC3339Nano)
	for in := map[string]any{"after": after, "limit": batchMessages}; ; {
		page, err := read(in)
		if err != nil {
			return nil, nil, unreadable(err)
		}
		if since.Conversation == nil {
			since.Conversation, since.Participants = page.Conversation, page.Participants
		}
		since.Messages = append(since.Messages, page.Messages...)
		if page.NextCursor == "" {
			break
		}
		if len(since.Messages) >= readMessages {
			return nil, nil, fmt.Errorf("its oldest message is more than %d messages back in the conversation", readMessages)
		}
		in["cursor"] = page.NextCursor
	}
	since.Messages = since.Messages[max(0, len(since.Messages)-batchMessages):]
	earlier, err := read(map[string]any{"before": oldest, "limit": before})
	if err != nil {
		return nil, nil, unreadable(err)
	}
	c := since.Conversation
	if c == nil {
		return nil, nil, errors.New("inbox_get_messages returned no conversation")
	}
	ev := &evidence{Conversation: evConv{ID: c.ID, Network: c.Network, Type: c.Type, Name: c.Name}, Decide: []string{}}
	for _, p := range since.Participants {
		ev.Conversation.Members = append(ev.Conversation.Members, cmp.Or(p.Name, p.ID))
	}
	ms := slices.DeleteFunc(slices.Concat(since.Messages, earlier.Messages), func(m messaging.MessageInfo) bool { return !shown(m) })
	ev.Messages = agents.Transcript(ms, textChars)
	// Left for later: past what the case shows, or deleted since the claim
	// (which the next claim skips).
	var later []string
	for _, x := range b.Reviews {
		if slices.ContainsFunc(ms, func(m messaging.MessageInfo) bool { return m.ID == x.MessageID }) {
			ev.Decide = append(ev.Decide, x.MessageID)
		} else {
			later = append(later, x.MessageID)
		}
	}
	if len(ev.Decide) == 0 {
		return nil, later, nil
	}
	if ev.Attentions, err = attentionsOf(ctx, r, b); err != nil {
		return nil, nil, err
	}
	return ev, later, nil
}

// unreadable is err reading the batch's conversation. While its network
// is unavailable (its connector is off) that is this batch's failure
// alone, not transient: the run goes on with other conversations.
func unreadable(err error) error {
	if api.KindOf(err) == api.KindUnavailable {
		return fmt.Errorf("its conversation cannot be read now: %s", err.Error())
	}
	return err
}

// shown reports whether the case shows m: not a draft, not deleted.
func shown(m messaging.MessageInfo) bool {
	return !m.Deleted && (m.Email == nil || !slices.Contains(m.Email.Labels, messaging.LabelDraft))
}

// attentionsOf are the attentions the case shows: those of the batch's
// conversation and of up to people of its senders, active ones first,
// closed ones only when closed within closedWithin, at most maxAttentions.
func attentionsOf(ctx context.Context, r *agents.Run, b batch) ([]evAttention, error) {
	all := []string{"open", "snoozed", "done", "dismissed"}
	queries := []map[string]any{{"conversation_id": b.ConversationID}}
	var senders []string
	for _, x := range b.Reviews {
		if x.Message != nil && !x.FromMe && !slices.Contains(senders, x.Message.SenderID) && len(senders) < people {
			senders = append(senders, x.Message.SenderID)
			queries = append(queries, map[string]any{"contact": x.Message.SenderID})
		}
	}
	// active is never nil, so a case with none shows [].
	active, seen := []evAttention{}, map[string]bool{}
	var closed []evAttention
	cutoff := clock.Now().Add(-closedWithin)
	for _, q := range queries {
		q["statuses"], q["limit"] = all, maxAttentions
		var out struct {
			Attentions []attentionInfo `json:"attentions"`
		}
		if err := r.Call(ctx, "attention_list_attentions", q, &out); err != nil {
			if api.KindOf(err) == api.KindNotFound { // a sender linked to no contact
				continue
			}
			return nil, err
		}
		for _, x := range out.Attentions {
			if seen[x.ID] {
				continue
			}
			seen[x.ID] = true
			e := evAttention{ID: x.ID, Kind: x.Kind, Title: x.Title, Summary: x.Summary, Why: x.Why, Urgency: x.Urgency, Due: x.Due, Status: x.Status,
				Note: x.Note, MessageIDs: []string{}, UpdatedAt: x.UpdatedAt}
			if x.Person != nil {
				e.Person = x.Person.Name
			}
			for _, m := range x.Messages {
				e.MessageIDs = append(e.MessageIDs, m.ID)
			}
			switch {
			case x.Status == "open" || x.Status == "snoozed":
				active = append(active, e)
			case !connector.ParseUTC(x.UpdatedAt).Before(cutoff):
				closed = append(closed, e)
			}
		}
	}
	slices.SortStableFunc(closed, func(x, y evAttention) int { return strings.Compare(y.UpdatedAt, x.UpdatedAt) })
	active = append(active, closed...)
	return active[:min(len(active), maxAttentions)], nil
}

// reviewTitle names the chat of a review of n new messages in the case's
// conversation.
func reviewTitle(c *evidence, n int) string {
	what := "1 new message"
	if n != 1 {
		what = fmt.Sprintf("%d new messages", n)
	}
	return fmt.Sprintf("%s in %s (%s)", what, cmp.Or(c.Conversation.Name, c.Conversation.ID), c.Conversation.Network)
}

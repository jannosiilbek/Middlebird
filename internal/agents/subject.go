package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// Subject is what a request is about: what the user is looking at. Any
// of its parts may be set; none is a request about nothing on screen yet
// (a new task the user describes).
type Subject struct {
	// ConversationID is a conversation, and MessageID the message the
	// user picked in it ("" for the latest).
	ConversationID, MessageID string
	// AttentionID is the attention the user came from.
	AttentionID string
	// TaskID is a saved task, and EventID a saved calendar event.
	TaskID, EventID string
	// ContactID is a contact.
	ContactID string
}

// Key names the subject for its chats: its task, event, conversation or
// contact, or "new:" for none.
func (s Subject) Key() string {
	switch {
	case s.TaskID != "":
		return "task:" + s.TaskID
	case s.EventID != "":
		return "event:" + s.EventID
	case s.ConversationID != "":
		return "conversation:" + s.ConversationID
	case s.ContactID != "":
		return "contact:" + s.ContactID
	}
	return "new:"
}

// What a case shows of a conversation; the model reads more with
// inbox_get_messages when it needs it.
const (
	subjectMessages = 30
	subjectBody     = 4000
	// focusWindow is how far back the case finds the message the user
	// picked.
	focusWindow = 200
	// TextChars clips a message's text in a transcript.
	TextChars = 4000
)

// LocalNow is t as the model sees "now": in the user's zone, with the
// weekday.
func LocalNow(t time.Time) string {
	return t.In(connector.UserZone()).Format("Mon 2006-01-02 15:04 MST")
}

// Msg is what the model sees of one message.
type Msg struct {
	// ID is the message's ID, where the model names the messages it acts
	// on.
	ID      string `json:"id,omitempty"`
	Who     string `json:"who"`
	Me      bool   `json:"me"`
	At      string `json:"at"`
	Subject string `json:"subject,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Text    string `json:"text"`
	// Files names its attachments.
	Files []string `json:"files,omitempty"`
}

// Transcript turns messages, newest first as inbox_get_messages answers,
// into what the model sees: oldest first, with their IDs, texts clipped to
// textChars. It is never nil, so an empty one shows as [].
func Transcript(ms []messaging.MessageInfo, textChars int) []Msg {
	out := make([]Msg, 0, len(ms))
	for i := len(ms) - 1; i >= 0; i-- {
		m := ms[i]
		em := Msg{ID: m.ID, Who: cmp.Or(m.SenderName, "?"), Me: m.FromMe, At: m.Time, Text: connector.Clip(m.Text, textChars)}
		if m.FromMe {
			em.Who = "me"
		}
		if m.Email != nil {
			em.Subject = m.Email.Subject
		}
		if m.Kind != "" && m.Kind != "text" {
			em.Kind = m.Kind
		}
		em.Files = files(m)
		out = append(out, em)
	}
	return out
}

// files names m's attachments: a chat's media file, an email's parts
// other than inline images.
func files(m messaging.MessageInfo) []string {
	var out []string
	if m.Media != nil && m.Media.FileName != "" {
		out = append(out, m.Media.FileName)
	}
	if m.Email != nil {
		for _, a := range m.Email.Attachments {
			if !a.Inline && a.FileName != "" {
				out = append(out, a.FileName)
			}
		}
	}
	return out
}

// Conv is what the model sees of a conversation: who is in it and its
// latest messages, oldest first.
type Conv struct {
	ID      string   `json:"id"`
	Network string   `json:"network"`
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Members []string `json:"members,omitempty"`
	// AppURL opens the conversation in its own app, where it has a link.
	AppURL   string `json:"app_url,omitempty"`
	Messages []Msg  `json:"messages"`
	// Focus is the ID of the message the request is about: the one the
	// user picked, else the newest one there the attention links (from
	// others first), else the latest one the user got.
	Focus string `json:"focus_message_id,omitempty"`
	// Earlier is true when the conversation has older messages than these.
	Earlier bool `json:"earlier_messages,omitempty"`
}

// SeenAttention is what the model sees of an attention: what it asks,
// and the messages that carry it on any network, newest last.
type SeenAttention struct {
	ID       string        `json:"id"`
	Kind     string        `json:"kind"`
	Title    string        `json:"title"`
	Summary  string        `json:"summary,omitempty"`
	Why      string        `json:"why,omitempty"`
	Urgency  int           `json:"urgency"`
	Due      string        `json:"due,omitempty"`
	Status   string        `json:"status"`
	Messages []AttendedMsg `json:"messages"`
}

// AttendedMsg is a message an attention links, with its conversation.
type AttendedMsg struct {
	Msg
	ConversationID string `json:"conversation_id"`
	Conversation   string `json:"conversation,omitempty"`
}

// Seen is a subject as the model sees it: the conversation as a
// transcript, the attention as SeenAttention, a task, an event and a
// contact as their operations return them.
type Seen struct {
	Conversation *Conv          `json:"conversation,omitempty"`
	Attention    *SeenAttention `json:"attention,omitempty"`
	Task         map[string]any `json:"task,omitempty"`
	Event        map[string]any `json:"event,omitempty"`
	Contact      map[string]any `json:"contact,omitempty"`
}

// See reads subject s as the model sees it. A saved task made from a
// message brings its conversation along, when that can still be read.
func (r *Run) See(ctx context.Context, s Subject) (Seen, error) {
	var out Seen
	get := func(op, key, id, field string) (map[string]any, error) {
		var res map[string]json.RawMessage
		if err := r.Call(ctx, op, map[string]any{key: id}, &res); err != nil {
			return nil, err
		}
		var v map[string]any
		err := json.Unmarshal(res[field], &v)
		return v, err
	}
	var err error
	implied := false // the conversation is the saved task's, not asked for
	if s.TaskID != "" {
		if out.Task, err = get("todo_get_task", "task_id", s.TaskID, "task"); err != nil {
			return out, err
		}
		if from, ok := out.Task["from"].(map[string]any); ok && s.ConversationID == "" {
			s.ConversationID, _ = from["conversation_id"].(string)
			s.MessageID, _ = from["message_id"].(string)
			implied = true
		}
	}
	if s.EventID != "" {
		if out.Event, err = get("calendar_get_event", "event_id", s.EventID, "event"); err != nil {
			return out, err
		}
	}
	if s.ContactID != "" {
		if out.Contact, err = get("contacts_get_contact", "contact_id", s.ContactID, "contact"); err != nil {
			return out, err
		}
	}
	focus := s.MessageID
	if s.AttentionID != "" {
		if out.Attention, err = r.attention(ctx, s.AttentionID); err != nil {
			return out, err
		}
		if focus == "" {
			focus = out.Attention.focus(s.ConversationID)
		}
	}
	if s.ConversationID != "" {
		if out.Conversation, err = r.conversation(ctx, s.ConversationID, focus); err != nil && !implied {
			return out, err
		}
	}
	return out, nil
}

// focus is the newest message of conversation conv the attention links
// from others, else the newest one there it links; "" for none there.
func (a *SeenAttention) focus(conv string) string {
	var mine, others string
	for _, m := range a.Messages { // oldest first
		switch {
		case m.ConversationID != conv:
		case m.Me:
			mine = m.ID
		default:
			others = m.ID
		}
	}
	return cmp.Or(others, mine)
}

// attention reads attention id as the model sees it.
func (r *Run) attention(ctx context.Context, id string) (*SeenAttention, error) {
	var out struct {
		Attention struct {
			ID            string                       `json:"id"`
			Kind          string                       `json:"kind"`
			Title         string                       `json:"title"`
			Summary       string                       `json:"summary"`
			Why           string                       `json:"why"`
			Urgency       int                          `json:"urgency"`
			Due           string                       `json:"due"`
			Status        string                       `json:"status"`
			Conversations []messaging.ConversationInfo `json:"conversations"`
			Messages      []struct {
				ID             string                 `json:"id"`
				ConversationID string                 `json:"conversation_id"`
				FromMe         bool                   `json:"from_me"`
				Message        *messaging.MessageInfo `json:"message"`
			} `json:"messages"`
		} `json:"attention"`
	}
	if err := r.Call(ctx, "attention_get_attention", map[string]any{"attention_id": id}, &out); err != nil {
		return nil, err
	}
	x := out.Attention
	names := map[string]string{}
	for _, c := range x.Conversations {
		names[c.ID] = c.Name
	}
	a := &SeenAttention{ID: x.ID, Kind: x.Kind, Title: x.Title, Summary: x.Summary, Why: x.Why, Urgency: x.Urgency, Due: x.Due, Status: x.Status, Messages: []AttendedMsg{}}
	for _, m := range x.Messages {
		msg := Msg{ID: m.ID, Me: m.FromMe}
		if m.Message != nil {
			msg = Transcript([]messaging.MessageInfo{*m.Message}, TextChars)[0]
		}
		a.Messages = append(a.Messages, AttendedMsg{Msg: msg, ConversationID: m.ConversationID, Conversation: names[m.ConversationID]})
	}
	return a, nil
}

// conversation reads conversation id's latest messages, or, when the
// message focus is older than those, the messages from it on; with no
// focus, the latest message the user got is the focus.
func (r *Run) conversation(ctx context.Context, id, focus string) (*Conv, error) {
	type thread struct {
		Conversation *messaging.ConversationInfo `json:"conversation"`
		Participants []messaging.ParticipantInfo `json:"participants"`
		Messages     []messaging.MessageInfo     `json:"messages"`
		NextCursor   string                      `json:"next_cursor"`
	}
	read := func(limit int) (thread, error) {
		var th thread
		err := r.Call(ctx, "inbox_get_messages", map[string]any{"conversation_id": id, "limit": limit, "max_body_chars": subjectBody}, &th)
		return th, err
	}
	th, err := read(subjectMessages)
	if err != nil {
		return nil, err
	}
	has := func(ms []messaging.MessageInfo) int {
		return slices.IndexFunc(ms, func(m messaging.MessageInfo) bool { return m.ID == focus })
	}
	if focus != "" && has(th.Messages) < 0 {
		older, err := read(focusWindow)
		if err != nil {
			return nil, err
		}
		i := has(older.Messages)
		if i < 0 {
			return nil, api.NotFound("message %q is not among the conversation's latest %d messages", focus, focusWindow)
		}
		th.Messages, th.NextCursor = older.Messages[i:min(len(older.Messages), i+subjectMessages)], "more"
	}
	if focus == "" {
		for _, m := range th.Messages { // newest first
			if !m.FromMe {
				focus = m.ID
				break
			}
		}
	}
	c := &Conv{ID: id, Messages: Transcript(th.Messages, TextChars), Focus: focus, Earlier: th.NextCursor != ""}
	if x := th.Conversation; x != nil {
		c.Network, c.Type, c.Name, c.AppURL = x.Network, x.Type, x.Name, x.AppURL
	}
	for _, p := range th.Participants {
		c.Members = append(c.Members, cmp.Or(p.Name, p.ID))
	}
	return c, nil
}

package attention

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Attentions: what needs the user, each one ask or topic, linked to the
// messages that carry it in any of their conversations.

// Kinds of attention.
const (
	// KindReply: someone waits for the user's answer or decision.
	KindReply = "reply"
	// KindAct: something for the user to do, pay or send.
	KindAct = "act"
	// KindInfo: worth knowing, with nothing to do.
	KindInfo = "info"
)

// Kinds are the kinds of attention.
var Kinds = []string{KindReply, KindAct, KindInfo}

// Statuses of an attention.
const (
	StatusOpen      = "open"
	StatusSnoozed   = "snoozed"
	StatusDone      = "done"
	StatusDismissed = "dismissed"
)

// Statuses are the statuses of an attention.
var Statuses = []string{StatusOpen, StatusSnoozed, StatusDone, StatusDismissed}

// Why an attention is done.
const (
	// DoneUser: the user marked it done.
	DoneUser = "user"
	// DoneAgent: the attention agent closed it, with a note: the user's
	// reply settled it, or the ask went away.
	DoneAgent = "agent"
	// DoneTasked: the user moved it to their to-do list.
	DoneTasked = "tasked"
)

// Who made an attention.
const (
	ByAgent = "agent"
	ByUser  = "user"
)

// Attention is one ask or topic that needs the user.
type Attention struct {
	ID, Kind, Title, Summary, Why string
	// Urgency is 0 to 3.
	Urgency int
	// Due is when it is due, as todo.Due renders it ("" for none);
	// Overdue says the due date or time has passed.
	Due     string
	Overdue bool
	// LastIn is when its newest incoming message was sent.
	LastIn time.Time
	Status string
	// Moved is when its status was last set or changed.
	Moved time.Time
	// DoneReason says why it is done (Done*); Note is the closer's note,
	// for done and dismissed.
	DoneReason, Note string
	// Until is when a snoozed attention opens again.
	Until time.Time
	// TaskID is the to-do task it became.
	TaskID string
	// CreatedBy is ByAgent or ByUser, and RunID the agent's run.
	CreatedBy, RunID string
	Created, Updated time.Time
	// Links are its messages, oldest first.
	Links []Link
}

// Link is a message of an attention.
type Link struct {
	MessageID, ConversationID string
	// SenderID is the message's sender handle.
	SenderID string
	At       time.Time
	FromMe   bool
}

// personOf is the handle links are about: the sender of their newest
// incoming message, "" when they hold only the user's own.
func personOf(links []Link) string {
	for _, l := range slices.Backward(links) {
		if !l.FromMe {
			return l.SenderID
		}
	}
	return ""
}

// NewAttention is an attention to create.
type NewAttention struct {
	Kind, Title, Summary, Why string
	Urgency                   int
	// Due is todo.Due's rendering and DueAt when it becomes overdue (ms).
	Due   string
	DueAt int64
	Links []Link
	// RunID is the creating agent run; "" when the user creates it.
	RunID string
}

// Change changes an attention; nil fields and an empty Status leave what
// they name as it is.
type Change struct {
	Title, Summary, Why, Kind *string
	Urgency                   *int
	// Due and DueAt as for NewAttention; an empty Due clears it.
	Due   *string
	DueAt int64
	// Status moves it: to StatusSnoozed with Until, to StatusDone with
	// DoneReason (and TaskID for DoneTasked), and to StatusDone or
	// StatusDismissed with Note.
	Status, DoneReason, TaskID, Note string
	Until                            time.Time
	// Add links more messages.
	Add []Link
	// RunID is the changing agent run; "" when the user changes it.
	RunID string
}

const attentionCols = `id, kind, title, summary, why, urgency, due, due_ts, last_in_ts, status, moved_ts, done_reason, note, until_ts, task_id,
	created_by, run_id, created_ts, updated_ts`

func scanAttention(r sqlindex.Scanner) (Attention, error) {
	var a Attention
	var dueAt, lastIn, moved, until, created, updated int64
	err := r.Scan(&a.ID, &a.Kind, &a.Title, &a.Summary, &a.Why, &a.Urgency, &a.Due, &dueAt, &lastIn, &a.Status, &moved, &a.DoneReason, &a.Note,
		&until, &a.TaskID, &a.CreatedBy, &a.RunID, &created, &updated)
	a.Overdue = dueAt > 0 && dueAt <= now()
	a.LastIn, a.Moved, a.Until, a.Created, a.Updated = sqlindex.FromMS(lastIn), sqlindex.FromMS(moved), sqlindex.FromMS(until), sqlindex.FromMS(created), sqlindex.FromMS(updated)
	return a, err
}

// Get returns an attention with its links.
func (s *Store) Get(ctx context.Context, id string) (Attention, error) {
	a, err := scanAttention(s.db.QueryRowContext(ctx, `SELECT `+attentionCols+` FROM attentions WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	links, err := s.links(ctx, []string{id})
	a.Links = links[id]
	return a, err
}

// links are the links of the attentions ids, oldest first, by attention.
func (s *Store) links(ctx context.Context, ids []string) (map[string][]Link, error) {
	out := map[string][]Link{}
	for chunk := range slices.Chunk(ids, 400) {
		// #nosec G202 -- only placeholders are concatenated
		rows, err := s.db.QueryContext(ctx, `SELECT attention_id, message_id, conversation_id, sender_id, ts, from_me FROM attention_messages
			WHERE attention_id IN (`+sqlindex.Placeholders(len(chunk))+`) ORDER BY ts, message_id`, sqlindex.Args(chunk)...)
		err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
			var id string
			var l Link
			var ts int64
			if err := r.Scan(&id, &l.MessageID, &l.ConversationID, &l.SenderID, &ts, &l.FromMe); err != nil {
				return err
			}
			l.At = sqlindex.FromMS(ts)
			out[id] = append(out[id], l)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Create records a new open attention and marks the reviews of its
// messages attention, in one transaction. An active attention with the
// same title and exactly the same messages is returned instead, with
// created false, so a repeated call creates nothing.
func (s *Store) Create(ctx context.Context, n NewAttention) (a Attention, created bool, err error) {
	ids := linkIDs(n.Links)
	var id string
	err = s.write(ctx, func(t *txn) error {
		if id, err = same(ctx, t, n.Title, ids); err != nil || id != "" {
			return err
		}
		if err := t.bump(ctx); err != nil {
			return err
		}
		id, created = sqlindex.NewID("at_", 6), true
		by := ByAgent
		if n.RunID == "" {
			by = ByUser
		}
		ts := now()
		if _, err := t.ExecContext(ctx, `INSERT INTO attentions (id, kind, title, summary, why, urgency, due, due_ts, last_in_ts, status, moved_ts,
			created_by, run_id, created_ts, updated_ts) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, n.Kind, n.Title, n.Summary, n.Why, n.Urgency, n.Due, n.DueAt, lastIn(n.Links), StatusOpen, ts, by, n.RunID, ts, ts); err != nil {
			return err
		}
		return link(ctx, t, id, n.Links, n.RunID)
	})
	if err != nil {
		return Attention{}, false, err
	}
	a, err = s.Get(ctx, id)
	return a, created, err
}

// same is the active attention titled title that links exactly the
// messages ids, or "".
func same(ctx context.Context, t *txn, title string, ids []string) (string, error) {
	// #nosec G202 -- only placeholders are concatenated
	var id string
	err := t.QueryRowContext(ctx, `SELECT a.id FROM attentions a WHERE a.status IN ('open', 'snoozed') AND a.title = ?
		AND (SELECT COUNT(*) FROM attention_messages l WHERE l.attention_id = a.id) = ?
		AND (SELECT COUNT(*) FROM attention_messages l WHERE l.attention_id = a.id AND l.message_id IN (`+sqlindex.Placeholders(len(ids))+`)) = ?
		ORDER BY a.created_ts LIMIT 1`, append(append([]any{title, len(ids)}, sqlindex.Args(ids)...), len(ids))...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// link adds links to attention id and marks the reviews of their
// messages attention, decided by run.
func link(ctx context.Context, t *txn, id string, links []Link, run string) error {
	for _, l := range links {
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO attention_messages (attention_id, message_id, conversation_id, sender_id, ts, from_me)
			VALUES (?, ?, ?, ?, ?, ?)`, id, l.MessageID, l.ConversationID, l.SenderID, sqlindex.MS(l.At), sqlindex.B2I(l.FromMe)); err != nil {
			return err
		}
	}
	ids := linkIDs(links)
	// #nosec G202 -- only placeholders are concatenated
	_, err := t.ExecContext(ctx, `UPDATE reviews SET status = ?, reason = '', filter_id = '', run_id = ?, holder = '', claimed_ts = 0, decided_ts = ?
		WHERE message_id IN (`+sqlindex.Placeholders(len(ids))+`) AND status != ?`, append(append([]any{ReviewAttention, run, now()}, sqlindex.Args(ids)...), ReviewAttention)...)
	return err
}

// The horizon of the agent's close of an attention is, per conversation,
// the newest message the agent knew of when it closed it: of the
// attention's messages, and of the batch it was deciding (see setBatch).
// A newer message from others opens the attention again, though sent
// before the close: the agent could not have weighed it.

// horizonOf is the horizon of attention id, which the agent closed (ms by
// conversation).
func horizonOf(ctx context.Context, t *txn, id string) (map[string]int64, error) {
	out := map[string]int64{}
	rows, err := t.QueryContext(ctx, `SELECT conversation_id, ts FROM attention_horizons WHERE attention_id = ?`, id)
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var conv string
		var ts int64
		if err := r.Scan(&conv, &ts); err != nil {
			return err
		}
		out[conv] = ts
		return nil
	})
	return out, err
}

// remember records the horizon of run's close of attention id, on top of
// that of an earlier close when it stayed closed since.
func remember(ctx context.Context, t *txn, id, run string) error {
	_, err := t.ExecContext(ctx, `INSERT INTO attention_horizons (attention_id, conversation_id, ts)
		SELECT ?1, conversation_id, MAX(ts) FROM (
			SELECT conversation_id, ts FROM attention_messages WHERE attention_id = ?1
			UNION ALL
			SELECT conversation_id, ts FROM batches WHERE run_id = ?2
		) WHERE true GROUP BY conversation_id
		ON CONFLICT (attention_id, conversation_id) DO UPDATE SET ts = MAX(ts, excluded.ts)`, id, run)
	return err
}

func linkIDs(links []Link) []string {
	ids := make([]string, len(links))
	for i, l := range links {
		ids[i] = l.MessageID
	}
	return ids
}

// lastIn is when the newest incoming message of links was sent (ms), 0
// for none.
func lastIn(links []Link) int64 {
	var out int64
	for _, l := range links {
		if !l.FromMe {
			out = max(out, sqlindex.MS(l.At))
		}
	}
	return out
}

// Update changes attention id. A linked incoming message newer than its
// newest one opens it again, unless c moves it itself, when it is news to
// whoever closed or snoozed it: sent after the user did, or, after the
// agent's close, newer than its horizon in its conversation. So a
// follow-up to the user's reply that settled it opens it again, however
// much later the agent got to that reply, and a message the agent was
// deciding about when it closed it does not.
func (s *Store) Update(ctx context.Context, id string, c Change) (Attention, error) {
	err := s.write(ctx, func(t *txn) error {
		a, err := scanAttention(t.QueryRowContext(ctx, `SELECT `+attentionCols+` FROM attentions WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := t.bump(ctx); err != nil {
			return err
		}
		agentClosed := a.Status == StatusDone && a.DoneReason == DoneAgent
		var horizon map[string]int64
		if agentClosed {
			if horizon, err = horizonOf(ctx, t, id); err != nil {
				return err
			}
		}
		in, moved := sqlindex.MS(a.LastIn), sqlindex.MS(a.Moved)
		status, doneReason, note, until, taskID := a.Status, a.DoneReason, a.Note, sqlindex.MS(a.Until), a.TaskID
		reopen := func() { status, doneReason, note, until, taskID = StatusOpen, "", "", 0, "" }
		news := func(l Link) bool {
			seen := moved
			if agentClosed {
				seen = horizon[l.ConversationID]
			}
			return !l.FromMe && sqlindex.MS(l.At) > max(in, seen)
		}
		if newer := lastIn(c.Add); newer > in {
			if status != StatusOpen && slices.ContainsFunc(c.Add, news) {
				reopen()
			}
			in = newer
		}
		switch c.Status {
		case "":
		case StatusOpen:
			reopen()
		case StatusSnoozed:
			status, doneReason, note, until, taskID = StatusSnoozed, "", "", sqlindex.MS(c.Until), ""
		case StatusDone:
			status, doneReason, note, until, taskID = StatusDone, c.DoneReason, c.Note, 0, c.TaskID
		case StatusDismissed:
			status, doneReason, note, until, taskID = StatusDismissed, "", c.Note, 0, ""
		}
		if status != a.Status || c.Status != "" {
			moved = now()
		}
		kind, title, summary, why, urgency, due, dueAt := a.Kind, a.Title, a.Summary, a.Why, a.Urgency, a.Due, int64(-1)
		set(&kind, c.Kind)
		set(&title, c.Title)
		set(&summary, c.Summary)
		set(&why, c.Why)
		set(&urgency, c.Urgency)
		if c.Due != nil {
			due, dueAt = *c.Due, c.DueAt
		}
		if _, err := t.ExecContext(ctx, `UPDATE attentions SET kind = ?, title = ?, summary = ?, why = ?, urgency = ?, due = ?,
			due_ts = CASE WHEN ? < 0 THEN due_ts ELSE ? END, last_in_ts = ?, status = ?, moved_ts = ?, done_reason = ?, note = ?, until_ts = ?, task_id = ?,
			updated_ts = ? WHERE id = ?`,
			kind, title, summary, why, urgency, due, dueAt, dueAt, in, status, moved, doneReason, note, until, taskID, now(), id); err != nil {
			return err
		}
		if len(c.Add) > 0 {
			if err := link(ctx, t, id, c.Add, c.RunID); err != nil {
				return err
			}
		}
		switch stillAgentClosed := status == StatusDone && doneReason == DoneAgent; {
		case stillAgentClosed && c.Status == StatusDone:
			return remember(ctx, t, id, c.RunID)
		case agentClosed && !stillAgentClosed:
			_, err := t.ExecContext(ctx, `DELETE FROM attention_horizons WHERE attention_id = ?`, id)
			return err
		}
		return nil
	})
	if err != nil {
		return Attention{}, err
	}
	return s.Get(ctx, id)
}

func set[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

// Query selects attentions.
type Query struct {
	// Statuses are the statuses to list; empty lists the open ones.
	Statuses []string
	Kinds    []string
	// Senders, when not nil, are a person's handles: only attentions with
	// an incoming message from one of them.
	Senders []string
	// ConversationID: only attentions with a message there.
	ConversationID string
	// Sources: only attentions with a message on one of these networks.
	Sources []string
	// Networks, when not nil, are the networks the caller may read: only
	// attentions with a message there, and the other conditions hold for
	// such a message.
	Networks []string
	Limit    int
	// Cursor is the next cursor of the page before ("" for the first).
	Cursor string
}

// Counts sum up attentions of a query, whatever its statuses.
type Counts struct {
	// Open, of which Urgent (urgency 2 or more, or overdue) and Overdue;
	// Snoozed.
	Open, Urgent, Overdue, Snoozed int
	// Waiting are the messages not reviewed yet: the whole queue, on the
	// networks of the query.
	Waiting int
}

// where is q's condition on attentions a, without its statuses.
func (q Query) where() ([]string, []any) {
	where, args := []string{"1 = 1"}, []any{}
	sqlindex.In(&where, &args, "a.kind", q.Kinds)
	// has adds that a has a message l, on a network the caller may read,
	// for which cond holds.
	has := func(cond string, cargs ...any) {
		conds := []string{cond}
		onNetworks(&conds, &cargs, "l.conversation_id", q.Networks)
		where = append(where, `EXISTS (SELECT 1 FROM attention_messages l WHERE l.attention_id = a.id AND `+strings.Join(conds, " AND ")+`)`)
		args = append(args, cargs...)
	}
	if q.Networks != nil {
		has("1 = 1")
	}
	if q.Senders != nil {
		if len(q.Senders) == 0 {
			where = append(where, "0 = 1")
		} else {
			has(`l.from_me = 0 AND l.sender_id IN (`+sqlindex.Placeholders(len(q.Senders))+`)`, sqlindex.Args(q.Senders)...)
		}
	}
	if q.ConversationID != "" {
		has(`l.conversation_id = ?`, q.ConversationID)
	}
	if len(q.Sources) > 0 {
		var ors []string
		var oargs []any
		sqlindex.SourcePrefix(&ors, &oargs, "l.conversation_id", q.Sources)
		has(ors[0], oargs...)
	}
	return where, args
}

// onNetworks adds the condition that col, a conversation ID, is on one of
// nets: any network for nil, none for an empty list.
func onNetworks(where *[]string, args *[]any, col string, nets []string) {
	switch {
	case nets == nil:
	case len(nets) == 0:
		*where = append(*where, "0 = 1")
	default:
		sqlindex.SourcePrefix(where, args, col, nets)
	}
}

// overdue is the condition that attention a's due time has passed, with
// the time now (ms) as its argument.
const overdue = `(a.due_ts > 0 AND a.due_ts <= ?)`

// List returns the attentions q selects with their links, and the cursor
// of the next page ("" on the last): active ones by urgency (overdue
// counts as 2), then by their newest message, the others most recently
// changed first.
func (s *Store) List(ctx context.Context, q Query) ([]Attention, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	where, args := q.where()
	statuses := q.Statuses
	if len(statuses) == 0 {
		statuses = []string{StatusOpen}
	}
	sqlindex.In(&where, &args, "a.status", statuses)
	limit := sqlindex.ClampLimit(q.Limit, 30, 100)
	args = append(args, now(), limit+1, cur.O)
	// #nosec G202 -- only constant SQL fragments and placeholders are concatenated; all values are bound parameters.
	rows, err := s.db.QueryContext(ctx, `SELECT `+sqlindex.PrefixCols("a.", attentionCols)+` FROM attentions a WHERE `+strings.Join(where, " AND ")+`
		ORDER BY a.status IN ('open', 'snoozed') DESC,
			CASE WHEN a.status IN ('open', 'snoozed') THEN MAX(a.urgency, CASE WHEN `+overdue+` THEN 2 ELSE 0 END) END DESC,
			CASE WHEN a.status NOT IN ('open', 'snoozed') THEN a.updated_ts WHEN a.last_in_ts > 0 THEN a.last_in_ts ELSE a.created_ts END DESC,
			a.id LIMIT ? OFFSET ?`, args...)
	out, err := sqlindex.Collect(rows, err, scanAttention)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out, next = out[:limit], sqlindex.Cursor{O: cur.O + limit}.Encode()
	}
	ids := make([]string, len(out))
	for i, a := range out {
		ids[i] = a.ID
	}
	links, err := s.links(ctx, ids)
	for i := range out {
		out[i].Links = links[out[i].ID]
	}
	return out, next, err
}

// Count sums up the attentions q selects, whatever its statuses.
func (s *Store) Count(ctx context.Context, q Query) (Counts, error) {
	where, args := q.where()
	ts := now()
	var c Counts
	// #nosec G202 -- only constant SQL fragments and placeholders are concatenated; all values are bound parameters.
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(a.status = 'open'), 0), COALESCE(SUM(a.status = 'open' AND (a.urgency >= 2 OR `+overdue+`)), 0),
		COALESCE(SUM(a.status = 'open' AND `+overdue+`), 0), COALESCE(SUM(a.status = 'snoozed'), 0)
		FROM attentions a WHERE `+strings.Join(where, " AND "), append([]any{ts, ts}, args...)...).Scan(&c.Open, &c.Urgent, &c.Overdue, &c.Snoozed)
	if err != nil {
		return c, err
	}
	waiting, wargs := []string{"status IN (?, ?, ?)"}, []any{ReviewPending, ReviewQueued, ReviewReviewing}
	onNetworks(&waiting, &wargs, "conversation_id", q.Networks)
	// #nosec G202 -- only constant SQL fragments and placeholders are concatenated; all values are bound parameters.
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM reviews WHERE `+strings.Join(waiting, " AND "), wargs...).Scan(&c.Waiting)
	return c, err
}

// Wake opens the snoozed attentions whose time has come, and returns how
// many.
func (s *Store) Wake(ctx context.Context) (int, error) {
	var n int64
	err := s.write(ctx, func(t *txn) error {
		ts := now()
		var due bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM attentions WHERE status = ? AND until_ts <= ?)`, StatusSnoozed, ts).Scan(&due); err != nil || !due {
			return err
		}
		if err := t.bump(ctx); err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `UPDATE attentions SET status = ?, moved_ts = ?, until_ts = 0, updated_ts = ? WHERE status = ? AND until_ts <= ?`,
			StatusOpen, ts, ts, StatusSnoozed, ts)
		if err == nil {
			n, err = res.RowsAffected()
		}
		return err
	})
	return int(n), err
}

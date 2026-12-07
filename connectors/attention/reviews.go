package attention

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Reviews: one per message the intake admitted, the queue the attention
// agent works through and the outcome the filter or the agent reached.

// Review statuses.
const (
	// ReviewPending: admitted; its conversation's burst has not settled.
	ReviewPending = "pending"
	// ReviewQueued: waits for the attention agent.
	ReviewQueued = "queued"
	// ReviewReviewing: an agent run holds it (see Lease).
	ReviewReviewing = "reviewing"
	// ReviewSkipped: a filter, or one of the Reason* rules, skipped it.
	ReviewSkipped = "skipped"
	// ReviewAttention: an attention links it.
	ReviewAttention = "attention"
	// ReviewNoAttention: the agent found nothing that needs the user.
	ReviewNoAttention = "no_attention"
	// ReviewFailed: the agent could not review it.
	ReviewFailed = "failed"
)

// ReviewStatuses are the statuses of a review.
var ReviewStatuses = []string{ReviewPending, ReviewQueued, ReviewReviewing, ReviewSkipped, ReviewAttention, ReviewNoAttention, ReviewFailed}

// undecided are the statuses of a review not decided yet.
var undecided = []string{ReviewPending, ReviewQueued, ReviewReviewing}

// decided are the statuses of a decided review.
var decided = []string{ReviewSkipped, ReviewAttention, ReviewNoAttention, ReviewFailed}

// Why a review is skipped without a filter.
const (
	// ReasonDeleted: the message was deleted, or left the index.
	ReasonDeleted = "deleted"
	// ReasonStale: it waited for the agent longer than Window.
	ReasonStale = "stale"
	// ReasonMine: the user's own message, in a conversation where nothing
	// waits for the agent's view of it any more (see Store.watched).
	ReasonMine = "mine"
)

// Timings of the intake and the queue.
const (
	// Window is how old a message may be when the index receives it and
	// still be reviewed (outages aside, see intake), and how long a queued
	// review waits before it is stale.
	Window = 72 * time.Hour
	// Settle and MaxHold ripen a conversation's burst: the filter judges
	// its pending reviews once no new one came for Settle, or MaxHold
	// after the first.
	Settle  = 2 * time.Minute
	MaxHold = 10 * time.Minute
	// Lease is how long a claim holds its reviews; then they are queued
	// again.
	Lease = 30 * time.Minute
	// MaxBatch is the most reviews one claim takes.
	MaxBatch = 50
	// Keep is how long decided reviews are kept.
	Keep = 30 * 24 * time.Hour
)

// Review is the review of one message.
type Review struct {
	MessageID, ConversationID string
	// At is when the message was sent.
	At time.Time
	// FromMe: the user's own message, reviewed for the attentions of its
	// conversation (see Store.watched).
	FromMe bool
	Status string
	// Reason says why it was decided: the deciding filter's title (also
	// for a queued review a review filter sent), a Reason*, or the agent's
	// words; FilterID is that filter's.
	Reason, FilterID string
	// Forced: the user asked for it to be reviewed again; it skips the
	// filter, is claimed first and never goes stale.
	Forced bool
	// Holder and Claimed are who claimed it and when, while it is
	// reviewed; RunID is the agent run that claimed or decided it.
	Holder  string
	Claimed time.Time
	RunID   string
	// Seen is when it was admitted, or queued again; Decided when it was
	// decided.
	Seen, Decided time.Time
}

// verdict is a review's new status, and why.
type verdict struct {
	MessageID, Status, Reason, FilterID string
}

const reviewCols = `message_id, conversation_id, ts, from_me, status, reason, filter_id, forced, holder, claimed_ts, run_id, seen_ts, decided_ts`

func scanReview(r sqlindex.Scanner) (Review, error) {
	var v Review
	var at, claimed, seen, decided int64
	err := r.Scan(&v.MessageID, &v.ConversationID, &at, &v.FromMe, &v.Status, &v.Reason, &v.FilterID, &v.Forced, &v.Holder, &claimed, &v.RunID, &seen, &decided)
	v.At, v.Claimed, v.Seen, v.Decided = sqlindex.FromMS(at), sqlindex.FromMS(claimed), sqlindex.FromMS(seen), sqlindex.FromMS(decided)
	return v, err
}

// ReviewQuery selects reviews.
type ReviewQuery struct {
	Statuses       []string
	ConversationID string
	FilterID       string
	MessageIDs     []string
	// FromMe, when set, keeps only the user's own messages (true) or only
	// others' (false).
	FromMe *bool
	// Networks, when not nil, keeps only the conversations on these
	// networks: those the caller may read.
	Networks []string
	Limit    int
	// Cursor is the next cursor of the page before ("" for the first).
	Cursor string
}

func (q ReviewQuery) where() ([]string, []any) {
	where, args := []string{"1 = 1"}, []any{}
	onNetworks(&where, &args, "conversation_id", q.Networks)
	if q.ConversationID != "" {
		where, args = append(where, "conversation_id = ?"), append(args, q.ConversationID)
	}
	if q.FilterID != "" {
		where, args = append(where, "filter_id = ?"), append(args, q.FilterID)
	}
	if q.MessageIDs != nil {
		if len(q.MessageIDs) == 0 {
			where = append(where, "0 = 1")
		}
		sqlindex.In(&where, &args, "message_id", q.MessageIDs)
	}
	if q.FromMe != nil {
		where, args = append(where, "from_me = ?"), append(args, sqlindex.B2I(*q.FromMe))
	}
	return where, args
}

// Reviews returns the reviews q selects, the newest messages first, and
// the cursor of the next page ("" on the last).
func (s *Store) Reviews(ctx context.Context, q ReviewQuery) ([]Review, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	where, args := q.where()
	sqlindex.In(&where, &args, "status", q.Statuses)
	if cur.K != "" {
		where, args = append(where, "(ts < ? OR (ts = ? AND message_id < ?))"), append(args, cur.T, cur.T, cur.K)
	}
	limit := sqlindex.ClampLimit(q.Limit, 50, 200)
	// #nosec G202 -- only constant SQL fragments and placeholders are concatenated; all values are bound parameters.
	rows, err := s.db.QueryContext(ctx, `SELECT `+reviewCols+` FROM reviews WHERE `+strings.Join(where, " AND ")+`
		ORDER BY ts DESC, message_id DESC LIMIT ?`, append(args, limit+1)...)
	out, err := sqlindex.Collect(rows, err, scanReview)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		l := out[limit-1]
		next = sqlindex.Cursor{T: sqlindex.MS(l.At), K: l.MessageID}.Encode()
	}
	return out, next, nil
}

// ReviewCounts counts the reviews q selects by status, whatever its
// statuses.
func (s *Store) ReviewCounts(ctx context.Context, q ReviewQuery) (map[string]int, error) {
	where, args := q.where()
	// #nosec G202 -- only constant SQL fragments and placeholders are concatenated; all values are bound parameters.
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM reviews WHERE `+strings.Join(where, " AND ")+` GROUP BY status`, args...)
	out := map[string]int{}
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var status string
		var n int
		err := r.Scan(&status, &n)
		out[status] = n
		return err
	})
	return out, err
}

// AttentionsOf returns the attentions that link each of the messages ids,
// by message.
func (s *Store) AttentionsOf(ctx context.Context, ids []string) (map[string][]string, error) {
	out := map[string][]string{}
	for chunk := range slices.Chunk(ids, 400) {
		// #nosec G202 -- only placeholders are concatenated
		rows, err := s.db.QueryContext(ctx, `SELECT message_id, attention_id FROM attention_messages WHERE message_id IN (`+sqlindex.Placeholders(len(chunk))+`)
			ORDER BY attention_id`, sqlindex.Args(chunk)...)
		err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
			var m, a string
			err := r.Scan(&m, &a)
			out[m] = append(out[m], a)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// watched returns which of the conversations ids have an active
// attention, or a message from others that an agent run is reviewing:
// there the user's own messages are reviewed too, for what they settle.
func (s *Store) watched(ctx context.Context, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for chunk := range slices.Chunk(ids, 400) {
		in := sqlindex.Placeholders(len(chunk))
		// #nosec G202 -- only placeholders are concatenated
		convs, err := sqlindex.QueryStrings(ctx, s.db, `SELECT l.conversation_id FROM attention_messages l JOIN attentions a ON a.id = l.attention_id
			WHERE a.status IN ('open', 'snoozed') AND l.conversation_id IN (`+in+`)
			UNION SELECT conversation_id FROM reviews WHERE status = 'reviewing' AND from_me = 0 AND conversation_id IN (`+in+`)`,
			append(sqlindex.Args(chunk), sqlindex.Args(chunk)...)...)
		if err != nil {
			return nil, err
		}
		for _, c := range convs {
			out[c] = true
		}
	}
	return out, nil
}

// --- the intake (see intake.go) ---

// intakeState is how far the intake has got.
type intakeState struct {
	// Seq is the index seq it has read up to; Seeded says it has one.
	Seq    int64
	Seeded bool
	// Pass is when it last passed (ms).
	Pass int64
	// Gaps are the outages it admits late messages from, [from, to] (ms).
	Gaps [][2]int64
}

func (s *Store) intakeState(ctx context.Context) (intakeState, error) {
	var st intakeState
	var err error
	if st.Seeded, err = meta(ctx, s.db, keySeq, &st.Seq); err != nil {
		return st, err
	}
	if _, err = meta(ctx, s.db, keyPass, &st.Pass); err != nil {
		return st, err
	}
	_, err = meta(ctx, s.db, keyGaps, &st.Gaps)
	return st, err
}

// admit adds a review, seen now, for each message of as that has none,
// and saves the intake's state, in one transaction. The review is pending,
// or attention for a message an attention links already (the agent may
// link what arrived while it read a conversation).
func (s *Store) admit(ctx context.Context, as []messaging.Arrival, st intakeState) error {
	return s.write(ctx, func(t *txn) error {
		ts := now()
		for _, a := range as {
			res, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO reviews (message_id, conversation_id, ts, from_me, status, seen_ts, decided_ts)
				SELECT ?1, ?2, ?3, ?4, CASE WHEN l.linked THEN ?5 ELSE ?6 END, ?7, CASE WHEN l.linked THEN ?7 ELSE 0 END
				FROM (SELECT EXISTS (SELECT 1 FROM attention_messages WHERE message_id = ?1) AS linked) l`,
				a.ID, a.ConversationID, sqlindex.MS(a.Time), sqlindex.B2I(a.FromMe), ReviewAttention, ReviewPending, ts)
			if err != nil {
				return err
			}
			if err := t.changed(ctx, res); err != nil {
				return err
			}
		}
		if err := setMeta(ctx, t, keySeq, st.Seq); err != nil {
			return err
		}
		if err := setMeta(ctx, t, keyPass, st.Pass); err != nil {
			return err
		}
		return setMeta(ctx, t, keyGaps, st.Gaps)
	})
}

// ripe returns the pending reviews of the conversations whose burst has
// settled at now (see Settle and MaxHold).
func (s *Store) ripe(ctx context.Context, at time.Time) ([]Review, error) {
	// #nosec G202 -- only constant column names are concatenated; all values are bound parameters.
	rows, err := s.db.QueryContext(ctx, `SELECT `+sqlindex.PrefixCols("r.", reviewCols)+` FROM reviews r
		JOIN (SELECT conversation_id FROM reviews WHERE status = ? GROUP BY conversation_id HAVING MAX(seen_ts) <= ? OR MIN(seen_ts) <= ?) b
			ON b.conversation_id = r.conversation_id
		WHERE r.status = ? ORDER BY r.conversation_id, r.ts LIMIT 5000`,
		ReviewPending, sqlindex.MS(at.Add(-Settle)), sqlindex.MS(at.Add(-MaxHold)), ReviewPending)
	return sqlindex.Collect(rows, err, scanReview)
}

// decide records verdicts on pending reviews. A review that is no longer
// pending (an attention linked it, or the user asked to review it again)
// keeps what it has.
func (s *Store) decide(ctx context.Context, vs []verdict) error {
	return s.write(ctx, func(t *txn) error {
		for _, v := range vs {
			res, err := t.ExecContext(ctx, `UPDATE reviews SET status = ?, reason = ?, filter_id = ?, decided_ts = ? WHERE message_id = ? AND status = ?`,
				v.Status, v.Reason, v.FilterID, decidedAt(v.Status), v.MessageID, ReviewPending)
			if err != nil {
				return err
			}
			if err := t.changed(ctx, res); err != nil {
				return err
			}
		}
		return nil
	})
}

// decidedAt is the decided time of a review moving to status now: 0 while
// it is undecided.
func decidedAt(status string) int64 {
	if slices.Contains(undecided, status) {
		return 0
	}
	return now()
}

// --- the queue ---

// next returns the queued reviews to claim next, of conversations on nets
// (see onNetworks): those of the conversation with a forced one, else of
// the one queued longest, forced ones first and then by message time, at
// most MaxBatch.
func (s *Store) next(ctx context.Context, nets []string) ([]Review, error) {
	where, args := []string{"status = ?"}, []any{ReviewQueued}
	onNetworks(&where, &args, "conversation_id", nets)
	var conv string
	// #nosec G202 -- only constant SQL fragments and placeholders are concatenated; all values are bound parameters.
	err := s.db.QueryRowContext(ctx, `SELECT conversation_id FROM reviews WHERE `+strings.Join(where, " AND ")+` ORDER BY forced DESC, seen_ts, ts LIMIT 1`,
		args...).Scan(&conv)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+reviewCols+` FROM reviews WHERE status = ? AND conversation_id = ? ORDER BY forced DESC, ts, message_id LIMIT ?`,
		ReviewQueued, conv, MaxBatch)
	return sqlindex.Collect(rows, err, scanReview)
}

// take claims reviews for holder and run by their verdicts: a skip is
// recorded as the filter's, a queued one is claimed. Only reviews still
// queued change. It returns the IDs it claimed, which are run's batch from
// then on (see setBatch).
func (s *Store) take(ctx context.Context, vs []verdict, holder, run string) ([]string, error) {
	var claimed []string
	err := s.write(ctx, func(t *txn) error {
		ts := now()
		for _, v := range vs {
			status, by, claimedAt, runID, decided := ReviewReviewing, holder, ts, run, int64(0)
			if v.Status != ReviewQueued {
				status, by, claimedAt, runID, decided = v.Status, "", 0, "", ts
			}
			res, err := t.ExecContext(ctx, `UPDATE reviews SET status = ?, reason = ?, filter_id = ?, holder = ?, claimed_ts = ?, run_id = ?, decided_ts = ?
				WHERE message_id = ? AND status = ?`, status, v.Reason, v.FilterID, by, claimedAt, runID, decided, v.MessageID, ReviewQueued)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n > 0 && status == ReviewReviewing {
				claimed = append(claimed, v.MessageID)
			}
			if err := t.changed(ctx, res); err != nil {
				return err
			}
		}
		if run == "" || len(claimed) == 0 {
			return nil
		}
		return setBatch(ctx, t, run, claimed, ts)
	})
	return claimed, err
}

// A run's batch is the reviews it decides: those of its latest claim,
// less those it gave back (release), such as the ones its case had no room
// for. It is recorded apart from the reviews, which change meanwhile
// (another caller links one, the user asks for one to be reviewed again,
// the lease runs out while the Mac sleeps), so the agent's close of an
// attention knows what it was deciding (see remember). The sweep drops
// batches after Keep.

// setBatch records claimed, the reviews run claimed at at, as its batch.
func setBatch(ctx context.Context, t *txn, run string, claimed []string, at int64) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM batches WHERE run_id = ?`, run); err != nil {
		return err
	}
	// #nosec G202 -- only placeholders are concatenated
	_, err := t.ExecContext(ctx, `INSERT INTO batches (run_id, message_id, conversation_id, ts, claimed_ts)
		SELECT ?, message_id, conversation_id, ts, ? FROM reviews WHERE message_id IN (`+sqlindex.Placeholders(len(claimed))+`)`,
		append([]any{run, at}, sqlindex.Args(claimed)...)...)
	return err
}

// conclude records the outcome holder reached on the reviews ids it
// holds, no_attention or failed with reason, as the agent's decision (no
// filter's). One whose message an attention links ends attention, as
// admit decides: it was linked before it was sent to the agent again. The
// others stay as they are (an attention linked them, or the lease ran
// out).
func (s *Store) conclude(ctx context.Context, ids []string, holder, status, reason string) error {
	return s.write(ctx, func(t *txn) error {
		const linked = `EXISTS (SELECT 1 FROM attention_messages l WHERE l.message_id = reviews.message_id)`
		// #nosec G202 -- only constant SQL fragments and placeholders are concatenated
		res, err := t.ExecContext(ctx, `UPDATE reviews SET status = CASE WHEN `+linked+` THEN ? ELSE ? END,
			reason = CASE WHEN `+linked+` THEN '' ELSE ? END, filter_id = '', holder = '', claimed_ts = 0, decided_ts = ?
			WHERE message_id IN (`+sqlindex.Placeholders(len(ids))+`) AND status = ? AND holder = ?`,
			append(append([]any{ReviewAttention, status, reason, now()}, sqlindex.Args(ids)...), ReviewReviewing, holder)...)
		if err != nil {
			return err
		}
		return t.changed(ctx, res)
	})
}

// release queues the reviews ids that holder claimed again; an agent run
// (whose holder is the run, see holderOf) gives them back from its batch,
// whatever became of them meanwhile.
func (s *Store) release(ctx context.Context, ids []string, holder string) error {
	return s.write(ctx, func(t *txn) error {
		// #nosec G202 -- only placeholders are concatenated
		res, err := t.ExecContext(ctx, `UPDATE reviews SET status = ?, holder = '', claimed_ts = 0, run_id = ''
			WHERE message_id IN (`+sqlindex.Placeholders(len(ids))+`) AND status = ? AND holder = ?`,
			append(append([]any{ReviewQueued}, sqlindex.Args(ids)...), ReviewReviewing, holder)...)
		if err != nil {
			return err
		}
		if err := t.changed(ctx, res); err != nil {
			return err
		}
		// #nosec G202 -- only placeholders are concatenated
		_, err = t.ExecContext(ctx, `DELETE FROM batches WHERE run_id = ? AND message_id IN (`+sqlindex.Placeholders(len(ids))+`)`,
			append([]any{holder}, sqlindex.Args(ids)...)...)
		return err
	})
}

// requeue queues the reviews of messages rs again, forced, creating those
// that do not exist (from rs's conversation, time and sender). A review an
// agent run holds stays with it; requeue returns the IDs of those.
func (s *Store) requeue(ctx context.Context, rs []Review) ([]string, error) {
	var held []string
	err := s.write(ctx, func(t *txn) error {
		ts := now()
		for _, r := range rs {
			res, err := t.ExecContext(ctx, `INSERT INTO reviews (message_id, conversation_id, ts, from_me, status, forced, seen_ts) VALUES (?, ?, ?, ?, ?, 1, ?)
				ON CONFLICT (message_id) DO UPDATE SET status = excluded.status, forced = 1, reason = '', filter_id = '', holder = '', claimed_ts = 0, run_id = '',
					seen_ts = excluded.seen_ts, decided_ts = 0 WHERE reviews.status != ?`,
				r.MessageID, r.ConversationID, sqlindex.MS(r.At), sqlindex.B2I(r.FromMe), ReviewQueued, ts, ReviewReviewing)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				held = append(held, r.MessageID)
			}
			if err := t.changed(ctx, res); err != nil {
				return err
			}
		}
		return nil
	})
	return held, err
}

// expire queues the reviews claimed at or before before again: those whose
// lease ran out, or every claim when Middlebird starts, as no run outlives it.
func (s *Store) expire(ctx context.Context, before time.Time) error {
	return s.write(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, `UPDATE reviews SET status = ?, holder = '', claimed_ts = 0, run_id = '' WHERE status = ? AND claimed_ts <= ?`,
			ReviewQueued, ReviewReviewing, sqlindex.MS(before))
		if err != nil {
			return err
		}
		return t.changed(ctx, res)
	})
}

// sweep skips queued reviews seen Window before at as stale (forced ones
// wait) and deletes decided reviews, and batches, older than Keep.
func (s *Store) sweep(ctx context.Context, at time.Time) error {
	return s.write(ctx, func(t *txn) error {
		res, err := t.ExecContext(ctx, `UPDATE reviews SET status = ?, reason = ?, filter_id = '', decided_ts = ? WHERE status = ? AND forced = 0 AND seen_ts <= ?`,
			ReviewSkipped, ReasonStale, sqlindex.MS(at), ReviewQueued, sqlindex.MS(at.Add(-Window)))
		if err != nil {
			return err
		}
		if err := t.changed(ctx, res); err != nil {
			return err
		}
		// #nosec G202 -- only placeholders are concatenated
		res, err = t.ExecContext(ctx, `DELETE FROM reviews WHERE status IN (`+sqlindex.Placeholders(len(decided))+`) AND decided_ts <= ?`,
			append(sqlindex.Args(decided), sqlindex.MS(at.Add(-Keep)))...)
		if err != nil {
			return err
		}
		if err := t.changed(ctx, res); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM batches WHERE claimed_ts <= ?`, sqlindex.MS(at.Add(-Keep)))
		return err
	})
}

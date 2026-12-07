package telegram

import (
	"context"
	"errors"

	"github.com/gotd/td/telegram/updates"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// state is Telegram-specific persistent state in telegram.db: the updates
// engine's pts/qts/seq (so no update is lost across restarts), access hashes
// needed to address peers, and per-conversation backfill progress.
type state struct{ sqlindex.StateDB }

const stateSchema = sqlindex.KVSchema + `
CREATE TABLE IF NOT EXISTS update_state (
	user_id INTEGER PRIMARY KEY,
	pts INTEGER NOT NULL, qts INTEGER NOT NULL, date INTEGER NOT NULL, seq INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS channel_pts (
	user_id INTEGER NOT NULL, channel_id INTEGER NOT NULL, pts INTEGER NOT NULL,
	PRIMARY KEY (user_id, channel_id)
);
CREATE TABLE IF NOT EXISTS access_hashes (
	user_id INTEGER NOT NULL, kind TEXT NOT NULL, peer_id INTEGER NOT NULL, hash INTEGER NOT NULL,
	PRIMARY KEY (user_id, kind, peer_id)
);
CREATE TABLE IF NOT EXISTS backfill (
	conversation_id TEXT PRIMARY KEY,
	oldest_id INTEGER NOT NULL DEFAULT 0,
	complete INTEGER NOT NULL DEFAULT 0,
	fetched INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS message_index (
	native_id INTEGER PRIMARY KEY,
	conversation_id TEXT NOT NULL
);
`

func openState(ctx context.Context, path string) (*state, error) {
	db, err := sqlindex.OpenState(ctx, path, stateSchema, "telegram")
	if err != nil {
		return nil, err
	}
	return &state{db}, nil
}

// --- updates.StateStorage ---

var _ updates.StateStorage = (*state)(nil)
var _ updates.ChannelAccessHasher = (*state)(nil)
var _ updates.UserAccessHasher = (*state)(nil)

func (s *state) GetState(ctx context.Context, userID int64) (updates.State, bool, error) {
	var st updates.State
	ok, err := sqlindex.Found(s.QueryRowContext(ctx, `SELECT pts, qts, date, seq FROM update_state WHERE user_id = ?`, userID).Scan(&st.Pts, &st.Qts, &st.Date, &st.Seq))
	return st, ok, err
}

func (s *state) SetState(ctx context.Context, userID int64, st updates.State) error {
	_, err := s.ExecContext(ctx, `INSERT INTO update_state (user_id, pts, qts, date, seq) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET pts = excluded.pts, qts = excluded.qts, date = excluded.date, seq = excluded.seq`,
		userID, st.Pts, st.Qts, st.Date, st.Seq)
	return err
}

func (s *state) setField(ctx context.Context, userID int64, field string, v int) error {
	res, err := s.ExecContext(ctx, `UPDATE update_state SET `+field+` = ? WHERE user_id = ?`, v, userID) // #nosec G202 -- field is a constant column name
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("update state not initialised")
	}
	return nil
}

func (s *state) SetPts(ctx context.Context, userID int64, v int) error {
	return s.setField(ctx, userID, "pts", v)
}
func (s *state) SetQts(ctx context.Context, userID int64, v int) error {
	return s.setField(ctx, userID, "qts", v)
}
func (s *state) SetDate(ctx context.Context, userID int64, v int) error {
	return s.setField(ctx, userID, "date", v)
}
func (s *state) SetSeq(ctx context.Context, userID int64, v int) error {
	return s.setField(ctx, userID, "seq", v)
}

func (s *state) SetDateSeq(ctx context.Context, userID int64, date, seq int) error {
	_, err := s.ExecContext(ctx, `UPDATE update_state SET date = ?, seq = ? WHERE user_id = ?`, date, seq, userID)
	return err
}

func (s *state) GetChannelPts(ctx context.Context, userID, channelID int64) (int, bool, error) {
	var pts int
	ok, err := sqlindex.Found(s.QueryRowContext(ctx, `SELECT pts FROM channel_pts WHERE user_id = ? AND channel_id = ?`, userID, channelID).Scan(&pts))
	return pts, ok, err
}

func (s *state) SetChannelPts(ctx context.Context, userID, channelID int64, pts int) error {
	_, err := s.ExecContext(ctx, `INSERT INTO channel_pts (user_id, channel_id, pts) VALUES (?, ?, ?)
		ON CONFLICT (user_id, channel_id) DO UPDATE SET pts = excluded.pts`, userID, channelID, pts)
	return err
}

func (s *state) ForEachChannels(ctx context.Context, userID int64, f func(ctx context.Context, channelID int64, pts int) error) error {
	type cp struct {
		id  int64
		pts int
	}
	// Collect reads every row before f runs, as f may write to this file.
	rows, err := s.QueryContext(ctx, `SELECT channel_id, pts FROM channel_pts WHERE user_id = ?`, userID)
	all, err := sqlindex.Collect(rows, err, func(r sqlindex.Scanner) (cp, error) {
		var c cp
		err := r.Scan(&c.id, &c.pts)
		return c, err
	})
	if err != nil {
		return err
	}
	for _, c := range all {
		if err := f(ctx, c.id, c.pts); err != nil {
			return err
		}
	}
	return nil
}

// --- access hashes ---

func (s *state) setHash(ctx context.Context, userID int64, kind string, peerID, hash int64) error {
	_, err := s.ExecContext(ctx, `INSERT INTO access_hashes (user_id, kind, peer_id, hash) VALUES (?, ?, ?, ?)
		ON CONFLICT (user_id, kind, peer_id) DO UPDATE SET hash = excluded.hash`, userID, kind, peerID, hash)
	return err
}

func (s *state) getHash(ctx context.Context, userID int64, kind string, peerID int64) (int64, bool, error) {
	var h int64
	ok, err := sqlindex.Found(s.QueryRowContext(ctx, `SELECT hash FROM access_hashes WHERE user_id = ? AND kind = ? AND peer_id = ?`, userID, kind, peerID).Scan(&h))
	return h, ok, err
}

func (s *state) SetChannelAccessHash(ctx context.Context, userID, channelID, hash int64) error {
	return s.setHash(ctx, userID, "channel", channelID, hash)
}

func (s *state) GetChannelAccessHash(ctx context.Context, userID, channelID int64) (int64, bool, error) {
	return s.getHash(ctx, userID, "channel", channelID)
}

func (s *state) SetUserAccessHash(ctx context.Context, userID, targetID, hash int64) error {
	return s.setHash(ctx, userID, "user", targetID, hash)
}

func (s *state) GetUserAccessHash(ctx context.Context, userID, targetID int64) (int64, bool, error) {
	return s.getHash(ctx, userID, "user", targetID)
}

// --- backfill progress ---

type backfillState struct {
	OldestID int
	Complete bool
	Fetched  int
}

func (s *state) backfill(ctx context.Context, convID string) (backfillState, error) {
	var b backfillState
	var complete int
	err := s.QueryRowContext(ctx, `SELECT oldest_id, complete, fetched FROM backfill WHERE conversation_id = ?`, convID).Scan(&b.OldestID, &complete, &b.Fetched)
	if ok, err := sqlindex.Found(err); !ok {
		return b, err
	}
	b.Complete = complete == 1
	return b, nil
}

func (s *state) setBackfill(ctx context.Context, convID string, b backfillState) error {
	_, err := s.ExecContext(ctx, `INSERT INTO backfill (conversation_id, oldest_id, complete, fetched) VALUES (?, ?, ?, ?)
		ON CONFLICT (conversation_id) DO UPDATE SET oldest_id = excluded.oldest_id, complete = excluded.complete, fetched = excluded.fetched`,
		convID, b.OldestID, sqlindex.B2I(b.Complete), b.Fetched)
	return err
}

package linkedin

import (
	"context"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// state is LinkedIn-specific persistent state in linkedin.db: the full URNs
// behind Middlebird's short IDs (needed to send and reply), per-conversation
// history paging cursors, the feed posts shared in messages, and small
// key/value items such as the conversations sync token.
type state struct{ sqlindex.StateDB }

const stateSchema = sqlindex.KVSchema + `
CREATE TABLE IF NOT EXISTS urns (
	id  TEXT PRIMARY KEY,
	urn TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS backfill (
	conversation_id TEXT PRIMARY KEY,
	prev_cursor     TEXT NOT NULL DEFAULT '',
	complete        INTEGER NOT NULL DEFAULT 0,
	fetched         INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS posts (
	urn    TEXT PRIMARY KEY,
	author TEXT NOT NULL DEFAULT '',
	text   TEXT NOT NULL DEFAULT ''
);
`

func openState(ctx context.Context, path string) (*state, error) {
	db, err := sqlindex.OpenState(ctx, path, stateSchema, "linkedin")
	if err != nil {
		return nil, err
	}
	return &state{db}, nil
}

func (s *state) setURN(ctx context.Context, id, urn string) error {
	_, err := s.ExecContext(ctx, `INSERT INTO urns (id, urn) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET urn = excluded.urn`, id, urn)
	return err
}

func (s *state) urn(ctx context.Context, id string) (string, bool, error) {
	var u string
	ok, err := sqlindex.Found(s.QueryRowContext(ctx, `SELECT urn FROM urns WHERE id = ?`, id).Scan(&u))
	return u, ok, err
}

// idOf returns the Middlebird ID stored for a full URN.
func (s *state) idOf(ctx context.Context, urn string) (string, bool, error) {
	var id string
	ok, err := sqlindex.Found(s.QueryRowContext(ctx, `SELECT id FROM urns WHERE urn = ?`, urn).Scan(&id))
	return id, ok, err
}

type backfillState struct {
	PrevCursor string
	Complete   bool
	Fetched    int
}

func (s *state) backfill(ctx context.Context, convID string) (backfillState, error) {
	var b backfillState
	var complete int
	err := s.QueryRowContext(ctx, `SELECT prev_cursor, complete, fetched FROM backfill WHERE conversation_id = ?`, convID).Scan(&b.PrevCursor, &complete, &b.Fetched)
	if ok, err := sqlindex.Found(err); !ok {
		return b, err
	}
	b.Complete = complete == 1
	return b, nil
}

func (s *state) setBackfill(ctx context.Context, convID string, b backfillState) error {
	_, err := s.ExecContext(ctx, `INSERT INTO backfill (conversation_id, prev_cursor, complete, fetched) VALUES (?, ?, ?, ?)
		ON CONFLICT (conversation_id) DO UPDATE SET prev_cursor = excluded.prev_cursor, complete = excluded.complete, fetched = excluded.fetched`,
		convID, b.PrevCursor, sqlindex.B2I(b.Complete), b.Fetched)
	return err
}

// sharedPost is a feed post shared in a message, as LinkedIn showed it
// when Middlebird fetched it.
type sharedPost struct {
	Author string
	Text   string
}

func (s *state) setPost(ctx context.Context, urn string, p sharedPost) error {
	_, err := s.ExecContext(ctx, `INSERT INTO posts (urn, author, text) VALUES (?, ?, ?)
		ON CONFLICT (urn) DO UPDATE SET author = excluded.author, text = excluded.text`, urn, p.Author, p.Text)
	return err
}

func (s *state) post(ctx context.Context, urn string) (sharedPost, bool, error) {
	var p sharedPost
	ok, err := sqlindex.Found(s.QueryRowContext(ctx, `SELECT author, text FROM posts WHERE urn = ?`, urn).Scan(&p.Author, &p.Text))
	return p, ok, err
}

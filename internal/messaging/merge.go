package messaging

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// MergeCount is how many rows of one network a merge copies.
type MergeCount struct {
	Network       string
	Conversations int
	Participants  int
	People        int
	Messages      int
	Meta          int
}

// MergeReport describes a merge into the shared index.
type MergeReport struct {
	Path     string
	DryRun   bool
	Networks []MergeCount
	Took     time.Duration
}

var mergeTables = []struct {
	name, count string
}{
	{"conversations", `SELECT COUNT(*) FROM src.conversations`},
	{"participants", `SELECT COUNT(*) FROM src.participants`},
	{"people", `SELECT COUNT(*) FROM src.people`},
	{"messages", `SELECT COUNT(*) FROM src.messages`},
	{"meta", `SELECT COUNT(*) FROM src.meta WHERE key NOT IN ('change_seq', 'schema_version')`},
}

// MergeIntoIndex copies the per-connector messages.db of each network into
// a new shared index at IndexPath(dataDir). The connectors' own files are
// only read and stay in place, so deleting the index rolls back. It refuses
// to run when the index already exists. The caller must make sure nothing
// is writing to the connector files (middlebird serve stopped).
//
// IDs are kept. Messages get new change sequences, in their original order
// per network.
func MergeIntoIndex(ctx context.Context, dataDir string, networks []string, dryRun bool) (MergeReport, error) {
	start := time.Now()
	final := IndexPath(dataDir)
	rep := MergeReport{Path: final, DryRun: dryRun}
	if _, err := os.Stat(final); err == nil {
		return rep, fmt.Errorf("%s already exists; the merge has been done", final)
	}
	tmp := final + ".tmp"
	if !dryRun {
		if err := os.MkdirAll(filepath.Dir(final), 0o700); err != nil {
			return rep, err
		}
		if err := sqlindex.Remove(tmp); err != nil {
			return rep, err
		}
	} else {
		tmp = ":memory:"
	}
	var dst *Store
	var err error
	if dryRun {
		dst, err = OpenMemory(ctx)
	} else {
		dst, err = Open(ctx, tmp)
	}
	if err != nil {
		return rep, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = dst.Close()
		}
	}()
	// One connection, so ATTACH applies to every statement below.
	conn, err := dst.sh.Write.Conn(ctx)
	if err != nil {
		return rep, err
	}
	defer func() { _ = conn.Close() }()

	for _, net := range networks {
		src := filepath.Join(dataDir, "connectors", net, LegacyFile)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		attach := `ATTACH DATABASE ? AS src`
		if dryRun {
			// Read only: serve may be running.
			src = "file:" + src + "?mode=ro"
		}
		if _, err := conn.ExecContext(ctx, attach, src); err != nil {
			return rep, fmt.Errorf("attach %s: %w", src, err)
		}
		mc, err := mergeOne(ctx, conn, net, dryRun)
		_, derr := conn.ExecContext(ctx, `DETACH DATABASE src`)
		if err != nil {
			return rep, fmt.Errorf("%s: %w", net, err)
		}
		if derr != nil {
			return rep, derr
		}
		rep.Networks = append(rep.Networks, mc)
	}
	rep.Took = time.Since(start)
	if dryRun {
		return rep, nil
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('change_seq', (SELECT CAST(COALESCE(MAX(change_seq), 0) AS TEXT) FROM messages))
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`); err != nil {
		return rep, err
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO messages_fts (messages_fts) VALUES ('integrity-check')`); err != nil {
		return rep, fmt.Errorf("full-text index check: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return rep, err
	}
	_ = conn.Close()
	closed = true
	if err := dst.Close(); err != nil {
		return rep, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(tmp + suffix)
	}
	if err := os.Rename(tmp, final); err != nil {
		return rep, err
	}
	rep.Took = time.Since(start)
	return rep, nil
}

func mergeOne(ctx context.Context, conn *sql.Conn, net string, dryRun bool) (MergeCount, error) {
	mc := MergeCount{Network: net}
	counts := map[string]*int{"conversations": &mc.Conversations, "participants": &mc.Participants, "people": &mc.People, "messages": &mc.Messages, "meta": &mc.Meta}
	for _, t := range mergeTables {
		if err := conn.QueryRowContext(ctx, t.count).Scan(counts[t.name]); err != nil {
			return mc, err
		}
	}
	if dryRun {
		return mc, nil
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return mc, err
	}
	defer func() { _ = tx.Rollback() }()
	var base int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(change_seq), 0) FROM messages`).Scan(&base); err != nil {
		return mc, err
	}
	stmts := []string{
		`INSERT INTO people (id, name, name_rank) SELECT id, name, name_rank FROM src.people`,
		`INSERT INTO conversations (id, network, type, name, name_rank, unread_count, archived, net_unread, net_archived, last_message_at)
			SELECT id, network, type, name, name_rank, unread_count, archived, unread_count, archived, last_message_at FROM src.conversations`,
		`INSERT INTO participants (conversation_id, person_id, is_admin) SELECT conversation_id, person_id, is_admin FROM src.participants`,
		`INSERT INTO messages (id, conversation_id, sender_id, sender_name, from_me, ts, kind, text, reply_to,
				media_mime, media_file_name, media_size, media_duration, has_media, edited, deleted, change_seq)
			SELECT id, conversation_id, sender_id, sender_name, from_me, ts, kind, text, reply_to,
				media_mime, media_file_name, media_size, media_duration, has_media, edited, deleted,
				?1 + ROW_NUMBER() OVER (ORDER BY change_seq, seq)
			FROM src.messages ORDER BY seq`,
		`INSERT INTO meta (key, value) SELECT ?2 || ':' || key, value FROM src.meta WHERE key NOT IN ('change_seq', 'schema_version')`,
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q, base, net); err != nil {
			return mc, fmt.Errorf("%w (in %.40s…)", err, q)
		}
	}
	// Every row must have arrived.
	checks := []struct {
		what string
		q    string
		want int
	}{
		{"conversations", `SELECT COUNT(*) FROM conversations WHERE id IN (SELECT id FROM src.conversations)`, mc.Conversations},
		{"participants", `SELECT COUNT(*) FROM participants p JOIN src.participants s USING (conversation_id, person_id)`, mc.Participants},
		{"people", `SELECT COUNT(*) FROM people WHERE id IN (SELECT id FROM src.people)`, mc.People},
		{"messages", `SELECT COUNT(*) FROM messages WHERE id IN (SELECT id FROM src.messages)`, mc.Messages},
	}
	for _, c := range checks {
		var got int
		if err := tx.QueryRowContext(ctx, c.q).Scan(&got); err != nil {
			return mc, err
		}
		if got != c.want {
			return mc, fmt.Errorf("%s: copied %d of %d rows", c.what, got, c.want)
		}
	}
	return mc, tx.Commit()
}

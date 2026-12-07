package messaging

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// The shared index is one SQLite file, <data dir>/index/index.db, holding
// every messaging connector's conversations and messages. While it exists,
// connectors use it through OpenNetwork instead of their own messages.db,
// so search and people lookups can span networks. `middlebird index migrate`
// creates it from the per-connector files.

const (
	// IndexFile is the shared index's file name.
	IndexFile = "index.db"
	// LegacyFile is a connector's own message store.
	LegacyFile = "messages.db"
)

// IndexPath is the shared index of the Middlebird data dir dataDir.
func IndexPath(dataDir string) string { return sqlindex.IndexPath(dataDir, IndexFile) }

// ErrNoIndex is returned by OpenIndex while the shared index does not
// exist yet (before `middlebird index merge`).
var ErrNoIndex = errors.New("no shared index")

// OpenIndex opens the shared index of the Middlebird data dir dataDir, or
// returns ErrNoIndex.
func OpenIndex(ctx context.Context, dataDir string) (*Store, error) {
	p := IndexPath(dataDir)
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoIndex
	}
	return Open(ctx, p)
}

// indexPathFor finds the shared index from a connector's data dir
// (<data dir>/connectors/<id>), or "" when dir is not laid out that way.
func indexPathFor(connectorDir string) string {
	parent := filepath.Dir(filepath.Clean(connectorDir))
	if filepath.Base(parent) != "connectors" {
		return ""
	}
	return IndexPath(filepath.Dir(parent))
}

// SharedIndexActive reports whether the shared index exists for the
// connector data dir connectorDir.
func SharedIndexActive(connectorDir string) bool {
	p := indexPathFor(connectorDir)
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

// OpenNetwork opens the message store of network for the connector whose
// data dir is connectorDir: its view of the shared index when that exists,
// otherwise the connector's own messages.db.
func OpenNetwork(ctx context.Context, connectorDir, network string) (*Store, error) {
	if !SharedIndexActive(connectorDir) {
		if err := os.MkdirAll(connectorDir, 0o700); err != nil {
			return nil, err
		}
		return Open(ctx, filepath.Join(connectorDir, LegacyFile))
	}
	s, err := Open(ctx, indexPathFor(connectorDir))
	if err != nil {
		return nil, err
	}
	s.network = network
	return s, nil
}

// RemoveNetwork deletes everything network has indexed: its rows in the
// shared index when that exists, otherwise the connector's own messages.db.
// Connectors call it when the user logs out with message deletion.
func RemoveNetwork(ctx context.Context, connectorDir, network string) error {
	if !SharedIndexActive(connectorDir) {
		return sqlindex.Remove(filepath.Join(connectorDir, LegacyFile))
	}
	s, err := OpenNetwork(ctx, connectorDir, network)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	return s.purge(ctx)
}

// purge deletes this view's network from the shared index.
func (s *Store) purge(ctx context.Context) error {
	if s.network == "" {
		return errors.New("purge needs a shared-index view")
	}
	return s.Batch(ctx, func(b *Batch) error {
		if err := b.DeleteConversations(ctx, s.network+":"); err != nil {
			return err
		}
		prefix := sqlindex.LikeEscape(s.network+":") + "%"
		for _, q := range []string{
			// The linker drops the links of the handles that are gone.
			`INSERT OR IGNORE INTO link_queue (handle_id) SELECT id FROM people WHERE id LIKE ? ESCAPE '\'`,
			`DELETE FROM people WHERE id LIKE ? ESCAPE '\'`,
			`DELETE FROM meta WHERE key LIKE ? ESCAPE '\'`,
		} {
			if _, err := b.tx.ExecContext(ctx, q, prefix); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteConversations deletes every conversation whose ID starts with
// prefix (a network, gmail:, or an account, gmail:work/), with its
// messages, media references and participants.
func (b *Batch) DeleteConversations(ctx context.Context, prefix string) error {
	like := sqlindex.LikeEscape(prefix) + "%"
	for _, q := range []string{
		// Who sent and took part are link inputs (the user's handles, who
		// talks with the user): the linker looks at them again.
		`INSERT OR IGNORE INTO link_queue (handle_id) SELECT DISTINCT sender_id FROM messages WHERE conversation_id LIKE ? ESCAPE '\' AND sender_id != ''`,
		`INSERT OR IGNORE INTO link_queue (handle_id) SELECT DISTINCT person_id FROM participants WHERE conversation_id LIKE ? ESCAPE '\'`,
		`INSERT OR IGNORE INTO link_queue (handle_id) SELECT id FROM conversations WHERE id LIKE ? ESCAPE '\' AND type = 'direct'`,
		`DELETE FROM space_items WHERE conversation_id LIKE ? ESCAPE '\'`,
		`DELETE FROM messages WHERE conversation_id LIKE ? ESCAPE '\'`,
		`DELETE FROM media_refs WHERE message_id LIKE ? ESCAPE '\'`,
		`DELETE FROM participants WHERE conversation_id LIKE ? ESCAPE '\'`,
		`DELETE FROM conversations WHERE id LIKE ? ESCAPE '\'`,
	} {
		if _, err := b.tx.ExecContext(ctx, q, like); err != nil {
			return err
		}
	}
	return nil
}

// --- schema versions ---

// migrations are applied in order; the index of a step plus one is the
// schema version it brings a database to. Never edit a released step;
// append a new one.
var migrations = []string{
	// 1: the original messaging schema (files created before versioning
	// already have it, and every statement is idempotent).
	schema,
	// 2: old per-connector get_updates cursors, translated after a
	// database is merged into the shared index.
	`CREATE TABLE IF NOT EXISTS legacy_cursor (
		network    TEXT NOT NULL,
		legacy_seq INTEGER NOT NULL,
		new_seq    INTEGER NOT NULL,
		PRIMARY KEY (network, legacy_seq)
	) WITHOUT ROWID;`,
	// 3: people across networks (see people.go).
	peopleSchema,
	// 4: embedding spaces (see spaces.go).
	spacesSchema,
	// 5: messages by sender, for people lookups and linking.
	`CREATE INDEX IF NOT EXISTS messages_by_sender ON messages (sender_id, from_me);`,
	// 6: the per-network get_updates tools are gone, and with them the
	// cursors step 2 translated.
	`DROP TABLE IF EXISTS legacy_cursor;`,
	// 7: address-book cards are handles (people.card), and the contact
	// sources' accounts are listed in accounts; so they join chat
	// handles like any other handle and stand as contacts of their own;
	// the macOS cards the iMessage connector wrote become legacy handles
	// that the applecontacts connector replaces on its first sync. A person
	// that a merge retired keeps resolving through person_aliases.
	`ALTER TABLE people ADD COLUMN card INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE IF NOT EXISTS person_aliases (
		old_id TEXT PRIMARY KEY,
		new_id TEXT NOT NULL
	) WITHOUT ROWID;
	INSERT OR IGNORE INTO people (id, name, name_rank, card)
		SELECT 'applecontacts:legacy-' || substr(card_id, 7), MAX(name), 3, 1 FROM contact_cards WHERE card_id LIKE 'apple:%' GROUP BY card_id;
	INSERT OR IGNORE INTO identifiers (handle_id, kind, value, source)
		SELECT 'applecontacts:legacy-' || substr(card_id, 7), kind, value, 'applecontacts' FROM contact_cards WHERE card_id LIKE 'apple:%';
	DROP TABLE contact_cards;
	INSERT INTO meta (key, value) VALUES ('people:inputs', '1') ON CONFLICT (key) DO UPDATE SET value = CAST(value AS INTEGER) + 1;` + sqlindex.AccountsSchema,
	// 8: organisations: the company on an address-book card, and the one
	// the user set for a contact (contacts_update_contact), which wins;
	// and what connectors need to download a message's media later.
	`ALTER TABLE people ADD COLUMN organization TEXT NOT NULL DEFAULT '';
	CREATE TABLE IF NOT EXISTS person_details (
		person_id    TEXT PRIMARY KEY,
		organization TEXT NOT NULL DEFAULT ''
	) WITHOUT ROWID;
	CREATE TABLE IF NOT EXISTS media_refs (
		message_id TEXT PRIMARY KEY,
		ref        BLOB NOT NULL
	) WITHOUT ROWID;`,
	// 9: email lives in the index (see internal/email): an email thread is
	// a conversation and an email a message, whose text is the subject and
	// body; these tables hold what only email has. The Gmail connector's
	// own mail.db is moved in by email.Open.
	emailSchema,
	// 10: reply state from index seeks alone: the user's newest message in
	// a conversation, and the messages from others after it (see
	// inboxBatch and fillUnanswered), without reading every message.
	`CREATE INDEX IF NOT EXISTS messages_reply_state ON messages (conversation_id, deleted, from_me, ts, sender_id);
	CREATE INDEX IF NOT EXISTS messages_by_sender_conversation ON messages (sender_id, conversation_id, ts);`,
	// 11: incremental linking (see link.go): writers queue the handles
	// whose link inputs changed, and the linker finds a handle's
	// neighbourhood by its folded full name; the user's own handles are
	// kept as a list for reads. A person's tier (contact or acquaintance,
	// see writeLinks) is the linker's too. The first linker run after this is a full
	// one (linkRulesKey is unset), which fills full_name, me_handles and tier.
	`CREATE TABLE IF NOT EXISTS link_queue (handle_id TEXT PRIMARY KEY) WITHOUT ROWID;
	ALTER TABLE people ADD COLUMN full_name TEXT NOT NULL DEFAULT '';
	CREATE INDEX IF NOT EXISTS people_by_full_name ON people (full_name);
	CREATE TABLE IF NOT EXISTS me_handles (handle_id TEXT PRIMARY KEY) WITHOUT ROWID;
	ALTER TABLE persons ADD COLUMN tier TEXT NOT NULL DEFAULT 'contact';
	CREATE INDEX IF NOT EXISTS participants_by_person ON participants (person_id);
	DELETE FROM meta WHERE key IN ('people:inputs', 'people:linked');`,
	// 12: reactions to a message, as JSON (see encodeReactions).
	`ALTER TABLE messages ADD COLUMN reactions TEXT NOT NULL DEFAULT '';`,
	// 13: conversation state kept apart: the network's own unread count
	// and archive state, and the read, unread and archive marks Middlebird
	// keeps for a network that cannot make them (see shownUnread);
	// unread_count and archived become what the inbox shows.
	`ALTER TABLE conversations ADD COLUMN net_unread INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE conversations ADD COLUMN net_archived INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE conversations ADD COLUMN held_read_at INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE conversations ADD COLUMN held_unread_at INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE conversations ADD COLUMN held_archived_at INTEGER NOT NULL DEFAULT 0;
	UPDATE conversations SET net_unread = unread_count, net_archived = archived;`,
	// 14: mail the mailbox put in Sent is the user's, whatever address it
	// went out from (an old address, a dotted Gmail variant); before, only
	// mail from the account's own addresses was. The linker's next run is
	// a full one (linkRules changed), which joins those senders to the user.
	`UPDATE messages SET from_me = 1 WHERE from_me = 0
		AND id IN (SELECT m.id FROM email_messages m, json_each(m.labels) l WHERE l.value = 'SENT');`,
	inboxEventSchema,
	// 16: freeze message tags at observation and keep stable tag IDs per subscription.
	`ALTER TABLE inbox_arrivals ADD COLUMN tag_ids TEXT;
	ALTER TABLE inbox_subscriptions ADD COLUMN include_tag_ids TEXT NOT NULL DEFAULT '[]';
	ALTER TABLE inbox_subscriptions ADD COLUMN exclude_tag_ids TEXT NOT NULL DEFAULT '[]';`,
	arrivalRulesSchema,
}

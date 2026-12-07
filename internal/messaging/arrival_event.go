package messaging

import (
	"context"
	"slices"
)

// Each receipt records the first positive evidence that an indexed message arrived.
// Historical imports never call RecordArrival. The message sequence survives edits.
const inboxEventSchema = `
CREATE TABLE inbox_arrivals (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 message_seq INTEGER NOT NULL UNIQUE,
 owner TEXT NOT NULL,
 observed INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000 AS INTEGER)),
 event_id TEXT NOT NULL UNIQUE DEFAULT (lower(hex(randomblob(16))))
);
CREATE INDEX inbox_arrivals_owner ON inbox_arrivals(owner,seq);
CREATE INDEX inbox_arrivals_age ON inbox_arrivals(observed,seq);
CREATE TRIGGER inbox_arrivals_delete AFTER DELETE ON messages BEGIN
 DELETE FROM inbox_arrivals WHERE message_seq = OLD.seq;
END;
CREATE TABLE inbox_subscriptions (
 id TEXT PRIMARY KEY, principal TEXT NOT NULL, account TEXT NOT NULL, owner TEXT NOT NULL,
 conversation TEXT NOT NULL, sender TEXT NOT NULL, destination BLOB NOT NULL, callback_key TEXT NOT NULL,
 started INTEGER NOT NULL, floor INTEGER NOT NULL, cursor INTEGER NOT NULL,
 expires INTEGER NOT NULL, verified INTEGER NOT NULL, revision INTEGER NOT NULL DEFAULT 1,
 attempts INTEGER NOT NULL DEFAULT 0, due INTEGER NOT NULL DEFAULT 0, stopped TEXT NOT NULL DEFAULT ''
);
CREATE INDEX inbox_subscriptions_due ON inbox_subscriptions(stopped,due,expires);
`

// SupportsMessageTags reports whether the index records message-level tags for this account.
func SupportsMessageTags(account string) bool { return NetworkOf(account) == "gmail" }

// RecordArrival promotes a history-first record too. Repeated live evidence is harmless.
// An account owner is a provider handle, or "imessage" for this Mac's local Messages store.
func (b *Batch) RecordArrival(ctx context.Context, id, owner string) error {
	if owner == "" {
		return nil
	}
	res, err := b.tx.ExecContext(ctx, `INSERT INTO inbox_arrivals(message_seq,owner,tag_ids)
 SELECT m.seq, ?, CASE WHEN c.network='gmail' THEN (SELECT labels FROM email_messages WHERE id=m.id) END FROM messages m JOIN conversations c ON c.id=m.conversation_id
 WHERE m.id=? AND m.edited=0 AND m.deleted=0 AND NOT `+fromMe+` AND `+notDraft+`
 ON CONFLICT(message_seq) DO NOTHING`, owner, id)
	if err == nil {
		var n int64
		n, err = res.RowsAffected()
		if n > 0 && SupportsMailEnvelope(id) {
			seq, e := res.LastInsertId()
			if e != nil {
				return e
			}
			if e = b.snapshotFacts(ctx, id, seq); e != nil {
				return e
			}
		}
		b.arrival = b.arrival || n > 0
	}
	return err
}

// ArrivalFilter describes the local index scope of one authorized subscription.
type ArrivalFilter struct {
	Account, Owner, Conversation, Sender string
	Rules                                ArrivalRules
	TagAdded                             bool
	Started                              int64  // Unix milliseconds
	IncludeTagIDs, ExcludeTagIDs         string // JSON arrays of stable IDs
}

// LiveArrival contains the immutable delivery fields. The receipt sequence orders
// live observations independently of message insertions during historical imports.
type LiveArrival struct {
	Sequence, Observed, Timestamp  int64
	EventID, Conversation, Message string
}

// NextLiveArrival finds the first eligible receipt in the specified sequence window.
func (s *Store) NextLiveArrival(ctx context.Context, after, head int64, f ArrivalFilter) (LiveArrival, error) {
	query, args := receiptQuery(after, head, f)
	where, extra := receiptConditions(f)
	var a LiveArrival
	err := s.db.QueryRowContext(ctx, "SELECT seq,event_id,observed,ts,conversation_id,id FROM ("+query+") WHERE "+where+" ORDER BY seq LIMIT 1", append(args, extra...)...).Scan(&a.Sequence, &a.EventID, &a.Observed, &a.Timestamp, &a.Conversation, &a.Message)
	return a, err
}

func receiptQuery(after, head int64, f ArrivalFilter) (string, []any) {
	network := NetworkOf(f.Account)
	table, stamp, facts := "inbox_arrivals", "m.ts", "a.rule_facts"
	if f.TagAdded {
		table, stamp, facts = "inbox_tag_events", "a.observed", "NULL"
	}
	query := `SELECT a.seq,a.event_id,a.observed,` + stamp + ` AS ts,m.conversation_id,m.id,m.sender_id,a.tag_ids,` + facts + ` AS facts
 FROM ` + table + ` a JOIN messages m ON m.seq=a.message_seq JOIN conversations c ON c.id=m.conversation_id
 WHERE a.seq>? AND a.seq<=? AND a.owner=? AND c.network=?
 AND ` + stamp + `>=? AND ` + fromOthers + ` AND ` + notDraft
	args := []any{after, head, f.Owner, network, f.Started / 1000 * 1000}
	if slices.Contains(EmailNetworks, network) {
		query += " AND EXISTS(SELECT 1 FROM email_messages em WHERE em.id=m.id AND em.account_id=?)"
		args = append(args, f.Account)
	}
	if network == "slack" {
		query += " AND substr(c.id,1,length(?))=?"
		args = append(args, f.Account+"/", f.Account+"/")
	}
	return query, args
}

func receiptConditions(f ArrivalFilter) (string, []any) {
	query := "1"
	var args []any
	add := func(clause string, arg any) { query += " AND " + clause; args = append(args, arg) }
	if f.Conversation != "" {
		add("conversation_id=?", f.Conversation)
	}
	if f.Sender != "" {
		add("sender_id=?", f.Sender)
	}
	if f.IncludeTagIDs != "" && f.IncludeTagIDs != "[]" {
		add("EXISTS (SELECT 1 FROM json_each(tag_ids) t JOIN json_each(?) i ON i.value=t.value)", f.IncludeTagIDs)
	}
	if f.ExcludeTagIDs != "" && f.ExcludeTagIDs != "[]" {
		add("tag_ids IS NOT NULL AND NOT EXISTS (SELECT 1 FROM json_each(tag_ids) t JOIN json_each(?) e ON e.value=t.value)", f.ExcludeTagIDs)
	}
	if r := f.Rules; r != (ArrivalRules{}) {
		if r.SenderDomain != "" {
			add("json_extract(facts,'$.domain')=?", r.SenderDomain)
		}
		if r.SubjectContains != "" {
			add("instr(json_extract(facts,'$.subject'),?)>0", r.SubjectContains)
		}
		if r.HasAttachment != nil {
			add("json_extract(facts,'$.has_attachment')=?", *r.HasAttachment)
		}
		if r.AttachmentType != "" {
			add("EXISTS (SELECT 1 FROM json_each(facts,'$.types') WHERE value=?)", r.AttachmentType)
		}
	}
	return query, args
}

// ReceiptPreview summarizes a bounded sample without message text, subject or addresses.
type ReceiptPreview struct {
	Examined     int      `json:"examined" jsonschema:"Eligible account receipts in this sample."`
	Matched      int      `json:"matched" jsonschema:"Receipts in the sample matching all criteria."`
	MissingFacts int      `json:"missing_envelope_facts" jsonschema:"Receipts lacking facts required by these filters."`
	HasMore      bool     `json:"has_more" jsonschema:"More eligible receipts exist beyond the sample cap."`
	Examples     []string `json:"example_message_ids" jsonschema:"At most three matching Middlebird message IDs."`
	Coverage     string   `json:"coverage" jsonschema:"Limits on the history used by this preview."`
}

// PreviewReceipts applies the dispatch conditions to the newest eligible account receipts.
func (s *Store) PreviewReceipts(ctx context.Context, f ArrivalFilter, limit int) (ReceiptPreview, error) {
	out := ReceiptPreview{Examples: []string{}, Coverage: "Eligible live receipts observed locally in the last seven days. Baseline imports and offline gaps are outside coverage."}
	query, args := receiptQuery(0, 1<<63-1, f)
	where, extra := receiptConditions(f)
	rows, err := s.db.QueryContext(ctx, "WITH sample AS MATERIALIZED ("+query+" AND a.observed>=? ORDER BY a.seq DESC LIMIT ?) SELECT id,COALESCE(("+where+"),0),facts IS NULL FROM sample ORDER BY seq DESC", append(append(args, f.Started, limit+1), extra...)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var match, missing bool
		if err := rows.Scan(&id, &match, &missing); err != nil {
			return out, err
		}
		if out.Examined == limit {
			out.HasMore = true
			break
		}
		out.Examined++
		if missing && f.Rules != (ArrivalRules{}) {
			out.MissingFacts++
		}
		if match {
			out.Matched++
			if len(out.Examples) < 3 {
				out.Examples = append(out.Examples, id)
			}
		}
	}
	return out, rows.Err()
}

// ArrivalSignal wakes a consumer after a transaction adding receipts commits.
func (s *Store) ArrivalSignal() <-chan struct{} { return s.sh.Committed }

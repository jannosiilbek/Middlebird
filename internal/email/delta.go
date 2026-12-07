package email

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// SaveDeltaCursor advances the mailbox cursor only if this page still owns it.
// Call inside the same Batch as the messages and receipts. Logout or another
// successful sync makes a stale page roll back.
func (b *Batch) SaveDeltaCursor(ctx context.Context, account, before, after string) error {
	res, err := b.tx.ExecContext(ctx, `UPDATE email_sync_state SET change_cursor=?, last_checked=?
		WHERE account_id=? AND change_cursor=? AND EXISTS (SELECT 1 FROM email_accounts WHERE id=?)`,
		after, clock.Now().UnixMilli(), account, before, account)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return errors.New("mailbox delta checkpoint changed")
	}
	return err
}

// PutFolderSnapshot applies an authoritative provider copy identified by its
// mailbox-wide native ID. Folder removal is reversible: a message can move
// between tracked folders in either delta order. Its local ID and receipt
// sequence survive. The return value reports the first observation only.
func (b *Batch) PutFolderSnapshot(ctx context.Context, m Message, other string) (bool, error) {
	old, err := scanMessage(b.tx.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM `+messageFrom+` WHERE e.account_id=? AND e.native_id=?`, m.AccountID, m.NativeID))
	if errors.Is(err, sql.ErrNoRows) {
		return b.PutMessage(ctx, m)
	}
	if err != nil {
		return false, err
	}
	// The folder delta is authoritative for its own membership. The other
	// folder's tombstone may still be in flight.
	if slices.Contains(old.Labels, other) {
		m.Labels = append(m.Labels, other)
	}
	return false, b.replaceFolderMessage(ctx, old, m)
}

func (b *Batch) replaceFolderMessage(ctx context.Context, old, m Message) error {
	// Preserve local references even when a provider corrects a thread ID.
	m.ID, m.ThreadID = old.ID, old.ThreadID
	m.Labels = normLabels(m.Labels)
	m.To, m.Cc, m.Bcc, m.ReplyTo = nonNil(m.To), nonNil(m.Cc), nonNil(m.Bcc), nonNil(m.ReplyTo)
	m.Attachments = nonNil(m.Attachments)
	m.Unread, m.Starred = LabelFlags(m.Labels)
	m.Date = sqlindex.FromMS(sqlindex.MS(m.Date))
	if reflect.DeepEqual(old, m) {
		return nil
	}

	// Reuse the normal address, email and search indexing path. Keep the
	// messaging row in place, including the sequence referenced by receipts.
	if _, err := b.tx.ExecContext(ctx, "DELETE FROM email_addresses WHERE message_id=?", m.ID); err != nil {
		return err
	}
	if _, err := b.tx.ExecContext(ctx, "DELETE FROM email_messages WHERE id=?", m.ID); err != nil {
		return err
	}
	if err := b.insert(ctx, m, m.Labels); err != nil {
		return err
	}
	own, err := b.ownAddresses(ctx)
	if err != nil {
		return err
	}
	from := strings.ToLower(strings.TrimSpace(m.From.Email))
	name := strings.TrimSpace(m.From.Name)
	if name == "" {
		name = from
	}
	mine := slices.Contains(m.Labels, LabelSent) || own[messaging.NormalizeEmail(from)]
	seq, err := sqlindex.NextChangeSeq(ctx, b.tx)
	if err != nil {
		return err
	}
	_, err = b.tx.ExecContext(ctx, `UPDATE messages SET deleted=0, sender_id=?, sender_name=?, from_me=?, ts=?, text=?, change_seq=? WHERE id=?`,
		messaging.EmailHandle(networkOf(m.AccountID), from), name, sqlindex.B2I(mine), sqlindex.MS(m.Date), text(m.Subject, m.Body), seq, m.ID)
	b.touch(m.ThreadID, true)
	return err
}

// RemoveFolderSnapshot withdraws only one folder's evidence. If it was the
// last tracked folder, erase the now out-of-scope message content.
func (b *Batch) RemoveFolderSnapshot(ctx context.Context, account, native, folder, other string) error {
	m, err := scanMessage(b.tx.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM `+messageFrom+` WHERE e.account_id=? AND e.native_id=? AND e.deleted=0`, account, native))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || !slices.Contains(m.Labels, folder) {
		return err
	}
	if slices.Contains(m.Labels, other) {
		next := m
		next.Labels = slices.DeleteFunc(slices.Clone(m.Labels), func(label string) bool { return label == folder })
		return b.replaceFolderMessage(ctx, m, next)
	}
	_, err = b.DeleteMessage(ctx, m.ID)
	return err
}

// MarkFolderSeen records membership while a baseline is in progress.
func (b *Batch) MarkFolderSeen(ctx context.Context, account, folder, native string) error {
	_, err := b.tx.ExecContext(ctx, "INSERT OR IGNORE INTO email_resync_seen(account_id,native_id) VALUES(?,?)", account, folder+"/"+native)
	return err
}

// ClearFolderSeen discards the markers from one completed or expired listing.
func (b *Batch) ClearFolderSeen(ctx context.Context, account, folder string) error {
	_, err := b.tx.ExecContext(ctx, "DELETE FROM email_resync_seen WHERE account_id=? AND substr(native_id,1,length(?))=?", account, folder+"/", folder+"/")
	return err
}

// FinishFolderBaseline withdraws missing members in the covered window. At the
// provider cap the listing is ambiguous, so local members are retained.
func (b *Batch) FinishFolderBaseline(ctx context.Context, account, folder, other string, since int64, capped bool) error {
	if !capped {
		ids, err := sqlindex.QueryStrings(ctx, b.tx, `SELECT m.native_id FROM email_messages m WHERE m.account_id=? AND m.deleted=0 AND m.ts>=?
			AND EXISTS(SELECT 1 FROM json_each(m.labels) WHERE value=?)
			AND NOT EXISTS(SELECT 1 FROM email_resync_seen s WHERE s.account_id=m.account_id AND s.native_id=?||m.native_id)`, account, since, folder, folder+"/")
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := b.RemoveFolderSnapshot(ctx, account, id, folder, other); err != nil {
				return err
			}
		}
	}
	return b.ClearFolderSeen(ctx, account, folder)
}

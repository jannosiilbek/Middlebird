package email

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Per-account sync bookkeeping, kept in the index with the mail (the
// email_email_sync_state and email_email_resync_seen tables) so connectors need no SQL
// of their own: the sync window, the resumable backfill run, the
// provider's change cursor (Gmail's history ID) and the last reported
// status, which CLI commands read without the daemon.

// SyncState is one account's sync bookkeeping.
type SyncState struct {
	AccountID    string
	WindowSince  int64 // ms; 0 = all mail
	RunSince     int64 // window of the current backfill run; -1 = none started
	PageToken    string
	Resync       bool
	Fetched      int
	CoveredSince int64 // -1 = nothing yet; 0 = all
	ChangeCursor string
	State        string
	Detail       string
	LastChecked  time.Time
}

// Complete reports whether the window is fully indexed.
func (s SyncState) Complete() bool {
	if s.CoveredSince < 0 {
		return false
	}
	if s.WindowSince == 0 {
		return s.CoveredSince == 0
	}
	return s.CoveredSince == 0 || s.CoveredSince <= s.WindowSince
}

// EnsureSync creates an account's sync state with a default window if it
// has none.
func (s *Store) EnsureSync(ctx context.Context, accountID string, defaultSince time.Time) error {
	err := s.exec(ctx, `INSERT INTO email_sync_state (account_id, window_since) VALUES (?, ?) ON CONFLICT (account_id) DO NOTHING`, accountID, sqlindex.MS(defaultSince))
	return err
}

// Sync returns an account's sync state; ok is false if there is none.
func (s *Store) Sync(ctx context.Context, accountID string) (SyncState, bool, error) {
	var st SyncState
	var resync int
	var checked int64
	err := s.db.QueryRowContext(ctx, `SELECT account_id, window_since, run_since, page_token, resync, fetched, covered_since, change_cursor, state, detail, last_checked
		FROM email_sync_state WHERE account_id = ?`, accountID).Scan(&st.AccountID, &st.WindowSince, &st.RunSince, &st.PageToken, &resync, &st.Fetched,
		&st.CoveredSince, &st.ChangeCursor, &st.State, &st.Detail, &checked)
	if ok, err := sqlindex.Found(err); !ok {
		return st, false, err
	}
	st.Resync, st.LastChecked = resync == 1, sqlindex.FromMS(checked)
	return st, true, nil
}

// SetSyncWindow changes the sync window (zero = all mail). A wider window
// makes the connector backfill the missing part; a narrower one keeps what
// is indexed.
func (s *Store) SetSyncWindow(ctx context.Context, accountID string, since time.Time) error {
	err := s.exec(ctx, `INSERT INTO email_sync_state (account_id, window_since) VALUES (?, ?)
		ON CONFLICT (account_id) DO UPDATE SET window_since = excluded.window_since`, accountID, sqlindex.MS(since))
	return err
}

// A backfill run lists the sync window page by page (StartSyncRun,
// SaveSyncPage, FinishSyncRun), and only the connector's backfill starts
// one. Others drop the run in progress (ResetSyncCoverage after lost change
// history, ResetMessages): the run's later writes, which name it by its
// runSince, then change nothing, and the backfill starts the next run.
// Only they set whether the next run is a resync, and a finished run
// clears it, so a run is a resync, or not, from its start to its end.

// StartSyncRun begins a backfill run listing everything since runSince (ms,
// 0 = all). It is a resync if lost change history asked for one (see
// ResetSyncCoverage), whatever the caller last read.
func (s *Store) StartSyncRun(ctx context.Context, accountID string, runSince int64) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE email_sync_state SET run_since = ?, page_token = '', fetched = 0 WHERE account_id = ?`, runSince, accountID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM email_resync_seen WHERE account_id = ?`, accountID)
		return err
	})
}

// SaveSyncPage records progress after one listing page of the run over
// runSince: the page to list next, and how many messages it fetched; a
// run that was dropped meanwhile records nothing.
func (s *Store) SaveSyncPage(ctx context.Context, accountID string, runSince int64, next string, fetched int) error {
	err := s.exec(ctx, `UPDATE email_sync_state SET page_token = ?, fetched = fetched + ? WHERE account_id = ? AND run_since = ?`, next, fetched, accountID, runSince)
	return err
}

// ResyncUnlisted returns the native IDs of an account's live messages that
// the resync has not listed (MarkResyncSeen). Each may still be in the
// mailbox, as a listing leaves out some of it (Gmail's leaves out spam and
// trash, and the window leaves out older mail, which threads read outside
// it bring in) and mail arrives while it runs; the connector asks the
// provider about each (see FinishSyncRun).
func (s *Store) ResyncUnlisted(ctx context.Context, accountID string) ([]string, error) {
	return sqlindex.QueryStrings(ctx, s.db, `SELECT native_id FROM email_messages m WHERE account_id = ? AND deleted = 0
		AND NOT EXISTS (SELECT 1 FROM email_resync_seen s WHERE s.account_id = m.account_id AND s.native_id = m.native_id)`, accountID)
}

// FinishSyncRun ends the run over runSince after its last page and marks
// its window covered. A resync passes gone, the native IDs of the messages
// it did not list (ResyncUnlisted) that the provider no longer has: they
// were deleted while the change history was lost, and are deleted here. It
// reports false, changing nothing, if the run was dropped meanwhile.
func (s *Store) FinishSyncRun(ctx context.Context, accountID string, runSince int64, gone []string) (bool, error) {
	finished := false
	err := s.Batch(ctx, func(b *Batch) error {
		var run int
		err := b.tx.QueryRowContext(ctx, `SELECT 1 FROM email_sync_state WHERE account_id = ? AND run_since = ?`, accountID, runSince).Scan(&run)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ids, err := sqlindex.QueryStrings(ctx, b.tx, `SELECT id FROM email_messages WHERE account_id = ? AND native_id IN (SELECT value FROM json_each(?))`,
			accountID, sqlindex.JSON(nonNil(gone)))
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := b.DeleteMessage(ctx, id); err != nil {
				return err
			}
		}
		if _, err := b.tx.ExecContext(ctx, `UPDATE email_sync_state SET covered_since = CASE
				WHEN run_since = 0 THEN 0
				WHEN covered_since < 0 THEN run_since
				WHEN covered_since = 0 THEN 0
				ELSE MIN(covered_since, run_since) END,
			page_token = '', resync = 0 WHERE account_id = ?`, accountID); err != nil {
			return err
		}
		if _, err := b.tx.ExecContext(ctx, `DELETE FROM email_resync_seen WHERE account_id = ?`, accountID); err != nil {
			return err
		}
		finished = true
		return nil
	})
	return finished && err == nil, err
}

// ResetSyncCoverage forgets what is covered after lost change history: the
// run in progress is dropped, the backfill lists the window again as a
// resync, and changes are followed from changeCursor.
func (s *Store) ResetSyncCoverage(ctx context.Context, accountID, changeCursor string) error {
	err := s.exec(ctx, `UPDATE email_sync_state SET covered_since = -1, run_since = -1, page_token = '', resync = 1, change_cursor = ? WHERE account_id = ?`, changeCursor, accountID)
	return err
}

// SetChangeCursor records the provider's change cursor and the check time.
func (s *Store) SetChangeCursor(ctx context.Context, accountID, cursor string) error {
	err := s.exec(ctx, `UPDATE email_sync_state SET change_cursor = ?, last_checked = ? WHERE account_id = ?`, cursor, clock.Now().UnixMilli(), accountID)
	return err
}

// SetSyncStatus records the connector's last reported state and detail.
func (s *Store) SetSyncStatus(ctx context.Context, accountID, state, detail string) error {
	err := s.exec(ctx, `UPDATE email_sync_state SET state = ?, detail = ? WHERE account_id = ?`, state, detail, accountID)
	return err
}

// ResetMessages deletes an account's indexed messages, threads and
// addresses and forgets what the sync covered, keeping its labels and
// change cursor, so the connector downloads and parses the window again
// (e.g. after a parser fix). Safe while the connector runs: its next check
// sees the window as not covered.
func (s *Store) ResetMessages(ctx context.Context, accountID string) error {
	return s.ix.Batch(ctx, func(b *messaging.Batch) error {
		if err := deleteMail(ctx, b, accountID); err != nil {
			return err
		}
		_, err := b.Tx().ExecContext(ctx, `UPDATE email_sync_state SET covered_since = -1, run_since = -1, page_token = '', resync = 0, fetched = 0 WHERE account_id = ?`, accountID)
		return err
	})
}

// MarkResyncSeen records native IDs that a resync listed.
func (s *Store) MarkResyncSeen(ctx context.Context, accountID string, nativeIDs []string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		for _, id := range nativeIDs {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO email_resync_seen (account_id, native_id) VALUES (?, ?)`, accountID, id); err != nil {
				return err
			}
		}
		return nil
	})
}

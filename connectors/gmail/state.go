package gmail

import (
	"context"
	"strconv"

	"github.com/jannosiilbek/Middlebird/internal/email"
)

func accountID(alias string) string { return email.AccountID(ID, alias) }

// syncState is one account's sync state, with Gmail's history ID.
type syncState struct {
	email.SyncState
	HistoryID uint64
}

// The methods below adapt the email store's per-account sync bookkeeping to
// Gmail: the change cursor as Gmail's numeric history ID. Everything else
// is called on the store directly; all storage goes through internal/email.

func (c *Connector) get(ctx context.Context, accountID string) (syncState, bool, error) {
	s, ok, err := c.store.Sync(ctx, accountID)
	out := syncState{SyncState: s}
	out.HistoryID, _ = strconv.ParseUint(s.ChangeCursor, 10, 64)
	return out, ok, err
}

func (c *Connector) resetCoverage(ctx context.Context, accountID string, historyID uint64) error {
	return c.store.ResetSyncCoverage(ctx, accountID, strconv.FormatUint(historyID, 10))
}

func (c *Connector) setHistoryID(ctx context.Context, accountID string, id uint64) error {
	return c.store.SetChangeCursor(ctx, accountID, strconv.FormatUint(id, 10))
}

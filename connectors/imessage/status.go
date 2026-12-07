package imessage

import (
	"context"
	"fmt"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// conn is the connection state that Health and inbox_list_accounts report; open is
// whether chat.db is open.
func (st runState) conn(open bool) messaging.ConnState {
	const indexing = "Reading the Messages history for the first time; the index can be read meanwhile but is incomplete."
	switch {
	case st.noAccess:
		return messaging.ConnNeedsUser(st.problem, st.problem)
	case st.problem != "":
		return messaging.ConnError(st.problem)
	case !open:
		return messaging.ConnStarting(indexing, "opening the Messages database")
	case !st.initialDone:
		return messaging.ConnStarting(indexing, "indexing Messages history")
	}
	return messaging.ConnOK("Reading the Messages database; new messages are indexed within a few seconds.")
}

// ReadStatus reports whether this process can read chat.db and what
// Middlebird's iMessage index holds, for `middlebird imessage status`. It opens
// nothing for writing, so it works while `middlebird serve` runs. macOS grants
// Full Disk Access per app, so the access checked is this process's.
func ReadStatus(ctx context.Context, dataDir, home string) (messaging.AccountStatus, error) {
	c := New()
	c.home = home
	return messaging.ReadAccount(ctx, dataDir, c.net, func(msgs *messaging.Store) (func(), error) {
		c.msgs = msgs
		c.loadState(ctx)
		db, err := openChatDB(ctx, c.chatDBPath())
		if err == nil {
			if _, err = db.MaxRowID(ctx); err != nil {
				_ = db.Close()
			}
		}
		c.setProblem(err)
		if err != nil {
			return nil, nil //nolint:nilerr // the status reports the problem
		}
		c.db = db
		return func() { _ = db.Close() }, nil
	})
}

// accountStatus is the account inbox_list_accounts shows.
func (c *Connector) accountStatus(ctx context.Context) messaging.AccountStatus {
	c.mu.Lock()
	st, open := c.status, c.db != nil
	c.mu.Unlock()
	cs := st.conn(open)
	return messaging.AccountStatus{
		Name: "Messages on this Mac", State: cs.State, Detail: cs.Detail, LastSyncedAt: st.lastSyncAt,
		Sync: fmt.Sprintf("Indexes the whole Messages history on this Mac; %d address-book names found. Sending also needs Automation permission for Messages, which only a send can test.",
			st.contactsCount),
		SyncComplete: st.initialDone,
	}
}

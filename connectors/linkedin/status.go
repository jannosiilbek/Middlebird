package linkedin

import (
	"context"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// Conn is the connection state that Health and inbox_list_accounts report.
func (st runState) Conn() messaging.ConnState {
	switch {
	case st.problem != "":
		return messaging.ConnError(st.problem)
	case !st.loggedIn:
		return messaging.ConnNeedsCommand("Middlebird has no LinkedIn session.", "middlebird linkedin login", "not logged in")
	case !st.connected:
		return messaging.ConnConnecting("LinkedIn")
	}
	return messaging.ConnConnected
}

// accountStatus is the account inbox_list_accounts shows.
func (c *Connector) accountStatus(ctx context.Context) messaging.AccountStatus {
	st, sy := c.Snapshot()
	cs := st.Conn()
	var fetched, complete int
	if c.st != nil {
		fetched, complete, _ = c.st.BackfillCounts(ctx)
	}
	return messaging.AccountStatus{
		Name: st.displayName, Handle: c.selfID(), State: cs.State, Detail: cs.Detail, LastSyncedAt: st.connectedAt,
		Sync: messaging.InitialSync(sy.Conversations, "conversations", "last 20 messages", fetched, complete), SyncComplete: sy.InitialComplete,
	}
}

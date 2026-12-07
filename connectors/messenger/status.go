package messenger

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
		return messaging.ConnNeedsCommand("Middlebird is not logged in to Messenger.", "middlebird messenger login", "not logged in")
	case !st.connected:
		return messaging.ConnConnecting("Messenger")
	case !st.e2eeConnected:
		return messaging.ConnStarting("Connected; encrypted chats are still connecting, so new encrypted messages may arrive late.",
			"connected; encrypted chats are connecting")
	}
	return messaging.ConnConnected
}

// accountStatus is the account inbox_list_accounts shows.
func (c *Connector) accountStatus(ctx context.Context) messaging.AccountStatus {
	st, sy := c.Snapshot()
	cs := st.Conn()
	out := messaging.AccountStatus{Name: st.displayName, State: cs.State, Detail: cs.Detail, LastSyncedAt: st.connectedAt, SyncComplete: sy.InitialComplete}
	if id := c.selfID(); id != 0 {
		out.Handle = personID(id)
	}
	var fetched, complete int
	if c.st != nil {
		fetched, complete, _ = c.st.BackfillCounts(ctx)
	}
	out.Sync = messaging.InitialSync(sy.Threads, "threads", "recent messages of the 50 most active chats", fetched, complete)
	if !st.history {
		out.Sync += " Encrypted chats have what was written before Messenger encrypted them and since Middlebird connected; the time between needs the user's secure storage PIN in `middlebird messenger login`."
	}
	return out
}

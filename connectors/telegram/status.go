package telegram

import (
	"context"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// Conn is the connection state that Health and inbox_list_accounts report.
func (st runState) Conn() messaging.ConnState {
	switch {
	case st.problem != "":
		return messaging.ConnError(st.problem)
	case !st.configured:
		return messaging.ConnNeedsCommand("Telegram API credentials are missing (then `middlebird telegram login` follows).", "middlebird telegram setup", "not set up")
	case !st.loggedIn:
		return messaging.ConnNeedsCommand("Middlebird is not logged in to Telegram.", "middlebird telegram login", "not logged in")
	case !st.connected:
		return messaging.ConnConnecting("Telegram")
	}
	return messaging.ConnConnected
}

// accountStatus is the account inbox_list_accounts shows.
func (c *Connector) accountStatus(ctx context.Context) messaging.AccountStatus {
	st, sy := c.Snapshot()
	cs := st.Conn()
	out := messaging.AccountStatus{Name: st.displayName, State: cs.State, Detail: cs.Detail, LastSyncedAt: st.connectedAt, SyncComplete: sy.InitialComplete}
	if st.username != "" {
		out.Name += " (@" + st.username + ")"
	}
	if id := c.selfID(); id != 0 {
		out.Handle = userID(id)
	}
	var fetched, complete int
	if c.st != nil {
		fetched, complete, _ = c.st.BackfillCounts(ctx)
	}
	out.Sync = messaging.InitialSync(sy.Dialogs, "dialogs", "last 100 messages", fetched, complete)
	return out
}

package whatsapp

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

type syncStats struct {
	Chunks        int       `json:"chunks"`
	Conversations int       `json:"conversations"`
	Messages      int       `json:"messages"`
	Progress      int       `json:"progress"`
	LastType      string    `json:"last_type"`
	LastChunkAt   time.Time `json:"last_chunk_at"`
}

func (c *Connector) recordSync(ctx context.Context, typ string, progress, convs, msgs int) {
	var st syncStats
	c.SetSync(func(y *syncStats) {
		y.Chunks++
		y.Conversations += convs
		y.Messages += msgs
		if progress > 0 {
			y.Progress = progress
		}
		y.LastType, y.LastChunkAt = typ, time.Now().UTC()
		st = *y
	})
	if b, err := json.Marshal(st); err == nil {
		_ = c.msgs.SetMeta(ctx, metaSync, string(b))
	}
}

func (c *Connector) loadSyncStats(ctx context.Context) {
	if v, _ := c.msgs.Meta(ctx, metaSync); v != "" {
		c.SetSync(func(y *syncStats) { _ = json.Unmarshal([]byte(v), y) })
	}
}

// Conn is the connection state that Health and inbox_list_accounts report.
func (st runState) Conn() messaging.ConnState {
	switch {
	case st.problem != "":
		return messaging.ConnError(st.problem)
	case !st.linked:
		return messaging.ConnNeedsCommand("Middlebird is not linked to WhatsApp.", "middlebird whatsapp link", "not linked")
	case !st.connected:
		return messaging.ConnConnecting("WhatsApp")
	}
	return messaging.ConnConnected
}

// accountStatus is the account inbox_list_accounts shows.
func (c *Connector) accountStatus(context.Context) messaging.AccountStatus {
	st, sy := c.Snapshot()
	cs := st.Conn()
	out := messaging.AccountStatus{
		State: cs.State, Detail: cs.Detail, LastSyncedAt: st.lastConnectedAt,
		Sync: fmt.Sprintf("History sync from the phone: %d chunks, %d messages, %d%%. Older messages are then requested from the phone in the background, 50 at a time per chat, while it is online.",
			sy.Chunks, sy.Messages, sy.Progress),
		SyncComplete: sy.Progress >= 100,
	}
	if st.linked {
		out.Name, out.Handle = st.pushName, ID+":"+st.account.String()
	}
	return out
}

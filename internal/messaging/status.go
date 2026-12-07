package messaging

import (
	"context"
	"fmt"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// IndexSummary is what a network's local index holds.
type IndexSummary struct {
	Conversations   int    `json:"conversations" jsonschema:"Conversations (email: threads) in the local index."`
	Messages        int    `json:"messages" jsonschema:"Messages in the local index."`
	OldestMessageAt string `json:"oldest_message_at,omitempty" jsonschema:"Time of the oldest indexed message, RFC 3339 in UTC."`
	NewestMessageAt string `json:"newest_message_at,omitempty" jsonschema:"Time of the newest indexed message, RFC 3339 in UTC."`
}

// Line is the index line of status texts.
func (s IndexSummary) Line() string {
	return fmt.Sprintf("Index: %d conversations, %d messages (oldest %s, newest %s).",
		s.Conversations, s.Messages, connector.OrNone(s.OldestMessageAt), connector.OrNone(s.NewestMessageAt))
}

// ErrNotRunning is the error while the connector titled title is not
// running, e.g. because it failed to start.
func ErrNotRunning(title string) error {
	return api.Unavailable("the %s connector is not running; ask the user to check `middlebird serve` logs", title)
}

// ErrNotConnected is the error of a request to the network titled title
// while its connector is not connected.
func ErrNotConnected(title string) error {
	return fmt.Errorf("not connected to %s right now; check inbox_list_accounts", title)
}

// ErrHistoryNotConnected is ErrNotConnected for a history fetch.
func ErrHistoryNotConnected(title string) error {
	return fmt.Errorf("not connected to %s right now, so older history cannot be fetched; the indexed messages are still readable", title)
}

// Summarize returns the index summary of network in s.
func Summarize(ctx context.Context, s *Store, network string) (IndexSummary, error) {
	st, err := s.Stats(ctx, network)
	if err != nil {
		return IndexSummary{}, err
	}
	return NewIndexSummary(st.Conversations, st.Messages, st.Oldest, st.Newest), nil
}

// AccountSummaries groups a multi-account network's indexed messages by the
// account prefix before the first slash of each conversation ID.
func (s *Store) AccountSummaries(ctx context.Context, network string) (map[string]IndexSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT substr(c.id,1,instr(c.id,'/')-1) AS account,
 count(DISTINCT c.id), count(m.seq), coalesce(min(m.ts),0), coalesce(max(m.ts),0)
 FROM conversations c LEFT JOIN messages m ON m.conversation_id=c.id
 WHERE c.network=? GROUP BY account`, network)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]IndexSummary{}
	for rows.Next() {
		var account string
		var convs, msgs int
		var oldest, newest int64
		if err := rows.Scan(&account, &convs, &msgs, &oldest, &newest); err != nil {
			return nil, err
		}
		if _, ok := AccountPrefix(account); ok && NetworkOf(account) == network {
			result[account] = NewIndexSummary(convs, msgs, sqlindex.FromMS(oldest), sqlindex.FromMS(newest))
		}
	}
	return result, rows.Err()
}

// NewIndexSummary is the summary of an index of convs conversations and
// msgs messages from oldest to newest.
func NewIndexSummary(convs, msgs int, oldest, newest time.Time) IndexSummary {
	return IndexSummary{Conversations: convs, Messages: msgs,
		OldestMessageAt: connector.RFC3339(oldest), NewestMessageAt: connector.RFC3339(newest)}
}

// ConnState is a messaging connector's connection state: the account
// state and detail inbox_list_accounts reports, and the health the gateway
// sees. Each connector derives it from its run state in one place, so
// Health and the account cannot disagree.
type ConnState struct {
	// State is the account state, one of the sources.Account* constants.
	State  string
	Detail string
	Health connector.Health
}

// ConnError is a problem Middlebird retries on its own (health down).
func ConnError(problem string) ConnState {
	return ConnState{State: sources.AccountError, Detail: problem, Health: connector.Health{Status: connector.StatusDown, Detail: problem}}
}

// ConnNeedsUser is a state only the user can fix: detail says how, short
// is the health line.
func ConnNeedsUser(detail, short string) ConnState {
	return ConnState{State: sources.AccountAuthError, Detail: detail, Health: connector.Health{Status: connector.StatusDown, Detail: short}}
}

// ConnNeedsCommand is ConnNeedsUser for a fix by a middlebird command: why it
// does not work, the command, and the short reason for the health line.
func ConnNeedsCommand(why, command, short string) ConnState {
	return ConnNeedsUser(why+" The user must run `"+command+"` on the Mac running Middlebird.", short+": run `"+command+"`")
}

// ConnStarting is a state in which the index is readable but the connector
// is not fully live yet (health degraded, with short).
func ConnStarting(detail, short string) ConnState {
	return ConnState{State: sources.AccountStarting, Detail: detail, Health: connector.Health{Status: connector.StatusDegraded, Detail: short}}
}

// ConnConnecting is a signed-in network that is connecting to title.
func ConnConnecting(title string) ConnState {
	return ConnStarting("Signed in; connecting to "+title+". The local index can be read meanwhile.", "connecting to "+title)
}

// ConnOK is the fully working state with detail.
func ConnOK(detail string) ConnState {
	return ConnState{State: sources.AccountOK, Detail: detail, Health: connector.Health{Status: connector.StatusOK}}
}

// ConnConnected is a chat network connected and indexing as messages arrive.
var ConnConnected = ConnOK("Connected; new messages are indexed as they arrive.")

package inbox

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// ScopeWrite allows marking read and archiving on every network through
// inbox_update_conversations; a network's own <network>:write allows just
// that network.
const ScopeWrite = "inbox:write"

// UpdateConversationsInput is the input of inbox_update_conversations.
type UpdateConversationsInput struct {
	IDs      []string `json:"ids" jsonschema:"Conversation IDs on any network, from inbox_list_conversations or inbox_search: chats, groups and email threads."`
	Read     *bool    `json:"read,omitempty" jsonschema:"true marks read up to the newest message (chats send read receipts), false marks unread."`
	Archived *bool    `json:"archived,omitempty" jsonschema:"true archives (email: removes from the inbox), false moves back out of the archive."`
}

// UpdateConversationsOutput is the output of inbox_update_conversations,
// shaped like email_update_messages'.
type UpdateConversationsOutput struct {
	Updated []messaging.ConversationInfo `json:"updated" jsonschema:"The conversations that were changed, as they are now."`
	Failed  []string                     `json:"failed" jsonschema:"Those that could not be changed, as '<ID>: <reason>'."`
}

func (c *Connector) updateOp() api.Operation {
	return api.New(api.Spec{
		Name:  "inbox_update_conversations",
		Route: "PATCH /v1/inbox/conversations",
		Title: "Mark conversations read or archived",
		Description: "Marks conversations on any network read or unread and archives them or moves them back out of the archive, for up to 100 IDs in one call, " +
			"on the network itself, so the user's phone and other devices show it too. Only the fields given change. Outlook applies read or unread to indexed members of the thread and does not support archive. " +
			"A change the network has no way to make (its account's middlebird_only in inbox_list_accounts, e.g. archiving on iMessage) is kept in Middlebird only: " +
			"Middlebird's inbox and the other tools show it, the phone does not, and a Middlebird-only archive ends when someone writes again. " +
			"Each ID is changed on its own: failures, such as a network that is offline, are listed in failed and do not stop the others. " +
			"For single email messages, stars, labels, trash and spam use email_update_messages. " +
			"Needs inbox:write, or the network's own write scope (e.g. whatsapp:write).",
		Effect: api.Write(true, true),
		Input:  api.Schema[UpdateConversationsInput](api.Refine(api.Required("ids"), api.Items("ids", 1, 100))),
		Scope:  ScopeWrite,
	}, c.updateConversations).WithAnyOf(messaging.NetworkScopes("write")...)
}

func (c *Connector) updateConversations(ctx context.Context, in UpdateConversationsInput) (UpdateConversationsOutput, string, error) {
	if in.Read == nil && in.Archived == nil {
		return UpdateConversationsOutput{}, "", messaging.ErrNothingToUpdate
	}
	out := UpdateConversationsOutput{Updated: []messaging.ConversationInfo{}, Failed: []string{}}
	for _, id := range slices.Compact(slices.Clone(in.IDs)) {
		conv, err := updateOne(ctx, messaging.UpdateRequest{ConversationID: id, Read: in.Read, Archived: in.Archived})
		if err != nil {
			out.Failed = append(out.Failed, id+": "+err.Error())
			continue
		}
		out.Updated = append(out.Updated, conv)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Updated %d, failed %d.\n", len(out.Updated), len(out.Failed))
	for _, u := range out.Updated {
		fmt.Fprintf(&b, "- %s (%s): unread %d, archived %t\n", u.Name, u.ID, u.UnreadCount, u.Archived)
	}
	for _, f := range out.Failed {
		fmt.Fprintf(&b, "- failed %s\n", f)
	}
	return out, connector.Text(b.String()), nil
}

func updateOne(ctx context.Context, q messaging.UpdateRequest) (messaging.ConversationInfo, error) {
	r, err := writable(ctx, q.ConversationID, "write", ScopeWrite, "changing %s conversations")
	if err != nil {
		return messaging.ConversationInfo{}, err
	}
	return r.Update(ctx, q)
}

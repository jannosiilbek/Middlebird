package messaging

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ConversationFilter selects conversations by where they are. Every query
// over the shared index (ListInbox, Search, Semantic.Search) takes one, so
// the same filter means the same thing for conversations and messages.
// Zero values filter nothing.
type ConversationFilter struct {
	Networks []string
	// IDPrefixes keeps conversations whose ID starts with one of them, e.g.
	// one email account: gmail:work/.
	IDPrefixes []string
	Types      []ConversationType
}

// IsZero reports whether the filter keeps everything.
func (f ConversationFilter) IsZero() bool {
	return len(f.Networks) == 0 && len(f.IDPrefixes) == 0 && len(f.Types) == 0
}

// where returns SQL conditions on the conversations table aliased c.
func (f ConversationFilter) where() ([]string, []any) {
	var where []string
	var args []any
	sqlindex.In(&where, &args, "c.network", f.Networks)
	if len(f.IDPrefixes) > 0 {
		ors := make([]string, len(f.IDPrefixes))
		for i, p := range f.IDPrefixes {
			ors[i] = "c.id LIKE ? ESCAPE '\\'"
			args = append(args, sqlindex.LikeEscape(p)+"%")
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}
	if len(f.Types) > 0 {
		ts := make([]string, len(f.Types))
		for i, t := range f.Types {
			ts[i] = string(t)
		}
		sqlindex.In(&where, &args, "c.type", ts)
	}
	return where, args
}

// matcher returns an in-memory check equivalent to where, for filtering
// items that are not read through SQL (embedding spaces). It loads the
// conversations of the wanted types only when the filter needs them.
func (f ConversationFilter) matcher(ctx context.Context, s *Store) (func(conv, network string) bool, error) {
	var typed map[string]bool
	if len(f.Types) > 0 {
		typed = map[string]bool{}
		// #nosec G202 -- only placeholders are concatenated.
		rows, err := s.db.QueryContext(ctx, `SELECT id FROM conversations WHERE type IN (`+sqlindex.Placeholders(len(f.Types))+`)`, sqlindex.Args(f.Types)...)
		err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
			var id string
			if err := r.Scan(&id); err != nil {
				return err
			}
			typed[id] = true
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return func(conv, network string) bool {
		if len(f.Networks) > 0 && !slices.Contains(f.Networks, network) {
			return false
		}
		if len(f.IDPrefixes) > 0 && !slices.ContainsFunc(f.IDPrefixes, func(p string) bool { return strings.HasPrefix(conv, p) }) {
			return false
		}
		return len(f.Types) == 0 || typed[conv]
	}, nil
}

// MessageFilter selects messages by where and when they are and who they
// are with. Keyword search (SearchQuery) and search by meaning
// (SemanticQuery) both take one, so the same filter means the same thing
// for both. Zero values filter nothing.
type MessageFilter struct {
	// Conversations narrows by network, account and type.
	Conversations ConversationFilter
	// ConversationID keeps one conversation; ExceptConversation leaves one
	// out.
	ConversationID     string
	ExceptConversation string
	// With limits results to messages with a person: sent by one of
	// With.Handles, or in one of With.Direct (their one-to-one chats, both
	// directions). IncludeGroups adds every message in With.Groups.
	With          *PersonScope
	IncludeGroups bool
	FromMe        *bool
	Before, After time.Time
}

// where returns SQL conditions on messages aliased m in conversations
// aliased c. none is set when the filter keeps no message (With selects
// nothing).
func (f MessageFilter) where() (where []string, args []any, none bool) {
	where, args = f.Conversations.where()
	if f.ConversationID != "" {
		where, args = append(where, "m.conversation_id = ?"), append(args, f.ConversationID)
	}
	if f.ExceptConversation != "" {
		where, args = append(where, "m.conversation_id != ?"), append(args, f.ExceptConversation)
	}
	if f.With != nil {
		var ors []string
		sqlindex.In(&ors, &args, "m.sender_id", f.With.Handles)
		convs := f.With.Direct
		if f.IncludeGroups {
			convs = append(slices.Clone(convs), f.With.Groups...)
		}
		sqlindex.In(&ors, &args, "m.conversation_id", convs)
		if len(ors) == 0 {
			return nil, nil, true
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}
	if f.FromMe != nil {
		where, args = append(where, "m.from_me = ?"), append(args, sqlindex.B2I(*f.FromMe))
	}
	sqlindex.TimeCond(&where, &args, "m.ts < ?", f.Before)
	sqlindex.TimeCond(&where, &args, "m.ts > ?", f.After)
	return where, args, false
}

package messaging

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// UpdateRequest changes a conversation's state on its network
// (inbox_update_conversations). Nil fields stay as they are.
type UpdateRequest struct {
	ConversationID string
	Read           *bool
	Archived       *bool
}

// ErrNothingToUpdate is the error for an UpdateRequest that changes nothing.
var ErrNothingToUpdate = api.Invalid("nothing to change: give read or archived")

func (n chatNetwork) Update(ctx context.Context, q UpdateRequest) (ConversationInfo, error) {
	return n.c.update(ctx, n.wc, q)
}

// update makes the change through the network's hooks and mirrors it into
// the index, so the inbox shows it before the network echoes it back. A
// change the network cannot make (see WriteConfig.Native) Middlebird keeps in
// the index only.
func (c *NetworkConfig) update(ctx context.Context, wc *WriteConfig, q UpdateRequest) (ConversationInfo, error) {
	if q.Read == nil && q.Archived == nil {
		return ConversationInfo{}, ErrNothingToUpdate
	}
	conv, err := c.conversation(ctx, q.ConversationID)
	if err != nil {
		return ConversationInfo{}, err
	}
	var last Message
	if msgs, _, err := c.Store.ListMessages(ctx, MessageQuery{ConversationID: conv.ID, Limit: 1}); err != nil {
		return ConversationInfo{}, err
	} else if len(msgs) > 0 {
		last = msgs[0]
	}
	readNative := q.Read != nil && wc.Native(readChange(*q.Read))
	archiveNative := q.Archived != nil && wc.Native(ChangeArchive)
	if readNative {
		if err := wc.MarkRead(ctx, conv, *q.Read, last); err != nil {
			return ConversationInfo{}, fmt.Errorf("%s did not mark it %s: %w", c.Title, readChange(*q.Read), err)
		}
	}
	if archiveNative {
		if err := wc.Archive(ctx, conv, *q.Archived, last); err != nil {
			return ConversationInfo{}, fmt.Errorf("%s did not change the archive: %w", c.Title, err)
		}
	}
	err = c.Store.Batch(ctx, func(b *Batch) error {
		if q.Read != nil {
			if err := b.markRead(ctx, conv.ID, *q.Read, readNative, last.Timestamp); err != nil {
				return err
			}
		}
		if q.Archived != nil {
			return b.markArchived(ctx, conv.ID, *q.Archived, archiveNative)
		}
		return nil
	})
	if errors.Is(err, errArchivedOnNetwork) {
		return ConversationInfo{}, api.Precondition("%s has this conversation in its own archive, which Middlebird cannot change; move it out of the archive in %s", c.Title, c.Title)
	}
	if err != nil {
		if readNative || archiveNative {
			return ConversationInfo{}, fmt.Errorf("changed on %s, but the index was not updated: %w", c.Title, err)
		}
		return ConversationInfo{}, err
	}
	if conv, err = c.Store.GetConversation(ctx, conv.ID); err != nil {
		return ConversationInfo{}, err
	}
	return ConversationInfoOf(conv), nil
}

// errArchivedOnNetwork is markArchived's error for a conversation that
// stays archived on a network Middlebird cannot unarchive on.
var errArchivedOnNetwork = errors.New("archived on the network")

// markRead mirrors a read (up to the newest message, at upTo) or unread
// mark: as the network's own state when it made the change (native), or
// kept by Middlebird.
func (b *Batch) markRead(ctx context.Context, id string, read, native bool, upTo time.Time) error {
	switch {
	case native && read:
		return writeState(ctx, b.tx, id, `net_unread = 0, held_read_at = 0, held_unread_at = 0`)
	case native:
		return writeState(ctx, b.tx, id, `net_unread = MAX(net_unread, 1), held_read_at = 0, held_unread_at = 0`)
	case read:
		return writeState(ctx, b.tx, id, `held_read_at = ?, held_unread_at = 0`, max(sqlindex.MS(upTo), 1))
	default:
		return writeState(ctx, b.tx, id, `held_unread_at = ?, held_read_at = 0`, clock.Now().UnixMilli())
	}
}

// markArchived mirrors archiving or unarchiving, as markRead does.
func (b *Batch) markArchived(ctx context.Context, id string, archived, native bool) error {
	var err error
	switch {
	case native:
		err = writeState(ctx, b.tx, id, `net_archived = ?, held_archived_at = 0`, sqlindex.B2I(archived))
	case archived:
		err = writeState(ctx, b.tx, id, `held_archived_at = ?`, clock.Now().UnixMilli())
	default:
		err = writeState(ctx, b.tx, id, `held_archived_at = 0`)
	}
	if err != nil || archived {
		return err
	}
	var still bool
	if err := b.tx.QueryRowContext(ctx, `SELECT archived FROM conversations WHERE id = ?`, id).Scan(&still); err != nil {
		return err
	}
	if still {
		return errArchivedOnNetwork
	}
	return nil
}

func readChange(read bool) Change {
	if read {
		return ChangeRead
	}
	return ChangeUnread
}

package telegram

import (
	"context"
	"strconv"

	"github.com/gotd/td/tg"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// peerOf returns the connected API and a conversation's input peer.
func (c *Connector) peerOf(ctx context.Context, conversationID string) (*tg.Client, tg.InputPeerClass, error) {
	api := c.api.Load()
	if api == nil {
		return nil, nil, messaging.ErrNotConnected(c.net.Title)
	}
	peer, err := c.inputPeer(ctx, conversationID)
	return api, peer, err
}

// markRead reads a chat's history up to its newest indexed message (so
// senders see it read), or marks the dialog unread, as the apps do.
func (c *Connector) markRead(ctx context.Context, conv messaging.Conversation, read bool, last messaging.Message) error {
	api, peer, err := c.peerOf(ctx, conv.ID)
	if err != nil {
		return err
	}
	if read {
		maxID, _ := strconv.Atoi(messaging.NativeID(last.ID)) // 0 reads everything
		if ch, ok := peer.(*tg.InputPeerChannel); ok {
			_, err = api.ChannelsReadHistory(ctx, &tg.ChannelsReadHistoryRequest{Channel: &tg.InputChannel{ChannelID: ch.ChannelID, AccessHash: ch.AccessHash}, MaxID: maxID})
		} else {
			_, err = api.MessagesReadHistory(ctx, &tg.MessagesReadHistoryRequest{Peer: peer, MaxID: maxID})
		}
		if err != nil {
			return c.explain(err)
		}
	}
	// Reading does not clear a manual unread mark, so it is set either way.
	_, err = api.MessagesMarkDialogUnread(ctx, &tg.MessagesMarkDialogUnreadRequest{Unread: !read, Peer: &tg.InputDialogPeer{Peer: peer}})
	return c.explain(err)
}

// archive moves a chat into the Archived Chats folder (1) or back to the
// main list (0).
func (c *Connector) archive(ctx context.Context, conv messaging.Conversation, archived bool, _ messaging.Message) error {
	api, peer, err := c.peerOf(ctx, conv.ID)
	if err != nil {
		return err
	}
	folder := 0
	if archived {
		folder = 1
	}
	upd, err := api.FoldersEditPeerFolders(ctx, []tg.InputFolderPeer{{Peer: peer, FolderID: folder}})
	if err != nil {
		return c.explain(err)
	}
	if g := c.gaps.Load(); g != nil {
		_ = g.Handle(ctx, upd)
	}
	return nil
}

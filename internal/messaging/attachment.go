package messaging

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

func (n chatNetwork) Attachment(ctx context.Context, q AttachmentRequest) (api.File, error) {
	return n.c.attachment(ctx, q)
}

// attachment downloads the media of a chat message through Download.
func (c *NetworkConfig) attachment(ctx context.Context, q AttachmentRequest) (api.File, error) {
	if err := c.ready(); err != nil {
		return api.File{}, err
	}
	if NetworkOf(q.MessageID) != c.Network {
		return api.File{}, api.Invalid("message_id %q is not a %s message ID; take it from %s", q.MessageID, c.Title, readTool)
	}
	m, err := c.Store.GetMessage(ctx, q.MessageID)
	if errors.Is(err, ErrNotFound) {
		return api.File{}, api.NotFound("message %q not found; take message IDs from %s", q.MessageID, readTool)
	}
	if err != nil {
		return api.File{}, err
	}
	switch {
	case m.Media == nil:
		return api.File{}, api.NotFound("message %q has no attachment", q.MessageID)
	case q.Index != 0:
		return api.File{}, api.Invalid("a %s message has one attachment; leave index out", c.Title)
	case m.Deleted:
		return api.File{}, api.Conflict("message %q was deleted", q.MessageID)
	case c.Download == nil:
		return api.File{}, api.Precondition("%s attachments cannot be downloaded through Middlebird", c.Title)
	}
	// Refuse a file known to be too big before downloading it.
	if err := api.CheckFileSize(m.Media.SizeBytes, "in "+c.Title); err != nil {
		return api.File{}, err
	}
	if m.Media.Ref, err = c.Store.MediaRef(ctx, m.ID); err != nil {
		return api.File{}, err
	}
	data, err := c.Download(ctx, m)
	if err != nil {
		return api.File{}, fmt.Errorf("%s did not hand over the attachment: %w", c.Title, err)
	}
	return api.NewFile(cmp.Or(m.Media.FileName, defaultName(m)), m.Media.MIMEType, data)
}

// defaultName names a file the network gave no name, e.g. photo.jpg.
func defaultName(m Message) string {
	return api.FileName(string(m.Kind), m.Media.MIMEType)
}

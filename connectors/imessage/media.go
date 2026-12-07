package imessage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// download reads a message's attachment from where Messages.app keeps it,
// under ~/Library/Messages/Attachments.
func (c *Connector) download(ctx context.Context, m messaging.Message) ([]byte, error) {
	db := c.chat()
	if db == nil {
		return nil, c.errNotReadable()
	}
	p, err := db.AttachmentPath(ctx, messaging.NativeID(m.ID))
	if err != nil {
		return nil, err
	}
	if p == "" {
		return nil, errors.New("chat.db has no file for this attachment")
	}
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		p = filepath.Join(c.home, rest)
	}
	// Only Messages' own attachments, whatever chat.db says.
	root := filepath.Join(c.home, "Library", "Messages", "Attachments") + string(filepath.Separator)
	if p = filepath.Clean(p); !strings.HasPrefix(p, root) {
		return nil, errors.New("the attachment is not in Messages' attachments folder")
	}
	fi, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("the file is not on this Mac (it may be in iCloud only); open it in Messages first")
	}
	if err != nil {
		return nil, err
	}
	if err := api.CheckFileSize(fi.Size(), "in Messages"); err != nil {
		return nil, err
	}
	return os.ReadFile(p) // #nosec G304 -- confined to the Messages attachments folder above
}

package messaging

import (
	"context"
	"strings"
	"testing"
)

func TestAttachmentDownloadsWithRef(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	conv := "whatsapp:1@s.whatsapp.net"
	photo := msg(conv, "p1", 1, "")
	photo.Kind, photo.Media = KindImage, &Media{MIMEType: "image/jpeg", Ref: []byte("keys")}
	mustPut(t, s, photo, Direct)
	mustPut(t, s, msg(conv, "t1", 2, "just text"), Direct)
	c := &NetworkConfig{Network: "whatsapp", Title: "WhatsApp", Store: s}

	if _, err := c.attachment(ctx, AttachmentRequest{MessageID: photo.ID}); err == nil || !strings.Contains(err.Error(), "cannot be downloaded") {
		t.Errorf("no Download hook = %v", err)
	}
	var gotRef string
	c.Download = func(_ context.Context, m Message) ([]byte, error) {
		gotRef = string(m.Media.Ref)
		return []byte("jpeg"), nil
	}
	f, err := c.attachment(ctx, AttachmentRequest{MessageID: photo.ID})
	if err != nil || string(f.Data) != "jpeg" || f.Name != "image.jpeg" || f.MIMEType != "image/jpeg" || f.SizeBytes != 4 || gotRef != "keys" {
		t.Fatalf("attachment = %+v ref %q, %v", f.FileInfo, gotRef, err)
	}
	for name, q := range map[string]AttachmentRequest{
		"no media":      {MessageID: MessageID(conv, "t1")},
		"unknown":       {MessageID: MessageID(conv, "nope")},
		"index":         {MessageID: photo.ID, Index: 1},
		"other network": {MessageID: "telegram:user1/5"},
	} {
		if _, err := c.attachment(ctx, q); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

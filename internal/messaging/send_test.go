package messaging

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeSender struct {
	calls []SendRequest
}

func (f *fakeSender) send(_ context.Context, req SendRequest) (Message, error) {
	f.calls = append(f.calls, req)
	return SentMessage(req, "N"+string(rune('0'+len(f.calls))), "whatsapp:me@s.whatsapp.net", t0.Add(time.Hour)), nil
}

func sendSetup(t *testing.T) (*NetworkConfig, *WriteConfig, *fakeSender, string) {
	t.Helper()
	s := newStore(t)
	conv := "whatsapp:1@s.whatsapp.net"
	mustPut(t, s, msg(conv, "orig", 1, "hello"), Direct)
	mustPut(t, s, msg("whatsapp:2@s.whatsapp.net", "other", 1, "x"), Direct)
	fs := &fakeSender{}
	data := t.TempDir()
	wc := &WriteConfig{MaxAttachmentBytes: 1 << 10, ForbiddenDir: data,
		SelfConversationID: func() string { return "whatsapp:me@s.whatsapp.net" }, Send: fs.send}
	return &NetworkConfig{Network: "whatsapp", Title: "WhatsApp", Store: s}, wc, fs, data
}

func TestSendValidation(t *testing.T) {
	c, wc, fs, data := sendSetup(t)
	ctx := context.Background()
	dir := t.TempDir()
	write := func(name string, size int) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(strings.Repeat("x", size)), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	secret := filepath.Join(data, "session.db")
	_ = os.WriteFile(secret, []byte("key"), 0o600)
	conv := "whatsapp:1@s.whatsapp.net"

	for name, in := range map[string]sendInput{
		"unknown conversation": {ConversationID: "whatsapp:999@s.whatsapp.net", Text: "hi"},
		"other network":        {ConversationID: "telegram:user1", Text: "hi"},
		"nothing to send":      {ConversationID: conv, Text: "  "},
		"relative path":        {ConversationID: conv, Attachment: "a.pdf"},
		"missing file":         {ConversationID: conv, Attachment: filepath.Join(dir, "nope.pdf")},
		"too large":            {ConversationID: conv, Attachment: write("big.bin", 2<<10)},
		"empty file":           {ConversationID: conv, Attachment: write("empty.txt", 0)},
		"middlebird data dir":  {ConversationID: conv, Attachment: secret},
		"directory":            {ConversationID: conv, Attachment: dir},
		"reply other chat":     {ConversationID: conv, Text: "hi", ReplyToMessageID: "whatsapp:2@s.whatsapp.net/other"},
		"reply unknown":        {ConversationID: conv, Text: "hi", ReplyToMessageID: conv + "/nope"},
	} {
		if _, err := c.send(ctx, wc, in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(fs.calls) != 0 {
		t.Fatalf("invalid requests reached the network: %d", len(fs.calls))
	}
}

func TestSendStoresAndDeduplicates(t *testing.T) {
	c, wc, fs, _ := sendSetup(t)
	ctx := context.Background()
	conv := "whatsapp:1@s.whatsapp.net"
	_ = c.Store.SetUnread(ctx, conv, 4)

	out, err := c.send(ctx, wc, sendInput{ConversationID: conv, Text: " Tere! ", ReplyToMessageID: conv + "/orig", IdempotencyKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(fs.calls) != 1 || fs.calls[0].Text != "Tere!" || fs.calls[0].ReplyTo == nil || fs.calls[0].IdempotencyKey != "k1" {
		t.Fatalf("send request = %+v", fs.calls)
	}
	if out.Duplicate || out.Message.ID != conv+"/N1" {
		t.Errorf("output = %+v", out)
	}
	stored, err := c.Store.GetMessage(ctx, conv+"/N1")
	if err != nil || stored.Text != "Tere!" || !stored.FromMe || stored.ReplyToID != conv+"/orig" {
		t.Errorf("not indexed: %+v, %v", stored, err)
	}
	if cv, _ := c.Store.GetConversation(ctx, conv); cv.UnreadCount != 0 {
		t.Errorf("unread after send = %d", cv.UnreadCount)
	}

	// Same key: nothing new is sent.
	out, err = c.send(ctx, wc, sendInput{ConversationID: conv, Text: "Tere!", IdempotencyKey: "k1"})
	if err != nil || !out.Duplicate || out.Message.ID != conv+"/N1" || len(fs.calls) != 1 {
		t.Errorf("retry: out=%+v err=%v calls=%d", out, err, len(fs.calls))
	}

	// Self conversation works before it is indexed; attachments are typed.
	png := filepath.Join(t.TempDir(), "pic.png")
	_ = os.WriteFile(png, []byte("\x89PNG\r\n\x1a\nfake"), 0o600)
	out, err = c.send(ctx, wc, sendInput{ConversationID: "whatsapp:me@s.whatsapp.net", Text: " vaade ", Attachment: png})
	if err != nil {
		t.Fatal(err)
	}
	a := fs.calls[1].Attachment
	sent, _ := c.Store.GetMessage(ctx, out.Message.ID)
	if a == nil || a.Kind != KindImage || a.MIMEType != "image/png" || a.Caption != "vaade" || sent.Kind != KindImage || sent.Text != "vaade" {
		t.Errorf("attachment = %+v, stored = %+v", a, sent)
	}
}

func TestChatNetworkReply(t *testing.T) {
	c, wc, fs, _ := sendSetup(t)
	ctx := context.Background()
	r := chatNetwork{c, wc}
	conv := "whatsapp:1@s.whatsapp.net"
	file := filepath.Join(t.TempDir(), "a.pdf")
	_ = os.WriteFile(file, []byte("pdf"), 0o600)

	res, err := r.Reply(ctx, ReplyRequest{ConversationID: conv, Text: "see attached", Attachments: []string{file}, IdempotencyKey: "k"})
	if err != nil || res.Message.ID == "" || len(fs.calls) != 1 || fs.calls[0].Attachment == nil || fs.calls[0].Attachment.Caption != "see attached" {
		t.Fatalf("reply = %+v %v (%d sends)", res, err, len(fs.calls))
	}
	if again, _ := r.Reply(ctx, ReplyRequest{ConversationID: conv, Text: "see attached", IdempotencyKey: "k"}); !again.Duplicate || len(fs.calls) != 1 {
		t.Errorf("retry sent again: %+v", again)
	}
	for _, q := range []ReplyRequest{{ConversationID: conv, Text: "x", ReplyAll: true}, {ConversationID: conv, Attachments: []string{file, file}}} {
		if _, err := r.Reply(ctx, q); err == nil {
			t.Errorf("%+v accepted", q)
		}
	}
}

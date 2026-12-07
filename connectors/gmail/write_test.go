package gmail

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	gm "google.golang.org/api/gmail/v1"

	emailconn "github.com/jannosiilbek/Middlebird/connectors/email"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// --- tests ---

// toolCaller calls c's tools through the gateway; on a tool error it
// returns the message when out is nil and fails the test otherwise.
// replyVia answers through the inbox network, as inbox_reply does, and
// returns the sent message as email_get_message shows it.
func replyVia(t *testing.T, n messaging.Network, call func(string, map[string]any, any) string, req messaging.ReplyRequest) email.MessageInfo {
	t.Helper()
	res, err := n.Reply(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var got email.GetMessageOutput
	call("email_get_message", map[string]any{"message_id": res.Message.ID, "keep_quoted": true}, &got)
	return got.Message
}

func toolCaller(t *testing.T, c *Connector) func(name string, args map[string]any, out any) string {
	t.Helper()
	ctx := context.Background()
	reg := connector.NewRegistry()
	for _, cn := range []connector.Connector{c, emailconn.New(c)} {
		if err := reg.Register(cn); err != nil {
			t.Fatal(err)
		}
	}
	g, err := gateway.New(gateway.Options{Registry: reg, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	cs, closeFn, err := g.Connect(ctx, emailconn.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFn)
	return func(name string, args map[string]any, out any) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		txt := res.Content[0].(*mcp.TextContent).Text
		if res.IsError {
			if out == nil {
				return txt
			}
			t.Fatalf("%s: %s", name, txt)
		}
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatal(err)
		}
		return txt
	}
}

func TestSendAsSignatureLabelsAndInboxReply(t *testing.T) {
	fake := newFake()
	fake.add(newMsg("m1", "t1", 1, "Ann <ann@acme.example>", "Pakkumine", plain("Saadan pakkumise homme."), "INBOX"))
	fake.history = nil
	fake.sendAs = []*gm.SendAs{
		{SendAsEmail: "me@example.com", DisplayName: "Me Myself", IsPrimary: true, IsDefault: true, Signature: "<div>Me <b>Myself</b></div>"},
		{SendAsEmail: "team@example.com", DisplayName: "Team", VerificationStatus: "accepted"},
		{SendAsEmail: "pending@example.com", VerificationStatus: "pending"},
	}
	c, _ := newTestConnector(t, fake)
	c.write.ForbiddenDir = c.dir
	c.startLoop()
	waitFor(t, "backfill", func() bool { return c.stateOf() == email.AccountOK })
	waitFor(t, "send-as", func() bool { ids, _ := c.store.Identities(context.Background(), "gmail:work"); return len(ids) == 2 })
	call := toolCaller(t, c)

	n, ok := messaging.Networks.Lookup(ID)
	if !ok {
		t.Fatal("gmail is not registered for the inbox tools")
	}
	if as, err := n.Accounts(context.Background()); err != nil || !slices.Equal(as[0].SendAs, []string{"me@example.com", "team@example.com"}) {
		t.Errorf("send_as = %+v %v", as, err)
	}

	// The default address signs; its signature is in the text and HTML.
	var sent email.SendMessageOutput
	sent.Message = replyVia(t, n, call, messaging.ReplyRequest{ConversationID: "gmail:work/t1", Text: "Aitäh!"})
	raw := string(fake.raws[sent.Message.ID[strings.LastIndex(sent.Message.ID, "/")+1:]])
	if !strings.Contains(sent.Message.Body, "Aitäh!\n\nMe Myself") || !strings.Contains(raw, "multipart/alternative") || !strings.Contains(raw, "Me Myself") {
		t.Errorf("signed reply body=%q", sent.Message.Body)
	}
	// An alias without signature; unverified aliases are refused.
	call("email_send_message", map[string]any{"to": []string{"bob@beta.example"}, "subject": "Hi", "text": "x", "from": "Team <team@example.com>", "signature": false}, &sent)
	if sent.Message.From != "Team <team@example.com>" || strings.Contains(sent.Message.Body, "Myself") {
		t.Errorf("alias send = %+v", sent.Message)
	}
	if msg := call("email_send_message", map[string]any{"to": []string{"bob@beta.example"}, "subject": "Hi", "from": "pending@example.com"}, nil); !strings.Contains(msg, "cannot send as") {
		t.Errorf("unverified alias = %q", msg)
	}

	// Nested labels get their parent.
	var cl email.CreateLabelOutput
	call("email_create_label", map[string]any{"name": "Projects/Middlebird"}, &cl)
	if cl.Label.Name != "Projects/Middlebird" || len(fake.labels) != 3 || fake.labels[1].Name != "Projects" {
		t.Errorf("label = %+v, created %d", cl, len(fake.labels)-1)
	}
	if msg := call("email_create_label", map[string]any{"name": "clients/acme"}, nil); !strings.Contains(msg, "already has label") {
		t.Errorf("duplicate label = %q", msg)
	}
	var up email.UpdateMessagesOutput
	call("email_update_messages", map[string]any{"ids": []string{"gmail:work/t1"}, "add_labels": []string{"Projects/Middlebird"}}, &up)
	if len(up.Updated) != 1 || !slices.Contains(up.Updated[0].Labels, "Projects/Middlebird") {
		t.Errorf("new label not usable: %+v", up)
	}

	// inbox_reply reaches Gmail through the registered network.
	res, err := n.Reply(context.Background(), messaging.ReplyRequest{ConversationID: "gmail:work/t1", Text: "Via inbox", IdempotencyKey: "ik"})
	if err != nil || !strings.HasPrefix(res.Message.ID, "gmail:work/t1/") || !strings.Contains(res.Summary, "Sent") {
		t.Errorf("inbox reply = %+v %v", res, err)
	}
	m, _ := c.store.GetMessage(context.Background(), res.Message.ID)
	if m.Subject != "Re: Pakkumine" || m.InReplyTo == "" {
		t.Errorf("inbox reply message = %+v", m)
	}
}

func TestWriteTools(t *testing.T) {
	fake := newFake()
	fake.add(newMsg("m1", "t1", 1, "Ann <ann@acme.example>", "Pakkumine", plain("Saadan pakkumise homme."), "INBOX", "UNREAD"))
	nl := newMsg("n1", "t2", 1, "News <news@x.example>", "Weekly", plain("News"), "INBOX")
	fake.add(nl)
	fake.history = nil

	c, _ := newTestConnector(t, fake)
	c.write.ForbiddenDir = c.dir // test temp dirs share a grandparent
	c.startLoop()
	waitFor(t, "backfill", func() bool { return c.stateOf() == email.AccountOK })

	ctx := context.Background()
	call := toolCaller(t, c)

	// A reply (inbox_reply's path) joins the thread, quotes the original and
	// is indexed at once.
	n, _ := messaging.Networks.Lookup(ID)
	req := messaging.ReplyRequest{ConversationID: "gmail:work/t1", ReplyToMessageID: "gmail:work/t1/m1", Text: "Aitäh!", IdempotencyKey: "k1"}
	m := replyVia(t, n, call, req)
	if m.ThreadID != "gmail:work/t1" || m.Subject != "Re: Pakkumine" || len(m.To) != 1 || m.To[0] != "Ann <ann@acme.example>" || m.InReplyTo != "<m1@mail>" ||
		!strings.Contains(m.Body, "> Saadan pakkumise homme.") || !slices.Contains(m.Labels, "SENT") {
		t.Errorf("reply = %+v", m)
	}
	if _, err := c.store.GetMessage(ctx, m.ID); err != nil {
		t.Errorf("reply not indexed: %v", err)
	}
	if again, err := n.Reply(ctx, req); err != nil || !again.Duplicate || again.Message.ID != m.ID || len(fake.raws) != 1 {
		t.Errorf("retry sent again: %+v %v (%d sent)", again, err, len(fake.raws))
	}
	// email_send_message only writes new mail and forwards.
	if msg := call("email_send_message", map[string]any{"reply_to_message_id": "gmail:work/t1/m1", "text": "x"}, nil); !strings.Contains(msg, "reply_to_message_id") {
		t.Errorf("send_message took a reply: %q", msg)
	}
	var sent email.SendMessageOutput

	// A forward carries a local attachment; Middlebird's own data is refused.
	file := filepath.Join(t.TempDir(), "offer.pdf")
	_ = os.WriteFile(file, []byte("%PDF-1.4 offer"), 0o600)
	call("email_send_message", map[string]any{"forward_message_id": "gmail:work/t1/m1", "to": []string{"Bob <bob@beta.example>"}, "attachments": []map[string]any{{"path": file}}}, &sent)
	if sent.Message.Subject != "Fwd: Pakkumine" || len(sent.Message.Attachments) != 1 || sent.Message.Attachments[0].FileName != "offer.pdf" ||
		!strings.Contains(sent.Message.Body, "Forwarded message") {
		t.Errorf("forward = %+v", sent.Message)
	}
	secret := filepath.Join(c.dir, "secret")
	_ = os.WriteFile(secret, []byte("key"), 0o600)
	if msg := call("email_send_message", map[string]any{"to": []string{"x@y.example"}, "attachments": []map[string]any{{"path": secret}}}, nil); !strings.Contains(msg, "own data directory") {
		t.Errorf("own data attached: %q", msg)
	}
	if msg := call("email_send_message", map[string]any{"subject": "no one"}, nil); !strings.Contains(msg, "no recipients") {
		t.Errorf("no recipients = %q", msg)
	}
	if msg := call("email_send_message", map[string]any{"to": []string{"not an address"}, "subject": "x"}, nil); !strings.Contains(msg, "not an email address") {
		t.Errorf("bad address = %q", msg)
	}

	// Drafts: create, update (new message ID, attachments kept), send (new
	// message ID too).
	var d email.DraftOutput
	call("email_create_draft", map[string]any{"subject": "Plan", "text": "first", "attachments": []map[string]any{{"path": file}}}, &d)
	if !slices.Contains(d.Draft.Labels, "DRAFT") || d.Draft.Subject != "Plan" {
		t.Fatalf("draft = %+v", d.Draft)
	}
	first := d.Draft.ID
	call("email_update_draft", map[string]any{"message_id": first, "text": "second", "to": []string{"ann@acme.example"}}, &d)
	if d.Draft.ID == first || d.Draft.Body != "second" || d.Draft.Subject != "Plan" || len(d.Draft.Attachments) != 1 || d.Draft.To[0] != "ann@acme.example" {
		t.Errorf("updated draft = %+v", d.Draft)
	}
	if old, _ := c.store.GetMessage(ctx, first); !old.Deleted {
		t.Error("old draft message still in the index")
	}
	call("email_send_draft", map[string]any{"message_id": d.Draft.ID}, &sent)
	if sent.Message.ID == d.Draft.ID || slices.Contains(sent.Message.Labels, "DRAFT") || !slices.Contains(sent.Message.Labels, "SENT") || sent.Message.Body != "second" {
		t.Errorf("sent draft = %+v", sent.Message)
	}
	if old, _ := c.store.GetMessage(ctx, d.Draft.ID); !old.Deleted || len(fake.drafts) != 0 {
		t.Error("sent draft still in the index")
	}
	if msg := call("email_delete_draft", map[string]any{"message_id": "gmail:work/t1/m1"}, nil); !strings.Contains(msg, "not a draft") {
		t.Errorf("delete non-draft = %q", msg)
	}
	call("email_create_draft", map[string]any{"subject": "Bin"}, &d)
	var del email.DeleteDraftOutput
	call("email_delete_draft", map[string]any{"message_id": d.Draft.ID}, &del)
	if gone, _ := c.store.GetMessage(ctx, d.Draft.ID); del.Deleted.ID != d.Draft.ID || !gone.Deleted || len(fake.drafts) != 0 {
		t.Error("deleted draft remains")
	}

	// Organize: read + archive a thread, star a message, trash, bad label.
	var up email.UpdateMessagesOutput
	call("email_update_messages", map[string]any{"ids": []string{"gmail:work/t1", "gmail:work/t2/n1", "gmail:other/t9"}, "read": true, "archived": true, "add_labels": []string{"Clients/Acme"}}, &up)
	if len(up.Updated) != 2 || len(up.Failed) != 1 || up.Updated[0].Unread || slices.Contains(up.Updated[0].Labels, "INBOX") || !slices.Contains(up.Updated[1].Labels, "Clients/Acme") {
		t.Errorf("update = %+v", up)
	}
	if fm := fake.msgs["m1"]; slices.Contains(fm.LabelIds, "UNREAD") || slices.Contains(fm.LabelIds, "INBOX") {
		t.Errorf("Gmail labels = %v", fm.LabelIds)
	}
	// inbox_update_conversations' path: the thread back to the inbox, unread.
	yes, no := true, false
	conv, err := n.Update(ctx, messaging.UpdateRequest{ConversationID: "gmail:work/t1", Read: &no, Archived: &no})
	if err != nil || conv.Archived || conv.UnreadCount == 0 || conv.Type != "email" || !slices.Contains(fake.msgs["m1"].LabelIds, "INBOX") || !slices.Contains(fake.msgs["m1"].LabelIds, "UNREAD") {
		t.Errorf("inbox update = %+v %v (Gmail labels %v)", conv, err, fake.msgs["m1"].LabelIds)
	}
	if _, err := n.Update(ctx, messaging.UpdateRequest{ConversationID: "gmail:work/t1/m1", Read: &yes}); err == nil {
		t.Error("inbox update took a message ID")
	}
	call("email_update_messages", map[string]any{"ids": []string{"gmail:work/t2/n1"}, "trashed": true}, &up)
	if !slices.Contains(fake.msgs["n1"].LabelIds, "TRASH") || !slices.Contains(up.Updated[0].Labels, "TRASH") {
		t.Errorf("trash = %+v", up)
	}
	call("email_update_messages", map[string]any{"ids": []string{"gmail:work/t2/n1"}, "add_labels": []string{"nope"}}, &up)
	if len(up.Failed) != 1 || !strings.Contains(up.Failed[0], "unknown label") {
		t.Errorf("bad label = %+v", up)
	}

	// Unsubscribe: one-click POST, else a mailto email, else the link.
	var posted string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 64)
		n, _ := r.Body.Read(b)
		posted = r.Method + " " + string(b[:n])
	}))
	defer srv.Close()
	c.write.HTTP = srv.Client()
	fake.mu.Lock()
	fake.raws["n1"] = []byte("List-Unsubscribe: <mailto:leave@x.example?subject=stop>, <" + srv.URL + "/u>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\nSubject: Weekly\r\n\r\nNews")
	fake.mu.Unlock()
	var un email.UnsubscribeOutput
	call("email_unsubscribe", map[string]any{"message_id": "gmail:work/t2/n1"}, &un)
	if un.Method != email.UnsubscribeOneClick || posted != "POST List-Unsubscribe=One-Click" {
		t.Errorf("one-click = %+v, posted %q", un, posted)
	}
	fake.mu.Lock()
	fake.raws["n1"] = []byte("List-Unsubscribe: <mailto:leave@x.example?subject=stop>, <https://x.example/u>\r\nSubject: Weekly\r\n\r\nNews")
	fake.mu.Unlock()
	call("email_unsubscribe", map[string]any{"message_id": "gmail:work/t2/n1"}, &un)
	if un.Method != email.UnsubscribeEmail || un.Message == nil || un.Message.To[0] != "leave@x.example" || un.Message.Subject != "stop" {
		t.Errorf("mailto = %+v", un)
	}
	if msg := call("email_unsubscribe", map[string]any{"message_id": "gmail:work/t1/m1"}, nil); !strings.Contains(msg, "no unsubscribe option") {
		t.Errorf("no header = %q", msg)
	}
}

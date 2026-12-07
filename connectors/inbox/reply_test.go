package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// fakeNetwork is a running network for the tools that reach one through
// messaging.Networks. It borrows whatsapp's name so the inbox knows it.
type fakeNetwork struct {
	got *messaging.ReplyRequest
	req *messaging.MessagesRequest
}

func (f *fakeNetwork) Name() string         { return "whatsapp" }
func (f *fakeNetwork) Title() string        { return "WhatsApp" }
func (f *fakeNetwork) AppURL(string) string { return "" }
func (f *fakeNetwork) AccountIdentity(ctx context.Context, id string) (messaging.AccountStatus, error) {
	as, err := f.Accounts(ctx)
	for _, a := range as {
		if a.ID == id {
			return a, err
		}
	}
	return messaging.AccountStatus{}, messaging.ErrNotFound
}
func (f *fakeNetwork) Accounts(context.Context) ([]messaging.AccountStatus, error) {
	return []messaging.AccountStatus{{ID: "whatsapp", Name: "Me", Handle: "whatsapp:me@s.whatsapp.net", State: sources.AccountOK, Detail: "Connected.",
		Sync: "History sync done.", SyncComplete: true, Index: messaging.IndexSummary{Conversations: 2, Messages: 5}}}, nil
}
func (f *fakeNetwork) Messages(_ context.Context, q messaging.MessagesRequest) (messaging.MessagesResult, error) {
	*f.req = q
	if q.ConversationID != "whatsapp:chat1" {
		return messaging.MessagesResult{}, errors.New("conversation not found")
	}
	return messaging.MessagesResult{
		Conversation: messaging.ConversationInfo{ID: q.ConversationID, Network: "whatsapp", Name: "Ann"},
		Messages:     []messaging.MessageInfo{{ID: q.ConversationID + "/m2", Text: "Tere"}},
		NextCursor:   "o1", Summary: "Ann (whatsapp:chat1)",
	}, nil
}
func (f *fakeNetwork) Reply(_ context.Context, q messaging.ReplyRequest) (messaging.ReplyResult, error) {
	*f.got = q
	return messaging.ReplyResult{Message: messaging.MessageInfo{ID: q.ConversationID + "/m9", ConversationID: q.ConversationID, Time: "2026-10-26T12:00:00Z"}, Summary: "Sent."}, nil
}

func (f *fakeNetwork) Update(_ context.Context, q messaging.UpdateRequest) (messaging.ConversationInfo, error) {
	if q.ConversationID != "whatsapp:chat1" {
		return messaging.ConversationInfo{}, errors.New("conversation not found")
	}
	return messaging.ConversationInfo{ID: q.ConversationID, Network: "whatsapp", Name: "Ann", Archived: *q.Archived}, nil
}

func (f *fakeNetwork) Attachment(_ context.Context, q messaging.AttachmentRequest) (api.File, error) {
	if q.MessageID != "whatsapp:chat1/m2" {
		return api.File{}, api.NotFound("no attachment")
	}
	return api.NewFile("photo.jpg", "image/jpeg", []byte("jpeg"))
}

func withFakeNetwork(t *testing.T) (*messaging.ReplyRequest, *messaging.MessagesRequest) {
	t.Helper()
	var got messaging.ReplyRequest
	var req messaging.MessagesRequest
	n := &fakeNetwork{got: &got, req: &req}
	messaging.Networks.Register(n)
	t.Cleanup(func() { messaging.Networks.Unregister(n) })
	return &got, &req
}

func TestReplyRoutesAndChecksScopes(t *testing.T) {
	got, _ := withFakeNetwork(t)
	c := New()
	in := ReplyInput{ConversationID: "whatsapp:chat1", Text: "Hi", Attachments: []connector.FileInput{{Path: "/tmp/a.pdf"}}, IdempotencyKey: "k"}

	for _, scopes := range [][]string{{"inbox:send"}, {"whatsapp:send"}} {
		ctx := api.WithCaller(context.Background(), api.Caller{Scopes: scopes})
		out, _, err := c.reply(ctx, in)
		if err != nil || out.Message.ID != "whatsapp:chat1/m9" || got.Text != "Hi" || got.Attachments[0] != "/tmp/a.pdf" || got.IdempotencyKey != "k" {
			t.Errorf("%v: out=%+v got=%+v err=%v", scopes, out, got, err)
		}
	}
	ctx := api.WithCaller(context.Background(), api.Caller{Scopes: []string{"telegram:send", "inbox:read"}})
	if _, _, err := c.reply(ctx, in); err == nil || !strings.Contains(err.Error(), "whatsapp:send") {
		t.Errorf("other network's scope allowed it: %v", err)
	}
	in.ConversationID = "nowhere:x"
	if _, _, err := c.reply(context.Background(), in); err == nil || !strings.Contains(err.Error(), "not an inbox conversation ID") {
		t.Errorf("unknown network = %v", err)
	}
}

func TestUpdateConversationsRoutesAndChecksScopes(t *testing.T) {
	withFakeNetwork(t)
	c := New()
	yes := true
	in := UpdateConversationsInput{IDs: []string{"whatsapp:chat1", "whatsapp:chat1", "whatsapp:gone", "telegram:user1"}, Archived: &yes}
	for _, scopes := range [][]string{{"inbox:write"}, {"whatsapp:write"}} {
		ctx := api.WithCaller(context.Background(), api.Caller{Scopes: scopes})
		out, res, err := c.updateConversations(ctx, in)
		if err != nil || len(out.Updated) != 1 || !out.Updated[0].Archived || len(out.Failed) != 2 || !strings.Contains(res, "Updated 1, failed 2") {
			t.Errorf("%v: out=%+v err=%v", scopes, out, err)
		}
	}
	ctx := api.WithCaller(context.Background(), api.Caller{Scopes: []string{"telegram:write", "inbox:read"}})
	if out, _, _ := c.updateConversations(ctx, in); len(out.Updated) != 0 || !strings.Contains(out.Failed[0], "whatsapp:write") {
		t.Errorf("other network's scope allowed it: %+v", out)
	}
	if _, _, err := c.updateConversations(ctx, UpdateConversationsInput{IDs: in.IDs}); err == nil || !strings.Contains(err.Error(), "nothing to change") {
		t.Errorf("empty change = %v", err)
	}
}

func TestGetMessagesRoutesAndChecksScopes(t *testing.T) {
	_, req := withFakeNetwork(t)
	c := New()
	for _, scopes := range [][]string{{"inbox:read"}, {"whatsapp:read"}} {
		ctx := api.WithCaller(context.Background(), api.Caller{Scopes: scopes})
		out, res, err := c.getMessages(ctx, GetMessagesInput{ConversationID: "whatsapp:chat1", Limit: 10, Cursor: "c", Before: "2026-10-26T12:00:00Z", KeepQuoted: true})
		if err != nil || len(out.Messages) != 1 || out.NextCursor != "o1" || out.Conversation.Name != "Ann" || req.Limit != 10 || req.Cursor != "c" ||
			!req.KeepQuoted || req.Before.IsZero() || !strings.Contains(res, "Ann") {
			t.Errorf("%v: out=%+v req=%+v err=%v", scopes, out, req, err)
		}
	}
	ctx := api.WithCaller(context.Background(), api.Caller{Scopes: []string{"telegram:read"}})
	if _, _, err := c.getMessages(ctx, GetMessagesInput{ConversationID: "whatsapp:chat1"}); err == nil {
		t.Error("another network's read scope read it")
	}
	all := api.WithCaller(context.Background(), api.Caller{Scopes: []string{"inbox:read"}})
	if _, _, err := c.getMessages(all, GetMessagesInput{ConversationID: "telegram:user1"}); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("network not running = %v", err)
	}
	if _, _, err := c.getMessages(all, GetMessagesInput{ConversationID: "whatsapp:chat1", After: "yesterday"}); err == nil || !strings.Contains(err.Error(), "RFC 3339") {
		t.Errorf("bad time = %v", err)
	}
}

func TestListAccounts(t *testing.T) {
	withFakeNetwork(t)
	c := New()
	ctx := api.WithCaller(context.Background(), api.Caller{Scopes: []string{"whatsapp:read", "telegram:read"}})
	out, res, err := c.listAccounts(ctx, ListAccountsInput{})
	if err != nil || len(out.Accounts) != 1 || out.Accounts[0].Network != "whatsapp" || out.Accounts[0].State != "ok" || out.Accounts[0].Index.Messages != 5 {
		t.Fatalf("accounts = %+v %v", out, err)
	}
	if txt := res; !strings.Contains(txt, "WhatsApp whatsapp (Me): ok") || !strings.Contains(txt, "5 messages") {
		t.Errorf("text = %q", txt)
	}
	if _, _, err := c.listAccounts(ctx, ListAccountsInput{Networks: []string{"gmail"}}); err == nil {
		t.Error("listed a network the token may not read")
	}
}

type acceptedOutlook struct{ fakeNetwork }

func (*acceptedOutlook) Name() string { return "outlook" }
func (*acceptedOutlook) Reply(_ context.Context, req messaging.ReplyRequest) (messaging.ReplyResult, error) {
	return messaging.ReplyResult{Accepted: true, Duplicate: req.IdempotencyKey == "duplicate", Summary: "Accepted by Outlook."}, nil
}

func TestReplyReturnsAsyncAcceptanceWithoutMessage(t *testing.T) {
	n := &acceptedOutlook{}
	messaging.Networks.Register(n)
	t.Cleanup(func() { messaging.Networks.Unregister(n) })
	op := New().replyOp()
	call := api.Call{Op: &op, Owner: ID, Caller: api.Caller{Scopes: []string{"outlook:send"}}, Args: json.RawMessage(`{"conversation_id":"outlook:work/th","text":"fixture","idempotency_key":"duplicate"}`)}
	raw, _, err := new(api.Invoker).Invoke(t.Context(), call)
	var out map[string]any
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out["message"]; ok || out["accepted"] != true || out["duplicate"] != true {
		t.Fatalf("asynchronous reply: %s", raw)
	}
	call.Caller.Scopes = []string{"gmail:send"}
	if _, _, err := new(api.Invoker).Invoke(t.Context(), call); api.KindOf(err) != api.KindDenied {
		t.Fatalf("Gmail scope sending via Outlook: %v", err)
	}
}

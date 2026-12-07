package mcpevents

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

func TestPreviewAndDeliveryShareMatching(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	const account = "gmail:fixture"
	_, tok, err := f.tokens.Create("envelopes", []string{"gmail:read"})
	if err != nil {
		t.Fatal(err)
	}
	mail := email.On(f.index)
	yes := true
	f.p.Arguments = filters{Account: account, IncludeTags: tagNames{"INBOX"}, ExcludeTags: tagNames{"spam"}, ArrivalRules: messaging.ArrivalRules{SenderDomain: "EXAMPLE.org.", SubjectContains: "Straße", HasAttachment: &yes, AttachmentType: ".PDF"}}
	sub, err := f.subscribe(ctx, tok.ID, f.p)
	if err != nil {
		t.Fatal(err)
	}
	thread := email.ThreadID(account, "t")
	put := func(id, from, subject string, att email.Attachment, tags ...string) string {
		t.Helper()
		m := email.Message{ID: email.MessageID(thread, id), ThreadID: thread, NativeID: id, AccountID: account, Date: f.clock.Add(time.Second), From: email.Address{Name: "example.org", Email: from}, Subject: subject, Attachments: []email.Attachment{att}, Labels: tags}
		if e := mail.Batch(ctx, func(b *email.Batch) error {
			if _, e := b.PutMessage(ctx, m); e != nil {
				return e
			}
			return b.RecordArrival(ctx, m.ID, "telegram:owner")
		}); e != nil {
			t.Fatal(e)
		}
		return m.ID
	}
	pdf := email.Attachment{FileName: "scan.PDF", MIMEType: "application/octet-stream"}
	want := put("a", "x@example.org", "STRASSE scan", pdf, "INBOX")
	put("b", "x@sub.example.org", "Straße scan", pdf, "INBOX")
	put("c", "x@example.org", "STRASSE", email.Attachment{FileName: "sig.pdf", Inline: true}, "INBOX")
	put("d", "x@example.org", "Straße", pdf, "SPAM", "INBOX")
	put("e", "x@unrelated.test", "STRASSE", pdf, "INBOX")
	put("f", "x@example.org", "other", pdf, "INBOX")
	in := PreviewInput{filterFields: filterFields(f.p.Arguments)}
	p, e := preview(ctx, f.index, in, f.account, f.clock)
	if e != nil || p.Examined != 6 || p.Matched != 1 || !slices.Equal(p.Examples, []string{want}) {
		t.Fatalf("preview=%+v %v", p, e)
	}
	if len(f.events) != 0 {
		t.Fatal("preview caused delivery")
	}
	if e = f.dispatch(ctx, sub.ID); e != nil || len(f.events) != 1 || f.events[0].Data.Message != want {
		t.Fatalf("dispatch=%+v %v", f.events, e)
	}
	if _, err := preview(api.WithCaller(ctx, api.Caller{Scopes: []string{"telegram:read"}}), f.index, in, func(context.Context, string) (string, error) {
		t.Fatal("resolved unauthorized mailbox")
		return "", nil
	}, f.clock); err == nil {
		t.Fatal("leaked preview")
	}
	in.Limit = 1
	p, e = preview(ctx, f.index, in, f.account, f.clock)
	if e != nil || p.Examined != 1 || !p.HasMore {
		t.Fatalf("%+v %v", p, e)
	}
	in.AttachmentType = "application/pdf"
	p, e = preview(ctx, f.index, in, f.account, f.clock)
	if e != nil || p.Matched != 0 {
		t.Fatalf("MIME inferred from filename: %+v %v", p, e)
	}
}
func TestFilterValidation(t *testing.T) {
	for _, raw := range []string{`{"account":"gmail:a","subject_contains":""}`, `{"account":"gmail:a","has_attachment":null}`, `{"account":"gmail:a","sender_domain":"*.example.org"}`, `{"account":"telegram","sender_domain":"example.org"}`, `{"account":"gmail:a","attachment_type":"image/*"}`, `{"account":"gmail:a","has_attachment":false,"attachment_type":".png"}`} {
		var f filters
		e := json.Unmarshal([]byte(raw), &f)
		if e == nil {
			_, e = f.identityJSON()
		}
		if e == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}
func TestTagAddedDoesNotWakeArrivalSubscription(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	const a = "gmail:work"
	_, tok, err := f.tokens.Create("tags", []string{"gmail:read"})
	if err != nil {
		t.Fatal(err)
	}
	s := email.On(f.index)
	thread := email.ThreadID(a, "old")
	id := email.MessageID(thread, "m")
	if _, err = s.PutMessage(ctx, email.Message{ID: id, NativeID: "m", ThreadID: thread, AccountID: a, From: email.Address{Email: "test@example.org"}, Date: f.clock.Add(-30 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	f.p.Arguments = filters{Account: a, IncludeTags: tagNames{"STARRED"}}
	arrival, err := f.subscribe(ctx, tok.ID, f.p)
	if err != nil {
		t.Fatal(err)
	}
	f.p.Name = tagEventName
	subscription, err := f.subscribe(ctx, tok.ID, f.p)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Batch(ctx, func(b *email.Batch) error {
		return b.ObserveTagAddition(ctx, a, id, "telegram:owner", []string{"STARRED"})
	}); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{arrival.ID, subscription.ID, subscription.ID} {
		if err := f.dispatch(ctx, sub); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.events) != 1 || f.events[0].Name != tagEventName || f.events[0].Data.Message != id {
		t.Fatalf("%+v", f.events)
	}
	encoded, _ := json.Marshal(f.events[0])
	if strings.Contains(string(encoded), "STARRED") {
		t.Fatal("leaked tag in callback")
	}
}

func TestOutlookMailboxArrivalIsolation(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	_, tok, err := f.tokens.Create("outlook-reader", []string{"outlook:read"})
	if err != nil {
		t.Fatal(err)
	}
	const owner = "outlook:me@example.org"
	f.account = func(context.Context, string) (string, error) { return owner, nil }
	f.p.Arguments = filters{Account: "outlook:work"}
	sub, err := f.subscribe(ctx, tok.ID, f.p)
	if err != nil {
		t.Fatal(err)
	}
	mail := email.On(f.index)
	put := func(account, native string, live bool) string {
		t.Helper()
		thread := email.ThreadID(account, "thread")
		m := email.Message{ID: email.MessageID(thread, native), ThreadID: thread, NativeID: native, AccountID: account, Date: f.clock.Add(time.Second), From: email.Address{Email: "sender@example.org"}, Subject: "private fixture text"}
		if err := mail.Batch(ctx, func(b *email.Batch) error {
			if _, err := b.PutMessage(ctx, m); err != nil {
				return err
			}
			if live {
				return b.RecordArrival(ctx, m.ID, owner)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	put("outlook:other", "same-owner", true)
	put("gmail:work", "same-alias", true)
	put("outlook:work", "backfill", false)
	want := put("outlook:work", "arrived", true)
	put("outlook:work", "arrived", true)
	r, err := preview(api.WithCaller(ctx, api.Caller{Scopes: []string{"outlook:read"}}), f.index, PreviewInput{filterFields: filterFields(f.p.Arguments)}, f.account, f.clock)
	if err != nil || r.Examined != 1 || !slices.Equal(r.Examples, []string{want}) {
		t.Fatalf("preview %+v %v", r, err)
	}
	if err := f.dispatch(ctx, sub.ID); err != nil || len(f.events) != 1 || f.events[0].Data.Message != want {
		t.Fatalf("deliveries %+v %v", f.events, err)
	}
}

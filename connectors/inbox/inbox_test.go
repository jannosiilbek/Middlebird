package inbox

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"

	// The networks' rules for handle IDs (see messaging.RegisterNetwork).
	_ "github.com/jannosiilbek/Middlebird/connectors/gmail"
	_ "github.com/jannosiilbek/Middlebird/connectors/imessage"
	_ "github.com/jannosiilbek/Middlebird/connectors/telegram"
	_ "github.com/jannosiilbek/Middlebird/connectors/whatsapp"
)

var t0 = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

// start builds a shared index with Alice on WhatsApp and iMessage (same
// phone) and on Telegram, and starts the inbox on it.
func start(t *testing.T) *Connector {
	t.Helper()
	ctx := context.Background()
	data := t.TempDir()
	for _, n := range []string{"whatsapp", "imessage", "telegram"} {
		s, err := messaging.OpenNetwork(ctx, filepath.Join(data, "connectors", n), n)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
	if _, err := messaging.MergeIntoIndex(ctx, data, []string{"whatsapp", "imessage", "telegram"}, false); err != nil {
		t.Fatal(err)
	}
	put := func(net, conv, sender, text string, n int) {
		s, err := messaging.OpenNetwork(ctx, filepath.Join(data, "connectors", net), net)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		if err := s.SetPersonName(ctx, conv, "Alice Example", messaging.RankContact); err != nil {
			t.Fatal(err)
		}
		m := messaging.Message{ID: messaging.MessageID(conv, text), ConversationID: conv, SenderID: sender, Timestamp: t0.Add(time.Duration(n) * time.Minute), Kind: messaging.KindText, Text: text}
		if _, err := s.PutMessage(ctx, m, messaging.Direct); err != nil {
			t.Fatal(err)
		}
	}
	put("whatsapp", "whatsapp:12025550154@s.whatsapp.net", "whatsapp:12025550154@s.whatsapp.net", "hello on whatsapp", 0)
	put("imessage", "imessage:+12025550154", "imessage:+12025550154", "hello on imessage", 1)
	put("telegram", "telegram:user9", "telegram:user9", "hello on telegram", 2)
	c := New()
	c.UseEmbedder(func(messaging.SpaceConfig) messaging.Embedder { return messaging.HashEmbedder{} })
	c.dataDirForTest = filepath.Join(data, "connectors", ID)
	if err := c.Start(ctx, connector.Env{DataDir: c.dataDirForTest, Logger: slog.New(slog.DiscardHandler)}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop(ctx) })
	if h := c.Health(ctx); h.Status != connector.StatusOK {
		t.Fatalf("health = %+v", h)
	}
	relink(t, c)
	return c
}

// relink links people now, as the connector does in the background.
func relink(t *testing.T, c *Connector) {
	t.Helper()
	if _, err := c.store.RelinkPeople(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestContactHistoryRespectsScopes(t *testing.T) {
	c := start(t)
	all := context.Background()
	// Telegram's Alice shares only the name, so the name alone is ambiguous.
	if _, _, err := c.getMessages(all, GetMessagesInput{Filters: Filters{Contact: "Alice Example"}}); err == nil || !strings.Contains(err.Error(), "several") {
		t.Fatalf("ambiguous contact: %v", err)
	}
	out, _, err := c.getMessages(all, GetMessagesInput{Filters: Filters{Contact: "+1 202 555 0154"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 2 || len(out.Conversations) != 2 || out.Contact == nil || len(out.Contact.Handles) != 2 || out.Conversation != nil {
		t.Fatalf("history = %+v", out)
	}
	if out.Messages[0].Text != "hello on imessage" {
		t.Errorf("newest first: %+v", out.Messages)
	}
	// A token that may read WhatsApp and iMessage sees neither the Telegram
	// message nor the Telegram contact, so the name is no longer ambiguous.
	ctx := api.WithCaller(all, api.Caller{Scopes: []string{"whatsapp:read", "imessage:read"}})
	sr, _, err := c.search(ctx, SearchInput{Query: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range sr.Results {
		if r.Network == "telegram" {
			t.Fatal("telegram leaked into a whatsapp+imessage token's search")
		}
	}
	if len(sr.Results) != 2 {
		t.Errorf("results = %d, want 2", len(sr.Results))
	}
	if out, _, err = c.getMessages(ctx, GetMessagesInput{Filters: Filters{Contact: "alice"}}); err != nil || len(out.Messages) != 2 {
		t.Fatalf("limited history = %+v, %v", out, err)
	}
	if _, _, err := c.search(ctx, SearchInput{Query: "hello", Filters: Filters{Where: Where{Networks: []string{"telegram"}}}}); err == nil || !strings.Contains(err.Error(), "may not read") {
		t.Errorf("telegram-only search with a limited token: %v", err)
	}
	for _, in := range []GetMessagesInput{{}, {ConversationID: "telegram:user9", Filters: Filters{Contact: "alice"}}, {ConversationID: "telegram:user9", IncludeGroups: true}} {
		if _, _, err := c.getMessages(all, in); err == nil {
			t.Errorf("get_messages %+v: no error", in)
		}
	}
	if _, _, err := c.search(all, SearchInput{Filters: Filters{Contact: "+12025550154"}}); err == nil {
		t.Error("search without query: no error")
	}
}

func TestListAndUpdates(t *testing.T) {
	c := start(t)
	ctx := context.Background()
	lc, _, err := c.listConversations(ctx, ListConversationsInput{Filters: Filters{Contact: "+1 202 555 0154"}})
	if err != nil || len(lc.Conversations) != 2 || lc.Contact == nil {
		t.Fatalf("conversations with alice = %+v, %v", lc, err)
	}
	up, _, err := c.getUpdates(ctx, GetUpdatesInput{Since: t0.Add(-time.Hour).Format(time.RFC3339)})
	if err != nil || len(up.Messages) != 3 {
		t.Fatalf("updates = %+v, %v", up, err)
	}
}

func TestSearchByMeaning(t *testing.T) {
	c := start(t)
	ctx := context.Background()
	// The test chats are fresh; embed them now instead of after 2 quiet minutes.
	for _, sp := range []string{"chat-meaning", "message-meaning"} {
		if err := c.sem.Update(ctx, sp); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := c.search(ctx, SearchInput{Query: "x", Spaces: []string{"nope"}}); err == nil || !strings.Contains(err.Error(), "chat-meaning (What chats are about)") {
		t.Fatalf("unknown space = %v", err)
	}
	out, _, err := c.search(ctx, SearchInput{Query: "greetings sent over imessage today", Mode: ModeSemantic})
	if err != nil {
		t.Fatal(err)
	}
	if out.Mode != ModeSemantic || len(out.Results) == 0 || out.Results[0].Network != "imessage" || out.Results[0].Window == nil {
		t.Fatalf("semantic = %+v", out)
	}
	out, _, err = c.search(ctx, SearchInput{Query: "hello"})
	if err != nil || out.Mode != ModeHybrid || len(out.Results) != 3 {
		t.Fatalf("auto short query = %+v, %v", out, err)
	}
	sim, _, err := c.findSimilar(ctx, FindSimilarInput{MessageID: out.Results[0].Message.ID, OtherChatsOnly: true})
	if err != nil || sim.Space != "chat-meaning" || len(sim.Results) == 0 || sim.Results[0].Message.ConversationID == out.Results[0].Message.ConversationID {
		t.Fatalf("similar = %+v, %v", sim, err)
	}
}

func TestFindSimilarWithoutDefault(t *testing.T) {
	ctx := t.Context()
	s, err := messaging.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	const conv = "telegram:user9"
	id := messaging.MessageID(conv, "fixture")
	if _, err := s.PutMessage(ctx, messaging.Message{ID: id, ConversationID: conv, SenderID: conv, Timestamp: t0, Kind: messaging.KindText, Text: "fixture"}, messaging.Direct); err != nil {
		t.Fatal(err)
	}
	const selected = "custom"
	custom := messaging.SpaceConfig{ID: selected, Unit: messaging.UnitMessage, Model: messaging.SpaceModel{Name: "fixture"}}
	for _, tc := range []struct {
		name   string
		spaces []messaging.SpaceConfig
	}{{"empty", nil}, {"nondefault", []messaging.SpaceConfig{custom}}} {
		t.Run(tc.name, func(t *testing.T) {
			sem, err := messaging.NewSemantic(ctx, s, tc.spaces, nil, func(messaging.SpaceConfig) messaging.Embedder { return messaging.HashEmbedder{} })
			if err != nil {
				t.Fatal(err)
			}
			c := &Connector{store: s, sem: sem}
			in := FindSimilarInput{MessageID: id}
			if _, _, err := c.findSimilar(ctx, in); api.KindOf(err) != api.KindPrecondition || !strings.Contains(err.Error(), "specify a space") {
				t.Fatalf("omitted space: %v", err)
			}
			restricted := api.WithCaller(ctx, api.Caller{Scopes: []string{"whatsapp:read"}})
			if _, _, err := c.findSimilar(restricted, in); api.KindOf(err) != api.KindNotFound {
				t.Fatalf("inaccessible source message: %v", err)
			}
			if len(tc.spaces) == 0 {
				return
			}
			if err := sem.Update(ctx, selected); err != nil {
				t.Fatal(err)
			}
			in.Space = selected
			got, _, err := c.findSimilar(ctx, in)
			if err != nil || got.Space != selected {
				t.Fatalf("explicit space: %+v, %v", got, err)
			}
		})
	}
}

func TestSearchFallsBackWithoutModel(t *testing.T) {
	c := start(t)
	ctx := context.Background()
	c.sem.Stop()
	c.UseEmbedder(func(messaging.SpaceConfig) messaging.Embedder { return messaging.HashEmbedder{Fail: true} })
	_ = c.Stop(ctx)
	if err := c.Start(ctx, connector.Env{DataDir: c.dataDirForTest, Logger: slog.New(slog.DiscardHandler)}); err != nil {
		t.Fatal(err)
	}
	out, _, err := c.search(ctx, SearchInput{Query: "hello on whatsapp please"})
	if err != nil || out.Mode != ModeKeyword || out.Note == "" || len(out.Results) == 0 || out.Results[0].Network != "whatsapp" {
		t.Fatalf("fallback = %+v, %v", out, err)
	}
}

package messaging

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// legacyStore fills <data>/connectors/<net>/messages.db the way a connector
// did before the shared index existed, and returns the connector dir.
func legacyStore(t *testing.T, data, net string, fill func(s *Store)) string {
	t.Helper()
	dir := filepath.Join(data, "connectors", net)
	s, err := OpenNetwork(context.Background(), dir, net)
	if err != nil {
		t.Fatal(err)
	}
	if s.network != "" {
		t.Fatal("expected a connector's own file before the merge")
	}
	fill(s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMergeIntoIndex(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	wa, tg := "whatsapp:111@s.whatsapp.net", "telegram:user5"
	waDir := legacyStore(t, data, "whatsapp", func(s *Store) {
		mustPut(t, s, msg(wa, "a", 0, "hello from whatsapp"), Direct)
		mustPut(t, s, msg(wa, "b", 1, "second"), Direct)
		mustPut(t, s, msg(wa, "c", 2, "third, after the cursor"), Direct)
		if err := s.SetPersonName(ctx, wa, "Alice", RankContact); err != nil {
			t.Fatal(err)
		}
		if err := s.SetMeta(ctx, "whatsapp.history_sync", "done"); err != nil {
			t.Fatal(err)
		}
	})
	tgDir := legacyStore(t, data, "telegram", func(s *Store) {
		mustPut(t, s, msg(tg, "1", 0, "hello from telegram"), Direct)
		if err := s.SetMeta(ctx, "whatsapp.history_sync", "a telegram key with the same name"); err != nil {
			t.Fatal(err)
		}
	})

	dry, err := MergeIntoIndex(ctx, data, []string{"whatsapp", "telegram", "linkedin"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.Networks) != 2 || dry.Networks[0].Messages != 3 || dry.Networks[1].Messages != 1 {
		t.Fatalf("dry run = %+v", dry.Networks)
	}
	if _, err := os.Stat(IndexPath(data)); !os.IsNotExist(err) {
		t.Fatal("dry run created the index")
	}

	if _, err := MergeIntoIndex(ctx, data, []string{"whatsapp", "telegram", "linkedin"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := MergeIntoIndex(ctx, data, []string{"whatsapp"}, false); err == nil {
		t.Fatal("second merge should refuse")
	}

	ws, err := OpenNetwork(ctx, waDir, "whatsapp")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	if ws.network != "whatsapp" {
		t.Fatal("after the merge the connector should use the shared index")
	}
	ts, err := OpenNetwork(ctx, tgDir, "telegram")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ts.Close() }()

	// Data and names arrived; meta keys are kept per network.
	if c, err := ws.GetConversation(ctx, wa); err != nil || c.Name != "Alice" {
		t.Fatalf("conversation = %+v, %v", c, err)
	}
	if v, _ := ws.Meta(ctx, "whatsapp.history_sync"); v != "done" {
		t.Errorf("whatsapp meta = %q", v)
	}
	if v, _ := ts.Meta(ctx, "whatsapp.history_sync"); v != "a telegram key with the same name" {
		t.Errorf("telegram meta = %q", v)
	}
	hits, _, err := ws.Search(ctx, SearchQuery{Conversations: ConversationFilter{Networks: []string{"telegram"}}, Query: "hello"})
	if err != nil || len(hits) != 1 || hits[0].Message.ConversationID != tg {
		t.Fatalf("search in the shared index = %+v, %v", hits, err)
	}

	// Changes keep flowing through the shared index's feed.
	_, next, _, err := ws.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}})
	if err != nil {
		t.Fatal(err)
	}
	mustPut(t, ws, msg(wa, "d", 3, "after the merge"), Direct)
	got, _, _, err := ws.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Cursor: next})
	if err != nil || len(got) != 1 || got[0].ID != MessageID(wa, "d") {
		t.Fatalf("updates after the merge = %+v, %v", got, err)
	}

	// Removing one network leaves the other alone.
	if err := RemoveNetwork(ctx, waDir, "whatsapp"); err != nil {
		t.Fatal(err)
	}
	if st, _ := ts.Stats(ctx, "whatsapp"); st.Messages != 0 || st.Conversations != 0 {
		t.Errorf("whatsapp left after removal: %+v", st)
	}
	if st, _ := ts.Stats(ctx, "telegram"); st.Messages != 1 {
		t.Errorf("telegram after whatsapp removal: %+v", st)
	}
	if v, _ := ws.Meta(ctx, "whatsapp.history_sync"); v != "" {
		t.Errorf("whatsapp meta survived removal: %q", v)
	}
}

func TestSharedHandle(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "x.db")
	a, err := Open(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if a.sh.Write != b.sh.Write || a.sh.Mu != b.sh.Mu {
		t.Fatal("stores on one file should share the write connection and lock")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	// b still works after a is closed.
	mustPut(t, b, msg("whatsapp:1@s.whatsapp.net", "x", 0, "still open"), Direct)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

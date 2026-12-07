package messaging

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

var t0 = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func msg(conv, id string, minutes int, text string) Message {
	return Message{
		ID: MessageID(conv, id), ConversationID: conv, SenderID: conv, Timestamp: t0.Add(time.Duration(minutes) * time.Minute),
		Kind: KindText, Text: text,
	}
}

func mustPut(t *testing.T, s *Store, m Message, typ ConversationType) {
	t.Helper()
	if _, err := s.PutMessage(context.Background(), m, typ); err != nil {
		t.Fatal(err)
	}
}

func TestOpenFilePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestConversationsAndNames(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	alice, team := "whatsapp:111@s.whatsapp.net", "whatsapp:999@g.us"

	// Name known before the conversation exists.
	if err := s.SetPersonName(ctx, alice, "Alice (push)", RankPushName); err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, msg(alice, "a1", 1, "hello"), Direct)
	mustPut(t, s, msg(team, "g1", 5, "standup"), Group)
	if err := s.UpsertConversation(ctx, Conversation{ID: team, Type: Group, Name: "Team", UnreadCount: 3}, RankChat); err != nil {
		t.Fatal(err)
	}

	c, err := s.GetConversation(ctx, alice)
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "Alice (push)" || c.Network != "whatsapp" || c.Type != Direct {
		t.Errorf("alice = %+v", c)
	}

	// Address-book name beats push name; a later push name does not undo it.
	_ = s.SetPersonName(ctx, alice, "Alice Smith", RankContact)
	_ = s.SetPersonName(ctx, alice, "ali", RankPushName)
	if c, _ := s.GetConversation(ctx, alice); c.Name != "Alice Smith" {
		t.Errorf("name = %q, want contact name", c.Name)
	}

	all, err := s.ListConversations(ctx, ConversationQuery{Networks: []string{"whatsapp"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].ID != team || !all[0].LastMessageAt.Equal(t0.Add(5*time.Minute)) {
		t.Errorf("order = %+v", all)
	}
	other, _ := s.ListConversations(ctx, ConversationQuery{Networks: []string{"telegram"}})
	some, _ := s.ListConversations(ctx, ConversationQuery{IDs: []string{alice}})
	if len(other) != 0 || len(some) != 1 || some[0].ID != alice {
		t.Errorf("filters: other=%d ids=%v", len(other), some)
	}
	if _, err := s.GetConversation(ctx, "whatsapp:nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing conversation err = %v", err)
	}
}

func TestPaging(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	conv := "whatsapp:1@s.whatsapp.net"
	for i := 0; i < 25; i++ {
		// Two messages share each timestamp to exercise the tie-breaker.
		mustPut(t, s, msg(conv, fmt.Sprint(i), i/2, fmt.Sprint("m", i)), Direct)
	}
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	var prev time.Time
	for {
		page, next, err := s.ListMessages(ctx, MessageQuery{ConversationID: conv, Limit: 10, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, m := range page {
			if seen[m.ID] {
				t.Fatalf("duplicate %s", m.ID)
			}
			if !prev.IsZero() && m.Timestamp.After(prev) {
				t.Fatalf("not newest-first at %s", m.ID)
			}
			seen[m.ID], prev = true, m.Timestamp
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 25 || pages != 3 {
		t.Errorf("saw %d messages in %d pages", len(seen), pages)
	}

	page, _, _ := s.ListMessages(ctx, MessageQuery{ConversationID: conv, After: t0.Add(5 * time.Minute), Before: t0.Add(8 * time.Minute)})
	if len(page) != 4 { // minutes 6 and 7, two messages each
		t.Errorf("time window returned %d messages", len(page))
	}
	if _, _, err := s.ListMessages(ctx, MessageQuery{ConversationID: conv, Cursor: "garbage!"}); !errors.Is(err, sqlindex.ErrBadCursor) {
		t.Errorf("bad cursor err = %v", err)
	}
}

func TestSearch(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	a, b := "whatsapp:1@s.whatsapp.net", "whatsapp:2@g.us"
	mustPut(t, s, msg(a, "1", 1, "Kohtume homme kell 10 kontoris"), Direct)
	mustPut(t, s, msg(a, "2", 2, "Lunch at the café?"), Direct)
	mustPut(t, s, msg(b, "3", 3, "Cafe opens at 9"), Group)
	mustPut(t, s, msg(b, "4", 4, `weird "quotes" AND (syntax*`), Group)

	hits, _, err := s.Search(ctx, SearchQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Query: "cafe"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("cafe: %d hits, want 2 (diacritics folded)", len(hits))
	}
	if !strings.Contains(hits[0].Snippet, SnippetOpen) {
		t.Errorf("snippet lacks highlight: %q", hits[0].Snippet)
	}
	if hits, _, _ := s.Search(ctx, SearchQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Query: "kont"}); len(hits) != 1 {
		t.Errorf("prefix search: %d hits", len(hits))
	}
	if hits, _, _ := s.Search(ctx, SearchQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Query: "cafe", ConversationID: b}); len(hits) != 1 {
		t.Errorf("conversation filter: %d hits", len(hits))
	}
	if hits, _, _ := s.Search(ctx, SearchQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Query: "cafe", After: t0.Add(150 * time.Second)}); len(hits) != 1 {
		t.Errorf("date filter: %d hits", len(hits))
	}
	if _, _, err := s.Search(ctx, SearchQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Query: `"quotes" AND (syntax*`}); err != nil {
		t.Errorf("FTS syntax should be treated literally: %v", err)
	}
	if _, _, err := s.Search(ctx, SearchQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Query: "   "}); err == nil {
		t.Error("empty query accepted")
	}

	// Paging through search results.
	for i := 0; i < 7; i++ {
		mustPut(t, s, msg(a, fmt.Sprint("p", i), 10+i, "paging test"), Direct)
	}
	first, next, _ := s.Search(ctx, SearchQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Query: "paging", Limit: 5})
	second, last, _ := s.Search(ctx, SearchQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Query: "paging", Limit: 5, Cursor: next})
	if len(first) != 5 || len(second) != 2 || last != "" {
		t.Errorf("search paging: %d + %d, last cursor %q", len(first), len(second), last)
	}
}

func TestEditDeleteAndUpdates(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	conv := "whatsapp:1@s.whatsapp.net"

	_, start, _, err := s.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}})
	if err != nil {
		t.Fatal(err)
	}
	m1, m2 := msg(conv, "1", 1, "original"), msg(conv, "2", 2, "secret plan")
	mustPut(t, s, m1, Direct)
	mustPut(t, s, m2, Direct)

	// Re-delivering an identical message is not a change.
	if changed, _ := s.PutMessage(ctx, m1, Direct); changed {
		t.Error("identical re-put reported as change")
	}

	ups, cur, more, err := s.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Cursor: start})
	if err != nil || len(ups) != 2 || more {
		t.Fatalf("updates = %d, more=%v, err=%v", len(ups), more, err)
	}

	if err := s.EditMessage(ctx, m1.ID, "edited"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMessage(ctx, m2.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.EditMessage(ctx, MessageID(conv, "missing"), "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("edit missing = %v", err)
	}
	ups, cur2, _, _ := s.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Cursor: cur})
	if len(ups) != 2 || !ups[0].Edited || ups[0].Text != "edited" || !ups[1].Deleted || ups[1].Text != "" {
		t.Fatalf("edit/delete updates = %+v", ups)
	}
	if ups, _, _, _ := s.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Cursor: cur2}); len(ups) != 0 {
		t.Errorf("expected no further updates, got %d", len(ups))
	}

	// Deleted text is gone from search, and a re-delivered original does not
	// resurrect it.
	if hits, _, _ := s.Search(ctx, SearchQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Query: "secret"}); len(hits) != 0 {
		t.Error("deleted message still searchable")
	}
	mustPut(t, s, m2, Direct)
	if page, _, _ := s.ListMessages(ctx, MessageQuery{ConversationID: conv}); !page[0].Deleted {
		t.Error("deleted message resurrected")
	}

	// Since backfill.
	ups, _, _, _ = s.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Since: t0.Add(90 * time.Second)})
	if len(ups) != 1 || ups[0].ID != m2.ID {
		t.Errorf("since backfill = %+v", ups)
	}
}

func TestStatsAndParticipants(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	g := "whatsapp:9@g.us"
	mustPut(t, s, msg(g, "1", 1, "a"), Group)
	mustPut(t, s, msg(g, "2", 30, "b"), Group)
	if err := s.SetParticipants(ctx, g, []Participant{{PersonID: "whatsapp:1@s.whatsapp.net", Name: "One", IsAdmin: true}, {PersonID: "whatsapp:2@s.whatsapp.net"}}); err != nil {
		t.Fatal(err)
	}
	ps, err := s.Participants(ctx, g)
	if err != nil || len(ps) != 2 || !ps[0].IsAdmin || ps[0].Name != "One" {
		t.Errorf("participants = %+v, %v", ps, err)
	}
	st, err := s.Stats(ctx, "whatsapp")
	if err != nil {
		t.Fatal(err)
	}
	if st.Conversations != 1 || st.Messages != 2 || !st.Oldest.Equal(t0.Add(time.Minute)) || !st.Newest.Equal(t0.Add(30*time.Minute)) {
		t.Errorf("stats = %+v", st)
	}
	if err := s.SetMeta(ctx, "k", "v"); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Meta(ctx, "k"); v != "v" {
		t.Errorf("meta = %q", v)
	}
}

func TestFillAddressNames(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	anon, named := "whatsapp:372111@s.whatsapp.net", "whatsapp:372222@s.whatsapp.net"
	mustPut(t, s, msg(anon, "1", 1, "hi"), Direct)
	mustPut(t, s, msg(named, "2", 2, "hi"), Direct)
	_ = s.SetPersonName(ctx, named, "Named", RankContact)
	n, err := s.FillAddressNames(ctx, "whatsapp", func(id string) string {
		return "+" + strings.TrimSuffix(strings.TrimPrefix(id, "whatsapp:"), "@s.whatsapp.net")
	})
	if err != nil || n != 1 {
		t.Fatalf("filled %d, err %v", n, err)
	}
	if c, _ := s.GetConversation(ctx, anon); c.Name != "+372111" {
		t.Errorf("fallback name = %q", c.Name)
	}
	if c, _ := s.GetConversation(ctx, named); c.Name != "Named" {
		t.Errorf("named conversation changed to %q", c.Name)
	}
	// It runs once per network.
	if n, err := s.FillAddressNames(ctx, "whatsapp", func(string) string { return "x" }); err != nil || n != 0 {
		t.Errorf("second fill = %d, %v", n, err)
	}
	// A real name later replaces the fallback.
	_ = s.SetPersonName(ctx, anon, "Push", RankPushName)
	if c, _ := s.GetConversation(ctx, anon); c.Name != "Push" {
		t.Errorf("push name did not replace fallback: %q", c.Name)
	}
}

// countEmbedder embeds every text as the same vector and counts the texts.
type countEmbedder struct{ n *int }

func (c countEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	*c.n += len(texts)
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{1, 0, 0}
	}
	return out, nil
}

func TestSemanticUpdatesOnlyChangedConversations(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	var embedded int
	spaces := []SpaceConfig{
		{ID: "msg", Unit: UnitMessage, Model: SpaceModel{Name: "m"}},
		{ID: "win", Unit: UnitWindow, Model: SpaceModel{Name: "m"}},
	}
	e, err := NewSemantic(ctx, s, spaces, nil, func(SpaceConfig) Embedder { return countEmbedder{&embedded} })
	if err != nil {
		t.Fatal(err)
	}
	update := func() int {
		t.Helper()
		embedded = 0
		for _, sp := range spaces {
			if err := e.Update(ctx, sp.ID); err != nil {
				t.Fatal(err)
			}
		}
		return embedded
	}
	quiet, busy := "imessage:quiet", "imessage:busy"
	mustPut(t, s, msg(quiet, "1", 0, "first message"), Direct)
	mustPut(t, s, msg(quiet, "2", 1, "second message"), Direct)
	// A chat active right now holds the watermark back.
	now := msg(busy, "1", 0, "just now")
	now.Timestamp = time.Now()
	mustPut(t, s, now, Direct)
	if n := update(); n != 3 { // two message items, one window
		t.Fatalf("first update embedded %d", n)
	}
	if n := update(); n != 0 {
		t.Fatalf("unchanged update embedded %d", n)
	}
	mustPut(t, s, msg(quiet, "3", 2, "third message"), Direct)
	if n := update(); n != 2 { // the new message, and the window again
		t.Fatalf("update after a new message embedded %d", n)
	}
	if err := s.EditMessage(ctx, MessageID(quiet, "1"), "first message, edited"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMessage(ctx, MessageID(quiet, "2")); err != nil {
		t.Fatal(err)
	}
	if n := update(); n != 2 { // the edited message, and the window again
		t.Fatalf("update after an edit embedded %d", n)
	}
	// The items built step by step are the ones a full rebuild makes.
	for _, sp := range e.spaces {
		var before int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM space_items WHERE space_id = ?`, sp.ID).Scan(&before); err != nil {
			t.Fatal(err)
		}
		embedded = 0
		if _, err := e.updateConversation(ctx, sp, quiet, "", 0); err != nil {
			t.Fatal(err)
		}
		var after int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM space_items WHERE space_id = ?`, sp.ID).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if embedded != 0 || after != before {
			t.Errorf("space %s: full rebuild embedded %d, items %d -> %d", sp.ID, embedded, before, after)
		}
	}
	if got := e.ContainingItem("msg", quiet, sqlindex.MS(t0.Add(time.Minute))); got != "" {
		t.Errorf("deleted message still has item %q", got)
	}
}

func TestSemanticLoadsInBackground(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	var embedded int
	spaces := []SpaceConfig{{ID: "msg", Unit: UnitMessage, Model: SpaceModel{Name: "m"}}}
	emb := func(SpaceConfig) Embedder { return countEmbedder{&embedded} }
	mustPut(t, s, msg("imessage:a", "1", 0, "hello"), Direct)
	e, err := NewSemantic(ctx, s, spaces, nil, emb)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Update(ctx, "msg"); err != nil || embedded != 1 {
		t.Fatalf("update embedded %d, %v", embedded, err)
	}
	// A new engine on the same index finds the stored vector once its loop
	// has loaded it, without embedding again.
	e2, err := NewSemantic(ctx, s, spaces, nil, emb)
	if err != nil {
		t.Fatal(err)
	}
	e2.Start()
	defer e2.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if sts := e2.Spaces(ctx); sts[0].Items == 1 && sts[0].Status == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("spaces = %+v", e2.Spaces(ctx))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if embedded != 1 {
		t.Errorf("loading embedded again: %d", embedded)
	}
}

func TestQuietNetworkCursorAdvances(t *testing.T) {
	ctx := context.Background()
	// A file store, so reads go through the read-only pool.
	s, err := Open(ctx, filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_, quiet, _, err := s.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"telegram"}}})
	if err != nil {
		t.Fatal(err)
	}
	busy := "whatsapp:1@s.whatsapp.net"
	for i := range 3 {
		mustPut(t, s, msg(busy, fmt.Sprint(i), i, "busy"), Direct)
	}
	ups, next, more, err := s.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"telegram"}}, Cursor: quiet})
	if err != nil || len(ups) != 0 || more {
		t.Fatalf("quiet updates = %+v, %v, %v", ups, more, err)
	}
	c, _ := sqlindex.DecodeCursor(next)
	if c.S != 3 {
		t.Errorf("quiet cursor at %d, want past the other network's 3 changes", c.S)
	}
	tg := "telegram:5"
	mustPut(t, s, msg(tg, "1", 9, "hello"), Direct)
	if ups, _, _, err := s.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"telegram"}}, Cursor: next}); err != nil || len(ups) != 1 || ups[0].Text != "hello" {
		t.Errorf("after the quiet cursor = %+v, %v", ups, err)
	}
	// A full page still stops at its last message.
	ups, next, more, err = s.Updates(ctx, UpdatesQuery{Conversations: ConversationFilter{Networks: []string{"whatsapp"}}, Since: t0.Add(-time.Hour), Limit: 2})
	if c, _ := sqlindex.DecodeCursor(next); err != nil || len(ups) != 2 || !more || c.S != ups[1].ChangeSeq {
		t.Errorf("full page = %d, more=%v, cursor %+v, %v", len(ups), more, c, err)
	}
}

func TestUpdatesSincePagesEligibleChanges(t *testing.T) {
	ctx := t.Context()
	s := newStore(t)
	const conv = "telegram:fixture"
	old := msg(conv, "old", -20, "old")
	live := msg(conv, "live", -10, "old before a live edit")
	first := msg(conv, "first", 1, "recent")
	second := msg(conv, "second", 2, "recent")
	mustPut(t, s, old, Direct)
	mustPut(t, s, live, Direct)
	mustPut(t, s, first, Direct)
	// This edit and the message at t0 both precede the initial poll. They
	// are interleaved by change sequence with the two eligible messages.
	if err := s.EditMessage(ctx, old.ID, "old edit"); err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, msg(conv, "boundary", 0, "before fractional cutoff"), Direct)
	mustPut(t, s, second, Direct)

	q := UpdatesQuery{Since: t0.Add(time.Nanosecond), Limit: 1}
	page := func(wantID string, wantMore bool) {
		t.Helper()
		rows, next, more, err := s.Updates(ctx, q)
		if err != nil || len(rows) != 1 || rows[0].ID != wantID || more != wantMore {
			t.Fatalf("page = %+v, more=%v, err=%v; want %s, more=%v", rows, more, err, wantID, wantMore)
		}
		q.Cursor, q.Since = next, time.Time{}
	}
	page(first.ID, true)
	if err := s.EditMessage(ctx, live.ID, "edited during backfill"); err != nil {
		t.Fatal(err)
	}
	page(second.ID, true)
	page(live.ID, false)
	if want := (sqlindex.Cursor{S: 7}).Encode(); q.Cursor != want {
		t.Errorf("drained cursor = %q; want sequence-only %q", q.Cursor, want)
	}

	// A sequence-only cursor issued by an older build continues to see
	// live changes regardless of message time.
	q.Cursor = "eyJzIjo2fQ" // {"s":6}
	page(live.ID, false)
}

func TestContainingItemMatchesScan(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	x := newSpaceIndex()
	scan := func(conv string, ts int64) string {
		best := ""
		for _, it := range x.items {
			if it.conv == conv && it.firstTs <= ts && ts <= it.lastTs && (best == "" || it.id < best) {
				best = it.id
			}
		}
		return best
	}
	convs := []string{"a", "b", "c"}
	for step := range 2000 {
		id := fmt.Sprint("w:", r.IntN(300))
		if r.IntN(4) == 0 {
			x.remove(id)
		} else {
			first := r.Int64N(1000)
			x.put(&vecItem{itemSpan: itemSpan{id: id, conv: convs[r.IntN(len(convs))], firstTs: first, lastTs: first + r.Int64N(60)}})
		}
		if step == 1000 {
			x.sortConvs() // as after a reload
		}
		conv, ts := convs[r.IntN(len(convs))], r.Int64N(1100)
		x.mu.RLock()
		got := ""
		if c := x.byConv[conv]; c != nil {
			got = c.containing(ts)
		}
		x.mu.RUnlock()
		if want := scan(conv, ts); got != want {
			t.Fatalf("step %d: item containing %s@%d = %q, want %q", step, conv, ts, got, want)
		}
	}
}

// shortEmbedder rejects texts longer than max as too long.
type shortEmbedder struct {
	max   int
	calls *int
}

func (e shortEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	*e.calls++
	out := make([][]float32, len(texts))
	for i, t := range texts {
		if len([]rune(t)) > e.max {
			return nil, fmt.Errorf("model: %w", ErrTooLong)
		}
		out[i] = []float32{float32(len([]rune(t)))}
	}
	return out, nil
}

func TestEmbedFittingShortensTooLongTexts(t *testing.T) {
	calls := 0
	vecs, err := embedFitting(context.Background(), shortEmbedder{max: 10, calls: &calls}, []string{"short", strings.Repeat("x", 40)})
	if err != nil {
		t.Fatal(err)
	}
	// The batch fails, "short" goes through alone, the long text is
	// halved twice: 40 and 20 are too long, 10 fits.
	if vecs[0][0] != 5 || vecs[1][0] != 10 || calls != 5 {
		t.Errorf("vecs = %v after %d calls", vecs, calls)
	}
	if _, err := embedFitting(context.Background(), shortEmbedder{max: 0, calls: &calls}, []string{"x"}); !errors.Is(err, ErrTooLong) {
		t.Errorf("a text that never fits = %v", err)
	}
}

// Reactions belong to their message: one per person, replaced by their
// next one, taken back with an empty emoji, read with the sender's name,
// and they never make the conversation await a reply.
func TestReactions(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	conv := "whatsapp:3725@s.whatsapp.net"
	mine := msg(conv, "1", 0, "test results are fine")
	mine.SenderID, mine.FromMe = "whatsapp:me", true
	mustPut(t, s, mine, Direct)
	if err := s.SetPersonName(ctx, conv, "Ann", RankAddress); err != nil {
		t.Fatal(err)
	}
	get := func() []Reaction {
		t.Helper()
		m, err := s.GetMessage(ctx, mine.ID)
		if err != nil {
			t.Fatal(err)
		}
		return m.Reactions
	}
	seq := func() int64 {
		t.Helper()
		m, err := s.GetMessage(ctx, mine.ID)
		if err != nil {
			t.Fatal(err)
		}
		return m.ChangeSeq
	}
	if err := s.React(ctx, mine.ID, Reaction{SenderID: conv, Emoji: "👍"}); err != nil {
		t.Fatal(err)
	}
	if err := s.React(ctx, mine.ID, Reaction{SenderID: conv, Emoji: "❤️"}); err != nil {
		t.Fatal(err)
	}
	if got := get(); len(got) != 1 || got[0].Emoji != "❤️" || got[0].SenderName != "Ann" || got[0].FromMe {
		t.Fatalf("reactions %+v", got)
	}
	before := seq()
	if err := s.React(ctx, mine.ID, Reaction{SenderID: conv, Emoji: "❤️"}); err != nil || seq() != before {
		t.Errorf("the same reaction again changed the message (%v)", err)
	}
	list, _, err := s.ListInbox(ctx, InboxQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].AwaitingReply || len(list[0].Last.Reactions) != 1 {
		t.Errorf("inbox after a reaction: %+v", list)
	}
	// Re-delivering the message keeps them; a network that reports them as
	// a whole replaces them.
	mustPut(t, s, mine, Direct)
	if got := get(); len(got) != 1 {
		t.Errorf("re-delivery dropped them: %+v", got)
	}
	if err := s.Batch(ctx, func(b *Batch) error {
		return b.SetReactions(ctx, mine.ID, []Reaction{{SenderID: "whatsapp:me", FromMe: true, Emoji: "😂"}})
	}); err != nil {
		t.Fatal(err)
	}
	if got := get(); len(got) != 1 || !got[0].FromMe || got[0].Emoji != "😂" {
		t.Errorf("snapshot not applied: %+v", got)
	}
	if err := s.React(ctx, mine.ID, Reaction{SenderID: "whatsapp:me"}); err != nil {
		t.Fatal(err)
	}
	if got := get(); got != nil {
		t.Errorf("taken back, still %+v", got)
	}
	if err := s.React(ctx, MessageID(conv, "nope"), Reaction{SenderID: conv, Emoji: "👍"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("reaction to an unknown message = %v", err)
	}
}

// A group waits for the user only when someone addressed them since their
// last message there: replied to one of their messages, or named them.
func TestGroupAwaitsWhenAddressed(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO persons (id, name, is_me) VALUES ('p_me', 'Casey Example', 1)`); err != nil {
		t.Fatal(err)
	}
	conv := "telegram:chat5"
	now := time.Now().Add(-time.Hour)
	put := func(id string, minutes int, sender, text, replyTo string) {
		t.Helper()
		m := msg(conv, id, 0, text)
		m.Timestamp, m.SenderID, m.ReplyToID = now.Add(time.Duration(minutes)*time.Minute), sender, replyTo
		m.FromMe = sender == "telegram:me"
		mustPut(t, s, m, Group)
	}
	waiting := func() InboxConversation {
		t.Helper()
		list, _, err := s.ListInbox(ctx, InboxQuery{})
		if err != nil || len(list) != 1 {
			t.Fatalf("list = %+v, %v", list, err)
		}
		return list[0]
	}
	put("1", 0, "telegram:me", "Kelder on vaba", "")
	put("2", 1, "telegram:ann", "Tore", "")
	put("3", 2, "telegram:bob", "Mõõtsin ära", "")
	if p := waiting(); p.AwaitingReply {
		t.Fatalf("a group talking among others waits: %+v", p)
	}
	put("4", 3, "telegram:erki", "Caseyle: kas panustad?", "")
	put("5", 4, "telegram:bob", "Ok", "")
	if p := waiting(); !p.AwaitingReply || p.Counterpart != "telegram:erki" || !p.WaitingSince.Equal(now.Add(3*time.Minute).Truncate(time.Millisecond)) {
		t.Fatalf("named: %+v", p)
	}
	put("6", 5, "telegram:me", "Jah", "")
	put("7", 6, "telegram:ann", "Ilus", "")
	if p := waiting(); p.AwaitingReply {
		t.Fatalf("answered, yet waits: %+v", p)
	}
	put("8", 7, "telegram:ann", "Mis mõttes?", MessageID(conv, "6"))
	if p := waiting(); !p.AwaitingReply || p.Counterpart != "telegram:ann" {
		t.Fatalf("a reply to the user's message: %+v", p)
	}
}

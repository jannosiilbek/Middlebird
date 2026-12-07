package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/prompt"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/zalando/go-keyring"
	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

const (
	me    = "ACoAAME"
	alice = "ACoAAALICE"
	bob   = "ACoAABOB"
	// Thread keys as LinkedIn sends them; the first contains a "/".
	aliceThread = "2-YWxp/Y2U=="
	teamThread  = "2-dGVhbQ=="
)

var t0 = time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)

func at(min int) int64 { return t0.Add(time.Duration(min) * time.Minute).UnixMilli() }

func convURN(thread string) string {
	return fmt.Sprintf("urn:li:msg_conversation:(urn:li:fsd_profile:%s,%s)", me, thread)
}

func msgURN(key string) string {
	return fmt.Sprintf("urn:li:msg_message:(urn:li:fsd_profile:%s,%s)", me, key)
}

func participant(id, first, last string) string {
	return fmt.Sprintf(`{"entityUrn":"urn:li:msg_messagingParticipant:urn:li:fsd_profile:%s","participantType":{"member":{"firstName":{"text":%q},"lastName":{"text":%q}}}}`, id, first, last)
}

func decode[T any](t *testing.T, s string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("decode %s: %v", s, err)
	}
	return v
}

func message(t *testing.T, thread, key, sender string, min int, text string, extra string) linkedingo.Message {
	t.Helper()
	names := map[string][2]string{me: {"Casey", "Example"}, alice: {"Alice", "Demo"}, bob: {"Bob", "Example"}}
	n := names[sender]
	if extra != "" {
		extra = "," + extra
	}
	return decode[linkedingo.Message](t, fmt.Sprintf(`{"entityUrn":%q,"conversationUrn":%q,"deliveredAt":%d,"body":{"text":%q},
		"messageBodyRenderFormat":"DEFAULT","sender":%s%s}`, msgURN(key), convURN(thread), at(min), text, participant(sender, n[0], n[1]), extra))
}

func aliceConversation(t *testing.T, read bool, lastRead int, msgs ...linkedingo.Message) linkedingo.Conversation {
	t.Helper()
	b, _ := json.Marshal(msgs)
	return decode[linkedingo.Conversation](t, fmt.Sprintf(`{"entityUrn":%q,"lastActivityAt":%d,"lastReadAt":%d,"read":%t,"groupChat":false,
		"categories":["INBOX","PRIMARY_INBOX"],"conversationParticipants":[%s,%s],"messages":{"elements":%s}}`,
		convURN(aliceThread), at(100), at(lastRead), read, participant(me, "Casey", "Example"), participant(alice, "Alice", "Demo"), b))
}

func teamConversation(t *testing.T) linkedingo.Conversation {
	t.Helper()
	return decode[linkedingo.Conversation](t, fmt.Sprintf(`{"entityUrn":%q,"title":"Middlebird team","lastActivityAt":%d,"read":true,"groupChat":true,
		"categories":["INBOX","PRIMARY_INBOX"],"conversationParticipants":[%s,%s,%s]}`,
		convURN(teamThread), at(50), participant(me, "Casey", "Example"), participant(alice, "Alice", "Demo"), participant(bob, "Bob", "Example")))
}

// fakeLinkedIn answers like LinkedIn's messaging endpoints.
type fakeLinkedIn struct {
	mu      sync.Mutex
	convs   []linkedingo.Conversation
	changed []linkedingo.Conversation
	history map[string][]linkedingo.Message // conversation URN -> newest first
	calls   int
	sends   []sentCall
	uploads []string
	posts   map[string]*linkedingo.IncludedData // feed update URN -> post
	marks   []string                            // "read:<urn>" or "unread:<urn>"
	fail    error
}

type sentCall struct {
	conv  string
	body  string
	rc    []linkedingo.SendRenderContent
	token string
}

func (f *fakeLinkedIn) GetCurrentUserProfile(context.Context) (*linkedingo.UserProfile, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	return &linkedingo.UserProfile{MiniProfile: linkedingo.MiniProfile{FirstName: "Casey", LastName: "Example", EntityURN: linkedingo.NewURN("urn:li:fs_miniProfile:" + me)}}, nil
}

func (f *fakeLinkedIn) GetConversationsUpdatedBefore(_ context.Context, before time.Time) (*linkedingo.CollectionResponse[linkedingo.ConversationCursorMetadata, linkedingo.Conversation], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	out := &linkedingo.CollectionResponse[linkedingo.ConversationCursorMetadata, linkedingo.Conversation]{}
	for _, c := range f.convs {
		if c.LastActivityAt.Before(before) && len(out.Elements) < 1 { // one per page, to exercise paging
			out.Elements = append(out.Elements, c)
		}
	}
	return out, nil
}

func (f *fakeLinkedIn) GetConversationsBySyncToken(context.Context) (*linkedingo.CollectionResponse[linkedingo.ConversationSyncMetadata, linkedingo.Conversation], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	out := &linkedingo.CollectionResponse[linkedingo.ConversationSyncMetadata, linkedingo.Conversation]{Elements: f.changed}
	out.Metadata.NewSyncToken = "fixture-next"
	f.changed = nil
	return out, nil
}

func (f *fakeLinkedIn) page(conv linkedingo.URN, from, count int) *linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message] {
	h := f.history[conv.String()]
	out := &linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message]{}
	end := min(from+count, len(h))
	if from < end {
		out.Elements = h[from:end]
	}
	if end < len(h) {
		out.Metadata.PrevCursor = fmt.Sprint(end)
	}
	return out
}

func (f *fakeLinkedIn) GetMessagesBefore(_ context.Context, conv linkedingo.URN, _ time.Time, count int) (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.page(conv, 0, count), nil
}

func (f *fakeLinkedIn) GetMessagesWithPrevCursor(_ context.Context, conv linkedingo.URN, cursor string, count int) (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	var from int
	_, _ = fmt.Sscan(cursor, &from)
	return f.page(conv, from, count), nil
}

func (f *fakeLinkedIn) UploadMedia(_ context.Context, typ linkedingo.MediaUploadType, filename, _ string, size int, r io.Reader) (linkedingo.URN, error) {
	b, _ := io.ReadAll(r)
	if len(b) != size {
		return linkedingo.URN{}, errors.New("size mismatch")
	}
	f.uploads = append(f.uploads, string(typ)+":"+filename)
	return linkedingo.NewURN("urn:li:digitalmediaAsset:D4E1"), nil
}

func (f *fakeLinkedIn) SendMessage(_ context.Context, conv linkedingo.URN, body linkedingo.SendMessageBody, rc []linkedingo.SendRenderContent, token string) (*linkedingo.MessageSentResponse, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	f.sends = append(f.sends, sentCall{conv: conv.String(), body: body.Text, rc: rc, token: token})
	var m linkedingo.Message
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"entityUrn":%q,"deliveredAt":%d}`, msgURN(fmt.Sprintf("2-c2VudA%d==", len(f.sends))), at(200))), &m)
	return &linkedingo.MessageSentResponse{Data: m}, nil
}

func (f *fakeLinkedIn) MarkConversationRead(_ context.Context, conv ...linkedingo.URN) (*linkedingo.MarkThreadReadResponse, error) {
	return f.mark("read", conv)
}

func (f *fakeLinkedIn) MarkConversationUnread(_ context.Context, conv ...linkedingo.URN) (*linkedingo.MarkThreadReadResponse, error) {
	return f.mark("unread", conv)
}

func (f *fakeLinkedIn) mark(how string, conv []linkedingo.URN) (*linkedingo.MarkThreadReadResponse, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	for _, u := range conv {
		f.marks = append(f.marks, how+":"+u.String())
	}
	return &linkedingo.MarkThreadReadResponse{}, nil
}

func (f *fakeLinkedIn) GetFeedDashUpdates(_ context.Context, update linkedingo.URN) (*linkedingo.IncludedData, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fail != nil {
		return nil, f.fail
	}
	if p, ok := f.posts[update.String()]; ok {
		return p, nil
	}
	return &linkedingo.IncludedData{}, nil
}

func newTestConnector(t *testing.T) *Connector {
	t.Helper()
	c := New()
	c.log = slog.New(slog.DiscardHandler)
	c.secrets = secrets.NewMemory()
	if err := c.open(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.release)
	c.self = ID + ":" + me
	return c
}

func TestIDs(t *testing.T) {
	u := linkedingo.NewURN(convURN(aliceThread))
	if got := convID(u); got != "linkedin:2-YWxp_Y2U==" {
		t.Errorf("convID = %q", got)
	}
	m := messageID(convID(u), linkedingo.NewURN(msgURN("2-bS8x==")))
	if m != "linkedin:2-YWxp_Y2U==/2-bS8x==" || messaging.NativeID(m) != "2-bS8x==" {
		t.Errorf("messageID = %q", m)
	}
	if got := personID(linkedingo.NewURN("urn:li:msg_messagingParticipant:urn:li:fsd_profile:" + alice)); got != "linkedin:"+alice {
		t.Errorf("personID = %q", got)
	}
	if got := urnKey(linkedingo.NewURN("urn:li:msg_conversation:2-plain")); got != "2-plain" {
		t.Errorf("non-tuple key = %q", got)
	}
}

func TestParseCurl(t *testing.T) {
	chrome := `curl 'https://www.linkedin.com/voyager/api/voyagerMessagingGraphQL/graphql?queryId=messengerConversations.abc&variables=(mailboxUrn:urn%3Ali%3Afsd_profile%3AACoAAME)' \
  -H 'accept: application/graphql' \
  -b $'bcookie="v=2&abc"; li_at=AQEDAT\'x; JSESSIONID="ajax:123"; g_state={"i_l":0}; lidc="b=VB"' \
  -H 'csrf-token: ajax:123' \
  -H $'x-li-page-instance: urn:li:page:d_flagship3_messaging_conversation_detail;AbC==' \
  -H 'x-li-track: {"clientVersion":"1.13.1","mpName":"voyager-web"}' \
  -H 'sec-ch-ua-platform: "macOS"' \
  -H 'user-agent: Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36' \
  --compressed`
	s, err := sessionFromCurl(chrome)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.Cookie, `li_at=AQEDAT'x`) || !strings.Contains(s.Cookie, `JSESSIONID="ajax:123"`) || strings.Contains(s.Cookie, "g_state") {
		t.Errorf("cookie = %q", s.Cookie)
	}
	if s.PageInstance != "urn:li:page:d_flagship3_messaging_conversation_detail;AbC==" || !strings.Contains(s.XLITrack, "voyager-web") {
		t.Errorf("headers = %q %q", s.PageInstance, s.XLITrack)
	}
	if !strings.Contains(s.BrowserHeaders["user-agent"], "Macintosh") || s.BrowserHeaders["sec-ch-ua-platform"] != `"macOS"` || len(s.BrowserHeaders) != 2 {
		t.Errorf("browser headers = %v", s.BrowserHeaders)
	}
	lc, jar, err := s.newClient(context.Background(), "", linkedingo.Handlers{})
	if err != nil || lc == nil || jar.GetCookie("JSESSIONID") != "ajax:123" {
		t.Errorf("client = %v, JSESSIONID %q", err, jar.GetCookie("JSESSIONID"))
	}

	firefox := "curl \"https://www.linkedin.com/voyager/api/me\" -H \"Cookie: li_at=A; JSESSIONID=\\\"ajax:9\\\"\" -H \"x-li-track: {}\""
	if s, err := sessionFromCurl(firefox); err != nil || !strings.Contains(s.Cookie, "li_at=A") {
		t.Errorf("firefox = %+v, %v", s, err)
	}

	for in, want := range map[string]string{
		"li_at=A; JSESSIONID=B":                                                    "not a cURL command",
		`curl 'https://www.linkedin.com/feed' -b 'bcookie=1'`:                      "no LinkedIn login cookies",
		`curl 'https://static.licdn.com/x.js' -b 'li_at=A; JSESSIONID=B'`:          "not to www.linkedin.com",
		`curl 'https://www.linkedin.com/feed' -b 'li_at=A; JSESSIONID=B`:           "unterminated",
		`curl 'https://evil-linkedin.com.example/' -b 'li_at=A; JSESSIONID=B'`:     "not to www.linkedin.com",
		`curl 'https://www.linkedin.com/voyager/api/me' -H 'cookie: JSESSIONID=B'`: "no LinkedIn login cookies",
	} {
		if _, err := sessionFromCurl(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", in, err, want)
		}
	}
}

// bigSecrets rejects large items like the macOS Keychain does.
type bigSecrets struct{ *secrets.Memory }

func (b bigSecrets) Set(k, v string) error {
	if len(v) > 3000 {
		return keyring.ErrSetDataTooBig
	}
	return b.Memory.Set(k, v)
}

func TestSessionStorage(t *testing.T) {
	dir := t.TempDir()
	st := newSessionStorage(bigSecrets{secrets.NewMemory()}, dir)
	if st.has() {
		t.Fatal("empty storage has a session")
	}
	small := session{Cookie: "li_at=A; JSESSIONID=B", ProfileID: me}
	if _, err := st.store(small); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.Path); !os.IsNotExist(err) {
		t.Error("small session written to a file")
	}
	big := session{Cookie: "li_at=A; JSESSIONID=B; x=" + strings.Repeat("y", 4000), ProfileID: me}
	raw, err := st.store(big)
	if err != nil {
		t.Fatal(err)
	}
	got, gotRaw, ok, err := st.load()
	if err != nil || !ok || got.Cookie != big.Cookie || gotRaw != raw {
		t.Errorf("load = %v %v", ok, err)
	}
	if fi, err := os.Stat(st.Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("fallback file = %v %v", fi, err)
	}
	if err := st.Delete(); err != nil || st.has() {
		t.Errorf("delete = %v", err)
	}
}

func TestInitialSyncAndBackfill(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	aliceURN := convURN(aliceThread)
	fake := &fakeLinkedIn{history: map[string][]linkedingo.Message{}}
	// 45 messages with Alice, newest first; every 15th mentions "verstapost".
	for i := 45; i >= 1; i-- {
		word, sender := "tavaline", alice
		if i%15 == 0 {
			word = "verstapost"
		}
		if i%2 == 0 {
			sender = me
		}
		fake.history[aliceURN] = append(fake.history[aliceURN], message(t, aliceThread, fmt.Sprintf("2-m%02d", i), sender, i, word, ""))
	}
	// Alice's conversation is unread since minute 43 and includes its last message.
	fake.convs = []linkedingo.Conversation{aliceConversation(t, false, 43, fake.history[aliceURN][0]), teamConversation(t)}
	fake.changed = []linkedingo.Conversation{teamConversation(t)}

	_ = c.initialSync(ctx, fake)
	if _, sy := c.Snapshot(); !sy.InitialComplete || sy.Conversations != 2 {
		t.Fatalf("sync = %+v", sy)
	}
	if f, _, _ := c.st.BackfillCounts(ctx); f != 2 {
		t.Fatalf("conversations with history = %d", f)
	}
	c.mu.Lock()
	c.cli = fake
	c.mu.Unlock()
	c.SetStatus(func(r *runState) { r.loggedIn, r.connected = true, true })

	n, ok := messaging.Networks.Lookup(ID)
	if !ok {
		t.Fatal("not registered for the inbox tools")
	}

	aliceID := "linkedin:2-YWxp_Y2U=="
	lc, err := c.msgs.ListConversations(ctx, messaging.ConversationQuery{Networks: []string{ID}})
	if err != nil || len(lc) != 2 {
		t.Fatalf("conversations = %+v %v", lc, err)
	}
	byID := map[string]messaging.Conversation{}
	for _, cv := range lc {
		byID[cv.ID] = cv
	}
	if a := byID[aliceID]; a.Name != "Alice Demo" || a.Type != messaging.Direct || a.UnreadCount != 1 {
		// Messages 44 (from me) and 45 (from Alice) are after minute 43.
		t.Errorf("alice = %+v", a)
	}
	if g := byID["linkedin:2-dGVhbQ=="]; g.Name != "Middlebird team" || g.Type != messaging.Group || g.UnreadCount != 0 {
		t.Errorf("team = %+v", g)
	}

	// The initial sync indexed 20; the history runner fetches the rest from
	// "LinkedIn" (reading only reads the index).
	fetchHistory(t, c, aliceID)
	seen, cursor := 0, ""
	for {
		gm, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: aliceID, Limit: 15, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		seen += len(gm.Messages)
		if seen == 15 {
			first := gm.Messages[0]
			if first.Text != "verstapost" || first.SenderName != "Alice Demo" || first.FromMe || first.ID != aliceID+"/2-m45" {
				t.Errorf("newest = %+v", first)
			}
		}
		if gm.NextCursor == "" {
			break
		}
		cursor = gm.NextCursor
	}
	if seen != 45 {
		t.Errorf("paged %d messages, want 45", seen)
	}
	if b, _ := c.st.backfill(ctx, aliceID); !b.Complete || b.Fetched != 45 {
		t.Errorf("backfill = %+v", b)
	}

	if hits, _, err := c.msgs.Search(ctx, messaging.SearchQuery{Conversations: messaging.ConversationFilter{Networks: []string{ID}}, Query: "verstapost"}); err != nil || len(hits) != 3 {
		t.Errorf("search hits = %d, want 3 (%v)", len(hits), err)
	}

	as, err := n.Accounts(ctx)
	if err != nil || len(as) != 1 || as[0].State != "ok" || as[0].Index.Messages != 45 || as[0].Handle != "linkedin:"+me || !strings.Contains(as[0].Sync, "2 complete") {
		t.Errorf("accounts = %+v %v", as, err)
	}

	team, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: "linkedin:2-dGVhbQ=="})
	if err != nil || !slices.ContainsFunc(team.Participants, func(p messaging.ParticipantInfo) bool { return p.Name == "Bob Example" }) {
		t.Errorf("team participants = %+v %v", team.Participants, err)
	}

	// Offline, reading still works and fetching history explains itself.
	c.mu.Lock()
	c.cli = nil
	c.mu.Unlock()
	if _, err := c.st.setURN(ctx, "linkedin:new", convURN("2-new")), c.msgs.EnsureConversation(ctx, messaging.Conversation{ID: "linkedin:new", Type: messaging.Direct}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: "linkedin:new"}); err != nil {
		t.Errorf("offline read = %v", err)
	}
	if _, err := c.backfill(ctx, "linkedin:new"); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("offline backfill = %v", err)
	}
}

// fetchHistory fetches a conversation's whole older history, as the
// history runner does.
func fetchHistory(t *testing.T, c *Connector, id string) {
	t.Helper()
	for {
		n, err := c.backfill(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
}

type failRecoveryPage struct{ *fakeLinkedIn }

func (f failRecoveryPage) GetMessagesWithPrevCursor(context.Context, linkedingo.URN, string, int) (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error) {
	return nil, errors.New("fixture page interrupted")
}

func TestRecoveryCommitsCheckpointAfterAllPages(t *testing.T) {
	c := newTestConnector(t)
	ctx := t.Context()
	key := kvSyncToken + ":" + c.selfID()
	before := deltaCheckpoint{Token: "durable", Since: time.Now().UTC().Add(-time.Hour)}
	if err := c.st.SetJSON(ctx, key, before); err != nil {
		t.Fatal(err)
	}
	f := &fakeLinkedIn{history: map[string][]linkedingo.Message{}}
	for i := 0; i < historyBatch+4; i++ {
		m := message(t, teamThread, fmt.Sprintf("new-%d", i), bob, i, "fixture", "")
		m.DeliveredAt.Time = before.Since.Add(time.Hour - time.Duration(i)*time.Minute)
		f.history[convURN(teamThread)] = append(f.history[convURN(teamThread)], m)
	}
	f.changed = []linkedingo.Conversation{teamConversation(t)}
	if err := c.catchUpChanges(ctx, failRecoveryPage{f}); err == nil {
		t.Fatal("expected second page failure")
	}
	got, err := c.checkpoint(ctx)
	if err != nil || got.Token != before.Token || !got.Since.Equal(before.Since) {
		t.Fatalf("checkpoint advanced on failure: %+v %v", got, err)
	}
	f.changed = []linkedingo.Conversation{teamConversation(t)}
	if err := c.catchUpChanges(ctx, f); err != nil {
		t.Fatal(err)
	}
	if got, err = c.checkpoint(ctx); err != nil || !got.Since.After(before.Since) {
		t.Fatal("checkpoint did not advance after recovery")
	}
	var count int
	if err := c.msgs.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM inbox_arrivals").Scan(&count); err != nil || count != historyBatch+4 {
		t.Fatalf("recovered %d: %v", count, err)
	}
}

func TestRealtimeEvents(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if _, err := c.ingestConversations(ctx, []linkedingo.Conversation{aliceConversation(t, true, 100)}); err != nil {
		t.Fatal(err)
	}
	aliceID := "linkedin:2-YWxp_Y2U=="
	ev := func(m linkedingo.Message) *linkedingo.DecoratedEvent {
		return &linkedingo.DecoratedEvent{Topic: linkedingo.NewURN("urn:li-realtime:messagesTopic:urn:li-realtime:myself"),
			Payload: linkedingo.DecoratedEventPayload{Data: linkedingo.DecoratedEventData{DecoratedMessage: &linkedingo.DecoratedMessage{Result: m}}}}
	}
	unread := func() int {
		cv, err := c.msgs.GetConversation(ctx, aliceID)
		if err != nil {
			t.Fatal(err)
		}
		return cv.UnreadCount
	}

	c.onDecoratedEvent(ctx, ev(message(t, aliceThread, "2-r1", alice, 101, "Tere!", "")))
	c.onDecoratedEvent(ctx, ev(message(t, aliceThread, "2-r2", alice, 102, "Kas said kätte?",
		fmt.Sprintf(`"renderContent":[{"file":{"name":"leping.pdf","mediaType":"application/pdf","byteSize":1234}},{"repliedMessageContent":{"originalMessage":{"entityUrn":%q}}}]`, msgURN("2-r1")))))
	if n := unread(); n != 2 {
		t.Errorf("unread after two messages = %d", n)
	}
	m, err := c.msgs.GetMessage(ctx, aliceID+"/2-r2")
	if err != nil {
		t.Fatal(err)
	}
	if m.Kind != messaging.KindDocument || m.Media.FileName != "leping.pdf" || m.ReplyToID != aliceID+"/2-r1" || m.Text != "Kas said kätte?" {
		t.Errorf("document reply = %+v", m)
	}

	// Edits and recalls arrive as the same message with a new render format.
	edited := message(t, aliceThread, "2-r1", alice, 101, "Tere, Casey!", "")
	edited.MessageBodyRenderFormat = linkedingo.MessageBodyRenderFormatEdited
	c.onDecoratedEvent(ctx, ev(edited))
	if m, _ := c.msgs.GetMessage(ctx, aliceID+"/2-r1"); !m.Edited || m.Text != "Tere, Casey!" {
		t.Errorf("edited = %+v", m)
	}
	recalled := message(t, aliceThread, "2-r2", alice, 102, "", "")
	recalled.MessageBodyRenderFormat = linkedingo.MessageBodyRenderFormatRecalled
	c.onDecoratedEvent(ctx, ev(recalled))
	if m, _ := c.msgs.GetMessage(ctx, aliceID+"/2-r2"); !m.Deleted || m.Text != "" {
		t.Errorf("recalled = %+v", m)
	}
	// A recall seen again (e.g. in a later sync) is no error.
	if _, err := c.writeMessages(ctx, aliceID, messaging.Direct, []linkedingo.Message{recalled}); err != nil {
		t.Errorf("recall again: %v", err)
	}
	system := message(t, aliceThread, "2-r3", alice, 103, "Alice joined", "")
	system.MessageBodyRenderFormat = linkedingo.MessageBodyRenderFormatSystem
	c.onDecoratedEvent(ctx, ev(system))
	if _, err := c.msgs.GetMessage(ctx, aliceID+"/2-r3"); !errors.Is(err, messaging.ErrNotFound) {
		t.Error("system message indexed")
	}
	if n := unread(); n != 2 {
		t.Errorf("unread changed by edit/recall: %d", n)
	}
	// The user replying from the browser clears the unread count.
	c.onDecoratedEvent(ctx, ev(message(t, aliceThread, "2-r4", me, 104, "Jah!", "")))
	if n := unread(); n != 0 {
		t.Errorf("unread after own reply = %d", n)
	}

	// Reactions: realtime, set and taken back by who reacted; with a
	// one-to-one message, as counts (the user's flagged, the rest Alice's).
	tere, _ := c.msgs.GetMessage(ctx, aliceID+"/2-r1")
	reaction := func(added bool) *linkedingo.DecoratedEvent {
		return &linkedingo.DecoratedEvent{Topic: linkedingo.NewURN("urn:li-realtime:messageReactionSummariesTopic:urn:li-realtime:myself"),
			Payload: linkedingo.DecoratedEventPayload{Data: linkedingo.DecoratedEventData{DecoratedReactionSummary: &linkedingo.DecoratedReactionSummary{
				Result: decode[linkedingo.RealtimeReactionSummary](t, fmt.Sprintf(`{"reactionAdded":%t,"actor":%s,"message":{"entityUrn":%q},"reactionSummary":{"emoji":"👍","count":1}}`,
					added, participant(alice, "Alice", "Demo"), msgURN("2-r4")))}}}}
	}
	c.onDecoratedEvent(ctx, reaction(true))
	if m, _ := c.msgs.GetMessage(ctx, aliceID+"/2-r4"); len(m.Reactions) != 1 || m.Reactions[0].SenderID != tere.SenderID || m.Reactions[0].Emoji != "👍" {
		t.Errorf("realtime reaction = %+v", m.Reactions)
	}
	c.onDecoratedEvent(ctx, reaction(false))
	if m, _ := c.msgs.GetMessage(ctx, aliceID+"/2-r4"); m.Reactions != nil {
		t.Errorf("reaction taken back, still %+v", m.Reactions)
	}
	if _, err := c.writeMessages(ctx, aliceID, messaging.Direct, []linkedingo.Message{
		message(t, aliceThread, "2-r1", alice, 101, "Tere, Casey!", `"reactionSummaries":[{"count":2,"emoji":"❤️","viewerReacted":true}]`)}); err != nil {
		t.Fatal(err)
	}
	if m, _ := c.msgs.GetMessage(ctx, aliceID+"/2-r1"); len(m.Reactions) != 2 {
		t.Errorf("reactions from counts = %+v", m.Reactions)
	}
	if n := unread(); n != 0 {
		t.Errorf("reactions changed the unread count: %d", n)
	}

	// A badge update without a conversation asks for a catch-up.
	c.onDecoratedEvent(ctx, &linkedingo.DecoratedEvent{Topic: linkedingo.NewURN("urn:li-realtime:tabBadgeUpdateTopic:urn:li-realtime:myself")})
	select {
	case <-c.catchUp:
	default:
		t.Error("no catch-up requested")
	}
	fake := &fakeLinkedIn{history: map[string][]linkedingo.Message{convURN(teamThread): {message(t, teamThread, "2-t2", bob, 106, "uus", ""), message(t, teamThread, "2-t1", bob, 105, "vana", "")}}}
	fake.changed = []linkedingo.Conversation{teamConversation(t)}
	if err := c.catchUpChanges(ctx, fake); err != nil {
		t.Fatal(err)
	}
	ms, _, _ := c.msgs.ListMessages(ctx, messaging.MessageQuery{ConversationID: "linkedin:2-dGVhbQ=="})
	if len(ms) != 2 || ms[0].SenderName != "Bob Example" {
		t.Errorf("caught-up messages = %+v", ms)
	}
}

func TestMarkRead(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if _, err := c.ingestConversations(ctx, []linkedingo.Conversation{aliceConversation(t, true, 100, message(t, aliceThread, "2-q", alice, 90, "Küsimus?", ""))}); err != nil {
		t.Fatal(err)
	}
	conv, err := c.msgs.GetConversation(ctx, "linkedin:2-YWxp_Y2U==")
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeLinkedIn{}
	c.mu.Lock()
	c.cli = fake
	c.mu.Unlock()
	if err := c.markRead(ctx, conv, true, messaging.Message{}); err != nil {
		t.Fatal(err)
	}
	if err := c.markRead(ctx, conv, false, messaging.Message{}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"read:" + convURN(aliceThread), "unread:" + convURN(aliceThread)}; !slices.Equal(fake.marks, want) {
		t.Errorf("marks = %v, want %v", fake.marks, want)
	}
}

func TestSendMessage(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if _, err := c.ingestConversations(ctx, []linkedingo.Conversation{aliceConversation(t, true, 100, message(t, aliceThread, "2-q", alice, 90, "Küsimus?", ""))}); err != nil {
		t.Fatal(err)
	}
	conv, err := c.msgs.GetConversation(ctx, "linkedin:2-YWxp_Y2U==")
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeLinkedIn{}
	c.mu.Lock()
	c.cli = fake
	c.mu.Unlock()

	m, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, Text: "Middlebird send test", IdempotencyKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if s := fake.sends[0]; s.conv != convURN(aliceThread) || s.body != "Middlebird send test" || s.token != originToken("k") || len(s.rc) != 0 {
		t.Errorf("send = %+v", s)
	}
	if m.ID != conv.ID+"/2-c2VudA1==" || !m.FromMe || m.SenderID != "linkedin:"+me || !m.Timestamp.Equal(t0.Add(200*time.Minute)) {
		t.Errorf("sent = %+v", m)
	}
	if u, ok, _ := c.st.urn(ctx, m.ID); !ok || u != msgURN("2-c2VudA1==") {
		t.Errorf("sent URN = %q", u)
	}

	// A reply with an image attachment.
	path := filepath.Join(t.TempDir(), "pilt.png")
	if err := os.WriteFile(path, []byte("\x89PNG...."), 0o600); err != nil {
		t.Fatal(err)
	}
	quoted, _ := c.msgs.GetMessage(ctx, conv.ID+"/2-q")
	m, err = c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, ReplyTo: &quoted,
		Attachment: &messaging.Attachment{Path: path, FileName: "pilt.png", MIMEType: "image/png", Kind: messaging.KindImage, Size: 8, Caption: "vaata"}})
	if err != nil {
		t.Fatal(err)
	}
	s := fake.sends[1]
	if s.body != "vaata" || len(s.rc) != 2 || s.rc[0].File == nil || s.rc[0].File.Name != "pilt.png" || fake.uploads[0] != "MESSAGING_PHOTO_ATTACHMENT:pilt.png" {
		t.Errorf("media send = %+v, uploads %v", s, fake.uploads)
	}
	if r := s.rc[1].RepliedMessageContent; r == nil || r.OriginalMessageURN.String() != msgURN("2-q") || r.MessageBody.Text != "Küsimus?" ||
		r.OriginalSenderURN.String() != "urn:li:msg_messagingParticipant:urn:li:fsd_profile:"+alice {
		t.Errorf("reply = %+v", s.rc[1].RepliedMessageContent)
	}
	if m.Kind != messaging.KindImage || m.ReplyToID != quoted.ID {
		t.Errorf("sent media = %+v", m)
	}

	// Errors an agent can act on.
	fake.fail = &linkedingo.ResponseError{StatusCode: 403}
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, Text: "x"}); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("403 = %v", err)
	}
	fake.fail = fmt.Errorf("wrapped: %w", linkedingo.ErrTokenInvalidated)
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, Text: "x"}); err == nil || !strings.Contains(err.Error(), "middlebird linkedin login") {
		t.Errorf("auth = %v", err)
	}
	c.mu.Lock()
	c.cli = nil
	c.mu.Unlock()
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, Text: "x"}); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("offline = %v", err)
	}
}

func TestLogin(t *testing.T) {
	dir := t.TempDir()
	mem := secrets.NewMemory()
	var out strings.Builder
	curl := `curl 'https://www.linkedin.com/voyager/api/me' -b 'li_at=A; JSESSIONID="ajax:1"' -H 'x-li-track: {"mpName":"voyager-web"}'`
	fake := &fakeLinkedIn{}
	o := LoginOptions{DataDir: dir, Secrets: mem, Stdin: true, Prompt: &prompt.Prompter{In: strings.NewReader(curl), Out: &out},
		newClient: func(session) (api, error) { return fake, nil }}
	if err := Login(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	st := newSessionStorage(mem, dir)
	s, _, ok, err := st.load()
	if err != nil || !ok || s.ProfileID != me || s.Name != "Casey Example" || !strings.Contains(s.Cookie, "li_at=A") {
		t.Errorf("stored = %+v %v", s, err)
	}
	if !strings.Contains(out.String(), "Logged in as Casey Example") || strings.Contains(out.String(), "li_at") {
		t.Errorf("output = %q", out.String())
	}

	fake.fail = &linkedingo.ResponseError{StatusCode: 401}
	o.Prompt = &prompt.Prompter{In: strings.NewReader(curl), Out: io.Discard}
	if err := Login(context.Background(), o); err == nil || !strings.Contains(err.Error(), "did not accept") {
		t.Errorf("rejected login = %v", err)
	}

	// The daemon's status reflects the stored session, without connecting.
	got, err := ReadStatus(context.Background(), dir, mem)
	if err != nil || got.State != "starting" || got.Handle != "linkedin:"+me {
		t.Errorf("status = %+v %v", got, err)
	}
	if err := Logout(context.Background(), dir, mem, true); err != nil || st.has() {
		t.Errorf("logout = %v", err)
	}
}

func TestStartWithoutLoginAndHealth(t *testing.T) {
	dir := t.TempDir()
	c := New()
	if err := c.Start(context.Background(), connector.Env{DataDir: dir, Secrets: secrets.NewMemory(), Logger: slog.New(slog.DiscardHandler)}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		h := c.Health(context.Background())
		if h.Status == connector.StatusDown && strings.Contains(h.Detail, "middlebird linkedin login") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("health = %+v", h)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := c.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}

	c = newTestConnector(t)
	c.SetStatus(func(s *runState) { s.loggedIn = true })
	if h := c.Health(context.Background()); h.Status != connector.StatusDegraded {
		t.Errorf("logged in, not connected = %+v", h)
	}
	c.SetStatus(func(s *runState) { s.problem = "LinkedIn ended the session" })
	if st, _ := c.Snapshot(); st.Conn().State != sources.AccountError {
		t.Errorf("state = %s", st.Conn().State)
	}
}

func TestSafeAPIRecoversPanics(t *testing.T) {
	_, err := guard(func() (*int, error) { panic("nil pointer") })
	if err == nil || !strings.Contains(err.Error(), "unexpected LinkedIn response") {
		t.Errorf("err = %v", err)
	}
	if _, err := guard(func() (*int, error) { return nil, nil }); !errors.Is(err, errEmpty) {
		t.Errorf("empty = %v", err)
	}
}

func TestSharedPosts(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	aliceID := "linkedin:2-YWxp_Y2U=="
	const post = "urn:li:fsd_update:(urn:li:activity:7389,MESSAGING_RESHARE,EMPTY,DEFAULT,false)"
	const link = "https://www.linkedin.com/feed/update/urn:li:activity:7389/"
	share := func(key string, min int, body string) linkedingo.Message {
		return message(t, aliceThread, key, alice, min, body, fmt.Sprintf(`"renderContent":[{"hostUrnData":{"type":"FEED_UPDATE","hostUrn":%q}}]`, post))
	}
	get := func(key string) messaging.Message {
		t.Helper()
		m, err := c.msgs.GetMessage(ctx, aliceID+"/"+key)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if _, err := c.ingestConversations(ctx, []linkedingo.Conversation{aliceConversation(t, true, 100)}); err != nil {
		t.Fatal(err)
	}

	// Offline, a shared post shows its link.
	if _, err := c.writeMessages(ctx, aliceID, messaging.Direct, []linkedingo.Message{share("2-s1", 10, "")}); err != nil {
		t.Fatal(err)
	}
	if m := get("2-s1"); m.Kind != messaging.KindOther || m.Text != link {
		t.Errorf("offline share = %+v", m)
	}

	// Connected, it shows the post's author and text, after any comment.
	fake := &fakeLinkedIn{posts: map[string]*linkedingo.IncludedData{post: decode[*linkedingo.IncludedData](t,
		`{"actor":{"name":{"text":"Kaarel Kotkas"}},"commentary":{"text":{"text":"Veriff is hiring."}}}`)}}
	c.mu.Lock()
	c.cli = fake
	c.mu.Unlock()
	if _, err := c.writeMessages(ctx, aliceID, messaging.Direct, []linkedingo.Message{share("2-s1", 10, ""), share("2-s2", 11, "Vaata seda")}); err != nil {
		t.Fatal(err)
	}
	if m := get("2-s1"); m.Kind != messaging.KindOther || m.Text != "Kaarel Kotkas — Veriff is hiring.\n"+link {
		t.Errorf("share = %q", m.Text)
	}
	if m := get("2-s2"); m.Text != "Vaata seda\nKaarel Kotkas — Veriff is hiring.\n"+link {
		t.Errorf("share with comment = %q", m.Text)
	}
	if fake.calls != 1 {
		t.Errorf("post fetched %d times, want once", fake.calls)
	}
	// The stored post outlives a failing LinkedIn, and realtime messages read it too.
	fake.fail = errors.New("down")
	c.onRealtimeMessage(ctx, share("2-s3", 12, ""))
	if m := get("2-s3"); m.Text != "Kaarel Kotkas — Veriff is hiring.\n"+link {
		t.Errorf("realtime share = %q", m.Text)
	}
}

func TestReadAgainAfterIngestUpgrade(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	aliceID := "linkedin:2-YWxp_Y2U=="
	const post = "urn:li:fsd_update:(urn:li:activity:7389,MESSAGING_RESHARE,EMPTY,DEFAULT,false)"
	shared := message(t, aliceThread, "2-s1", alice, 10, "", fmt.Sprintf(`"renderContent":[{"hostUrnData":{"type":"FEED_UPDATE","hostUrn":%q}}]`, post))
	older := message(t, aliceThread, "2-s0", alice, 5, "", fmt.Sprintf(`"renderContent":[{"hostUrnData":{"type":"FEED_UPDATE","hostUrn":%q}}]`, post))
	fake := &fakeLinkedIn{
		convs:   []linkedingo.Conversation{aliceConversation(t, true, 100, shared)},
		history: map[string][]linkedingo.Message{convURN(aliceThread): {shared, older}},
		posts:   map[string]*linkedingo.IncludedData{post: {Actor: &linkedingo.Actor{Name: &linkedingo.TextViewModel{Text: "Kaarel Kotkas"}}}},
	}
	// Indexed by an older Middlebird: synced, but the share read as empty.
	if err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		for _, m := range []string{"2-s1", "2-s0"} {
			if _, err := b.PutMessage(ctx, messaging.Message{ID: aliceID + "/" + m, ConversationID: aliceID, SenderID: "linkedin:" + alice, Kind: messaging.KindOther, Timestamp: t0}, messaging.Direct); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.st.setBackfill(ctx, aliceID, backfillState{Fetched: 2, Complete: true}); err != nil {
		t.Fatal(err)
	}
	c.SetSync(func(y *syncStats) { y.InitialComplete = true })
	c.mu.Lock()
	c.cli = fake
	c.mu.Unlock()

	_ = c.initialSync(ctx, fake)
	if _, sy := c.Snapshot(); !sy.InitialComplete || sy.IngestVersion != ingestVersion {
		t.Fatalf("sync = %+v", sy)
	}
	for _, key := range []string{"2-s1", "2-s0"} {
		if m, _ := c.msgs.GetMessage(ctx, aliceID+"/"+key); !strings.HasPrefix(m.Text, "Kaarel Kotkas\nhttps://") {
			t.Errorf("%s after upgrade = %q", key, m.Text)
		}
	}
	// Once read with the current version, a restart does not read again.
	calls := fake.calls
	_ = c.initialSync(ctx, fake)
	if fake.calls != calls {
		t.Errorf("read again on restart: %d calls", fake.calls-calls)
	}
}

func TestOriginTokenFromKey(t *testing.T) {
	// A retried send must derive the same token, or LinkedIn sends it twice.
	if got := originToken("k1"); got != "7628144c-d89a-dd99-1ca7-b2391fd34d76" {
		t.Errorf("originToken = %s", got)
	}
}

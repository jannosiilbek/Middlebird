package messenger

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/prompt"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	"go.mau.fi/whatsmeow/proto/waArmadilloBackupCommon"
	"go.mau.fi/whatsmeow/proto/waArmadilloBackupMessage"
	"go.mau.fi/whatsmeow/proto/waArmadilloXMA"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"maunium.net/go/mautrix/bridgev2"
)

const (
	me     int64 = 100001
	alice  int64 = 200001
	bob    int64 = 200002
	family int64 = 900001 // unencrypted group
	carol  int64 = 200003 // encrypted one-to-one
	club   int64 = 900002 // encrypted group
	oldKey int64 = 800001 // Facebook thread key that moved to club
	spam   int64 = 700001
)

var t0 = time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)

func at(min int) int64 { return t0.Add(time.Duration(min) * time.Minute).UnixMilli() }

func newTestConnector(t *testing.T) *Connector {
	t.Helper()
	c := New()
	c.log = slog.New(slog.DiscardHandler)
	c.secrets = secrets.NewMemory()
	if err := c.open(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.release)
	c.self.Store(me)
	return c
}

func lsText(thread int64, id string, sender int64, min int, text string) *table.LSInsertMessage {
	return &table.LSInsertMessage{ThreadKey: thread, MessageId: id, SenderId: sender, TimestampMs: at(min), Text: text}
}

// inbox is a sync table like the one messenger.com loads on start.
func inbox() *table.LSTable {
	return &table.LSTable{
		LSDeleteThenInsertContact: []*table.LSDeleteThenInsertContact{{Id: me, Name: "Casey Example"}, {Id: alice, Name: "Alice Demo"}},
		LSVerifyContactRowExists:  []*table.LSVerifyContactRowExists{{ContactId: bob, Name: "Bob Example"}, {ContactId: carol, Name: "Carol Sample"}},
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{
			{ThreadKey: alice, ThreadType: table.ONE_TO_ONE, FolderName: "inbox", LastActivityTimestampMs: at(10), UnreadMessageCount: 2},
			{ThreadKey: family, ThreadType: table.GROUP_THREAD, ThreadName: "Pere", FolderName: "archived", LastActivityTimestampMs: at(20)},
			{ThreadKey: carol, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE, FolderName: "inbox", LastActivityTimestampMs: at(5)},
			{ThreadKey: spam, ThreadType: table.ONE_TO_ONE, FolderName: "spam"},
		},
		LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{ThreadKey: oldKey, ThreadJID: club, ThreadType: table.ENCRYPTED_OVER_WA_GROUP}},
		LSUpdateOrInsertThread:     []*table.LSUpdateOrInsertThread{{ThreadKey: oldKey, ThreadType: table.GROUP_THREAD, ThreadName: "Klubi"}},
		LSAddParticipantIdToGroupThread: []*table.LSAddParticipantIdToGroupThread{
			{ThreadKey: family, ContactId: me}, {ThreadKey: family, ContactId: alice, IsAdmin: true}, {ThreadKey: family, ContactId: bob},
		},
		LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: alice, MinMessageId: "mid.$a1", MinTimestampMs: at(1), MaxTimestampMs: at(3), HasMoreBefore: true}},
		LSUpsertMessage: []*table.LSUpsertMessage{
			{ThreadKey: alice, MessageId: "mid.$a1", SenderId: alice, TimestampMs: at(1), Text: "Tere! Kas homme sobib?"},
			{ThreadKey: alice, MessageId: "mid.$a2", SenderId: me, TimestampMs: at(2), Text: "Sobib", ReplySourceId: "mid.$a1"},
			{ThreadKey: alice, MessageId: "mid.$a3", SenderId: alice, TimestampMs: at(3)},
			{ThreadKey: alice, MessageId: "mid.$admin", SenderId: alice, TimestampMs: at(3), Text: "Alice waved", IsAdminMessage: true},
		},
		LSInsertBlobAttachment: []*table.LSInsertBlobAttachment{
			{MessageId: "mid.$a3", AttachmentType: table.AttachmentTypeAudio, Filename: "audioclip-1.mp4", AttachmentMimeType: "audio/mpeg", Filesize: 2048, PlayableDurationMs: 7000},
		},
	}
}

func TestStateStorage(t *testing.T) {
	ctx := context.Background()
	db, err := sqlindex.OpenMemory(ctx, stateSchema)
	if err != nil {
		t.Fatal(err)
	}
	s := &state{sqlindex.StateDB{DB: db}}
	defer func() { _ = s.Close() }()
	if err := s.setThread(ctx, convID(carol), threadInfo{Type: int64(table.ENCRYPTED_OVER_WA_ONE_TO_ONE), E2EE: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.markE2EE(ctx, convID(club), int64(table.ENCRYPTED_OVER_WA_GROUP)); err != nil {
		t.Fatal(err)
	}
	if ti, ok, _ := s.thread(ctx, convID(club)); !ok || !ti.E2EE || table.ThreadType(ti.Type) != table.ENCRYPTED_OVER_WA_GROUP {
		t.Errorf("thread = %+v %t", ti, ok)
	}
	if _, ok, _ := s.thread(ctx, convID(bob)); ok {
		t.Error("unknown thread found")
	}
	_ = s.setHybrid(ctx, oldKey, club)
	if s.mapKey(ctx, oldKey) != club || s.mapKey(ctx, alice) != alice {
		t.Error("hybrid mapping")
	}
	group, direct := threadInfo{Type: int64(table.ENCRYPTED_OVER_WA_GROUP), E2EE: true}, threadInfo{Type: int64(table.ENCRYPTED_OVER_WA_ONE_TO_ONE), E2EE: true}
	if k, _ := s.openKey(ctx, club, group); k != oldKey {
		t.Errorf("openKey(club) = %d, want the group thread it was before", k)
	}
	if k, _ := s.openKey(ctx, family, group); k != 0 {
		t.Errorf("openKey(family) = %d, want none", k)
	}
	if k, _ := s.openKey(ctx, carol, direct); k != carol {
		t.Errorf("openKey(carol) = %d, want the one-to-one thread with the same key", k)
	}
	_ = s.setProgress(ctx, openThread, convID(club), backfillState{OldestID: "mid.$old", Complete: true})
	if own, _ := s.backfill(ctx, convID(club)); own != (backfillState{}) {
		t.Errorf("the old thread's progress leaked into the chat's own: %+v", own)
	}
	_ = s.addMember(ctx, convID(family), personID(alice), false)
	_ = s.addMember(ctx, convID(family), personID(alice), true)
	_ = s.addMember(ctx, convID(family), personID(bob), false)
	_ = s.removeMember(ctx, convID(family), personID(bob))
	if ms, _ := s.members(ctx, convID(family)); len(ms) != 1 || !ms[0].Admin {
		t.Errorf("members = %+v", ms)
	}
	b := backfillState{OldestTS: 5, OldestID: "mid.$x", Fetched: 3}
	_ = s.setBackfill(ctx, convID(alice), b)
	if got, _ := s.backfill(ctx, convID(alice)); got != b {
		t.Errorf("backfill = %+v", got)
	}
	if f, comp, _ := s.BackfillCounts(ctx); f != 1 || comp != 0 {
		t.Errorf("counts = %d %d", f, comp)
	}
	_ = s.IndexMessageKeep(ctx, "mid.$x", convID(alice))
	if conv, ok, _ := s.ConversationOf(ctx, "mid.$x"); !ok || conv != convID(alice) {
		t.Error("message index")
	}
	_ = s.SetKV(ctx, "k", "v")
	if v, _ := s.KV(ctx, "k"); v != "v" {
		t.Error("kv")
	}
}

func TestSessionStorage(t *testing.T) {
	dir := t.TempDir()
	st := newSessionStorage(secrets.NewMemory(), dir)
	if _, err := st.load(); !errors.Is(err, errNoSession) || st.Has() {
		t.Fatalf("empty store: %v", err)
	}
	ck := &cookies.Cookies{Platform: platform}
	ck.UpdateValues(map[cookies.MetaCookieName]string{cookies.MetaCookieName("c_user"): "100001", cookies.MetaCookieName("xs"): "secret"})
	in := &session{Platform: platform, Cookies: ck, WADeviceID: 7, UserID: me, Name: "Casey",
		HistoryDevice: &securehistory.Device{ID: "dev", BackupID: "b"}}
	if err := st.store(in); err != nil {
		t.Fatal(err)
	}
	out, err := st.load()
	if err != nil {
		t.Fatal(err)
	}
	if out.WADeviceID != 7 || !out.historyEnabled() || out.cookies().Platform != platform || out.Cookies.GetUserID() != me {
		t.Errorf("session = %+v", out)
	}
	if err := st.Delete(); err != nil || st.Has() {
		t.Fatalf("delete: %v", err)
	}
	if !types.MessengerLiteAndroid.IsMessenger() {
		t.Error("platform is not a Messenger platform")
	}
}

func TestIngestTable(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	res, err := c.ingestTable(ctx, inbox(), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.ranges[alice] == nil || res.added[convID(alice)] != 3 {
		t.Errorf("result = %+v", res)
	}

	convs, _ := c.msgs.ListConversations(ctx, messaging.ConversationQuery{Networks: []string{ID}})
	byID := map[string]messaging.Conversation{}
	for _, v := range convs {
		byID[v.ID] = v
	}
	if a := byID[convID(alice)]; a.Name != "Alice Demo" || a.Type != messaging.Direct || a.UnreadCount != 2 {
		t.Errorf("alice = %+v", a)
	}
	if f := byID[convID(family)]; f.Name != "Pere" || f.Type != messaging.Group || !f.Archived {
		t.Errorf("family = %+v", f)
	}
	if k := byID[convID(club)]; k.Name != "Klubi" || k.Type != messaging.Group {
		t.Errorf("hybrid group = %+v (all %v)", k, byID)
	}
	if _, ok := byID[convID(spam)]; ok {
		t.Error("spam thread indexed")
	}
	if ti, _, _ := c.st.thread(ctx, convID(club)); !ti.E2EE {
		t.Error("hybrid thread lost its encrypted type")
	}
	if ti, _, _ := c.st.thread(ctx, convID(carol)); !ti.E2EE {
		t.Error("encrypted thread not marked")
	}
	ps, _ := c.msgs.Participants(ctx, convID(family))
	if len(ps) != 3 || !ps[0].IsAdmin || ps[0].Name != "Alice Demo" {
		t.Errorf("participants = %+v", ps)
	}

	msgs, _, _ := c.msgs.ListMessages(ctx, messaging.MessageQuery{ConversationID: convID(alice)})
	if len(msgs) != 3 {
		t.Fatalf("messages = %+v", msgs)
	}
	voice, sobib := msgs[0], msgs[1]
	if voice.Kind != messaging.KindVoice || voice.Media.DurationSeconds != 7 || voice.Media.MIMEType != "audio/mpeg" {
		t.Errorf("voice = %+v %+v", voice, voice.Media)
	}
	if !sobib.FromMe || sobib.SenderName != "Casey Example" || sobib.ReplyToID != convID(alice)+"/mid.$a1" {
		t.Errorf("reply = %+v", sobib)
	}

	// Live: a new message, an edit (no thread key), an unsend, reactions
	// (one taken back), and the user reading the chat elsewhere.
	live := &table.LSTable{
		LSInsertMessage: []*table.LSInsertMessage{lsText(family, "mid.$f1", bob, 30, "Kes toob kooki?")},
		LSUpsertReaction: []*table.LSUpsertReaction{
			{ThreadKey: family, MessageId: "mid.$f1", ActorId: me, Reaction: "😋"},
			{ThreadKey: family, MessageId: "mid.$f1", ActorId: alice, Reaction: "👍"},
		},
		LSDeleteReaction: []*table.LSDeleteReaction{{ThreadKey: family, MessageId: "mid.$f1", ActorId: alice}},
		LSEditMessage:    []*table.LSEditMessage{{MessageID: "mid.$a1", Text: "Tere! Kas ülehomme sobib?", EditCount: 1}},
		LSDeleteThenInsertMessage: []*table.LSDeleteThenInsertMessage{
			{ThreadKey: alice, MessageId: "mid.$a2", IsUnsent: true},
			{ThreadKey: alice, MessageId: "mid.$unknown", IsUnsent: true},
		},
	}
	if _, err := c.ingestTable(ctx, live, true); err != nil {
		t.Fatal(err)
	}
	var receipts int
	if err := c.msgs.Reader().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM inbox_arrivals WHERE owner=?", personID(c.selfID())).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("incoming receipts = %d, want 1: %v", receipts, err)
	}
	if f, _ := c.msgs.GetConversation(ctx, convID(family)); f.UnreadCount != 1 {
		t.Errorf("family unread = %d", f.UnreadCount)
	}
	if m, _ := c.msgs.GetMessage(ctx, convID(alice)+"/mid.$a1"); !m.Edited || !strings.Contains(m.Text, "ülehomme") {
		t.Errorf("edited = %+v", m)
	}
	if m, _ := c.msgs.GetMessage(ctx, convID(alice)+"/mid.$a2"); !m.Deleted {
		t.Errorf("unsent = %+v", m)
	}
	if m, _ := c.msgs.GetMessage(ctx, convID(family)+"/mid.$f1"); len(m.Reactions) != 1 || m.Reactions[0].Emoji != "😋" || !m.Reactions[0].FromMe {
		t.Errorf("reactions = %+v", m.Reactions)
	}
	if _, err := c.ingestTable(ctx, &table.LSTable{LSMarkThreadReadV2: []*table.LSMarkThreadReadV2{{ThreadKey: alice}}}, true); err != nil {
		t.Fatal(err)
	}
	if a, _ := c.msgs.GetConversation(ctx, convID(alice)); a.UnreadCount != 0 {
		t.Errorf("read elsewhere: unread = %d", a.UnreadCount)
	}

	// An unnamed group is named after its members.
	tbl := &table.LSTable{
		LSDeleteThenInsertThread:        []*table.LSDeleteThenInsertThread{{ThreadKey: 900009, ThreadType: table.GROUP_THREAD}},
		LSAddParticipantIdToGroupThread: []*table.LSAddParticipantIdToGroupThread{{ThreadKey: 900009, ContactId: me}, {ThreadKey: 900009, ContactId: bob}, {ThreadKey: 900009, ContactId: alice}},
	}
	if _, err := c.ingestTable(ctx, tbl, false); err != nil {
		t.Fatal(err)
	}
	if g, _ := c.msgs.GetConversation(ctx, convID(900009)); g.Name != "Alice, Bob" {
		t.Errorf("unnamed group = %q", g.Name)
	}
}

func consumer(content *waConsumerApplication.ConsumerApplication_Content) *waConsumerApplication.ConsumerApplication {
	return &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{Content: content}}}
}

func textContent(s string) *waConsumerApplication.ConsumerApplication_Content {
	return &waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_MessageText{
		MessageText: &waCommon.MessageText{Text: proto.String(s)}}}
}

func fbEvent(chat waTypes.JID, sender int64, id string, min int, msg any) *events.FBMessage {
	e := &events.FBMessage{
		Info: waTypes.MessageInfo{
			MessageSource: waTypes.MessageSource{Chat: chat, Sender: waTypes.NewJID(personKey(sender), waTypes.MessengerServer), IsFromMe: sender == me},
			ID:            id, Timestamp: t0.Add(time.Duration(min) * time.Minute),
		},
		FBApplication: &waMsgApplication.MessageApplication{},
	}
	switch m := msg.(type) {
	case *waConsumerApplication.ConsumerApplication:
		e.Message = m
	case *waArmadilloApplication.Armadillo:
		e.Message = m
	}
	return e
}

func personKey(k int64) string { return strings.TrimPrefix(personID(k), ID+":") }

func TestEncryptedMessages(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if _, err := c.ingestTable(ctx, inbox(), false); err != nil {
		t.Fatal(err)
	}
	dm := waTypes.NewJID(personKey(carol), waTypes.MessengerServer)
	grp := waTypes.NewJID(personKey(club), waTypes.GroupServer)
	carolConv := convID(carol)

	in := []*events.FBMessage{
		fbEvent(dm, carol, "W1", 40, consumer(textContent("Salajane plaan"))),
		fbEvent(dm, me, "W2", 41, consumer(textContent("Räägime homme"))),
		fbEvent(dm, carol, "W3", 42, consumer(&waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_AudioMessage{
			AudioMessage: &waConsumerApplication.ConsumerApplication_AudioMessage{PTT: proto.Bool(true)}}})),
		fbEvent(dm, carol, "W4", 43, consumer(&waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_LocationMessage{
			LocationMessage: &waConsumerApplication.ConsumerApplication_LocationMessage{Location: &waConsumerApplication.ConsumerApplication_Location{
				DegreesLatitude: proto.Float64(59.437), DegreesLongitude: proto.Float64(24.7536), Name: proto.String("Raekoja plats")}}}})),
		fbEvent(grp, alice, "G1", 44, &waArmadilloApplication.Armadillo{Payload: &waArmadilloApplication.Armadillo_Payload{
			Payload: &waArmadilloApplication.Armadillo_Payload_Content{Content: &waArmadilloApplication.Armadillo_Content{
				Content: &waArmadilloApplication.Armadillo_Content_ExtendedContentMessage{ExtendedContentMessage: &waArmadilloXMA.ExtendedContentMessage{
					TitleText: proto.String("Middlebird on GitHub"), SubtitleText: proto.String("github.com")}}}}}}),
	}
	in[1].FBApplication.Metadata = &waMsgApplication.MessageApplication_Metadata{QuotedMessage: &waMsgApplication.MessageApplication_Metadata_QuotedMessage{StanzaID: proto.String("W1")}}
	for _, e := range in {
		if _, err := c.ingestFB(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	msgs, _, _ := c.msgs.ListMessages(ctx, messaging.MessageQuery{ConversationID: carolConv})
	if len(msgs) != 4 {
		t.Fatalf("encrypted messages = %+v", msgs)
	}
	if loc := msgs[0]; loc.Kind != messaging.KindLocation || !strings.Contains(loc.Text, "Raekoja plats") || !strings.Contains(loc.Text, "59.437000,24.753600") {
		t.Errorf("location = %+v", loc)
	}
	if msgs[1].Kind != messaging.KindVoice {
		t.Errorf("voice = %+v", msgs[1])
	}
	if r := msgs[2]; !r.FromMe || r.ReplyToID != carolConv+"/W1" {
		t.Errorf("reply = %+v", r)
	}
	if v, _ := c.msgs.GetConversation(ctx, carolConv); v.Name != "Carol Sample" || v.UnreadCount != 2 {
		t.Errorf("carol = %+v (2 unread after the user's own reply)", v)
	}
	if g, _ := c.msgs.GetMessage(ctx, convID(club)+"/G1"); g.Kind != messaging.KindOther || g.Text != "Middlebird on GitHub — github.com" {
		t.Errorf("xma = %+v", g)
	}

	// Edit, revoke, and a reaction (on its message).
	edit := fbEvent(dm, carol, "W5", 45, consumer(&waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_EditMessage{
		EditMessage: &waConsumerApplication.ConsumerApplication_EditMessage{Key: &waCommon.MessageKey{ID: proto.String("W1")}, Message: &waCommon.MessageText{Text: proto.String("Uus plaan")}}}}))
	revoke := fbEvent(dm, carol, "W6", 46, &waConsumerApplication.ConsumerApplication{Payload: &waConsumerApplication.ConsumerApplication_Payload{
		Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
			ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{
				Key: &waCommon.MessageKey{ID: proto.String("W3")}}}}}}})
	react := fbEvent(dm, carol, "W7", 47, consumer(&waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_ReactionMessage{
		ReactionMessage: &waConsumerApplication.ConsumerApplication_ReactionMessage{Key: &waCommon.MessageKey{ID: proto.String("W1")}, Text: proto.String("👍")}}}))
	for _, e := range []*events.FBMessage{edit, revoke, react} {
		if _, err := c.ingestFB(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if m, _ := c.msgs.GetMessage(ctx, carolConv+"/W1"); m.Text != "Uus plaan" || !m.Edited {
		t.Errorf("edited = %+v", m)
	}
	if m, _ := c.msgs.GetMessage(ctx, carolConv+"/W3"); !m.Deleted {
		t.Errorf("revoked = %+v", m)
	}
	if _, err := c.msgs.GetMessage(ctx, carolConv+"/W7"); !errors.Is(err, messaging.ErrNotFound) {
		t.Error("reaction indexed as a message")
	}
	if m, _ := c.msgs.GetMessage(ctx, carolConv+"/W1"); len(m.Reactions) != 1 || m.Reactions[0].Emoji != "👍" || m.Reactions[0].SenderID != personID(carol) {
		t.Errorf("reactions of W1 = %+v", m.Reactions)
	}
	// Server we do not know: ignored.
	if ok, err := c.ingestFB(ctx, fbEvent(waTypes.NewJID("x", waTypes.BroadcastServer), carol, "B1", 1, consumer(textContent("x")))); ok || err != nil {
		t.Errorf("broadcast = %t %v", ok, err)
	}
}

// archived encodes a message the way Messenger's encrypted backup stores it.
func archived(t *testing.T, id string, sender int64, app *waConsumerApplication.ConsumerApplication) *waArmadilloBackupMessage.BackupMessage {
	t.Helper()
	sub := &waMsgApplication.MessageApplication_SubProtocolPayload_ConsumerMessage{}
	if err := sub.Set(app); err != nil {
		t.Fatal(err)
	}
	ma := &waMsgApplication.MessageApplication{Payload: &waMsgApplication.MessageApplication_Payload{
		Content: &waMsgApplication.MessageApplication_Payload_SubProtocol{SubProtocol: &waMsgApplication.MessageApplication_SubProtocolPayload{SubProtocol: sub}}}}
	raw, err := proto.Marshal(ma)
	if err != nil {
		t.Fatal(err)
	}
	return &waArmadilloBackupMessage.BackupMessage{
		Metadata: &waArmadilloBackupCommon.Metadata{MessageID: proto.String(id), SenderID: proto.String(personKey(sender))},
		Payload:  &waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage{EncryptedTransportMessage: raw},
	}
}

func TestArchivedHistory(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	dm := waTypes.NewJID(personKey(carol), waTypes.MessengerServer)
	editApp := consumer(&waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_EditMessage{
		EditMessage: &waConsumerApplication.ConsumerApplication_EditMessage{Key: &waCommon.MessageKey{ID: proto.String("H1")}, Message: &waCommon.MessageText{Text: proto.String("parandatud")}}}})
	d := &securehistory.DecryptedMessage{
		ID:      "H1",
		Message: &securehistory.DecryptedProtobuf{Message: archived(t, "H1", me, consumer(textContent("vana sõnum"))), TimestampMS: at(-600)},
		Supplementals: map[string]*securehistory.DecryptedProtobuf{
			"e1": {Message: archived(t, "E1", me, editApp), TimestampMS: at(-590)},
		},
	}
	var ok bool
	err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		var err error
		ok, err = c.ingestArchived(ctx, b, dm, d)
		return err
	})
	if err != nil || !ok {
		t.Fatalf("ingest = %t %v", ok, err)
	}
	m, err := c.msgs.GetMessage(ctx, convID(carol)+"/H1")
	if err != nil || !m.FromMe || m.Text != "parandatud" || !m.Edited || !m.Timestamp.Equal(time.UnixMilli(at(-600)).UTC()) {
		t.Errorf("archived = %+v %v", m, err)
	}
	if v, _ := c.msgs.GetConversation(ctx, convID(carol)); v.UnreadCount != 0 {
		t.Error("history counted as unread")
	}
	// Admin and transport events in the backup are skipped.
	evt, err := archivedFBMessage(dm, &waArmadilloBackupMessage.BackupMessage{Payload: &waArmadilloBackupMessage.BackupMessage_MiTransportAdminMessage{}}, at(0), me)
	if evt != nil || err != nil {
		t.Errorf("admin message = %v %v", evt, err)
	}
	if _, err := archivedFBMessage(dm, &waArmadilloBackupMessage.BackupMessage{Payload: &waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage{EncryptedTransportMessage: []byte{0xff}}}, at(0), me); err == nil {
		t.Error("garbage decoded")
	}
	// Without an enrolled history device, encrypted history is simply absent.
	c.setSession(&session{Platform: platform, Cookies: &cookies.Cookies{}})
	if n, err := c.fetchEncrypted(ctx, nil, convID(carol), carol, threadInfo{E2EE: true}, backfillState{}); n != 0 || err != nil {
		t.Errorf("fetch without history device = %d %v", n, err)
	}
}

func TestNetwork(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if _, err := c.ingestTable(ctx, inbox(), false); err != nil {
		t.Fatal(err)
	}
	c.SetStatus(func(s *runState) {
		s.loggedIn, s.connected, s.e2eeConnected, s.displayName = true, true, true, "Casey Example"
	})
	n, ok := messaging.Networks.Lookup(ID)
	if !ok {
		t.Fatal("not registered for the inbox tools")
	}

	if cv, err := c.msgs.GetConversation(ctx, convID(alice)); err != nil || !strings.Contains(strings.ToLower(cv.Name), "alice") {
		t.Errorf("conversation = %+v %v", cv, err)
	}
	if hits, _, err := c.msgs.Search(ctx, messaging.SearchQuery{Conversations: messaging.ConversationFilter{Networks: []string{ID}}, Query: "homme"}); err != nil || len(hits) != 1 {
		t.Errorf("search = %+v %v", hits, err)
	}
	as, err := n.Accounts(ctx)
	if err != nil || len(as) != 1 || as[0].State != "ok" || as[0].Handle != personID(me) || as[0].Index.Messages != 3 || as[0].Name != "Casey Example" {
		t.Errorf("accounts = %+v %v", as, err)
	}

	// Reading never needs a connection; fetching older history does, and
	// says so.
	if _, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: convID(alice), Limit: 50}); err != nil {
		t.Errorf("read = %v", err)
	}
	if _, err := c.backfill(ctx, convID(alice)); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("offline backfill = %v", err)
	}
	// Sending needs one too.
	if _, err := n.Reply(ctx, messaging.ReplyRequest{ConversationID: convID(alice), Text: "Tere"}); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("offline send = %v", err)
	}
}

func TestSendWithoutConnection(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if _, err := c.ingestTable(ctx, inbox(), false); err != nil {
		t.Fatal(err)
	}
	e2eeWait = 300 * time.Millisecond
	t.Cleanup(func() { e2eeWait = 15 * time.Second })
	for _, conv := range []string{convID(alice), convID(carol)} {
		_, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: messaging.Conversation{ID: conv}, Text: "x"})
		if err == nil || !strings.Contains(err.Error(), "not connected") {
			t.Errorf("%s: %v", conv, err)
		}
	}
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: messaging.Conversation{ID: "messenger:abc"}, Text: "x"}); err == nil {
		t.Error("bad conversation ID accepted")
	}
}

func TestHealthAndStatus(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if h := c.Health(ctx); h.Status != connector.StatusDown || !strings.Contains(h.Detail, "login") {
		t.Errorf("logged out = %+v", h)
	}
	if st, _ := c.Snapshot(); st.Conn().State != sources.AccountAuthError {
		t.Errorf("state = %s", st.Conn().State)
	}
	c.SetStatus(func(s *runState) { s.loggedIn = true })
	if h := c.Health(ctx); h.Status != connector.StatusDegraded {
		t.Errorf("logged in, not connected = %+v", h)
	}
	c.SetStatus(func(s *runState) { s.connected = true })
	if h := c.Health(ctx); h.Status != connector.StatusDegraded || !strings.Contains(h.Detail, "encrypted") {
		t.Errorf("no e2ee = %+v", h)
	}
	c.SetStatus(func(s *runState) { s.e2eeConnected = true })
	if h := c.Health(ctx); h.Status != connector.StatusOK {
		t.Errorf("connected = %+v", h)
	}
	c.SetStatus(func(s *runState) { s.problem = "checkpoint" })
	if st, _ := c.Snapshot(); st.Conn().State != sources.AccountError || st.Conn().Detail != "checkpoint" {
		t.Errorf("problem = %+v", st)
	}
}

func TestStartWithoutSessionReleasesLock(t *testing.T) {
	dir := t.TempDir()
	c := New()
	if err := c.Start(context.Background(), connector.Env{DataDir: dir, Secrets: secrets.NewMemory(), Logger: slog.New(slog.DiscardHandler)}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop(context.Background()) }()
	// `middlebird messenger login` must be able to take the lock while serve runs.
	c2 := New()
	c2.secrets = secrets.NewMemory()
	if err := c2.open(context.Background(), dir); err != nil {
		t.Fatalf("lock still held by a logged-out connector: %v", err)
	}
	c2.release()
	if st, err := ReadStatus(context.Background(), dir, secrets.NewMemory()); err != nil || st.State != "auth_error" {
		t.Errorf("offline status = %+v %v", st, err)
	}
}

func TestLoginAnswer(t *testing.T) {
	var out bytes.Buffer
	p := &prompt.Prompter{In: strings.NewReader("casey@example.com\nhunter2\n2\n"), Out: &out}
	step := &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		Instructions: "Log in",
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{
			{ID: "username", Name: "Email", Type: bridgev2.LoginInputFieldTypeEmail},
			{ID: "password", Name: "Password", Type: bridgev2.LoginInputFieldTypePassword},
			{ID: "method", Name: "Method", Type: bridgev2.LoginInputFieldTypeSelect, Options: []string{"SMS", "Authenticator app"}},
		}},
	}
	in, err := answer(p, t.TempDir(), step)
	if err != nil {
		t.Fatal(err)
	}
	if in["username"] != "casey@example.com" || in["password"] != "hunter2" || in["method"] != "Authenticator app" {
		t.Errorf("input = %v", in)
	}
	if strings.Contains(out.String(), "hunter2") || !strings.Contains(out.String(), "input hidden") {
		t.Errorf("output = %q", out.String())
	}
	wait, err := answer(p, t.TempDir(), &bridgev2.LoginStep{Type: bridgev2.LoginStepTypeDisplayAndWait, Instructions: "Approve the login in the Facebook app"})
	if err != nil || wait != nil || !strings.Contains(out.String(), "Approve") {
		t.Errorf("wait step = %v %v", wait, err)
	}
	if _, err := answer(p, t.TempDir(), &bridgev2.LoginStep{Type: bridgev2.LoginStepTypeCookies}); err == nil {
		t.Error("cookie step accepted")
	}
}

func TestHelpers(t *testing.T) {
	if k, err := parseKey(convID(42)); err != nil || k != 42 {
		t.Errorf("parse = %d %v", k, err)
	}
	for _, bad := range []string{"telegram:42", "messenger:", "messenger:-1", "messenger:x"} {
		if _, err := parseKey(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	if w, h := clamp400(1600, 800); w != 400 || h != 200 {
		t.Errorf("clamp = %d %d", w, h)
	}
	if w, h := clamp400(300, 900); w != 133 || h != 400 {
		t.Errorf("clamp tall = %d %d", w, h)
	}
	if w, h := clamp400(0, 10); w != 0 || h != 0 {
		t.Error("clamp zero")
	}
	if attachmentKind(table.AttachmentTypeImage, "") != messaging.KindImage || attachmentKind(table.AttachmentTypeFile, "a.pdf") != messaging.KindDocument ||
		attachmentKind(table.AttachmentTypeAudio, "song.mp3") != messaging.KindAudio || attachmentKind(table.AttachmentTypeXMA, "") != messaging.KindOther {
		t.Error("attachment kinds")
	}
	if convType(table.ENCRYPTED_OVER_WA_GROUP) != messaging.Group || convType(table.ENCRYPTED_OVER_WA_ONE_TO_ONE) != messaging.Direct ||
		convType(table.DISCOVERABLE_PUBLIC_BROADCAST_CHAT) != messaging.Channel {
		t.Error("conversation types")
	}
	if j := e2eeJID(club, threadInfo{Type: int64(table.ENCRYPTED_OVER_WA_GROUP)}); j.Server != waTypes.GroupServer {
		t.Errorf("group jid = %s", j)
	}

	// A paletted PNG is re-encoded as NRGBA; anything else passes through.
	img := image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	out := nrgbaPNG(buf.Bytes())
	cfg, err := png.DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if _, paletted := cfg.ColorModel.(color.Palette); paletted || bytes.Equal(out, buf.Bytes()) {
		t.Errorf("not re-encoded: %T", cfg.ColorModel)
	}
	if got := nrgbaPNG([]byte("not a png")); string(got) != "not a png" {
		t.Error("non-PNG changed")
	}

	if err := New().explain(context.DeadlineExceeded); !strings.Contains(err.Error(), "idempotency_key") {
		t.Errorf("timeout = %v", err)
	}
	if err := New().explain(httpclient.ErrTokenInvalidated); !strings.Contains(err.Error(), "messenger login") {
		t.Errorf("expired = %v", err)
	}
	if loadErr(httpclient.ErrCheckpointRequired) == nil || !errors.Is(loadErr(httpclient.ErrCheckpointRequired), errCheckpoint) ||
		!errors.Is(loadErr(httpclient.ErrTokenInvalidated), errLoggedOut) {
		t.Error("load error classification")
	}
}

func TestLogAdapters(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(slog.NewJSONHandler(&buf, nil))
	z := zlog(l)
	z.Debug().Str("cookie", "secret").Msg("debug dump")
	z.Warn().Str("thread", "1").Int("n", 2).Interface("table", map[string]any{"x": 1}).Msg("careful")
	z.Error().Err(errors.New("boom")).Msg("failed")
	out := buf.String()
	if strings.Contains(out, "secret") || strings.Contains(out, "debug dump") {
		t.Errorf("debug output leaked: %s", out)
	}
	if !strings.Contains(out, `"msg":"careful"`) || !strings.Contains(out, `"thread":"1"`) || strings.Contains(out, `"table"`) {
		t.Errorf("warn output = %s", out)
	}
	if !strings.Contains(out, `"level":"ERROR"`) || !strings.Contains(out, "boom") {
		t.Errorf("error output = %s", out)
	}
}

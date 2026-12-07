package messaging

import (
	"context"
	"strings"
	"testing"
	"time"
)

func personOf(t *testing.T, s *Store, handle string) string {
	t.Helper()
	p, err := s.PersonOfHandle(context.Background(), handle)
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}

// Two persons the user confirmed stay two, even when a handle neither of
// them was confirmed for shares a number with both.
func TestConfirmedPersonsStayApart(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	wa := "whatsapp:12025550154@s.whatsapp.net"
	mustPut(t, s, msg(wa, "1", 0, "hi"), Direct)
	if err := setCards(ctx, s, "applecontacts:book", []ContactCard{
		{ID: "1", Name: "Ann Example", Phones: []string{"+1 202 555 0154"}},
		{ID: "2", Name: "Ann Example", Phones: []string{"+1 202 555 0154"}},
	}); err != nil {
		t.Fatal(err)
	}
	tg := "telegram:user1"
	mustPut(t, s, msg(tg, "2", 1, "hello"), Direct)
	relink(t, s)
	if _, err := s.ChangeLinks(ctx, LinkMerge, []string{"applecontacts:book/1"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangeLinks(ctx, LinkMerge, []string{"applecontacts:book/2"}, personOf(t, s, tg)); err != nil {
		t.Fatal(err)
	}
	relink(t, s)
	one, two, w := personOf(t, s, "applecontacts:book/1"), personOf(t, s, "applecontacts:book/2"), personOf(t, s, wa)
	if one == "" || two == "" || w == "" || one == two {
		t.Fatalf("persons: card 1 %q, card 2 %q, whatsapp %q", one, two, w)
	}
	var blank int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons WHERE id = ''`).Scan(&blank); err != nil || blank != 0 {
		t.Fatalf("%d persons without an ID, %v", blank, err)
	}
}

// The user's own address on a card that also holds someone else's number
// does not make that someone the user; a card with only the user's values
// is the user's.
func TestOwnValuesDoNotBridge(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	me, partner, th := "gmail:me@example.com", "whatsapp:12025550154@s.whatsapp.net", "gmail:personal/t1"
	mustPut(t, s, Message{ID: MessageID(th, "1"), ConversationID: th, SenderID: me, FromMe: true, Timestamp: t0, Kind: KindText, Text: "hello"}, Email)
	if err := s.AddIdentifier(ctx, me, IdentEmail, "me@example.com", "test"); err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, msg(partner, "2", 1, "dinner?"), Direct)
	if err := setCards(ctx, s, "applecontacts:book", []ContactCard{
		{ID: "home", Name: "Home", Phones: []string{"+1 202 555 0154"}, Emails: []string{"me@example.com"}},
		{ID: "me", Name: "Me Myself", Emails: []string{"me@example.com"}},
	}); err != nil {
		t.Fatal(err)
	}
	relink(t, s)
	if personOf(t, s, partner) == personOf(t, s, me) {
		t.Error("the partner joined the user through the user's address on a shared card")
	}
	if personOf(t, s, "applecontacts:book/home") != personOf(t, s, partner) {
		t.Error("the shared card left its other owner")
	}
	if personOf(t, s, "applecontacts:book/me") != personOf(t, s, me) {
		t.Error("the user's own card is not the user")
	}
	// The user's card under the name they go by joins them although it
	// also lists an address they never wrote from.
	if err := s.SetPersonName(ctx, me, "Mia Example", RankPushName); err != nil {
		t.Fatal(err)
	}
	if err := setCards(ctx, s, "applecontacts:book", []ContactCard{
		{ID: "home", Name: "Home", Phones: []string{"+1 202 555 0154"}, Emails: []string{"me@example.com"}},
		{ID: "mia", Name: "Mia Example", Emails: []string{"me@example.com", "mia@old-job.example"}},
	}); err != nil {
		t.Fatal(err)
	}
	relink(t, s)
	if personOf(t, s, "applecontacts:book/mia") != personOf(t, s, me) || personOf(t, s, partner) == personOf(t, s, me) {
		t.Error("the user's own card under their name is not the user, or the partner joined")
	}
}

func TestPeopleOfNames(t *testing.T) {
	for want, names := range map[int][]string{
		1: {"lucia example", "sandra lucia", "lucia lucia example"}, // one person's name variants
		0: nil,
		2: {"ann example", "bob demo", "ann example"},
		3: {"ann example", "bob demo", "cid sample"},
	} {
		if want == 2 {
			names = append(names, "ann demo") // joins them: one family
			want = 1
		}
		if got := people(names); got != want {
			t.Errorf("people(%q) = %d, want %d", names, got, want)
		}
	}
}

// A number on the cards of three or more people with different names (an
// office line) joins none of them.
func TestSharedNumberJoinsNoOne(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := setCards(ctx, s, "applecontacts:book", []ContactCard{
		{ID: "1", Name: "Ann Example", Phones: []string{"+1 202 555 0173"}},
		{ID: "2", Name: "Bob Demo", Phones: []string{"+1 202 555 0173"}},
		{ID: "3", Name: "Cid Sample", Phones: []string{"+1 202 555 0173"}},
	}); err != nil {
		t.Fatal(err)
	}
	relink(t, s)
	a, b, c := personOf(t, s, "applecontacts:book/1"), personOf(t, s, "applecontacts:book/2"), personOf(t, s, "applecontacts:book/3")
	if a == b || b == c || a == c {
		t.Fatalf("an office number joined people: %s %s %s", a, b, c)
	}
}

// A channel posting in its own name is no person.
func TestChannelsAreNotPeople(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ch := "telegram:channel5"
	mustPut(t, s, Message{ID: MessageID(ch, "1"), ConversationID: ch, SenderID: ch, Timestamp: t0, Kind: KindText, Text: "news"}, Channel)
	relink(t, s)
	if p := personOf(t, s, ch); p != "" {
		t.Fatalf("channel is person %s", p)
	}
	if ms, _, err := s.ListPeople(ctx, PeopleQuery{Tier: "all"}); err != nil || len(ms) != 0 {
		t.Fatalf("people = %+v, %v", ms, err)
	}
}

// A card Google made from mail (other contacts) neither names its person
// over a network name nor makes it a contact; a card the user saved does.
func TestSuggestedCards(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := setCards(ctx, s, "gcontacts:personal", []ContactCard{
		{ID: "otherContacts/c1", Name: "ann", Emails: []string{"ann@example.com"}, Suggested: true},
		{ID: "people/c2", Name: "Bob Demo", Emails: []string{"bob@example.com"}},
	}); err != nil {
		t.Fatal(err)
	}
	relink(t, s)
	tier := func(h string) string {
		var tr string
		if err := s.db.QueryRowContext(ctx, `SELECT ps.tier FROM person_links l JOIN persons ps ON ps.id = l.person_id WHERE l.handle_id = ?`, h).Scan(&tr); err != nil {
			t.Fatal(err)
		}
		return tr
	}
	if got := tier("gcontacts:personal/otherContacts/c1"); got != TierAcquaintance {
		t.Errorf("other contact tier %s", got)
	}
	if got := tier("gcontacts:personal/people/c2"); got != TierContact {
		t.Errorf("saved card tier %s", got)
	}
}

// Manual link changes take a retired person ID for the person it became,
// refuse unknown IDs, and a reset keeps the split-off person's ID
// resolving.
func TestChangeLinksAndRetiredIDs(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	wa1, wa2, tg := "whatsapp:12025550150@s.whatsapp.net", "whatsapp:12025550151@s.whatsapp.net", "telegram:user9"
	for i, h := range []string{wa1, wa2, tg} {
		mustPut(t, s, msg(h, h, i, "hi"), Direct)
	}
	relink(t, s)
	first, second := personOf(t, s, wa1), personOf(t, s, wa2)
	if first == second {
		t.Fatal("unrelated handles already linked")
	}
	if err := setCards(ctx, s, "applecontacts:book", []ContactCard{{ID: "eve", Name: "Eve Sample", Phones: []string{"+1 202 555 0150", "+1 202 555 0151"}}}); err != nil {
		t.Fatal(err)
	}
	relink(t, s)
	eve := personOf(t, s, wa1)
	if got := personOf(t, s, wa2); got != eve {
		t.Fatalf("the card did not merge: %s and %s", eve, got)
	}
	old := second
	if old == eve {
		old = first
	}
	// Merging into the retired ID merges into Eve, not into a revived ghost.
	res, err := s.ChangeLinks(ctx, LinkMerge, []string{tg}, old)
	if err != nil || res[tg] != eve {
		t.Fatalf("merge into a retired ID = %v, %v; want %s", res, err, eve)
	}
	if _, err := s.ChangeLinks(ctx, LinkMerge, []string{tg}, "p_000000000000"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("merge into an unknown ID: %v", err)
	}
	// Split off and reset: the split person's ID still finds the handle.
	res, err = s.ChangeLinks(ctx, LinkSplit, []string{tg}, "")
	if err != nil {
		t.Fatal(err)
	}
	split := res[tg]
	if _, err := s.ChangeLinks(ctx, LinkReset, []string{tg}, ""); err != nil {
		t.Fatal(err)
	}
	p, err := s.GetPerson(ctx, split, nil)
	if err != nil || p.ID != personOf(t, s, tg) {
		t.Fatalf("split ID after reset = %+v, %v; handle is with %s", p.ID, err, personOf(t, s, tg))
	}
}

// Deleting a conversation queues who was in it, so an incremental run
// sees what a full one would.
func TestDeletingConversationsQueuesLinks(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	th := "gmail:work/t1"
	mustPut(t, s, Message{ID: MessageID(th, "1"), ConversationID: th, SenderID: "gmail:me@work.example", FromMe: true, Timestamp: t0, Kind: KindText, Text: "hi"}, Email)
	relink(t, s)
	if err := s.Batch(ctx, func(b *Batch) error { return b.DeleteConversations(ctx, "gmail:work/") }); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM link_queue WHERE handle_id = 'gmail:me@work.example'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("queued %d, %v", n, err)
	}
}

func TestMaskedNumbersAreNoNames(t *testing.T) {
	for name, want := range map[string]string{"+37∙∙∙∙∙∙∙∙12": "", "Ann Example": "ann example", "Ann 2": "", "R2 D2": "r2 d2"} {
		if got := fullName(name); got != want {
			t.Errorf("fullName(%q) = %q, want %q", name, got, want)
		}
	}
}

// A handle that learns its phone number later (a WhatsApp LID) joins the
// handle that carries the number in its ID.
func TestLaterIdentifierJoins(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	lid, pn := "whatsapp:123456789@lid", "whatsapp:12025550154@s.whatsapp.net"
	mustPut(t, s, msg(pn, "1", 0, "hi"), Direct)
	mustPut(t, s, Message{ID: MessageID("whatsapp:1@g.us", "2"), ConversationID: "whatsapp:1@g.us", SenderID: lid, Timestamp: t0, Kind: KindText, Text: "hi all"}, Group)
	relink(t, s)
	got, err := s.HandleIDs(ctx, "whatsapp:", "@lid")
	if err != nil || len(got) != 1 || got[0] != lid {
		t.Fatalf("LID handles = %v, %v", got, err)
	}
	if personOf(t, s, lid) == personOf(t, s, pn) {
		t.Fatal("joined before the number was known")
	}
	if err := s.AddIdentifier(ctx, lid, IdentPhone, "+12025550154", "whatsapp"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.linkQueued(ctx); err != nil {
		t.Fatal(err)
	}
	if personOf(t, s, lid) != personOf(t, s, pn) {
		t.Fatal("the LID handle did not join its phone number")
	}
}

// A conversation's other side stays the same whoever wrote last, comes
// from the members where a direct chat's ID is no handle (LinkedIn), and
// is never the user.
func TestCounterpart(t *testing.T) {
	ctx := context.Background()
	RegisterNetwork("lnk", NetworkRules{OpaqueDirectIDs: true})
	s := newStore(t)
	wa, me, li, self := "whatsapp:12025550154@s.whatsapp.net", "whatsapp:12025550143@s.whatsapp.net", "lnk:thread-1", "telegram:user1"
	mustPut(t, s, msg(wa, "1", 0, "hi"), Direct)
	mustPut(t, s, Message{ID: MessageID(wa, "2"), ConversationID: wa, SenderID: me, FromMe: true, Timestamp: t0.Add(time.Minute), Kind: KindText, Text: "hi back"}, Direct)
	mustPut(t, s, Message{ID: MessageID(li, "3"), ConversationID: li, SenderID: "lnk:me", FromMe: true, Timestamp: t0, Kind: KindText, Text: "hello"}, Direct)
	if err := s.SetParticipants(ctx, li, []Participant{{PersonID: "lnk:me"}, {PersonID: "lnk:ann"}}); err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, Message{ID: MessageID(self, "4"), ConversationID: self, SenderID: self, FromMe: true, Timestamp: t0, Kind: KindText, Text: "note to self"}, Direct)
	relink(t, s)
	list, _, err := s.ListInbox(ctx, InboxQuery{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{wa: wa, li: "lnk:ann", self: ""}
	for _, p := range list {
		if w, ok := want[p.ID]; ok && p.Counterpart != w {
			t.Errorf("%s: counterpart %q, want %q", p.ID, p.Counterpart, w)
		}
	}
}

// A full relink restores every direct chat's partner as a handle, except
// where the network's direct conversation IDs are thread IDs (opaque).
func TestRelinkSkipsOpaqueDirectIDs(t *testing.T) {
	ctx := context.Background()
	RegisterNetwork("lnk", NetworkRules{OpaqueDirectIDs: true})
	s := newStore(t)
	wa, li := "whatsapp:12025550154@s.whatsapp.net", "lnk:thread"
	mustPut(t, s, Message{ID: MessageID(wa, "1"), ConversationID: wa, SenderID: "whatsapp:me", FromMe: true, Timestamp: t0, Kind: KindText, Text: "hi"}, Direct)
	mustPut(t, s, Message{ID: MessageID(li, "2"), ConversationID: li, SenderID: "lnk:me", FromMe: true, Timestamp: t0, Kind: KindText, Text: "hello"}, Direct)
	// Drop the handles the writers added, so only the relink brings them back.
	if err := s.Batch(ctx, func(b *Batch) error {
		_, err := b.tx.ExecContext(ctx, `DELETE FROM people`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	relink(t, s)
	for id, want := range map[string]bool{wa: true, li: false} {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM people WHERE id = ?`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if (n > 0) != want {
			t.Errorf("handle %s exists = %v, want %v", id, n > 0, want)
		}
	}
}

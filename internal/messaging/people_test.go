package messaging

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// peopleFixture: Alice is on WhatsApp and iMessage with one phone number,
// on iMessage by email too (joined by an address-book card), and on
// Telegram under the same name with no shared number. Bob is on WhatsApp.
// Two Carol Kasks are on WhatsApp and a third on Telegram; the bank
// texts and emails as "Coop Pank".
func peopleFixture(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	s := newStore(t)
	waAlice, imAlice, imAliceMail := "whatsapp:12025550154@s.whatsapp.net", "imessage:+12025550154", "imessage:alice@example.com"
	tgAlice, waBob, group := "telegram:user42", "whatsapp:12025550162@s.whatsapp.net", "whatsapp:999@g.us"
	waCarol1, waCarol2, tgCarol := "whatsapp:12025550166@s.whatsapp.net", "whatsapp:12025550167@s.whatsapp.net", "telegram:user77"
	smsBank, mailBank := "imessage:Coop Pank", "gmail:no-reply@bank.example"
	for id, name := range map[string]string{waAlice: "Alice Example", imAlice: "Alice Example", imAliceMail: "alice@example.com", tgAlice: "Alice Example", waBob: "Bob",
		waCarol1: "Carol Demo", waCarol2: "Carol Demo", tgCarol: "Carol Demo", smsBank: "Coop Pank", mailBank: "Coop Pank"} {
		if err := s.SetPersonName(ctx, id, name, RankContact); err != nil {
			t.Fatal(err)
		}
	}
	mustPut(t, s, msg(waAlice, "1", 0, "lunch tomorrow?"), Direct)
	mustPut(t, s, Message{ID: MessageID(waAlice, "2"), ConversationID: waAlice, SenderID: "whatsapp:12025550143@s.whatsapp.net", FromMe: true, Timestamp: t0.Add(1), Kind: KindText, Text: "sure, at noon"}, Direct)
	mustPut(t, s, msg(imAlice, "3", 2, "running late"), Direct)
	mustPut(t, s, msg(tgAlice, "4", 3, "telegram hello"), Direct)
	mustPut(t, s, msg(waBob, "5", 4, "hi from bob"), Direct)
	mustPut(t, s, msg(waCarol1, "c1", 6, "carol one"), Direct)
	mustPut(t, s, msg(waCarol2, "c2", 7, "carol two"), Direct)
	mustPut(t, s, msg(tgCarol, "c3", 8, "carol on telegram"), Direct)
	mustPut(t, s, msg(smsBank, "b1", 9, "your code is 1234"), Direct)
	mustPut(t, s, Message{ID: MessageID("gmail:personal/t1", "b2"), ConversationID: "gmail:personal/t1", SenderID: mailBank, Timestamp: t0.Add(10 * time.Minute), Kind: KindText, Text: "statement"}, Email)
	mustPut(t, s, Message{ID: MessageID(group, "6"), ConversationID: group, SenderID: waBob, Timestamp: t0.Add(5), Kind: KindText, Text: "group news"}, Group)
	if err := s.SetParticipants(ctx, group, []Participant{{PersonID: waAlice}, {PersonID: waBob}}); err != nil {
		t.Fatal(err)
	}
	if err := setCards(ctx, s, "applecontacts:book", []ContactCard{
		{ID: "1", Name: "Alice Example", Phones: []string{"+12025550154"}, Emails: []string{"Alice@Example.com"}},
		{ID: "2", Name: "Nobody we chat with", Phones: []string{"+1 202 555 0172"}},
		{ID: "3", Name: "Only Bob", Phones: []string{"+1 202 555 0162"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddIdentifier(ctx, imAliceMail, IdentEmail, "alice@example.com", "test"); err != nil {
		t.Fatal(err)
	}
	relink(t, s)
	return s
}

func handleIDs(p Person) []string {
	var out []string
	for _, h := range p.Handles {
		out = append(out, h.ID)
	}
	slices.Sort(out)
	return out
}

func TestLinkingByPhoneEmailAndCard(t *testing.T) {
	ctx := context.Background()
	s := peopleFixture(t)
	ms, err := s.FindPeople(ctx, PeopleQuery{Text: "+1 202 555 0154"})
	if err != nil || len(ms) != 1 {
		t.Fatalf("find by phone = %+v, %v", ms, err)
	}
	alice := ms[0].Person
	// Telegram Alice shares no number, but nobody else is called Alice Example.
	want := []string{"applecontacts:book/1", "imessage:+12025550154", "imessage:alice@example.com", "telegram:user42", "whatsapp:12025550154@s.whatsapp.net"}
	if got := handleIDs(alice); !slices.Equal(got, want) {
		t.Fatalf("alice handles = %v, want %v", got, want)
	}
	for _, h := range alice.Handles {
		if h.ID == "telegram:user42" && (h.Method != "name" || h.Confidence != nameConfidence) {
			t.Errorf("telegram alice linked by %s %v, want name", h.Method, h.Confidence)
		}
	}
	if alice.Name != "Alice Example" || len(alice.Possible) != 0 {
		t.Errorf("alice = %q, possible %+v; want the address-book name and no suggestions", alice.Name, alice.Possible)
	}
	// Two WhatsApp Carols: the name is not one person's, so Telegram Carol
	// is only a possible match of each.
	ms, err = s.FindPeople(ctx, PeopleQuery{Text: "telegram:user77"})
	if err != nil || len(ms) != 1 || len(ms[0].Handles) != 1 || len(ms[0].Possible) != 2 {
		t.Fatalf("telegram carol = %+v, %v", ms, err)
	}
	// Senders that don't read replies are never linked by name.
	ms, err = s.FindPeople(ctx, PeopleQuery{Text: "imessage:Coop Pank"})
	if err != nil || len(ms) != 1 || len(ms[0].Handles) != 1 {
		t.Fatalf("bank = %+v, %v", ms, err)
	}
	// Name lookup is accent- and typo-tolerant.
	for _, q := range []string{"alice", "ALICE EXA", "Alcie"} {
		ms, err := s.FindPeople(ctx, PeopleQuery{Text: q})
		if err != nil || len(ms) == 0 {
			t.Errorf("find %q = %+v, %v", q, ms, err)
		}
	}
	// A limit keeps the best matches in the same order.
	all, err := s.FindPeople(ctx, PeopleQuery{Text: "carol"})
	if err != nil || len(all) != 3 {
		t.Fatalf("find carol = %+v, %v", all, err)
	}
	top, err := s.FindPeople(ctx, PeopleQuery{Text: "carol", Limit: 1})
	if err != nil || len(top) != 1 || top[0].ID != all[0].ID || len(top[0].Handles) != len(all[0].Handles) {
		t.Errorf("find carol, limit 1 = %+v, %v; want %s first", top, err, all[0].ID)
	}
	// The scope of a person looked up is the scope of their ID.
	byID, err := s.ScopeFor(ctx, alice.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if of, err := s.ScopeOf(ctx, alice); err != nil || !slices.Equal(of.Handles, byID.Handles) || !slices.Equal(of.Direct, byID.Direct) || !slices.Equal(of.Groups, byID.Groups) {
		t.Errorf("scope of alice = %+v, %v; by ID %+v", of, err, byID)
	}
	// The user's own handle is "me" and never matched as someone else.
	ms, _ = s.FindPeople(ctx, PeopleQuery{Text: "whatsapp:12025550143@s.whatsapp.net"})
	if len(ms) != 1 || !ms[0].IsMe {
		t.Errorf("own handle = %+v", ms)
	}
}

func TestPersonScopeAndSearch(t *testing.T) {
	ctx := context.Background()
	s := peopleFixture(t)
	sc, err := s.ScopeFor(ctx, "Alice Example", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(sc.Handles, "telegram:user42") {
		t.Fatalf("scope = %+v", sc)
	}
	// Several people with one name are an error that lists them.
	if _, err := s.ScopeFor(ctx, "Carol Demo", nil); err == nil || !strings.Contains(err.Error(), "several people") {
		t.Errorf("carol scope err = %v", err)
	}
	hits, _, err := s.Search(ctx, SearchQuery{With: &sc})
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, h := range hits {
		texts = append(texts, h.Message.Text)
	}
	// Both directions of the direct chats, newest first; not Bob's group post.
	if strings.Join(texts, "|") != "telegram hello|running late|sure, at noon|lunch tomorrow?" {
		t.Errorf("with alice = %q", texts)
	}
	// Activity counts the same messages, each once.
	if act, err := s.ActivityWith(ctx, sc); err != nil || act.Messages != 4 || !act.Last.Equal(t0.Add(3*time.Minute)) {
		t.Errorf("activity = %+v, %v", act, err)
	}
	hits, _, _ = s.Search(ctx, SearchQuery{With: &sc, IncludeGroups: true})
	if len(hits) != 5 {
		t.Errorf("with groups: %d hits, want 5", len(hits))
	}
	hits, _, _ = s.Search(ctx, SearchQuery{With: &sc, Query: "noon"})
	if len(hits) != 1 {
		t.Errorf("words + person: %d hits", len(hits))
	}
	// Limited to one network.
	sc, err = s.ScopeFor(ctx, "alice", []string{"whatsapp"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sc.Handles, []string{"whatsapp:12025550154@s.whatsapp.net"}) || len(sc.Groups) != 1 {
		t.Errorf("whatsapp scope = %+v", sc)
	}
	convs, _ := s.ListConversations(ctx, ConversationQuery{IDs: append(sc.Direct, sc.Groups...)})
	if len(convs) != 2 {
		t.Errorf("conversations with alice on whatsapp = %d", len(convs))
	}
	if _, _, err := s.Search(ctx, SearchQuery{}); err == nil {
		t.Error("empty search should fail")
	}
}

func TestManualLinks(t *testing.T) {
	ctx := context.Background()
	s := peopleFixture(t)
	ms, _ := s.FindPeople(ctx, PeopleQuery{Text: "+12025550154"})
	alice := ms[0].ID
	// Rejecting the name match of Telegram Alice sticks across relinks.
	res, err := s.ChangeLinks(ctx, LinkReject, []string{"telegram:user42"}, alice)
	if err != nil || res["telegram:user42"] == alice {
		t.Fatalf("reject = %v, %v", res, err)
	}
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	p, _ := s.GetPerson(ctx, alice, nil)
	if slices.Contains(handleIDs(p), "telegram:user42") {
		t.Fatalf("after reject = %v", handleIDs(p))
	}
	// Merging a WhatsApp Carol in is kept although the name is ambiguous.
	carol := "whatsapp:12025550166@s.whatsapp.net"
	res, err = s.ChangeLinks(ctx, LinkMerge, []string{carol}, alice)
	if err != nil || res[carol] != alice {
		t.Fatalf("merge = %v, %v", res, err)
	}
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	if p, _ = s.GetPerson(ctx, alice, nil); !slices.Contains(handleIDs(p), carol) {
		t.Fatalf("after merge = %v", handleIDs(p))
	}
	// Splitting the iMessage email handle out is kept even though the
	// address-book card joins it.
	res, err = s.ChangeLinks(ctx, LinkSplit, []string{"imessage:alice@example.com"}, "")
	if err != nil || res["imessage:alice@example.com"] == alice {
		t.Fatalf("split = %v, %v", res, err)
	}
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	p, _ = s.GetPerson(ctx, alice, nil)
	if slices.Contains(handleIDs(p), "imessage:alice@example.com") {
		t.Fatalf("split handle came back: %v", handleIDs(p))
	}
	// Reset forgets the decisions: the name match is back, the merge gone.
	if _, err := s.ChangeLinks(ctx, LinkReset, []string{"imessage:alice@example.com", "telegram:user42", carol}, ""); err != nil {
		t.Fatal(err)
	}
	p, _ = s.GetPerson(ctx, alice, nil)
	if got := handleIDs(p); !slices.Contains(got, "imessage:alice@example.com") || !slices.Contains(got, "telegram:user42") || slices.Contains(got, carol) {
		t.Fatalf("after reset = %v", got)
	}
}

func TestLinkInputs(t *testing.T) {
	ctx := context.Background()
	s := peopleFixture(t)
	queued := func() []string {
		t.Helper()
		got, err := sqlindex.QueryStrings(ctx, s.db, `SELECT handle_id FROM link_queue ORDER BY handle_id`)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	same := func(what string, f func() error) {
		t.Helper()
		if err := f(); err != nil {
			t.Fatal(err)
		}
		if got := queued(); len(got) > 0 {
			t.Errorf("%s queued %v", what, got)
		}
	}
	changed := func(what string, f func() error, want ...string) {
		t.Helper()
		if err := f(); err != nil {
			t.Fatal(err)
		}
		if got := queued(); !slices.Equal(got, want) {
			t.Errorf("%s queued %v, want %v", what, got, want)
		}
		if _, err := s.linkQueued(ctx); err != nil {
			t.Fatal(err)
		}
	}
	waBob := "whatsapp:12025550162@s.whatsapp.net"
	put := func(m Message, typ ConversationType) func() error {
		return func() error { _, err := s.PutMessage(ctx, m, typ); return err }
	}
	same("a message from a known sender", put(msg(waBob, "7", 9, "again"), Direct))
	same("a known identifier", func() error {
		return s.AddIdentifier(ctx, "imessage:alice@example.com", IdentEmail, "alice@example.com", "test")
	})
	same("the same name", func() error { return s.SetPersonName(ctx, waBob, "Bob", RankContact) })
	same("the same address book", func() error {
		return setCards(ctx, s, "applecontacts:book", []ContactCard{
			{ID: "1", Name: "Alice Example", Phones: []string{"+12025550154"}, Emails: []string{"Alice@Example.com"}},
			{ID: "2", Name: "Nobody we chat with", Phones: []string{"+1 202 555 0172"}},
			{ID: "3", Name: "Only Bob", Phones: []string{"+1 202 555 0162"}},
		})
	})
	changed("a new sender", put(Message{ID: MessageID("whatsapp:999@g.us", "8"), ConversationID: "whatsapp:999@g.us", SenderID: "whatsapp:1@s.whatsapp.net",
		Timestamp: t0, Kind: KindText, Text: "hi"}, Group), "whatsapp:1@s.whatsapp.net")
	changed("a new direct chat", put(msg("signal:x", "1", 0, "hey"), Direct), "signal:x")
	changed("a new name", func() error { return s.SetPersonName(ctx, waBob, "Bob Builder", RankContact) }, waBob)
	changed("a new identifier", func() error { return s.AddIdentifier(ctx, waBob, IdentEmail, "bob@example.com", "test") }, waBob)
	changed("a new member", func() error {
		return s.SetParticipants(ctx, "whatsapp:999@g.us", []Participant{{PersonID: waBob}, {PersonID: "whatsapp:2@s.whatsapp.net"}})
	}, "whatsapp:2@s.whatsapp.net")
	changed("a changed address book", func() error {
		return setCards(ctx, s, "applecontacts:book", []ContactCard{{ID: "3", Name: "Only Bob", Phones: []string{"+1 202 555 0162"}}})
	}, "applecontacts:book/1", "applecontacts:book/2")
}

// linkState is everything the linker writes, for comparing runs.
func linkState(t *testing.T, s *Store) []string {
	t.Helper()
	got, err := sqlindex.QueryStrings(context.Background(), s.db, `SELECT 'link ' || handle_id || ' ' || person_id || ' ' || status || ' ' || method || ' ' || evidence FROM person_links
		UNION ALL SELECT 'person ' || id || ' ' || name || ' ' || is_me || ' ' || tier FROM persons
		UNION ALL SELECT 'me ' || handle_id FROM me_handles
		UNION ALL SELECT 'alias ' || old_id || ' ' || new_id FROM person_aliases
		UNION ALL SELECT 'name ' || id || ' ' || full_name FROM people
		UNION ALL SELECT 'ident ' || handle_id || ' ' || kind || ' ' || value FROM identifiers ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// Linking only the queued handles' neighbourhoods ends where relinking
// everything does, step after step.
func TestIncrementalLinkingMatchesFull(t *testing.T) {
	ctx := context.Background()
	inc, full := peopleFixture(t), peopleFixture(t)
	waBob, tgAlice := "whatsapp:12025550162@s.whatsapp.net", "telegram:user42"
	steps := []struct {
		what string
		do   func(s *Store) error
	}{
		{"a new sender named like Bob", func(s *Store) error {
			_, err := s.PutMessage(ctx, Message{ID: MessageID("telegram:g1", "1"), ConversationID: "telegram:g1", SenderID: "telegram:user9", SenderName: "Bob Builder",
				Timestamp: t0, Kind: KindText, Text: "hi"}, Group)
			return err
		}},
		{"Bob gets his full name", func(s *Store) error { return s.SetPersonName(ctx, waBob, "Bob Builder", RankContact) }},
		{"a card for Bob", func(s *Store) error {
			return setCards(ctx, s, "applecontacts:book", []ContactCard{
				{ID: "1", Name: "Alice Example", Phones: []string{"+12025550154"}, Emails: []string{"Alice@Example.com"}},
				{ID: "3", Name: "Bob Builder", Phones: []string{"+1 202 555 0162"}},
			})
		}},
		{"the user on a new handle", func(s *Store) error {
			_, err := s.PutMessage(ctx, Message{ID: MessageID("telegram:g1", "2"), ConversationID: "telegram:g1", SenderID: "telegram:me", FromMe: true,
				Timestamp: t0.Add(time.Minute), Kind: KindText, Text: "hello"}, Group)
			return err
		}},
		{"a new handle with Bob's phone", func(s *Store) error {
			if err := s.SetPersonName(ctx, "signal:x", "B.", RankPushName); err != nil {
				return err
			}
			return s.AddIdentifier(ctx, "signal:x", IdentPhone, "+12025550162", "test")
		}},
		{"Telegram Alice shares the phone", func(s *Store) error { return s.AddIdentifier(ctx, tgAlice, IdentPhone, "+12025550154", "test") }},
		{"Alice's card is gone", func(s *Store) error {
			return setCards(ctx, s, "applecontacts:book", []ContactCard{{ID: "3", Name: "Bob Builder", Phones: []string{"+1 202 555 0162"}}})
		}},
		{"a one-to-one chat with the group stranger", func(s *Store) error {
			mustPut(t, s, msg("telegram:user9", "d1", 20, "hi in private"), Direct)
			return nil
		}},
		{"an email thread the user answers", func(s *Store) error {
			th := "gmail:personal/t9"
			mustPut(t, s, Message{ID: MessageID(th, "1"), ConversationID: th, SenderID: "gmail:ann@example.com", Timestamp: t0, Kind: KindText, Text: "hello"}, Email)
			if err := s.SetParticipants(ctx, th, []Participant{{PersonID: "gmail:ann@example.com"}, {PersonID: "gmail:cc@example.com"}}); err != nil {
				return err
			}
			if _, err := s.linkQueued(ctx); s == inc && err != nil {
				return err
			}
			mustPut(t, s, Message{ID: MessageID(th, "2"), ConversationID: th, SenderID: "gmail:me@example.com", FromMe: true, Timestamp: t0.Add(time.Minute), Kind: KindText, Text: "hi Ann"}, Email)
			return nil
		}},
		{"Telegram is removed", func(s *Store) error { return s.purgeNetwork(ctx, "telegram") }},
	}
	for _, st := range steps {
		for _, s := range []*Store{inc, full} {
			if err := st.do(s); err != nil {
				t.Fatalf("%s: %v", st.what, err)
			}
		}
		if _, err := inc.linkQueued(ctx); err != nil {
			t.Fatal(err)
		}
		relink(t, full)
		if a, b := linkState(t, inc), linkState(t, full); !slices.Equal(a, b) {
			t.Fatalf("after %s:\nincremental %v\nfull        %v", st.what, a, b)
		}
	}
	if q, _ := sqlindex.QueryStrings(ctx, inc.db, `SELECT handle_id FROM link_queue`); len(q) > 0 {
		t.Fatalf("queue not drained: %v", q)
	}
}

// An incremental run reads only the neighbourhood: a new stranger in a
// group touches nobody else.
func TestNeighbourhoodIsSmall(t *testing.T) {
	ctx := context.Background()
	s := peopleFixture(t)
	if _, err := s.PutMessage(ctx, Message{ID: MessageID("telegram:g1", "1"), ConversationID: "telegram:g1", SenderID: "telegram:user9", SenderName: "Someone New",
		Timestamp: t0, Kind: KindText, Text: "hi"}, Group); err != nil {
		t.Fatal(err)
	}
	st, err := s.linkQueued(ctx)
	if err != nil || st.Handles != 1 {
		t.Fatalf("linked %d handles, %v; want 1", st.Handles, err)
	}
	if st, err = s.linkQueued(ctx); err != nil || st.Handles != 0 {
		t.Fatalf("idle run linked %d handles, %v", st.Handles, err)
	}
}

func TestRelinkWritesOnlyChanges(t *testing.T) {
	ctx := context.Background()
	s := peopleFixture(t)
	snapshot := func() []string {
		t.Helper()
		got, err := sqlindex.QueryStrings(ctx, s.db, `SELECT handle_id || ' ' || person_id || ' ' || status || ' ' || method || ' ' || evidence || ' ' || updated_at FROM person_links
			UNION ALL SELECT id || ' ' || name || ' ' || is_me || ' ' || updated_at FROM persons ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first, err := s.RelinkPeople(ctx)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot()
	time.Sleep(2 * time.Millisecond)
	again, err := s.RelinkPeople(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after := snapshot(); !slices.Equal(before, after) {
		t.Errorf("relinking unchanged inputs rewrote rows:\n%v\n%v", before, after)
	}
	again.Took, first.Took = 0, 0
	if again != first {
		t.Errorf("stats %+v, then %+v", first, again)
	}
}

func setCards(ctx context.Context, s *Store, account string, cards []ContactCard) error {
	return s.Batch(ctx, func(b *Batch) error { return b.SetContactCards(ctx, account, cards) })
}

func TestReplaceContactCardsRollsBack(t *testing.T) {
	ctx := t.Context()
	s := newStore(t)
	account := sources.Account{ID: "gcontacts:test", Source: "gcontacts", Alias: "test", Name: "Before"}
	if err := s.ReplaceContactCards(ctx, account, []ContactCard{{ID: "original", Name: "Original"}}); err != nil {
		t.Fatal(err)
	}
	exec(t, s, `CREATE TRIGGER reject_test_card BEFORE INSERT ON people
		WHEN NEW.id = 'gcontacts:test/new' BEGIN SELECT RAISE(ABORT, 'card write failed'); END`)
	account.Name = "After"
	if err := s.ReplaceContactCards(ctx, account, []ContactCard{{ID: "new", Name: "New"}}); err == nil {
		t.Fatal("expected card write to fail")
	}
	accounts, err := s.ContactAccounts(ctx)
	if err != nil || len(accounts) != 1 || accounts[0].Name != "Before" {
		t.Fatalf("accounts after failed replacement: %+v, %v", accounts, err)
	}
	ids, err := sqlindex.QueryStrings(ctx, s.db, `SELECT id FROM people WHERE card = 1`)
	if err != nil || !slices.Equal(ids, []string{CardID(account.ID, "original")}) {
		t.Fatalf("cards after failed replacement: %v, %v", ids, err)
	}
}

func TestCardsAndNameLinks(t *testing.T) {
	ctx := context.Background()
	s := peopleFixture(t)
	find := func(q string) Person {
		t.Helper()
		if _, err := s.RelinkPeople(ctx); err != nil {
			t.Fatal(err)
		}
		ms, err := s.FindPeople(ctx, PeopleQuery{Text: q})
		if err != nil || len(ms) == 0 {
			t.Fatalf("find %q = %+v, %v", q, ms, err)
		}
		return ms[0].Person
	}
	// A card that matches no chat handle is a contact of its own.
	if p := find("+1 202 555 0172"); p.Name != "Nobody we chat with" || !slices.Equal(handleIDs(p), []string{"applecontacts:book/2"}) {
		t.Errorf("card-only = %+v", p)
	}
	// Two cards sharing a number are one contact, whatever their names.
	if err := setCards(ctx, s, "applecontacts:work", []ContactCard{
		{ID: "a", Name: "Avo Alender", Phones: []string{"+1 202 555 0171"}},
		{ID: "b", Name: "Viimsi Kumm", Phones: []string{"+1 202 555 0171"}},
	}); err != nil {
		t.Fatal(err)
	}
	if p := find("Viimsi Kumm"); len(p.Handles) != 2 || p.Handles[1].Method != "phone" {
		t.Errorf("shared number = %+v", p)
	}
	// Placeholder names never link.
	for _, id := range []string{"messenger:1", "linkedin:2"} {
		mustPut(t, s, msg(id, "d"+id, 20, "hi"), Direct)
		if err := s.SetPersonName(ctx, id, "Deleted Account", RankPushName); err != nil {
			t.Fatal(err)
		}
	}
	if p := find("messenger:1"); len(p.Handles) != 1 || len(p.Possible) != 0 {
		t.Errorf("placeholder = %+v", p)
	}
	// A Messenger account named like a card joins it; its own person ID
	// lives on as an alias.
	mustPut(t, s, msg("messenger:9", "m9", 21, "hi from messenger"), Direct)
	if err := s.SetPersonName(ctx, "messenger:9", "Nobody We-Chat With", RankPushName); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPersonName(ctx, "messenger:9", "Nobody we chat with", RankChat); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	if p := find("+1 202 555 0172"); !slices.Contains(handleIDs(p), "messenger:9") {
		t.Fatalf("messenger by name = %v", handleIDs(p))
	}
	// The link sticks when a stranger with the same name shows up.
	nobody := find("+1 202 555 0172").ID
	mustPut(t, s, msg("whatsapp:12025550170@s.whatsapp.net", "x", 22, "hello"), Direct)
	if err := s.SetPersonName(ctx, "whatsapp:12025550170@s.whatsapp.net", "Nobody we chat with", RankPushName); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetPerson(ctx, nobody, nil); !slices.Contains(handleIDs(p), "messenger:9") || slices.Contains(handleIDs(p), "whatsapp:12025550170@s.whatsapp.net") {
		t.Errorf("after a same-name stranger = %v", handleIDs(p))
	}
	// A Messenger account with a name only it and a WhatsApp account
	// carry, without a card, is only suggested.
	if p := find("whatsapp:12025550170@s.whatsapp.net"); len(p.Handles) != 1 {
		t.Errorf("stranger = %v", handleIDs(p))
	}
}

func TestPersonAliases(t *testing.T) {
	ctx := context.Background()
	s := peopleFixture(t)
	wa1, wa2 := "whatsapp:12025550150@s.whatsapp.net", "whatsapp:12025550151@s.whatsapp.net"
	mustPut(t, s, msg("messenger:5", "m5", 30, "hey"), Direct)
	mustPut(t, s, msg(wa1, "e1", 31, "eve on whatsapp"), Direct)
	mustPut(t, s, msg(wa2, "e2", 31, "eve's other phone"), Direct)
	if err := s.SetPersonName(ctx, "messenger:5", "Eve Sample", RankPushName); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	var before []string
	for _, h := range []string{"messenger:5", wa1, wa2} {
		ms, err := s.FindPeople(ctx, PeopleQuery{Text: h})
		if err != nil || len(ms) != 1 {
			t.Fatal(ms, err)
		}
		before = append(before, ms[0].ID)
	}
	// Eve's card joins her two numbers, and her Messenger account by name:
	// three persons become one, and every old ID still finds her.
	if err := setCards(ctx, s, "applecontacts:home", []ContactCard{{ID: "eve", Name: "Eve Sample", Phones: []string{"+1 202 555 0150", "+1 202 555 0151"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	for _, old := range before {
		p, err := s.GetPerson(ctx, old, nil)
		if err != nil || len(p.Handles) != 4 {
			t.Fatalf("old ID %s = %+v, %v", old, p, err)
		}
		if ms, _ := s.FindPeople(ctx, PeopleQuery{Text: old}); len(ms) != 1 || ms[0].ID != p.ID {
			t.Errorf("find by old ID %s = %+v", old, ms)
		}
	}
}

func TestOrganization(t *testing.T) {
	ctx := context.Background()
	s := peopleFixture(t)
	wa := "whatsapp:12025550150@s.whatsapp.net"
	mustPut(t, s, msg(wa, "e1", 31, "hi"), Direct)
	mustPut(t, s, msg("messenger:5", "m5", 30, "hey"), Direct)
	if err := s.SetPersonName(ctx, "messenger:5", "Eve Sample", RankPushName); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	ms, _ := s.FindPeople(ctx, PeopleQuery{Text: "messenger:5"})
	old := ms[0].ID
	// Set on a person that a card merge later retires: it carries over.
	if err := s.SetOrganization(ctx, old, " Sample Consulting "); err != nil {
		t.Fatal(err)
	}
	seq, _ := s.ChangeSeq(ctx)
	if err := setCards(ctx, s, "applecontacts:home", []ContactCard{{ID: "eve", Name: "Eve Sample", Organization: "Acme", Phones: []string{"+1 202 555 0150"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := s.GetPerson(ctx, old, nil)
	if err != nil || p.ID == old || p.Organization != "Sample Consulting" {
		t.Fatalf("after merge = %q (%s), %v", p.Organization, p.ID, err)
	}
	// Cleared, the card's shows; a card edit to the company alone is seen.
	if err := s.SetOrganization(ctx, p.ID, ""); err != nil {
		t.Fatal(err)
	}
	if p, _ = s.GetPerson(ctx, p.ID, nil); p.Organization != "Acme" {
		t.Errorf("from card = %q", p.Organization)
	}
	if err := setCards(ctx, s, "applecontacts:home", []ContactCard{{ID: "eve", Name: "Eve Sample", Organization: "Acme AS", Phones: []string{"+1 202 555 0150"}}}); err != nil {
		t.Fatal(err)
	}
	if p, _ = s.GetPerson(ctx, p.ID, nil); p.Organization != "Acme AS" {
		t.Errorf("edited card = %q", p.Organization)
	}
	if now, _ := s.ChangeSeq(ctx); now <= seq {
		t.Errorf("change seq %d, then %d", seq, now)
	}
	if err := s.SetOrganization(ctx, "p_nobody", "X"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown person = %v", err)
	}
}

// relink links people as KeepLinked does in the background.
func relink(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.RelinkPeople(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// purgeNetwork removes network from s as RemoveNetwork does.
func (s *Store) purgeNetwork(ctx context.Context, network string) error {
	return (&Store{db: s.db, sh: s.sh, network: network}).purge(ctx)
}

// People the user deals with are contacts; those only seen in groups or
// in mail never answered are acquaintances, until the user talks to them.
func TestTiers(t *testing.T) {
	ctx := context.Background()
	s := peopleFixture(t)
	tier := func(handle string) string {
		t.Helper()
		var got string
		if err := s.db.QueryRowContext(ctx, `SELECT ps.tier FROM person_links l JOIN persons ps ON ps.id = l.person_id
			WHERE l.handle_id = ? AND l.status IN ('confirmed', 'auto')`, handle).Scan(&got); err != nil {
			t.Fatalf("%s: %v", handle, err)
		}
		return got
	}
	link := func() {
		t.Helper()
		if _, err := s.linkQueued(ctx); err != nil {
			t.Fatal(err)
		}
	}
	stranger, th := "whatsapp:3725@s.whatsapp.net", "gmail:personal/t9"
	mustPut(t, s, Message{ID: MessageID("whatsapp:999@g.us", "s1"), ConversationID: "whatsapp:999@g.us", SenderID: stranger, Timestamp: t0, Kind: KindText, Text: "hi all"}, Group)
	mustPut(t, s, Message{ID: MessageID(th, "1"), ConversationID: th, SenderID: "gmail:ann@example.com", Timestamp: t0, Kind: KindText, Text: "hello"}, Email)
	if err := s.SetParticipants(ctx, th, []Participant{{PersonID: "gmail:ann@example.com"}}); err != nil {
		t.Fatal(err)
	}
	link()
	for h, want := range map[string]string{
		"whatsapp:12025550162@s.whatsapp.net": TierContact, // a one-to-one chat
		"applecontacts:book/2":                TierContact, // a card
		stranger:                              TierAcquaintance,
		"gmail:ann@example.com":               TierAcquaintance,
	} {
		if got := tier(h); got != want {
			t.Errorf("%s: tier %s, want %s", h, got, want)
		}
	}
	mustPut(t, s, msg(stranger, "d1", 20, "about that"), Direct)
	mustPut(t, s, Message{ID: MessageID(th, "2"), ConversationID: th, SenderID: "gmail:me@example.com", FromMe: true, Timestamp: t0.Add(time.Minute), Kind: KindText, Text: "hi Ann"}, Email)
	link()
	for _, h := range []string{stranger, "gmail:ann@example.com"} {
		if got := tier(h); got != TierContact {
			t.Errorf("%s after talking: tier %s", h, got)
		}
	}
	ms, _, err := s.ListPeople(ctx, PeopleQuery{Tier: TierAcquaintance})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.Tier != TierAcquaintance {
			t.Errorf("tier filter let %s (%s) through", m.Name, m.Tier)
		}
	}
}

// Handles whose IDs carry no readable number (SMS sender names, numbers
// too short) share nothing, so they are not one person.
func TestUnreadableIDsAreNotLinked(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustPut(t, s, msg("imessage:Coop Pank", "1", 0, "code 1234"), Direct)
	mustPut(t, s, msg("whatsapp:3725@s.whatsapp.net", "2", 1, "hi"), Direct)
	relink(t, s)
	p, err := s.PersonOfHandle(ctx, "imessage:Coop Pank")
	if err != nil {
		t.Fatal(err)
	}
	q, err := s.PersonOfHandle(ctx, "whatsapp:3725@s.whatsapp.net")
	if err != nil || p.ID == q.ID {
		t.Fatalf("one person %s for both, %v", p.ID, err)
	}
}

// A person is called by the full name on their cards, the one on most
// cards, even when another card, sorting first, carries a nickname.
func TestPersonNameFromCards(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	phone := []string{"+1 202 555 0149"}
	for account, cards := range map[string][]ContactCard{
		"applecontacts:a": {{ID: "1", Name: "Mom", Phones: phone}},
		"applecontacts:b": {{ID: "2", Name: "Jane Doe", Phones: phone}},
		"gcontacts:c":     {{ID: "3", Name: "Jane Doe", Phones: phone}, {ID: "4", Name: "J Doe", Phones: phone}},
	} {
		if err := setCards(ctx, s, account, cards); err != nil {
			t.Fatal(err)
		}
	}
	mustPut(t, s, msg("whatsapp:12025550149@s.whatsapp.net", "1", 0, "hi"), Direct)
	relink(t, s)
	p, err := s.PersonOfHandle(ctx, "whatsapp:12025550149@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "Jane Doe" {
		t.Errorf("name %q, want Jane Doe", p.Name)
	}
}

// PeopleByEmail matches addresses the way identifiers are stored (case,
// and Gmail's dots and +tags, ignored) and keys the result by the address
// as given.
func TestPeopleByEmailNormalises(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	wa := "whatsapp:12025550154@s.whatsapp.net"
	mustPut(t, s, msg(wa, "1", 0, "hi"), Direct)
	if err := s.AddIdentifier(ctx, wa, IdentEmail, "fixture_two.mail@gmail.com", "test"); err != nil {
		t.Fatal(err)
	}
	relink(t, s)
	given := []string{"Fixture_Two.Mail+Work@Gmail.com", "FIXTURE_TWOMAIL@googlemail.com", "nobody@example.com"}
	got, err := s.PeopleByEmail(ctx, given)
	if err != nil {
		t.Fatal(err)
	}
	want := personOf(t, s, wa)
	for _, e := range given[:2] {
		if got[e].ID != want {
			t.Errorf("PeopleByEmail[%q] = %+v, want person %s", e, got[e], want)
		}
	}
	if len(got) != 2 {
		t.Errorf("PeopleByEmail = %v, want the two addresses of %s", got, want)
	}
}

package messaging

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// incoming is a store with the user's person and a second handle of
// theirs, and a test mail network whose handles are addresses (noreply
// ones read no replies).
func incoming(t *testing.T) *Store {
	t.Helper()
	RegisterNetwork("testmail", NetworkRules{
		Identifier:   func(rest string) (string, string) { return IdentEmail, NormalizeEmail(rest) },
		ReadsReplies: func(rest string) bool { return !strings.HasPrefix(rest, "noreply@") },
	})
	s := newStore(t)
	exec(t, s, `INSERT INTO persons (id, name, is_me) VALUES ('p_me', 'Casey Example', 1)`)
	exec(t, s, `INSERT INTO me_handles (handle_id) VALUES ('telegram:me2')`)
	return s
}

func exec(t *testing.T, s *Store, q string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatal(err)
	}
}

// put stores message id of conv at minute minutes after t0, from sender
// (from_me for telegram:me and testmail:me@home.example).
func put(t *testing.T, s *Store, conv, id string, minutes int, sender string, typ ConversationType, change func(*Message)) Message {
	t.Helper()
	m := msg(conv, id, minutes, "text "+id)
	m.SenderID, m.FromMe = sender, sender == "telegram:me" || sender == "testmail:me@home.example"
	if change != nil {
		change(&m)
	}
	mustPut(t, s, m, typ)
	return m
}

// mail stores the email part of message m: its subject and labels.
func mail(t *testing.T, s *Store, m Message, subject string, labels string) {
	t.Helper()
	exec(t, s, `INSERT INTO email_messages (id, thread_id, account_id, native_id, subject, ts, labels) VALUES (?, ?, 'testmail:work', ?, ?, 0, ?)
		ON CONFLICT (id) DO UPDATE SET labels = excluded.labels`, m.ID, m.ConversationID, m.ID, subject, labels)
}

func seqOf(t *testing.T, s *Store, id string) int64 {
	t.Helper()
	var n int64
	if err := s.db.QueryRowContext(context.Background(), `SELECT seq FROM messages WHERE id = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func ids(as []Arrival) []string {
	out := []string{}
	for _, a := range as {
		out = append(out, a.ID)
	}
	return out
}

// Arrivals pages on the order the index received messages, the user's own
// marked (their other handles too) and deleted ones and drafts left out: a
// page of only those still moves the cursor, and an edit never arrives
// again.
func TestArrivals(t *testing.T) {
	ctx := context.Background()
	s := incoming(t)
	dm, group, e := "telegram:ann", "telegram:chat5", "testmail:work/t1"
	put(t, s, dm, "1", 0, "telegram:me", Direct, nil)
	put(t, s, group, "2", 1, "telegram:me2", Group, nil)
	ann := put(t, s, dm, "3", 2, dm, Direct, nil)
	put(t, s, group, "4", 3, "telegram:bob", Group, func(m *Message) { m.Deleted, m.Text = true, "" })
	put(t, s, group, "5", -60, "telegram:bob", Group, nil) // history arrives late
	draft := put(t, s, e, "6", 4, "testmail:me@home.example", Email, nil)
	mail(t, s, draft, "Re: order", `["DRAFT"]`)
	sent := put(t, s, e, "7", 5, "testmail:me@home.example", Email, nil)
	mail(t, s, sent, "Re: order", `["SENT"]`)

	type got struct {
		id     string
		fromMe bool
	}
	read := func(after int64) ([]got, int64) {
		t.Helper()
		page, next, err := s.Arrivals(ctx, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		out := []got{}
		for _, a := range page {
			out = append(out, got{a.ID, a.FromMe})
		}
		return out, next
	}
	page, next := read(0)
	if want := []got{{MessageID(dm, "1"), true}, {MessageID(group, "2"), true}}; !slices.Equal(page, want) || next != seqOf(t, s, MessageID(group, "2")) {
		t.Fatalf("the user's messages = %v, next %d", page, next)
	}
	page, next = read(next)
	if want := []got{{ann.ID, false}}; !slices.Equal(page, want) || next != seqOf(t, s, MessageID(group, "4")) {
		t.Fatalf("second page = %v, next %d", page, next)
	}
	full, _, err := s.Arrivals(ctx, seqOf(t, s, MessageID(group, "2")), 1)
	if a := full[0]; err != nil || a.ConversationID != dm || !a.Time.Equal(ann.Timestamp) || a.Seq != seqOf(t, s, ann.ID) {
		t.Fatalf("arrival = %+v, %v", a, err)
	}
	page, next = read(next)
	if want := []got{{MessageID(group, "5"), false}}; !slices.Equal(page, want) || next != seqOf(t, s, draft.ID) {
		t.Fatalf("third page = %v, next %d", page, next)
	}
	page, next = read(next)
	if want := []got{{sent.ID, true}}; !slices.Equal(page, want) || next != seqOf(t, s, sent.ID) {
		t.Fatalf("after the draft = %v, next %d", page, next)
	}
	ann.Text, ann.Edited = "edited", true
	mustPut(t, s, ann, Direct)
	if page, again := read(next); len(page) != 0 || again != next {
		t.Fatalf("after the edit = %v, next %d (was %d)", page, again, next)
	}
}

// Unanswered seeds what waits for the user: the newest messages from
// others after the user's last one, in conversations active since since.
// The user's other handles answer too; drafts and deleted messages do not
// count, and a draft waits for nobody, whatever address it is from.
func TestUnanswered(t *testing.T) {
	ctx := context.Background()
	s := incoming(t)
	a, b, g, e, e2, old := "telegram:ann", "telegram:bob", "telegram:chat5", "testmail:work/t1", "testmail:work/t2", "telegram:fay"
	put(t, s, a, "0", -10, a, Direct, nil) // before since
	put(t, s, a, "1", 1, "telegram:me", Direct, nil)
	for i := 2; i <= 8; i++ {
		put(t, s, a, string(rune('0'+i)), i, a, Direct, nil)
	}
	put(t, s, b, "1", 2, b, Direct, nil)
	put(t, s, b, "2", 3, "telegram:me", Direct, nil)
	put(t, s, g, "1", 2, "telegram:cid", Group, nil)
	put(t, s, g, "2", 3, "telegram:me2", Group, nil)
	put(t, s, g, "3", 4, "telegram:dan", Group, nil)
	put(t, s, e, "1", 2, "testmail:eve@shop.example.com", Email, nil)
	draft := put(t, s, e, "2", 3, "testmail:me@home.example", Email, nil)
	mail(t, s, draft, "Re: order", `["DRAFT"]`)
	put(t, s, e, "3", 4, "testmail:eve@shop.example.com", Email, func(m *Message) { m.Deleted, m.Text = true, "" })
	put(t, s, e2, "1", 9, "testmail:gus@shop.example.com", Email, nil)
	stray := put(t, s, e2, "2", 10, "testmail:casey@elsewhere.example", Email, nil)
	mail(t, s, stray, "Re: parts", `["DRAFT"]`)
	put(t, s, old, "1", -5, old, Direct, nil)

	got, last, err := s.Unanswered(ctx, t0, 5)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{MessageID(e, "1"), MessageID(a, "4"), MessageID(g, "3"), MessageID(a, "5"), MessageID(a, "6"), MessageID(a, "7"), MessageID(a, "8"), MessageID(e2, "1")}
	if !slices.Equal(ids(got), want) {
		t.Fatalf("unanswered = %v, want %v", ids(got), want)
	}
	if last != seqOf(t, s, MessageID(old, "1")) {
		t.Fatalf("newest seq = %d", last)
	}
	// Sent, the draft answers.
	mail(t, s, draft, "Re: order", `["SENT"]`)
	if got, _, err = s.Unanswered(ctx, t0, 5); err != nil || slices.Contains(ids(got), MessageID(e, "1")) {
		t.Fatalf("after sending = %v, %v", ids(got), err)
	}
}

// MessageFacts reads where a message is, who sent it and, for email, its
// subject and labels, fresh each time.
func TestMessageFacts(t *testing.T) {
	ctx := context.Background()
	s := incoming(t)
	exec(t, s, `INSERT INTO persons (id, name, tier) VALUES ('p_ann', 'Ann Example', 'acquaintance')`)
	exec(t, s, `INSERT INTO person_links (handle_id, person_id, status, method, confidence) VALUES ('telegram:ann', 'p_ann', 'confirmed', 'manual', 1)`)
	exec(t, s, `INSERT INTO person_aliases (old_id, new_id) VALUES ('p_old', 'p_ann')`)
	g, dm, e := "telegram:chat5", "telegram:bob", "testmail:work/t1"
	mine := put(t, s, g, "1", 0, "telegram:me", Group, nil)
	reply := put(t, s, g, "2", 1, "telegram:ann", Group, func(m *Message) { m.ReplyToID, m.SenderName = mine.ID, "Ann" })
	named := put(t, s, g, "3", 2, "telegram:bob", Group, func(m *Message) { m.Text = "Casey, vaata" })
	chatter := put(t, s, g, "4", 3, "telegram:bob", Group, nil)
	other := put(t, s, g, "5", 4, "telegram:me2", Group, nil)
	gone := put(t, s, g, "6", 5, "telegram:bob", Group, func(m *Message) { m.Deleted, m.Text = true, "" })
	direct := put(t, s, dm, "1", 0, dm, Direct, nil)
	order := put(t, s, e, "1", 0, "testmail:Eve@Shop.Example.com", Email, nil)
	mail(t, s, order, "Your order", `["INBOX","CATEGORY_UPDATES"]`)
	robot := put(t, s, e, "2", 1, "testmail:noreply@shop.example.com", Email, nil)
	// Email is addressed to the user when it lists them in To or names
	// them; mail they are only copied on is not.
	copied := put(t, s, e, "3", 2, "testmail:eve@shop.example.com", Email, nil)
	namedCopy := put(t, s, e, "4", 3, "testmail:eve@shop.example.com", Email, func(m *Message) { m.Text = "Tere Casey!" })
	exec(t, s, `INSERT INTO me_handles (handle_id) VALUES ('testmail:me@home.example')`)
	for _, a := range [][3]string{
		{order.ID, "to", "me@home.example"}, {robot.ID, "to", "me@home.example"},
		{copied.ID, "to", "board@shop.example.com"}, {copied.ID, "cc", "me@home.example"},
		{namedCopy.ID, "to", "board@shop.example.com"}, {namedCopy.ID, "cc", "me@home.example"},
	} {
		exec(t, s, `INSERT INTO email_addresses (message_id, role, address) VALUES (?, ?, ?)`, a[0], a[1], a[2])
	}
	exec(t, s, `UPDATE conversations SET archived = 1 WHERE id = ?`, dm)

	all := []string{reply.ID, named.ID, chatter.ID, other.ID, gone.ID, direct.ID, order.ID, robot.ID, copied.ID, namedCopy.ID, "telegram:nope/1"}
	facts, err := s.MessageFacts(ctx, all)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != len(all)-1 {
		t.Fatalf("facts of %d messages", len(facts))
	}
	for _, tc := range []struct {
		id                         string
		addressed, mine, automated bool
	}{
		{reply.ID, true, false, false}, {named.ID, true, false, false}, {chatter.ID, false, false, false},
		{other.ID, false, true, false}, {direct.ID, true, false, false}, {order.ID, true, false, false}, {robot.ID, true, false, true},
		{copied.ID, false, false, false}, {namedCopy.ID, true, false, false},
	} {
		if f := facts[tc.id]; f.Addressed != tc.addressed || f.FromMe != tc.mine || f.Automated != tc.automated {
			t.Errorf("%s: addressed %v, from me %v, automated %v", tc.id, f.Addressed, f.FromMe, f.Automated)
		}
	}
	if f := facts[reply.ID]; f.Network != "telegram" || f.Account != "telegram" || f.Type != Group || f.Contact != "p_ann" || f.Tier != TierAcquaintance ||
		f.SenderName != "Ann" || f.Domain != "" || f.Subject != "" || len(f.Labels) != 0 || f.Archived || f.Kind != KindText {
		t.Errorf("a linked sender in a group: %+v", f)
	}
	if f := facts[chatter.ID]; f.Contact != "" || f.Tier != TierNone {
		t.Errorf("an unlinked sender: %q, %q", f.Contact, f.Tier)
	}
	if f := facts[gone.ID]; !f.Deleted || f.Text != "" {
		t.Errorf("deleted: %+v", f)
	}
	if f := facts[direct.ID]; !f.Archived || f.Type != Direct {
		t.Errorf("archived direct chat: %+v", f)
	}
	if f := facts[order.ID]; f.Account != "testmail:work" || f.Network != "testmail" || f.Domain != "shop.example.com" || f.Subject != "Your order" ||
		!slices.Equal(f.Labels, []string{"INBOX", "CATEGORY_UPDATES"}) || !f.Timestamp.Equal(order.Timestamp) {
		t.Errorf("email: %+v", f)
	}
	if f := facts[copied.ID]; !slices.Equal(slices.Sorted(slices.Values(f.Recipients)), []string{"board@shop.example.com", "me@home.example"}) {
		t.Errorf("recipients of copied mail: %v", f.Recipients)
	}
	if f := facts[reply.ID]; len(f.Recipients) != 0 {
		t.Errorf("a chat message has recipients %v", f.Recipients)
	}
	if id, err := s.ResolvePerson(ctx, "p_old"); err != nil || id != "p_ann" {
		t.Errorf("p_old resolves to %q, %v", id, err)
	}
	if id, err := s.ResolvePerson(ctx, "p_other"); err != nil || id != "p_other" {
		t.Errorf("p_other resolves to %q, %v", id, err)
	}
}

// Facts use the same preferred link as a single-handle lookup. A stale
// confirmed link must not fall through to a different automatic contact.
func TestMessageFactsPreferredPerson(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	const sender = "telegram:fixture"
	m := put(t, s, sender, "m", 1, sender, Direct, nil)
	exec(t, s, `INSERT INTO persons (id, tier) VALUES ('a', 'contact'), ('z', 'acquaintance')`)
	exec(t, s, `INSERT INTO person_links (handle_id, person_id, status, method, confidence)
		VALUES (?, 'a', 'auto', 'single', 1), (?, 'z', 'possible', 'name', 0.5)`, sender, sender)
	check := func(wantLink, wantContact, wantTier string) {
		t.Helper()
		link, err := personOfHandle(ctx, s.db, sender)
		if err != nil || link != wantLink {
			t.Fatalf("single handle lookup = %q, %v; want %q", link, err, wantLink)
		}
		facts, err := s.MessageFacts(ctx, []string{m.ID})
		if f := facts[m.ID]; err != nil || f.Contact != wantContact || f.Tier != wantTier {
			t.Fatalf("contact and tier = %q, %q, %v; want %q, %q", f.Contact, f.Tier, err, wantContact, wantTier)
		}
	}
	check("a", "a", TierContact)
	exec(t, s, `UPDATE person_links SET status = 'confirmed' WHERE person_id = 'z'`)
	check("z", "z", TierAcquaintance)
	exec(t, s, `DELETE FROM persons WHERE id = 'z'`)
	check("z", "", TierNone)
	exec(t, s, `UPDATE person_links SET status = 'rejected'`)
	check("", "", TierNone)
}

// A draft is the user's, but nobody has it yet: it answers nothing, and
// the inbox shows the newest message that went out or came in.
func TestDraftsAnswerNothing(t *testing.T) {
	ctx := context.Background()
	s := incoming(t)
	e := "testmail:work/t1"
	asked := put(t, s, e, "1", 0, "testmail:eve@shop.example.com", Email, nil)
	draft := put(t, s, e, "2", 1, "testmail:me@home.example", Email, nil)
	mail(t, s, draft, "Re: order", `["DRAFT"]`)
	list := func() InboxConversation {
		t.Helper()
		l, _, err := s.ListInbox(ctx, InboxQuery{})
		if err != nil || len(l) != 1 {
			t.Fatalf("list = %+v, %v", l, err)
		}
		return l[0]
	}
	if p := list(); !p.AwaitingReply || p.LastFromMe || p.Last == nil || p.Last.ID != asked.ID || !p.MyLastAt.IsZero() || p.Unanswered != 1 {
		t.Fatalf("with a draft: %+v", p)
	}
	mail(t, s, draft, "Re: order", `["SENT"]`)
	if p := list(); p.AwaitingReply || !p.LastFromMe || p.Last.ID != draft.ID || !p.MyLastAt.Equal(draft.Timestamp) || p.Unanswered != 0 {
		t.Fatalf("sent: %+v", p)
	}
}

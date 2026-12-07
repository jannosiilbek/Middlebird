package attention

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

const day = 24 * time.Hour

// The intake admits what the index receives, incoming messages under
// Window old and the user's own only where watched, lets each burst settle
// and has the filter judge it: the shipped rules skip channels, group talk
// not for the user, Gmail's categories and archived threads.
func TestIntakeJudges(t *testing.T) {
	f := newFx(t)
	f.pass() // seeds from the empty index
	ann := f.chat("telegram:ann", messaging.Direct, "1", t0.Add(-time.Minute), "telegram:ann", "Can you sign the lease?")
	f.chat("telegram:bob", messaging.Direct, "1", t0, me, "see you")
	news := f.chat("telegram:news", messaging.Channel, "1", t0, "telegram:news", "Breaking")
	chatter := f.chat("telegram:grp", messaging.Group, "1", t0, "telegram:carl", "lunch anyone?")
	asked := f.chat("telegram:grp", messaging.Group, "2", t0, "telegram:dora", "Casey, are you coming?")
	f.chat("telegram:eve", messaging.Direct, "1", t0.Add(-4*day), "telegram:eve", "old news")
	promo := f.mail("t1", t0, "shop@example.com", "Sale", "INBOX", "CATEGORY_PROMOTIONS")
	bill := f.mail("t2", t0, "billing@power.example", "Your bill", "INBOX")
	archived := f.mail("t3", t0, "ann@example.com", "Filed away", "Label_1")
	f.pass()
	pending := map[string]string{ann: "pending", news: "pending", chatter: "pending", asked: "pending", promo: "pending", bill: "pending", archived: "pending"}
	f.want(pending)

	f.clk.Advance(Settle - time.Second)
	f.pass()
	f.want(pending)
	f.clk.Advance(time.Second)
	f.pass()
	f.want(map[string]string{ann: "queued", news: "skipped: Group and channel talk not for me", chatter: "skipped: Group and channel talk not for me", asked: "queued",
		promo: "skipped: Spam, promotions, social and forums", bill: "queued", archived: "skipped: Archived conversations"})
	if out := f.list(ListAttentionsInput{}); out.Counts.Waiting != 3 {
		t.Fatalf("counts = %+v", out.Counts)
	}
}

// A conversation's burst is judged once it was quiet for Settle, or
// MaxHold after its first message however long it goes on.
func TestIntakeBurst(t *testing.T) {
	f := newFx(t)
	f.pass()
	var first string
	for i := 0; ; i++ {
		id := f.chat("telegram:ann", messaging.Direct, strconv.Itoa(i), clock.Now(), "telegram:ann", "and "+strconv.Itoa(i))
		if i == 0 {
			first = id
		}
		f.pass()
		st := f.reviews()[first]
		if clock.Since(t0) < MaxHold {
			if st != ReviewPending {
				t.Fatalf("after %v: %s", clock.Since(t0), st)
			}
			f.clk.Advance(20 * time.Second)
			continue
		}
		if st != ReviewQueued || f.reviews()[id] != ReviewQueued {
			t.Fatalf("after MaxHold: %v", f.reviews())
		}
		return
	}
}

// The user's own messages are admitted where something waits on the
// agent's view of them, a conversation with an active attention, and go to
// the agent past the filter: the agent decides what they settle. Once
// nothing is active there, they are not admitted, and one admitted while
// it was is skipped as mine.
func TestIntakeWatched(t *testing.T) {
	f := newFx(t)
	f.pass()
	ask := f.chat("telegram:grp", messaging.Group, "1", t0, "telegram:ann", "Casey, can you bring the keys?")
	f.pass()
	f.settle()
	run := f.run("run_1")
	if got := f.claim(run); len(got.Reviews) != 1 {
		t.Fatalf("claim = %+v", got)
	}
	at := f.create(run, CreateAttentionInput{Kind: KindReply, Title: "Ann: bring the keys", MessageIDs: []string{ask}}).Attention

	// "Group messages not for me" would skip the reply: it is the user's own
	// in a watched group.
	reply := f.chat("telegram:grp", messaging.Group, "2", clock.Now(), me, "sure, at six")
	f.pass()
	f.settle()
	f.want(map[string]string{ask: "attention", reply: "queued"})
	run2 := f.run("run_2")
	if got := f.claim(run2); len(got.Reviews) != 1 || !got.Reviews[0].FromMe || got.Reviews[0].Message == nil {
		t.Fatalf("claim = %+v", got)
	}
	f.update(run2, UpdateAttentionInput{AttentionRef: AttentionRef{AttentionID: at.ID}, Status: StatusDone, Note: "Casey will bring them at six",
		AddMessageIDs: []string{reply}})
	f.want(map[string]string{ask: "attention", reply: "attention"})

	// Nothing is active there now.
	thanks := f.chat("telegram:grp", messaging.Group, "3", clock.Now(), me, "thanks all")
	f.pass()
	f.settle()
	if _, ok := f.reviews()[thanks]; ok {
		t.Fatalf("admitted in an unwatched conversation: %v", f.reviews())
	}

	// Watched when admitted, not when judged.
	f.update(f.ctx, UpdateAttentionInput{AttentionRef: AttentionRef{AttentionID: at.ID}, Status: StatusOpen})
	late := f.chat("telegram:grp", messaging.Group, "4", clock.Now(), me, "on my way")
	f.pass()
	f.update(f.ctx, UpdateAttentionInput{AttentionRef: AttentionRef{AttentionID: at.ID}, Status: StatusDismissed})
	f.settle()
	if got := f.reviews()[late]; got != "skipped: "+ReasonMine {
		t.Fatalf("late = %q", got)
	}
}

// A restart right after the agent created an attention re-reviews
// nothing: the linked reviews are decided, the intake's cursor is kept,
// and only what the run held without deciding is queued again, once.
func TestRestartAfterCreate(t *testing.T) {
	f := newFx(t)
	f.pass()
	lease := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you sign the lease?")
	friday := f.chat("telegram:ann", messaging.Direct, "2", t0, "telegram:ann", "By Friday")
	weather := f.chat("telegram:ann", messaging.Direct, "3", t0, "telegram:ann", "Nice weather")
	f.pass()
	f.settle()
	run := f.run("run_1")
	if got := f.claim(run); len(got.Reviews) != 3 {
		t.Fatalf("claim = %+v", got)
	}
	f.create(run, CreateAttentionInput{Kind: KindReply, Title: "Ann: sign the lease by Friday", MessageIDs: []string{lease, friday}})

	f.restart()
	f.pass()
	f.settle()
	f.want(map[string]string{lease: "attention", friday: "attention", weather: "queued"})
	again := f.claim(f.run("run_2"))
	if len(again.Reviews) != 1 || again.Reviews[0].MessageID != weather {
		t.Fatalf("claim after restart = %+v", again)
	}
	f.updateReviews(f.run("run_2"), UpdateReviewsInput{MessageIDs: []string{weather}, Action: ActNoAttention, Reason: "small talk"})
	f.restart()
	f.pass()
	f.settle()
	f.want(map[string]string{lease: "attention", friday: "attention", weather: "no_attention: small talk"})
	if got := f.claim(f.run("run_3")); len(got.Reviews) != 0 {
		t.Fatalf("claim after the second restart = %+v", got)
	}
}

// An outage (Middlebird stopped, the Mac asleep) is remembered: what was sent
// during it is admitted however late the index receives it, older history
// is not, and an outage older than Window is forgotten. A queued review
// that waits longer than Window goes stale.
func TestIntakeOutage(t *testing.T) {
	f := newFx(t)
	f.pass()
	f.clk.Advance(Pass)
	f.pass()
	f.clk.Advance(5 * day)
	during := f.chat("telegram:ann", messaging.Direct, "1", t0.Add(day), "telegram:ann", "sent while the Mac slept")
	f.chat("telegram:bob", messaging.Direct, "1", t0.Add(-4*day), "telegram:bob", "older than the outage")
	f.pass()
	f.want(map[string]string{during: "pending"})
	st, err := f.k().store.intakeState(f.ctx)
	if err != nil || len(st.Gaps) != 1 || st.Gaps[0] != [2]int64{sqlindex.MS(t0.Add(Pass)), sqlindex.MS(t0.Add(Pass + 5*day))} {
		t.Fatalf("gaps = %v, %v", st.Gaps, err)
	}
	f.settle()
	f.want(map[string]string{during: "queued"})

	f.clk.Advance(4 * day)
	late := f.chat("telegram:carl", messaging.Direct, "1", t0.Add(2*day), "telegram:carl", "sent during the old outage")
	f.pass()
	f.want(map[string]string{during: "skipped: " + ReasonStale})
	if _, ok := f.reviews()[late]; ok {
		t.Fatal("admitted from an outage older than Window")
	}
	if st, _ := f.k().store.intakeState(f.ctx); len(st.Gaps) != 1 || st.Gaps[0][0] != sqlindex.MS(t0.Add(Pass+5*day+Settle)) {
		t.Fatalf("gaps = %v", st.Gaps)
	}
}

// The sweep deletes what is kept for Keep: decided reviews, and the
// batches agent runs decided.
func TestIntakeSweep(t *testing.T) {
	f := newFx(t)
	f.pass()
	thanks := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Thanks for yesterday!")
	f.pass()
	f.settle()
	run := f.run("run_1")
	f.claim(run)
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{thanks}, Action: ActNoAttention, Reason: "A thank-you."})
	batches := func() (n int) {
		t.Helper()
		if err := f.k().store.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM batches`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	f.clk.Advance(Keep - SweepEvery)
	f.pass()
	if _, kept := f.reviews()[thanks]; !kept || batches() != 1 {
		t.Fatalf("swept before Keep: reviews %v, batches %d", f.reviews(), batches())
	}
	f.clk.Advance(2 * SweepEvery)
	f.pass()
	if _, kept := f.reviews()[thanks]; kept || batches() != 0 {
		t.Fatalf("kept after Keep: reviews %v, batches %d", f.reviews(), batches())
	}
}

// The first pass seeds from what waits for the user: up to SeedPer
// unanswered messages per conversation from the last SeedWindow, however
// old. It reads the index's newest seq in the same snapshot, so what a
// connector writes meanwhile is admitted once, by the next pass; an index
// that went back (restored from a snapshot) is seeded again.
func TestIntakeSeed(t *testing.T) {
	f := newFx(t)
	asked := t0.Add(-10 * day)
	var ann []string
	for i := range SeedPer + 2 {
		ann = append(ann, f.chat("telegram:ann", messaging.Direct, strconv.Itoa(i), asked.Add(time.Duration(i)*time.Minute), "telegram:ann", "and?"))
	}
	f.chat("telegram:bob", messaging.Direct, "1", asked, "telegram:bob", "hi")
	f.chat("telegram:bob", messaging.Direct, "2", asked.Add(time.Minute), me, "hello")
	f.chat("telegram:carl", messaging.Direct, "1", t0.Add(-SeedWindow-day), "telegram:carl", "long ago")
	f.pass()
	want := map[string]string{}
	for _, id := range ann[2:] {
		want[id] = ReviewPending
	}
	f.want(want)

	dora := f.chat("telegram:dora", messaging.Direct, "1", t0, "telegram:dora", "new")
	f.pass()
	want[dora] = ReviewPending
	f.want(want)

	if err := f.k().store.write(f.ctx, func(t *txn) error { return setMeta(f.ctx, t, keySeq, int64(1e9)) }); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.want(want)
	last, _ := f.ix.LastSeq(f.ctx)
	if st, _ := f.k().store.intakeState(f.ctx); st.Seq != last {
		t.Fatalf("seq %d after reseeding, last %d", st.Seq, last)
	}
}

// Deleted messages are skipped as deleted, wherever the review waits.
func TestIntakeDeleted(t *testing.T) {
	f := newFx(t)
	f.pass()
	id := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "oops")
	f.pass()
	if err := f.ix.DeleteMessage(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	f.settle()
	f.want(map[string]string{id: "skipped: " + ReasonDeleted})
}

// The intake wakes snoozed attentions whose time came.
func TestIntakeWakes(t *testing.T) {
	f := newFx(t)
	f.pass()
	ask := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Call me tomorrow")
	at := f.create(f.ctx, CreateAttentionInput{Kind: KindReply, Title: "Ann: call", MessageIDs: []string{ask}}).Attention
	f.update(f.ctx, UpdateAttentionInput{AttentionRef: AttentionRef{AttentionID: at.ID}, Status: StatusSnoozed, Until: t0.Add(time.Hour).Format(time.RFC3339)})
	if out := f.list(ListAttentionsInput{}); len(out.Attentions) != 0 || out.Counts.Snoozed != 1 {
		t.Fatalf("while snoozed: %+v", out)
	}
	f.clk.Advance(time.Hour)
	f.pass()
	if out := f.list(ListAttentionsInput{}); len(out.Attentions) != 1 || out.Attentions[0].Status != StatusOpen || out.Counts.Snoozed != 0 {
		t.Fatalf("after waking: %+v", out)
	}
	if !slices.Contains(f.list(ListAttentionsInput{}).Attentions[0].Messages, LinkInfo{ID: ask, ConversationID: "telegram:ann", SenderID: "telegram:ann",
		Time: t0.Format(time.RFC3339)}) {
		t.Fatalf("links = %+v", f.list(ListAttentionsInput{}).Attentions[0].Messages)
	}
}

// A message an attention links before the intake takes it (the agent read
// on past its batch) is admitted as attention, not reviewed again.
func TestIntakeLinkedFirst(t *testing.T) {
	f := newFx(t)
	f.pass()
	ask := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you sign the lease?")
	f.pass()
	f.settle()
	run := f.run("run_1")
	f.claim(run)
	more := f.chat("telegram:ann", messaging.Direct, "2", clock.Now(), "telegram:ann", "And bring the keys")
	f.create(run, CreateAttentionInput{Kind: KindAct, Title: "Ann: the lease and the keys", MessageIDs: []string{ask, more}})
	f.pass()
	f.settle()
	f.want(map[string]string{ask: "attention", more: "attention"})
}

// The user's emailed reply in a watched thread is reviewed once sent, not
// while it is a draft. Gmail sends a draft as a new message, with an ID of
// its own, and deletes the draft (so email_send_draft indexes it).
func TestIntakeDraftSent(t *testing.T) {
	f := newFx(t)
	f.pass()
	ask := f.mail("t1", t0, "ann@example.com", "Lease", "INBOX", "UNREAD")
	f.pass()
	f.settle()
	run := f.run("run_1")
	f.claim(run)
	f.create(run, CreateAttentionInput{Kind: KindReply, Title: "Ann: the lease", MessageIDs: []string{ask}})

	th := email.ThreadID("gmail:work", "t1")
	mine := func(native, label string) email.Message {
		return email.Message{ID: email.MessageID(th, native), ThreadID: th, AccountID: "gmail:work", NativeID: native,
			From: email.Address{Email: "casey@work.example"}, Subject: "Re: Lease", Date: clock.Now(), Body: "Signed", Labels: []string{label}}
	}
	draft, sent := mine("m2", email.LabelDraft), mine("m3", email.LabelSent)
	mail := email.On(f.ix)
	if _, err := mail.PutMessage(f.ctx, draft); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.settle()
	f.want(map[string]string{ask: "attention"})
	if _, err := mail.DeleteMessage(f.ctx, draft.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := mail.PutMessage(f.ctx, sent); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.settle()
	f.want(map[string]string{ask: "attention", sent.ID: "queued"})
	if got := f.claim(f.run("run_2")); len(got.Reviews) != 1 || got.Reviews[0].MessageID != sent.ID || !got.Reviews[0].FromMe {
		t.Fatalf("claim = %+v", got)
	}
}

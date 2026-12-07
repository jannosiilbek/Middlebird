package attention

import (
	"slices"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// The agent creates an attention on the exact messages that carry it; a
// repeated create makes nothing new. It closes one only with a note, a
// message from others sent after the reply it was closed with opens it
// again (one sent before the user moved it does not), and the user moves
// them as they like.
func TestAttentions(t *testing.T) {
	f := newFx(t)
	f.sql(`INSERT INTO persons (id, name, tier) VALUES ('p_ann', 'Ann Example', 'contact')`)
	f.sql(`INSERT INTO person_links (handle_id, person_id, status, method, confidence) VALUES ('telegram:ann', 'p_ann', 'confirmed', 'manual', 1)`)
	f.pass()
	ask := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you sign the lease by Friday?")
	f.pass()
	f.settle()
	run := f.run("run_1")
	f.claim(run)
	in := CreateAttentionInput{Kind: KindReply, Title: " Ann: sign the lease ", Summary: "The flat on Pikk", Due: "2026-11-06", Urgency: ptr(2),
		MessageIDs: []string{ask}}
	out := f.create(run, in)
	a := out.Attention
	if !out.Created || a.Title != "Ann: sign the lease" || a.Status != StatusOpen || a.CreatedBy != ByAgent || a.RunID != "run_1" || a.Due != "2026-11-06" ||
		a.Overdue || !a.Urgent || a.Person == nil || a.Person.ID != "p_ann" || a.Person.Name != "Ann Example" || len(a.Conversations) != 1 ||
		a.Conversations[0].ID != "telegram:ann" || len(a.Messages) != 1 || a.Messages[0].Message == nil || a.Messages[0].Message.Text != "Can you sign the lease by Friday?" ||
		a.LastMessageAt != t0.Format(time.RFC3339) {
		t.Fatalf("created = %+v", out)
	}
	if again := f.create(run, in); again.Created || again.Attention.ID != a.ID {
		t.Fatalf("created again = %+v", again)
	}
	f.want(map[string]string{ask: "attention"})
	for _, bad := range []CreateAttentionInput{
		{Kind: KindReply, Title: "Ann", MessageIDs: []string{"telegram:ann/nope"}},
		{Kind: KindReply, Title: " ", MessageIDs: []string{ask}},
		{Kind: KindReply, Title: "Ann", Due: "Friday", MessageIDs: []string{ask}},
		{Kind: KindReply, Title: "Ann"},
	} {
		if _, _, err := f.c.createAttention(run, bad); err == nil || api.KindOf(err) == api.KindInternal {
			t.Errorf("%+v: %v", bad, err)
		}
	}

	ref := AttentionRef{AttentionID: a.ID}
	reply := f.chat("telegram:ann", messaging.Direct, "2", clock.Now(), me, "Signed")
	// Ann writes again right after the reply, before the agent closes the
	// attention with it.
	f.clk.Advance(10 * time.Second)
	more := f.chat("telegram:ann", messaging.Direct, "3", clock.Now(), "telegram:ann", "One more page to sign")
	f.clk.Advance(50 * time.Second)
	if _, _, err := f.c.updateAttention(run, UpdateAttentionInput{AttentionRef: ref, Status: StatusDone}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("the agent closed without a note: %v", err)
	}
	for _, st := range []string{StatusDismissed, StatusOpen} {
		if _, _, err := f.c.updateAttention(run, UpdateAttentionInput{AttentionRef: ref, Status: st}); api.KindOf(err) != api.KindInvalid {
			t.Fatalf("the agent set %s: %v", st, err)
		}
	}
	done := f.update(run, UpdateAttentionInput{AttentionRef: ref, Status: StatusDone, Note: "Casey signed it", AddMessageIDs: []string{reply}})
	if done.Status != StatusDone || done.DoneReason != DoneAgent || done.Note != "Casey signed it" || len(done.Messages) != 2 || !done.Messages[1].FromMe ||
		done.Person == nil || done.Person.HandleID != "telegram:ann" {
		t.Fatalf("done = %+v", done)
	}
	if out := f.list(ListAttentionsInput{}); len(out.Attentions) != 0 || out.Counts.Open != 0 {
		t.Fatalf("open after done = %+v", out)
	}
	if out := f.list(ListAttentionsInput{Statuses: []string{StatusDone}}); len(out.Attentions) != 1 || out.Attentions[0].Messages[0].Message != nil {
		t.Fatalf("done list = %+v", out)
	}

	f.clk.Advance(time.Minute)
	open := f.update(run, UpdateAttentionInput{AttentionRef: ref, AddMessageIDs: []string{more}, Summary: ptr("One more page")})
	if open.Status != StatusOpen || open.DoneReason != "" || open.Note != "" || open.Summary != "One more page" ||
		open.LastMessageAt != connectorTime(clock.Now().Add(-110*time.Second)) {
		t.Fatalf("reopened = %+v", open)
	}

	for _, bad := range []UpdateAttentionInput{
		{AttentionRef: ref},
		{AttentionRef: ref, Status: StatusSnoozed},
		{AttentionRef: ref, Status: StatusSnoozed, Until: "2020-01-01"},
		{AttentionRef: ref, Until: "2026-12-01"},
		{AttentionRef: ref, TaskID: "t_1"},
		{AttentionRef: ref, Note: "why"},
		{AttentionRef: ref, Title: ptr("")},
		{AttentionRef: AttentionRef{AttentionID: "at_nope"}, Status: StatusOpen},
	} {
		if _, _, err := f.c.updateAttention(f.ctx, bad); err == nil || api.KindOf(err) == api.KindInternal {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	f.clk.Advance(2 * time.Minute)
	tasked := f.update(f.ctx, UpdateAttentionInput{AttentionRef: ref, Status: StatusDone, TaskID: "t_1"})
	if tasked.DoneReason != DoneTasked || tasked.TaskID != "t_1" {
		t.Fatalf("tasked = %+v", tasked)
	}
	byUser := f.update(f.ctx, UpdateAttentionInput{AttentionRef: ref, Status: StatusDone})
	if byUser.DoneReason != DoneUser || byUser.TaskID != "" {
		t.Fatalf("done by the user = %+v", byUser)
	}
	snoozed := f.update(f.ctx, UpdateAttentionInput{AttentionRef: ref, Status: StatusSnoozed, Until: "2026-11-03"})
	until := connector.RFC3339(time.Date(2026, 11, 3, 7, 0, 0, 0, connector.UserZone())) // a date snoozes until 07:00 the user's time
	if snoozed.SnoozedUntil != until {
		t.Fatalf("snoozed until %s, want %s", snoozed.SnoozedUntil, until)
	}
	// Ann wrote again just before the user snoozed it; the agent links it
	// later.
	early := f.chat("telegram:ann", messaging.Direct, "4", clock.Now().Add(-30*time.Second), "telegram:ann", "No rush, next week is fine")
	f.clk.Advance(time.Minute)
	if kept := f.update(run, UpdateAttentionInput{AttentionRef: ref, AddMessageIDs: []string{early}}); kept.Status != StatusSnoozed || kept.SnoozedUntil != until ||
		kept.LastMessageAt != connectorTime(clock.Now().Add(-90*time.Second)) {
		t.Fatalf("after an earlier follow-up = %+v", kept)
	}

	f.clk.AdvanceTo(time.Date(2026, 11, 7, 0, 0, 1, 0, connector.UserZone())) // the due date ended in the user's zone
	f.pass()
	got, _, err := f.c.getAttention(f.ctx, ref)
	if err != nil || !got.Attention.Overdue || got.Attention.Status != StatusOpen || len(got.Attention.Messages) != 4 || got.Attention.Messages[3].Message == nil {
		t.Fatalf("after the due date = %+v, %v", got, err)
	}
	if _, _, err := f.c.getAttention(f.ctx, AttentionRef{AttentionID: "at_nope"}); api.KindOf(err) != api.KindNotFound {
		t.Fatalf("get of a missing attention: %v", err)
	}
}

// The agent's close keeps, per conversation, the newest message the agent
// knew of then (its horizon): a message it was deciding about, linked after
// the close, keeps the attention closed; one sent after it opens it again,
// though sent before the close.
func TestAgentClose(t *testing.T) {
	f := newFx(t)
	f.pass()
	ask := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you pick up the kids at 5?")
	f.pass()
	f.settle()
	first := f.run("run_1")
	f.claim(first)
	a := f.create(first, CreateAttentionInput{Kind: KindReply, Title: "Ann: pick up the kids", MessageIDs: []string{ask}}).Attention
	f.clk.Advance(10 * time.Minute)
	never := f.chat("telegram:ann", messaging.Direct, "2", clock.Now(), "telegram:ann", "Never mind, my mom will do it")
	f.pass()
	f.settle()
	run := f.run("run_2")
	if got := f.claim(run); len(got.Reviews) != 1 || got.Reviews[0].MessageID != never {
		t.Fatalf("claimed = %+v", got)
	}
	f.clk.Advance(time.Minute)
	later := f.chat("telegram:ann", messaging.Direct, "3", clock.Now(), "telegram:ann", "Actually, can you take them tomorrow?")
	ref := AttentionRef{AttentionID: a.ID}
	if done := f.update(run, UpdateAttentionInput{AttentionRef: ref, Status: StatusDone, Note: "Ann's mom picks them up"}); done.Status != StatusDone {
		t.Fatalf("done = %+v", done)
	}
	if kept := f.update(run, UpdateAttentionInput{AttentionRef: ref, AddMessageIDs: []string{never}}); kept.Status != StatusDone || kept.Note != "Ann's mom picks them up" {
		t.Fatalf("linking the message the close was about reopened it: %+v", kept)
	}
	if open := f.update(run, UpdateAttentionInput{AttentionRef: ref, AddMessageIDs: []string{later}}); open.Status != StatusOpen {
		t.Fatalf("a message sent after what the agent knew of kept it closed: %+v", open)
	}
}

// A message the agent's close was about stays known to it when the agent
// linked it to another attention first (one message, two asks).
func TestAgentCloseLinkedElsewhere(t *testing.T) {
	f := newFx(t)
	f.pass()
	ask := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you pick up the kids at 5?")
	f.pass()
	f.settle()
	first := f.run("run_1")
	f.claim(first)
	a := f.create(first, CreateAttentionInput{Kind: KindReply, Title: "Ann: pick up the kids", MessageIDs: []string{ask}}).Attention
	f.clk.Advance(10 * time.Minute)
	f.chat("telegram:ann", messaging.Direct, "2", clock.Now(), "telegram:ann", "Change of plans")
	f.clk.Advance(30 * time.Second)
	never := f.chat("telegram:ann", messaging.Direct, "3", clock.Now(), "telegram:ann", "My mom picks them up. Can you get milk on the way home?")
	f.pass()
	f.settle()
	run := f.run("run_2")
	if got := f.claim(run); len(got.Reviews) != 2 || got.Reviews[1].MessageID != never {
		t.Fatalf("claimed = %+v", got)
	}
	f.create(run, CreateAttentionInput{Kind: KindAct, Title: "Ann: get milk", MessageIDs: []string{never}})
	ref := AttentionRef{AttentionID: a.ID}
	f.update(run, UpdateAttentionInput{AttentionRef: ref, Status: StatusDone, Note: "Ann's mom picks them up"})
	if kept := f.update(run, UpdateAttentionInput{AttentionRef: ref, AddMessageIDs: []string{never}}); kept.Status != StatusDone {
		t.Fatalf("linking the message the close was about reopened it: %+v", kept)
	}
}

// A message from others in another conversation, which the agent had not
// seen when it closed the attention, opens it again, though older than
// the newest message of the batch it closed it from.
func TestAgentCloseUnseenElsewhere(t *testing.T) {
	f := newFx(t)
	f.pass()
	ask := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you send me the contract by Friday?")
	f.pass()
	f.settle()
	first := f.run("run_1")
	f.claim(first)
	a := f.create(first, CreateAttentionInput{Kind: KindReply, Title: "Ann: send the contract", MessageIDs: []string{ask}}).Attention
	f.clk.Advance(time.Hour)
	reply := f.chat("telegram:ann", messaging.Direct, "2", clock.Now(), me, "Sent it to your email")
	f.clk.Advance(20 * time.Second)
	missing := f.mail("contract", clock.Now(), "ann@example.com", "Re: contract: page 3 is missing, can you resend?", "INBOX")
	f.clk.Advance(20 * time.Second)
	thanks := f.chat("telegram:ann", messaging.Direct, "3", clock.Now(), "telegram:ann", "Thanks!")
	f.pass()
	f.settle()
	run := f.run("run_2")
	if got := f.claim(run); got.ConversationID != "telegram:ann" || len(got.Reviews) != 2 {
		t.Fatalf("claimed = %+v", got)
	}
	ref := AttentionRef{AttentionID: a.ID}
	f.update(run, UpdateAttentionInput{AttentionRef: ref, Status: StatusDone, Note: "Casey sent the contract", AddMessageIDs: []string{reply}})
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{thanks}, Action: ActNoAttention, Reason: "Ann says thanks."})
	if got := f.claim(run); len(got.Reviews) != 1 || got.Reviews[0].MessageID != missing {
		t.Fatalf("claimed = %+v", got)
	}
	if open := f.update(run, UpdateAttentionInput{AttentionRef: ref, AddMessageIDs: []string{missing}}); open.Status != StatusOpen {
		t.Fatalf("an email the agent had not seen when it closed the attention kept it closed: %+v", open)
	}
}

// earlierBatch sets up attention p of Ann's ask on telegram, then her
// email and her telegram "never mind": run_2 claimed the email and
// decided it needs nothing, and "never mind" waits for its next claim.
func earlierBatch(t *testing.T) (f *fx, p AttentionRef, mail, never string) {
	t.Helper()
	f = newFx(t)
	f.pass()
	ask := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you pick up the kids at 5?")
	f.pass()
	f.settle()
	first := f.run("run_1")
	f.claim(first)
	a := f.create(first, CreateAttentionInput{Kind: KindReply, Title: "Ann: pick up the kids", MessageIDs: []string{ask}}).Attention
	f.clk.Advance(time.Hour)
	mail = f.mail("seat", clock.Now(), "ann@example.com", "Re: kids: can you bring the car seat too?", "INBOX")
	f.pass()
	f.clk.Advance(time.Minute)
	never = f.chat("telegram:ann", messaging.Direct, "2", clock.Now(), "telegram:ann", "Never mind, my mom will do it")
	f.pass()
	f.settle()
	run := f.run("run_2")
	if got := f.claim(run); len(got.Reviews) != 1 || got.Reviews[0].MessageID != mail {
		t.Fatalf("first claim = %+v", got)
	}
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{mail}, Action: ActNoAttention, Reason: "A note on the plan."})
	return f, AttentionRef{AttentionID: a.ID}, mail, never
}

// claimNever has run_2 claim Ann's "never mind".
func claimNever(t *testing.T, f *fx, never string) {
	t.Helper()
	run := f.run("run_2")
	if got := f.claim(run); len(got.Reviews) != 1 || got.Reviews[0].MessageID != never {
		t.Fatalf("second claim = %+v", got)
	}
}

// Only the batch the agent closed an attention from counts: a message its
// run decided in an earlier batch, of another conversation, was not in
// that case, and opens the attention again. Claims of one run are told
// apart though the clock has not moved.
func TestAgentCloseEarlierBatch(t *testing.T) {
	f, p, mail, never := earlierBatch(t)
	claimNever(t, f, never)
	f.update(f.run("run_2"), UpdateAttentionInput{AttentionRef: p, Status: StatusDone, Note: "Ann's mom picks them up"})
	if open := f.update(f.run("run_3"), UpdateAttentionInput{AttentionRef: p, AddMessageIDs: []string{mail}}); open.Status != StatusOpen {
		t.Fatalf("an email of an earlier batch kept it closed: %+v", open)
	}
}

// A message of the batch that someone else links while the agent decides
// it stays in the agent's batch: the close knows it, and not the run's
// earlier batch.
func TestAgentCloseClientLink(t *testing.T) {
	for _, then := range []string{"never", "mail"} {
		t.Run(then, func(t *testing.T) {
			f, p, mail, never := earlierBatch(t)
			claimNever(t, f, never)
			f.create(f.ctx, CreateAttentionInput{Kind: KindInfo, Title: "Ann's mom picks up the kids", MessageIDs: []string{never}})
			f.update(f.run("run_2"), UpdateAttentionInput{AttentionRef: p, Status: StatusDone, Note: "Ann's mom picks them up"})
			switch then {
			case "never":
				if kept := f.update(f.run("run_2"), UpdateAttentionInput{AttentionRef: p, AddMessageIDs: []string{never}}); kept.Status != StatusDone {
					t.Fatalf("linking the message the close was about reopened it: %+v", kept)
				}
			case "mail":
				if open := f.update(f.run("run_3"), UpdateAttentionInput{AttentionRef: p, AddMessageIDs: []string{mail}}); open.Status != StatusOpen {
					t.Fatalf("an email of the run's earlier batch kept it closed: %+v", open)
				}
			}
		})
	}
}

// A run's claims stay in order when the clock steps back between them.
func TestAgentCloseClockStepBack(t *testing.T) {
	f, p, _, never := earlierBatch(t)
	clock.Use(clock.NewManual(clock.Now().Add(-2 * time.Minute)))
	claimNever(t, f, never)
	f.update(f.run("run_2"), UpdateAttentionInput{AttentionRef: p, Status: StatusDone, Note: "Ann's mom picks them up"})
	if kept := f.update(f.run("run_2"), UpdateAttentionInput{AttentionRef: p, AddMessageIDs: []string{never}}); kept.Status != StatusDone {
		t.Fatalf("linking the message the close was about reopened it: %+v", kept)
	}
}

// Another close by the agent while the attention stays closed adds to what
// the first knew of.
func TestAgentCloseTwice(t *testing.T) {
	f, p, _, never := earlierBatch(t)
	claimNever(t, f, never)
	run := f.run("run_2")
	f.update(run, UpdateAttentionInput{AttentionRef: p, Status: StatusDone, Note: "Ann's mom picks them up"})
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{never}, Action: ActNoAttention, Reason: "Settled."})
	f.clk.Advance(time.Minute)
	f.chat("whatsapp:ann", messaging.Direct, "1", clock.Now(), "whatsapp:ann", "All good then")
	f.pass()
	f.settle()
	third := f.run("run_3")
	if got := f.claim(third); got.ConversationID != "whatsapp:ann" {
		t.Fatalf("claimed = %+v", got)
	}
	f.update(third, UpdateAttentionInput{AttentionRef: p, Status: StatusDone, Note: "Still settled"})
	if kept := f.update(third, UpdateAttentionInput{AttentionRef: p, AddMessageIDs: []string{never}}); kept.Status != StatusDone {
		t.Fatalf("a message the first close knew of reopened it after the second: %+v", kept)
	}
}

// The user's close counts from when it happened, also when the attention
// was closed already: making a task of what the agent closed keeps a
// message sent before that from opening it again.
func TestUserCloseOfAgentClosed(t *testing.T) {
	f, p, _, never := earlierBatch(t)
	claimNever(t, f, never)
	run := f.run("run_2")
	f.update(run, UpdateAttentionInput{AttentionRef: p, Status: StatusDone, Note: "Ann's mom picks them up"})
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{never}, Action: ActNoAttention, Reason: "Settled."})
	f.clk.Advance(5 * time.Minute)
	seat := f.chat("whatsapp:ann", messaging.Direct, "1", clock.Now(), "whatsapp:ann", "Could you still drop the car seat off tonight?")
	f.clk.Advance(5 * time.Minute)
	if tasked := f.update(f.ctx, UpdateAttentionInput{AttentionRef: p, Status: StatusDone, TaskID: "t_seat"}); tasked.DoneReason != DoneTasked {
		t.Fatalf("tasked = %+v", tasked)
	}
	f.clk.Advance(5 * time.Minute)
	if got := f.update(f.run("run_3"), UpdateAttentionInput{AttentionRef: p, AddMessageIDs: []string{seat}}); got.Status != StatusDone || got.TaskID != "t_seat" {
		t.Fatalf("a message sent before the user's close opened it again: %+v", got)
	}
}

// The agent's close knows the batch it was deciding though its reviews
// were queued again meanwhile: the lease ran out while the Mac slept, or
// the user linked a message of it elsewhere and asked for it to be
// reviewed again.
func TestAgentCloseAfterRequeue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		queue func(f *fx, never string)
	}{
		{"lease", func(f *fx, _ string) {
			f.clk.Advance(Lease + time.Minute)
			f.pass()
		}},
		{"review again", func(f *fx, never string) {
			f.create(f.ctx, CreateAttentionInput{Kind: KindInfo, Title: "Ann's mom picks up the kids", MessageIDs: []string{never}})
			f.updateReviews(f.ctx, UpdateReviewsInput{MessageIDs: []string{never}, Action: ActReviewAgain})
		}},
	} {
		for _, then := range []string{"never", "mail"} {
			t.Run(tc.name+"/"+then, func(t *testing.T) {
				f, p, mail, never := earlierBatch(t)
				claimNever(t, f, never)
				tc.queue(f, never)
				if got := f.reviews()[never]; got != ReviewQueued {
					t.Fatalf("never mind = %q, want queued again", got)
				}
				run := f.run("run_2")
				f.update(run, UpdateAttentionInput{AttentionRef: p, Status: StatusDone, Note: "Ann's mom picks them up"})
				switch then {
				case "never":
					if kept := f.update(run, UpdateAttentionInput{AttentionRef: p, AddMessageIDs: []string{never}}); kept.Status != StatusDone {
						t.Fatalf("linking the message the close was about reopened it: %+v", kept)
					}
				case "mail":
					if open := f.update(f.run("run_3"), UpdateAttentionInput{AttentionRef: p, AddMessageIDs: []string{mail}}); open.Status != StatusOpen {
						t.Fatalf("an email of the run's earlier batch kept it closed: %+v", open)
					}
				}
			})
		}
	}
}

// What the agent gives back from its batch (its case had no room for it)
// is not what it decided: its close does not know of it, and linking it
// afterwards opens the attention again.
func TestAgentCloseAfterRelease(t *testing.T) {
	f := newFx(t)
	f.pass()
	ask := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you buy the concert tickets?")
	f.pass()
	f.settle()
	first := f.run("run_1")
	f.claim(first)
	p := AttentionRef{AttentionID: f.create(first, CreateAttentionInput{Kind: KindReply, Title: "Ann: buy the tickets", MessageIDs: []string{ask}}).Attention.ID}
	f.clk.Advance(time.Hour)
	reply := f.chat("telegram:ann", messaging.Direct, "2", clock.Now(), me, "Bought them, 4 tickets")
	f.clk.Advance(20 * time.Minute)
	exchange := f.chat("telegram:ann", messaging.Direct, "3", clock.Now(), "telegram:ann", "They are for the wrong day, can you exchange them?")
	f.pass()
	f.settle()
	run := f.run("run_2")
	if got := f.claim(run); len(got.Reviews) != 2 {
		t.Fatalf("claim = %+v", got)
	}
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{exchange}, Action: ActRelease})
	f.update(run, UpdateAttentionInput{AttentionRef: p, Status: StatusDone, Note: "Casey bought the tickets", AddMessageIDs: []string{reply}})
	if got := f.claim(run); len(got.Reviews) != 1 || got.Reviews[0].MessageID != exchange {
		t.Fatalf("claim again = %+v", got)
	}
	if open := f.update(run, UpdateAttentionInput{AttentionRef: p, AddMessageIDs: []string{exchange}}); open.Status != StatusOpen {
		t.Fatalf("a message the agent gave back before its close kept it closed: %+v", open)
	}
}

// A link decides the reviews of its messages for the run that links them,
// also one that a client holds.
func TestLinkDecidesForRun(t *testing.T) {
	for _, how := range []string{"create", "update"} {
		t.Run(how, func(t *testing.T) {
			f := newFx(t)
			f.pass()
			ask := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you pick up the kids at 5?")
			f.pass()
			f.settle()
			run := f.run("run_1")
			f.claim(run)
			p := AttentionRef{AttentionID: f.create(run, CreateAttentionInput{Kind: KindReply, Title: "Ann: pick up the kids", MessageIDs: []string{ask}}).Attention.ID}
			f.clk.Advance(time.Minute)
			seat := f.chat("telegram:ann", messaging.Direct, "2", clock.Now(), "telegram:ann", "And bring the car seat")
			f.pass()
			f.settle()
			if got := f.claim(f.ctx); len(got.Reviews) != 1 || got.Reviews[0].MessageID != seat || got.Reviews[0].RunID != "" {
				t.Fatalf("client claim = %+v", got)
			}
			run = f.run("run_2")
			switch how {
			case "create":
				f.create(run, CreateAttentionInput{Kind: KindAct, Title: "Ann: bring the car seat", MessageIDs: []string{seat}})
			case "update":
				f.update(run, UpdateAttentionInput{AttentionRef: p, AddMessageIDs: []string{seat}})
			}
			if rs := f.listReviews(ListReviewsInput{ReviewFilters: ReviewFilters{MessageIDs: []string{seat}}}).Reviews; len(rs) != 1 ||
				rs[0].Status != ReviewAttention || rs[0].RunID != "run_2" {
				t.Fatalf("reviews = %+v", rs)
			}
		})
	}
}

// Opening an attention again forgets what the agent's close knew of: its
// next close knows only what it is shown then.
func TestAgentCloseAfterReopen(t *testing.T) {
	f := newFx(t)
	f.pass()
	ask := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you pick up the kids at 5?")
	f.pass()
	f.settle()
	first := f.run("run_1")
	f.claim(first)
	a := f.create(first, CreateAttentionInput{Kind: KindReply, Title: "Ann: pick up the kids", MessageIDs: []string{ask}}).Attention
	f.clk.Advance(10 * time.Minute)
	never := f.chat("telegram:ann", messaging.Direct, "2", clock.Now(), "telegram:ann", "Never mind, my mom will do it")
	f.pass()
	f.settle()
	ref := AttentionRef{AttentionID: a.ID}
	second := f.run("run_2")
	f.claim(second)
	f.update(second, UpdateAttentionInput{AttentionRef: ref, Status: StatusDone, Note: "Ann's mom picks them up"})
	f.updateReviews(second, UpdateReviewsInput{MessageIDs: []string{never}, Action: ActNoAttention, Reason: "Settled."})
	f.update(f.ctx, UpdateAttentionInput{AttentionRef: ref, Status: StatusOpen})
	f.clk.Advance(time.Hour)
	f.chat("whatsapp:ann", messaging.Direct, "1", clock.Now(), "whatsapp:ann", "See you at the party!")
	f.pass()
	f.settle()
	third := f.run("run_3")
	if got := f.claim(third); got.ConversationID != "whatsapp:ann" {
		t.Fatalf("claimed = %+v", got)
	}
	f.update(third, UpdateAttentionInput{AttentionRef: ref, Status: StatusDone, Note: "Ann's mom picks them up"})
	if open := f.update(third, UpdateAttentionInput{AttentionRef: ref, AddMessageIDs: []string{never}}); open.Status != StatusOpen {
		t.Fatalf("a message only the close before the reopening knew of kept it closed: %+v", open)
	}
}

func connectorTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Attentions list by urgency (overdue counts as 2) and then by their
// newest message; kinds, sources, conversations and contacts narrow them,
// and counts sum up what is selected whatever the statuses.
func TestListAttentions(t *testing.T) {
	f := newFx(t)
	f.sql(`INSERT INTO persons (id, name) VALUES ('p_bob', 'Bob')`)
	f.sql(`INSERT INTO person_links (handle_id, person_id, status, method, confidence) VALUES ('telegram:bob', 'p_bob', 'confirmed', 'manual', 1),
		('gmail:bob@example.com', 'p_bob', 'confirmed', 'manual', 1)`)
	ann := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "lunch?")
	bob := f.chat("telegram:bob", messaging.Direct, "1", t0.Add(time.Minute), "telegram:bob", "the report")
	mail := f.mail("t1", t0.Add(2*time.Minute), "bob@example.com", "Invoice", "INBOX")
	mk := func(kind, title string, urgency int, due string, ids ...string) string {
		return f.create(f.ctx, CreateAttentionInput{Kind: kind, Title: title, Urgency: &urgency, Due: due, MessageIDs: ids}).Attention.ID
	}
	lunch := mk(KindReply, "Ann: lunch", 1, "", ann)
	report := mk(KindAct, "Bob: the report", 1, "2026-10-31", bob) // past in every zone at t0
	invoice := mk(KindAct, "Pay Bob's invoice", 3, "", mail)
	ids := func(out ListAttentionsOutput) []string {
		var got []string
		for _, a := range out.Attentions {
			got = append(got, a.ID)
		}
		return got
	}
	if got := ids(f.list(ListAttentionsInput{})); !slices.Equal(got, []string{invoice, report, lunch}) {
		t.Fatalf("order = %v", got)
	}
	for name, tc := range map[string]struct {
		in   ListAttentionsInput
		want []string
	}{
		"kinds":        {ListAttentionsInput{AttentionFilters: AttentionFilters{Kinds: []string{KindReply}}}, []string{lunch}},
		"sources":      {ListAttentionsInput{AttentionFilters: AttentionFilters{Sources: []string{"gmail"}}}, []string{invoice}},
		"conversation": {ListAttentionsInput{AttentionFilters: AttentionFilters{ConversationID: "telegram:bob"}}, []string{report}},
		"contact":      {ListAttentionsInput{AttentionFilters: AttentionFilters{Contact: "p_bob"}}, []string{invoice, report}},
	} {
		if got := ids(f.list(tc.in)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	out := f.list(ListAttentionsInput{AttentionFilters: AttentionFilters{Contact: "p_bob"}})
	if out.Counts != (CountsInfo{Open: 2, Urgent: 2, Overdue: 1}) {
		t.Fatalf("counts = %+v", out.Counts)
	}
	first := f.list(ListAttentionsInput{Limit: 2})
	second := f.list(ListAttentionsInput{Limit: 2, Page: pageOf(first.NextCursor)})
	if len(first.Attentions) != 2 || first.NextCursor == "" || !slices.Equal(ids(second), []string{lunch}) || second.NextCursor != "" {
		t.Fatalf("pages = %v %q, %v %q", ids(first), first.NextCursor, ids(second), second.NextCursor)
	}
	if _, _, err := f.c.listAttentions(f.ctx, ListAttentionsInput{Page: pageOf("nonsense")}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("a bad cursor: %v", err)
	}
}

// A claim takes the oldest queued conversation's reviews, judged again
// first; only its holder records the outcome. Sent back to the agent, a
// message passes the filter and goes first; a release queues claims again.
func TestReviewQueue(t *testing.T) {
	f := newFx(t)
	f.pass()
	ann := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Hi")
	bob := f.chat("telegram:bob", messaging.Direct, "1", t0, "telegram:bob", "Hello")
	f.pass()
	f.clk.Advance(time.Second)
	carl := f.chat("telegram:carl", messaging.Direct, "1", clock.Now(), "telegram:carl", "Hey")
	f.pass()
	f.settle()
	mute := f.createFilter(CreateFilterInput{Title: "Mute Ann and Bob", Action: ActionSkip,
		Conditions: []ConditionInfo{{Field: "sender", Op: OpIs, Values: []string{"telegram:ann", "telegram:bob"}}}})

	run := f.run("run_1")
	got := f.claim(run)
	if got.ConversationID != "telegram:carl" || len(got.Reviews) != 1 || got.Reviews[0].MessageID != carl || got.Reviews[0].Status != ReviewReviewing ||
		got.Reviews[0].RunID != "run_1" || got.Decided != 2 || got.LeaseUntil != connectorTime(clock.Now().Add(Lease)) {
		t.Fatalf("claim = %+v", got)
	}
	f.want(map[string]string{ann: "skipped: Mute Ann and Bob", bob: "skipped: Mute Ann and Bob", carl: "reviewing"})
	if empty := f.claim(f.run("run_2")); len(empty.Reviews) != 0 || empty.ConversationID != "" {
		t.Fatalf("empty claim = %+v", empty)
	}

	f.updateReviews(f.run("run_2"), UpdateReviewsInput{MessageIDs: []string{carl}, Action: ActNoAttention, Reason: "not mine to decide"})
	f.want(map[string]string{ann: "skipped: Mute Ann and Bob", bob: "skipped: Mute Ann and Bob", carl: "reviewing"})
	if _, _, err := f.c.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{carl}, Action: ActNoAttention}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("no_attention without a reason: %v", err)
	}
	if _, _, err := f.c.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{carl}, Action: ActRelease, Reason: "x"}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("release with a reason: %v", err)
	}
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{carl}, Action: ActRelease})
	f.want(map[string]string{ann: "skipped: Mute Ann and Bob", bob: "skipped: Mute Ann and Bob", carl: "queued"})

	again := f.updateReviews(f.ctx, UpdateReviewsInput{MessageIDs: []string{bob}, Action: ActReviewAgain})
	if len(again) != 1 || again[0].Status != ReviewQueued || !again[0].Forced || again[0].Reason != "" || again[0].FilterID != "" {
		t.Fatalf("review again = %+v", again)
	}
	got = f.claim(run)
	if got.ConversationID != "telegram:bob" || len(got.Reviews) != 1 || got.Decided != 0 {
		t.Fatalf("claim after review again = %+v", got)
	}
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{bob}, Action: ActFailed, Reason: "the model refused"})
	got = f.claim(run)
	if got.ConversationID != "telegram:carl" {
		t.Fatalf("claim = %+v", got)
	}
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{carl}, Action: ActNoAttention, Reason: "a greeting"})
	f.want(map[string]string{ann: "skipped: Mute Ann and Bob", bob: "failed: the model refused", carl: "no_attention: a greeting"})

	// review_again also takes a message the intake never admitted.
	old := f.chat("telegram:dora", messaging.Direct, "1", t0.Add(-30*day), "telegram:dora", "from long ago")
	f.updateReviews(f.ctx, UpdateReviewsInput{MessageIDs: []string{old}, Action: ActReviewAgain})
	if st := f.reviews()[old]; st != ReviewQueued {
		t.Fatalf("review again of an old message: %q", st)
	}
	if _, _, err := f.c.updateReviews(f.ctx, UpdateReviewsInput{MessageIDs: []string{"telegram:dora/nope"}, Action: ActReviewAgain}); api.KindOf(err) != api.KindNotFound {
		t.Fatalf("review again of a missing message: %v", err)
	}
	// A draft has not gone out: nobody reviews it, and it carries no
	// attention.
	th := email.ThreadID("gmail:work", "t1")
	draft := email.Message{ID: email.MessageID(th, "d1"), ThreadID: th, AccountID: "gmail:work", NativeID: "d1",
		From: email.Address{Email: "me@work.example"}, Subject: "Re: Lunch", Date: clock.Now(), Body: "Sure", Labels: []string{email.LabelDraft}}
	if _, err := email.On(f.ix).PutMessage(f.ctx, draft); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.c.updateReviews(f.ctx, UpdateReviewsInput{MessageIDs: []string{draft.ID}, Action: ActReviewAgain}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("review again of a draft: %v", err)
	}
	if _, _, err := f.c.createAttention(f.ctx, CreateAttentionInput{Kind: KindReply, Title: "Lunch", MessageIDs: []string{draft.ID}}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("an attention on a draft: %v", err)
	}

	// What the agent decides is its own, also on what a review rule sent
	// it; a linked message sent to it again stays linked.
	f.clk.Advance(time.Minute)
	eve := f.chat("telegram:eve", messaging.Direct, "1", clock.Now(), "telegram:eve", "Lunch?")
	always := f.createFilter(CreateFilterInput{Title: "Always review Eve", Action: ActionReview, Conditions: []ConditionInfo{when("sender", OpIs, "telegram:eve")}})
	f.pass()
	f.settle()
	if got := f.claim(run); got.ConversationID != "telegram:dora" {
		t.Fatalf("claim = %+v", got)
	}
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{old}, Action: ActNoAttention, Reason: "old news"})
	if got := f.claim(run); got.ConversationID != "telegram:eve" {
		t.Fatalf("claim = %+v", got)
	}
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{eve}, Action: ActNoAttention, Reason: "small talk"})
	if r := f.listReviews(ListReviewsInput{ReviewFilters: ReviewFilters{MessageIDs: []string{eve}}}).Reviews[0]; r.Status != ReviewNoAttention || r.FilterID != "" {
		t.Fatalf("decided by the agent after %s: %+v", always.ID, r)
	}
	lunch := f.create(f.ctx, CreateAttentionInput{Kind: KindReply, Title: "Eve: lunch", MessageIDs: []string{eve}}).Attention
	f.updateReviews(f.ctx, UpdateReviewsInput{MessageIDs: []string{eve}, Action: ActReviewAgain})
	f.claim(run)
	f.updateReviews(run, UpdateReviewsInput{MessageIDs: []string{eve}, Action: ActNoAttention, Reason: "already there"})
	if r := f.listReviews(ListReviewsInput{ReviewFilters: ReviewFilters{MessageIDs: []string{eve}}}).Reviews[0]; r.Status != ReviewAttention || r.Reason != "" ||
		!slices.Equal(r.AttentionIDs, []string{lunch.ID}) {
		t.Fatalf("linked, reviewed again: %+v", r)
	}

	lr, _, err := f.c.listReviews(f.ctx, ListReviewsInput{ReviewFilters: ReviewFilters{FilterID: mute.ID}})
	if err != nil || len(lr.Reviews) != 1 || lr.Reviews[0].MessageID != ann || lr.Reviews[0].Message == nil || lr.Counts[ReviewSkipped] != 1 {
		t.Fatalf("reviews of the rule = %+v, %v", lr, err)
	}
	all, _, _ := f.c.listReviews(f.ctx, ListReviewsInput{Limit: 3})
	rest, _, _ := f.c.listReviews(f.ctx, ListReviewsInput{Limit: 3, Page: pageOf(all.NextCursor)})
	if len(all.Reviews) != 3 || len(rest.Reviews) != 2 || rest.NextCursor != "" || all.Reviews[2].MessageID == rest.Reviews[0].MessageID {
		t.Fatalf("pages = %+v / %+v", all, rest)
	}
}

// An email's review shows the email as the inbox does: its body, with its
// subject and labels apart; once deleted for good, as a deleted message of
// its sender.
func TestEmailMessages(t *testing.T) {
	f := newFx(t)
	f.pass()
	bill := f.mail("t1", t0, "billing@utility.example", "Invoice", "INBOX", "UNREAD")
	f.pass()
	lr, _, err := f.c.listReviews(f.ctx, ListReviewsInput{ReviewFilters: ReviewFilters{MessageIDs: []string{bill}}})
	if err != nil || len(lr.Reviews) != 1 {
		t.Fatalf("reviews = %+v, %v", lr, err)
	}
	if m := lr.Reviews[0].Message; m == nil || m.Text != "body of Invoice" || m.Email == nil || m.Email.Subject != "Invoice" || !slices.Contains(m.Email.Labels, "UNREAD") {
		t.Fatalf("message = %+v", m)
	}
	if v := lr.Reviews[0].Conversation; v == nil || v.ID != lr.Reviews[0].ConversationID || v.Type != "email" {
		t.Fatalf("conversation = %+v", v)
	}
	if _, err := email.On(f.ix).DeleteMessage(f.ctx, bill); err != nil {
		t.Fatal(err)
	}
	lr = f.listReviews(ListReviewsInput{ReviewFilters: ReviewFilters{MessageIDs: []string{bill}}})
	if m := lr.Reviews[0].Message; m == nil || !m.Deleted || m.Text != "" || m.SenderID != "gmail:billing@utility.example" {
		t.Fatalf("deleted message = %+v", m)
	}
}

// A caller sees attentions, reviews and previews only on the networks it
// may read: an attention with no message there is not found, and of one
// it sees only those messages.
func TestReadableNetworks(t *testing.T) {
	f := newFx(t)
	f.pass()
	tg := f.chat("telegram:ann", messaging.Direct, "1", t0, "telegram:ann", "Can you sign the lease?")
	wa := f.chat("whatsapp:peeter", messaging.Direct, "1", t0, "whatsapp:peeter", "Your test results are in")
	f.pass()
	f.settle()
	both := f.create(f.ctx, CreateAttentionInput{Kind: KindReply, Title: "Ann and Peeter", MessageIDs: []string{tg, wa}}).Attention
	hidden := f.create(f.ctx, CreateAttentionInput{Kind: KindInfo, Title: "Peeter: test results", MessageIDs: []string{wa}}).Attention
	f.updateReviews(f.ctx, UpdateReviewsInput{MessageIDs: []string{tg, wa}, Action: ActReviewAgain})

	ctx := api.WithCaller(f.ctx, api.Caller{Name: "client", Scopes: []string{ScopeRead, ScopeWrite, "telegram:read"}})
	list, _, err := f.c.listAttentions(ctx, ListAttentionsInput{})
	if err != nil || len(list.Attentions) != 1 || list.Attentions[0].ID != both.ID || len(list.Attentions[0].Messages) != 1 ||
		list.Attentions[0].Messages[0].ID != tg || list.Attentions[0].Person == nil || list.Attentions[0].Person.HandleID != "telegram:ann" ||
		list.Counts.Open != 1 || list.Counts.Waiting != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if _, _, err := f.c.listAttentions(ctx, ListAttentionsInput{AttentionFilters: AttentionFilters{Sources: []string{"whatsapp"}}}); api.KindOf(err) != api.KindDenied {
		t.Fatalf("listed by a source the caller may not read: %v", err)
	}
	if _, _, err := f.c.getAttention(ctx, AttentionRef{AttentionID: hidden.ID}); api.KindOf(err) != api.KindNotFound {
		t.Fatalf("get of a hidden attention: %v", err)
	}
	if _, _, err := f.c.updateAttention(ctx, UpdateAttentionInput{AttentionRef: AttentionRef{AttentionID: hidden.ID}, Status: StatusDismissed}); api.KindOf(err) != api.KindNotFound {
		t.Fatalf("update of a hidden attention: %v", err)
	}
	if _, _, err := f.c.createAttention(ctx, CreateAttentionInput{Kind: KindInfo, Title: "Peeter", MessageIDs: []string{wa}}); api.KindOf(err) != api.KindNotFound {
		t.Fatalf("create on a message the caller may not read: %v", err)
	}
	reviews, _, err := f.c.listReviews(ctx, ListReviewsInput{})
	if err != nil || len(reviews.Reviews) != 1 || reviews.Reviews[0].MessageID != tg || reviews.Counts[ReviewQueued] != 1 || len(reviews.Counts) != 1 {
		t.Fatalf("reviews = %+v, %v", reviews, err)
	}
	if claimed, _, err := f.c.claimReviews(ctx, ClaimReviewsInput{}); err != nil || claimed.ConversationID != "telegram:ann" {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if claimed, _, err := f.c.claimReviews(ctx, ClaimReviewsInput{}); err != nil || len(claimed.Reviews) != 0 {
		t.Fatalf("second claim = %+v, %v", claimed, err)
	}
	filters, _, err := f.c.listFilters(ctx, ListFiltersInput{})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range filters.Filters {
		for _, s := range x.Preview.Samples {
			if messaging.NetworkOf(s.ConversationID) != "telegram" {
				t.Fatalf("preview of %s shows %+v", x.Title, s)
			}
		}
		if x.Preview.Messages != 1 {
			t.Fatalf("preview of %s tried %d messages", x.Title, x.Preview.Messages)
		}
	}

	// A caller that may read no network sees no attention, and finds no
	// one by name: not even who shares a name.
	f.sql(`INSERT INTO persons (id, name) VALUES ('p_ann', 'Ann Example'), ('p_peeter', 'Ann Peeter')`)
	f.sql(`INSERT INTO person_links (handle_id, person_id, status, method, confidence) VALUES ('telegram:ann', 'p_ann', 'confirmed', 'manual', 1),
		('whatsapp:peeter', 'p_peeter', 'confirmed', 'manual', 1)`)
	if _, _, err := f.c.listAttentions(f.ctx, ListAttentionsInput{AttentionFilters: AttentionFilters{Contact: "Ann"}}); api.KindOf(err) != api.KindInvalid {
		t.Fatalf("an ambiguous contact: %v", err)
	}
	blind := api.WithCaller(f.ctx, api.Caller{Name: "client", Scopes: []string{ScopeRead, ScopeWrite}})
	if list, _, err := f.c.listAttentions(blind, ListAttentionsInput{AttentionFilters: AttentionFilters{Contact: "Ann"}}); err != nil || len(list.Attentions) != 0 {
		t.Fatalf("by contact, reading no network = %+v, %v", list, err)
	}
}

package attention

import (
	"context"
	"log/slog"
	"maps"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// t0 is when the tests' clock starts.
var t0 = time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)

// me is the user's handle in the tests' chats.
const me = "telegram:me"

// fx is the attention connector over a shared index of its own, with the
// clock stopped at t0 and no background loop: tests pass the intake
// themselves.
type fx struct {
	t   *testing.T
	ctx context.Context
	clk *clock.Manual
	dir string
	ix  *messaging.Store
	c   *Connector
}

func newFx(t *testing.T) *fx {
	t.Helper()
	messaging.RegisterNetwork("gmail", email.Rules)
	f := &fx{t: t, ctx: t.Context(), clk: clock.NewManual(t0), dir: t.TempDir()}
	clock.Use(f.clk)
	t.Cleanup(func() { clock.Use(clock.System{}) })
	ix, err := messaging.Open(f.ctx, messaging.IndexPath(f.dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ix.Close() })
	f.ix = ix
	f.sql(`INSERT INTO persons (id, name, is_me) VALUES ('p_me', 'Casey Example', 1)`)
	if err := email.On(ix).PutAccount(f.ctx, email.Account{ID: "gmail:work", Network: "gmail", Alias: "work", Address: "casey@work.example"}); err != nil {
		t.Fatal(err)
	}
	f.start()
	t.Cleanup(func() { _ = f.k().store.Close() })
	return f
}

// start opens the connector's store and core as Start does, without the
// loop.
func (f *fx) start() {
	f.t.Helper()
	s, err := OpenFor(f.ctx, connector.DataDir(f.dir, ID))
	if err != nil {
		f.t.Fatal(err)
	}
	k := &core{store: s, ix: f.ix, mails: email.On(f.ix)}
	k.in = &intake{store: s, ix: f.ix, mails: k.mails, log: slog.New(slog.DiscardHandler)}
	f.c = &Connector{core: k}
}

// restart stops the connector and starts it again, queuing every claim
// again as the intake's start does.
func (f *fx) restart() {
	f.t.Helper()
	if err := f.k().store.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.start()
	if err := f.k().store.expire(f.ctx, clock.Now()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) k() *core { return f.c.core }

// sql runs a statement on the shared index.
func (f *fx) sql(q string) {
	f.t.Helper()
	if err := f.ix.Batch(f.ctx, func(b *messaging.Batch) error {
		_, err := b.Tx().ExecContext(f.ctx, q)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

// chat puts message id of conversation conv, sent at at by sender (the
// user's for me), in the index and returns its ID.
func (f *fx) chat(conv string, typ messaging.ConversationType, id string, at time.Time, sender, text string) string {
	f.t.Helper()
	m := messaging.Message{ID: messaging.MessageID(conv, id), ConversationID: conv, SenderID: sender, SenderName: sender, FromMe: sender == me,
		Timestamp: at, Kind: messaging.KindText, Text: text}
	if _, err := f.ix.PutMessage(f.ctx, m, typ); err != nil {
		f.t.Fatal(err)
	}
	return m.ID
}

// mail puts the email that starts thread in the mailbox gmail:work, from
// address from with labels (without INBOX the thread is archived), and
// returns its ID.
func (f *fx) mail(thread string, at time.Time, from, subject string, labels ...string) string {
	f.t.Helper()
	th := email.ThreadID("gmail:work", thread)
	m := email.Message{ID: email.MessageID(th, "m1"), ThreadID: th, AccountID: "gmail:work", NativeID: "m1", From: email.Address{Name: from, Email: from},
		Subject: subject, Date: at, Body: "body of " + subject, Labels: labels}
	if _, err := email.On(f.ix).PutMessage(f.ctx, m); err != nil {
		f.t.Fatal(err)
	}
	return m.ID
}

// pass runs one pass of the intake at the clock's time.
func (f *fx) pass() {
	f.t.Helper()
	f.k().in.pass(f.ctx)
	if err := f.k().in.Fault(); err != nil {
		f.t.Fatal(err)
	}
}

// settle passes once the bursts settled, so what was admitted is judged.
func (f *fx) settle() {
	f.t.Helper()
	f.clk.Advance(Settle)
	f.pass()
}

// reviews are the reviews as "status" or "status: reason", by message.
func (f *fx) reviews() map[string]string {
	f.t.Helper()
	rs, _, err := f.k().store.Reviews(f.ctx, ReviewQuery{Limit: 200})
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range rs {
		out[r.MessageID] = r.Status
		if r.Reason != "" {
			out[r.MessageID] += ": " + r.Reason
		}
	}
	return out
}

// want fails unless the reviews are want.
func (f *fx) want(want map[string]string) {
	f.t.Helper()
	if got := f.reviews(); !maps.Equal(got, want) {
		f.t.Fatalf("reviews\n%v\nwant\n%v", got, want)
	}
}

// run is the context of agent run id's calls.
func (f *fx) run(id string) context.Context { return api.WithRun(f.ctx, id) }

func (f *fx) claim(ctx context.Context) ClaimReviewsOutput {
	f.t.Helper()
	out, _, err := f.c.claimReviews(ctx, ClaimReviewsInput{})
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fx) updateReviews(ctx context.Context, in UpdateReviewsInput) []ReviewInfo {
	f.t.Helper()
	out, _, err := f.c.updateReviews(ctx, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return out.Reviews
}

func (f *fx) create(ctx context.Context, in CreateAttentionInput) CreateAttentionOutput {
	f.t.Helper()
	out, _, err := f.c.createAttention(ctx, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fx) update(ctx context.Context, in UpdateAttentionInput) AttentionInfo {
	f.t.Helper()
	out, _, err := f.c.updateAttention(ctx, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return out.Attention
}

func (f *fx) list(in ListAttentionsInput) ListAttentionsOutput {
	f.t.Helper()
	out, _, err := f.c.listAttentions(f.ctx, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fx) listReviews(in ListReviewsInput) ListReviewsOutput {
	f.t.Helper()
	out, _, err := f.c.listReviews(f.ctx, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fx) createFilter(in CreateFilterInput) FilterInfo {
	f.t.Helper()
	out, _, err := f.c.createFilter(f.ctx, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return out.Filter
}

func (f *fx) filters() ListFiltersOutput {
	f.t.Helper()
	out, _, err := f.c.listFilters(f.ctx, ListFiltersInput{})
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// when is a condition of one value.
func when(field, op, value string) ConditionInfo {
	return ConditionInfo{Field: field, Op: op, Values: []string{value}}
}

func ptr[T any](v T) *T { return &v }

// pageOf is the page after cursor.
func pageOf(cursor string) connector.Page { return connector.Page{Cursor: cursor} }

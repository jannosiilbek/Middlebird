package outlook

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

type scriptedDelta func(context.Context, string, string, time.Time) (deltaPage, error)

func (f scriptedDelta) Delta(ctx context.Context, folder, link string, since time.Time) (deltaPage, error) {
	return f(ctx, folder, link, since)
}

func TestMailboxDeltaRestartMovesAndReplay(t *testing.T) {
	ctx := t.Context()
	timer := clock.NewManual(time.Now().UTC())
	originalClock := clock.Get()
	clock.Use(timer)
	t.Cleanup(func() { clock.Use(originalClock) })
	path := filepath.Join(t.TempDir(), "index.db")
	a := email.Account{ID: "outlook:fixture", Network: "outlook", Alias: "fixture", Address: "me@example.test"}
	owner := messaging.EmailHandle("outlook", a.Address)
	open := func() *email.Store {
		t.Helper()
		ix, err := messaging.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return email.On(ix)
	}
	s := open()
	defer func() { _ = s.Index().Close() }()
	if err := s.PutAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	old := graphMessage{ID: "/stable+id==", ConversationID: "a/b", From: email.Address{Email: "other@example.test"}, Subject: "baseline", Body: "body", ReceivedAt: time.Now().UTC().Add(-time.Hour)}
	fresh := old
	fresh.ID = "fresh"
	fresh.ReceivedAt = timer.Now().Add(time.Second)
	fresh.Subject = "arrival"
	own := fresh
	own.ID = "own"
	own.From.Email = a.Address
	draft := fresh
	draft.ID = "draft"
	draft.IsDraft = true
	ancient := old
	ancient.ID = "moved-old"
	rows := func() int {
		t.Helper()
		var n int
		if err := s.Index().Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM inbox_arrivals WHERE owner=?", owner).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	phase := 0
	var seenSent bool
	graph := scriptedDelta(func(_ context.Context, folder, link string, since time.Time) (deltaPage, error) {
		if since.IsZero() {
			t.Fatal("missing window")
		}
		if folder == "sentitems" {
			seenSent = true
			if phase == 3 {
				return deltaPage{Messages: []graphMessage{old}, DeltaLink: "sent"}, nil
			}
			return deltaPage{DeltaLink: "sent"}, nil
		}
		switch link {
		case "":
			return deltaPage{Messages: []graphMessage{old}, NextLink: "2"}, nil
		case "2":
			if phase == 0 {
				return deltaPage{}, errors.New("offline")
			}
			return deltaPage{DeltaLink: "live"}, nil
		case "live":
			switch phase {
			case 1:
				return deltaPage{DeltaLink: "live"}, nil
			case 2:
				return deltaPage{Messages: []graphMessage{fresh, own, draft, ancient, fresh}, DeltaLink: "live"}, nil
			case 3:
				return deltaPage{Messages: []graphMessage{{ID: old.ID, Removed: true}}, DeltaLink: "live"}, nil
			case 4:
				return deltaPage{Messages: []graphMessage{{ID: old.ID, Removed: true}, fresh}, DeltaLink: "live"}, nil
			case 5:
				return deltaPage{}, errDeltaExpired
			}
		}
		t.Fatalf("unexpected folder %s link %s phase %d", folder, link, phase)
		return deltaPage{}, nil
	})
	run := func() {
		t.Helper()
		if complete, err := syncMailbox(ctx, s, a, owner, graph); err != nil || !complete {
			t.Fatalf("complete=%v err=%v", complete, err)
		}
	}
	if _, err := syncMailbox(ctx, s, a, owner, graph); err == nil || !seenSent || rows() != 0 {
		t.Fatalf("interrupted baseline: err=%v sent=%v", err, seenSent)
	}
	if err := s.Index().Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	phase = 1
	run()
	if rows() != 0 {
		t.Fatal("baseline replayed")
	}
	// Graph has not exposed fresh yet, although its received time is already
	// behind the clock. Two empty delta rounds and a restart must not lose it.
	timer.Advance(2 * pollInterval)
	run()
	timer.Advance(pollInterval)
	run()
	if err := s.Index().Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	phase = 2
	run()
	run()
	if rows() != 1 {
		t.Fatalf("live receipt count=%d", rows())
	}
	phase = 3
	run()
	id := folderMessage(a, email.LabelInbox, old).ID
	check := func(want string) {
		t.Helper()
		m, err := s.GetMessage(ctx, id)
		if err != nil || m.Deleted || m.NativeID != old.ID || m.Body != "body" || !slices.Contains(m.Labels, want) {
			t.Fatalf("restored message %+v err=%v", m, err)
		}
	}
	check(email.LabelSent)
	phase = 4
	run()
	check(email.LabelSent)
	if rows() != 1 {
		t.Fatal("move or replay emitted another receipt")
	}
	phase = 5
	// A stale cursor starts a new baseline. Reconciliation removes formerly
	// observed inbox mail that disappeared while the token was stale.
	run()
	m, err := s.GetMessage(ctx, folderMessage(a, email.LabelInbox, fresh).ID)
	if err != nil || !m.Deleted || rows() != 1 {
		t.Fatalf("reconciled deleted=%v receipts=%d err=%v", m.Deleted, rows(), err)
	}
	if err := s.RemoveAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Sync(ctx, a.ID); ok || err != nil {
		t.Fatalf("retained checkpoint: %v %v", ok, err)
	}
}

func TestDeltaPageAtomicAndBounded(t *testing.T) {
	ctx := t.Context()
	s, err := email.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := email.Account{Network: "outlook", ID: "outlook:test", Alias: "test", Address: "me@example.test"}
	owner := messaging.EmailHandle("outlook", a.Address)
	if err = s.PutAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	row := graphMessage{ID: "ok", ConversationID: "t", Subject: "fixture", ReceivedAt: time.Now()}
	run := func(f scriptedDelta) (bool, error) { return syncMailbox(ctx, s, a, owner, f) }
	bad := true
	complete, err := run(func(_ context.Context, folder, link string, _ time.Time) (deltaPage, error) {
		if folder == "inbox" && bad {
			bad = false
			return deltaPage{Messages: []graphMessage{row, {}}, DeltaLink: "b"}, nil
		}
		return deltaPage{DeltaLink: "sent"}, nil
	})
	if complete || err == nil {
		t.Fatal("accepted malformed page")
	}
	if _, err := s.GetMessage(ctx, folderMessage(a, email.LabelInbox, row).ID); !errors.Is(err, email.ErrNotFound) {
		t.Fatalf("partial row committed: %v", err)
	}
	complete, err = run(func(_ context.Context, folder, link string, _ time.Time) (deltaPage, error) {
		calls[folder]++
		if folder == "inbox" && calls[folder] == 1 && link != "" {
			t.Fatalf("failed page advanced cursor %q", link)
		}
		return deltaPage{NextLink: link + "n"}, nil
	})
	if err != nil || complete || calls["inbox"] != pagesPerFolder || calls["sentitems"] != pagesPerFolder {
		t.Fatalf("complete=%v calls=%v err=%v", complete, calls, err)
	}
	total := 0
	_, err = run(func(_ context.Context, folder, link string, _ time.Time) (deltaPage, error) {
		total++
		return deltaPage{}, &connector.Limited{Until: time.Now().Add(time.Minute)}
	})
	if _, limited := connector.AsLimited(err); !limited || total != 1 {
		t.Fatalf("limit ignored, calls=%d err=%v", total, err)
	}
}

func TestFolderDeltaScopeAndStaleWriter(t *testing.T) {
	ctx := t.Context()
	s, err := email.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	account := func(alias string) email.Account {
		t.Helper()
		a := email.Account{Network: "outlook", ID: "outlook:" + alias, Alias: alias, Address: alias + "@example.test"}
		if err := s.PutAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	a, b := account("alpha"), account("beta")
	row := graphMessage{ID: "shared/native", ConversationID: "thread", ReceivedAt: time.Now(), From: email.Address{Email: "other@example.test"}, Body: "fixture"}
	for _, mailbox := range []email.Account{a, b} {
		m := folderMessage(mailbox, email.LabelInbox, row)
		if err := s.Batch(ctx, func(batch *email.Batch) error {
			_, err := batch.PutFolderSnapshot(ctx, m, email.LabelSent)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	id := folderMessage(a, email.LabelInbox, row).ID
	check := func(wantDeleted bool) {
		t.Helper()
		m, err := s.GetMessage(ctx, id)
		if err != nil || m.Deleted != wantDeleted {
			t.Fatalf("first mailbox deleted=%v err=%v", m.Deleted, err)
		}
		m, err = s.GetMessage(ctx, folderMessage(b, email.LabelInbox, row).ID)
		if err != nil || m.Deleted {
			t.Fatalf("other mailbox deleted=%v err=%v", m.Deleted, err)
		}
	}
	if err := s.EnsureSync(ctx, a.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	err = s.Batch(ctx, func(batch *email.Batch) error {
		if err := batch.RemoveFolderSnapshot(ctx, a.ID, row.ID, email.LabelInbox, email.LabelSent); err != nil {
			return err
		}
		return batch.SaveDeltaCursor(ctx, a.ID, "stale", "next")
	})
	if err == nil {
		t.Fatal("stale writer committed")
	}
	check(false)
	for _, capped := range []bool{true, false} {
		if err := s.Batch(ctx, func(batch *email.Batch) error {
			return batch.FinishFolderBaseline(ctx, a.ID, email.LabelInbox, email.LabelSent, 0, capped)
		}); err != nil {
			t.Fatal(err)
		}
		check(!capped)
	}
}

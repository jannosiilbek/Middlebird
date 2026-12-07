package gmail

import (
	"context"
	"errors"
	"fmt"
	"html"
	"slices"
	"sync"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	gm "google.golang.org/api/gmail/v1"

	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// mailbox is one account of the connector's pool.
type mailbox = google.PoolAccount[*conn]

// conn is an account's Gmail client. live is set while a sync session is
// connected, for the tools' live reads.
type conn struct {
	client api

	mu   sync.Mutex
	live api
}

func (cn *conn) liveClient() api {
	if cn == nil {
		return nil
	}
	cn.mu.Lock()
	defer cn.mu.Unlock()
	return cn.live
}

func (cn *conn) setLive(a api) {
	cn.mu.Lock()
	defer cn.mu.Unlock()
	cn.live = a
}

// worker syncs one account for one session: it backfills the sync window
// and follows the mailbox's history.
type worker struct {
	c         *Connector
	m         *mailbox
	alias     string
	accountID string
	owner     string // verified mailbox handle for events in this session
}

// runAccount implements google.Pool.Run: it connects once and runs the
// backfill and history loops until one fails or ctx ends; the pool retries
// with backoff, and stops the account when Google rejects the login.
func (c *Connector) runAccount(ctx context.Context, m *mailbox) error {
	w := &worker{c: c, m: m, alias: m.Entry.Alias, accountID: m.ID}
	return w.session(ctx)
}

// session connects once and runs the backfill and history loops until one
// fails or ctx ends.
func (w *worker) session(ctx context.Context) error {
	cn := w.m.State()
	defer cn.setLive(nil)
	a := cn.client
	prof, err := a.Profile(ctx)
	if err != nil {
		return err
	}
	w.owner = messaging.EmailHandle(ID, prof.EmailAddress)
	if err := w.c.store.PutAccount(ctx, email.Account{ID: w.accountID, Network: ID, Alias: w.alias, Address: prof.EmailAddress}); err != nil {
		return err
	}
	if err := w.c.store.EnsureSync(ctx, w.accountID, w.c.now().AddDate(0, 0, -defaultWindowDays)); err != nil {
		return err
	}
	s, _, err := w.c.get(ctx, w.accountID)
	if err != nil {
		return err
	}
	if s.HistoryID == 0 {
		// Changes are followed from before the backfill starts, so nothing
		// arriving during it is missed.
		if err := w.c.setHistoryID(ctx, w.accountID, prof.HistoryId); err != nil {
			return err
		}
	}
	cn.setLive(a)
	if err := w.syncLabels(ctx, a); err != nil {
		return err
	}

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 2)
	go func() { errc <- w.backfillLoop(sctx, a) }()
	go func() { errc <- w.historyLoop(sctx, a) }()
	err = <-errc
	cancel()
	<-errc //nolint:errcheck // the other loop only stops because of the cancel
	return err
}

func (w *worker) syncLabels(ctx context.Context, a api) error {
	ls, err := a.Labels(ctx)
	if err != nil {
		return err
	}
	out := make([]email.Label, 0, len(ls))
	for _, l := range ls {
		out = append(out, email.Label{NativeID: l.Id, Name: l.Name, Type: l.Type})
	}
	if err := w.c.store.ReplaceLabels(ctx, w.accountID, out); err != nil {
		return err
	}
	// Without aliases, mail goes out from the account's own address.
	if err := w.syncSendAs(ctx, a); err != nil && ctx.Err() == nil {
		w.c.log.Warn("gmail: reading send-as addresses failed", "account", w.accountID, "err", err)
	}
	return nil
}

// syncSendAs keeps the addresses the account sends from, with their
// signatures, for the write tools. Only verified aliases can be used.
func (w *worker) syncSendAs(ctx context.Context, a api) error {
	sa, err := a.SendAs(ctx)
	if err != nil {
		return err
	}
	var ids []email.Identity
	for _, s := range sa {
		if s.IsPrimary || s.VerificationStatus == "accepted" {
			ids = append(ids, email.Identity{Address: s.SendAsEmail, Name: s.DisplayName, SignatureHTML: s.Signature, Default: s.IsDefault})
		}
	}
	return w.c.store.ReplaceIdentities(ctx, w.accountID, ids)
}

// --- backfill ---

func windowQuery(sinceMS int64) string {
	if sinceMS <= 0 {
		return ""
	}
	return fmt.Sprintf("after:%d", sinceMS/1000)
}

func (w *worker) backfillLoop(ctx context.Context, a api) error {
	for {
		s, _, err := w.c.get(ctx, w.accountID)
		if err != nil {
			return err
		}
		if s.Complete() && !s.Resync {
			w.m.SetStatus(email.AccountOK, fmt.Sprintf("Synced (%s); following changes.", windowText(s.WindowSince)))
			select {
			case <-ctx.Done():
				return nil
			case <-w.m.Woken():
				continue
			}
		}
		if s.RunSince != s.WindowSince {
			if err := w.c.store.StartSyncRun(ctx, w.accountID, s.WindowSince); err != nil {
				return err
			}
			continue
		}
		done, err := w.backfillPage(ctx, a, s)
		if err != nil {
			return err
		}
		if done {
			var gone []string
			if s.Resync {
				if gone, err = w.gone(ctx, a); err != nil {
					return err
				}
			}
			finished, err := w.c.store.FinishSyncRun(ctx, w.accountID, s.RunSince, gone)
			if err != nil {
				return err
			}
			if finished {
				done, _, _ := w.c.get(ctx, w.accountID)
				w.c.log.Info("gmail: backfill complete", "account", w.alias, "window", windowText(s.WindowSince), "fetched", done.Fetched)
			}
		}
		if ctx.Err() != nil {
			return nil //nolint:nilerr // stopping is not a failure
		}
	}
}

func windowText(sinceMS int64) string {
	if sinceMS <= 0 {
		return "all mail"
	}
	return "mail since " + sqlindex.FromMS(sinceMS).Format("2006-01-02")
}

// backfillPage lists one page of the window (newest first), fetches the
// messages not yet indexed and saves the page cursor with how many it
// stored; a resync also gives the indexed ones the labels Gmail has for
// them, since their changes went with the history. It reports whether that
// was the last page. A page keeps its own cursor when a fetch failed, and
// the last one until the run's end clears it: the page is listed again,
// not the whole window, and finds what it stored indexed.
func (w *worker) backfillPage(ctx context.Context, a api, s syncState) (bool, error) {
	verb := "Indexing"
	if s.Resync {
		verb = "Re-listing (Gmail's change history had expired)"
	}
	w.m.SetStatus(email.AccountSyncing, fmt.Sprintf("%s %s: %d messages fetched so far; new mail is indexed meanwhile.", verb, windowText(s.WindowSince), s.Fetched))
	resp, err := a.ListMessages(ctx, windowQuery(s.WindowSince), s.PageToken, listPageSize)
	if err != nil {
		return false, err
	}
	ids := make([]string, 0, len(resp.Messages))
	for _, m := range resp.Messages {
		ids = append(ids, m.Id)
	}
	if s.Resync {
		if err := w.c.store.MarkResyncSeen(ctx, w.accountID, ids); err != nil {
			return false, err
		}
	}
	known, err := w.c.store.KnownNativeIDs(ctx, w.accountID, ids)
	if err != nil {
		return false, err
	}
	var missing, indexed []string
	for _, id := range ids {
		if !known[id] {
			missing = append(missing, id)
		} else if s.Resync {
			indexed = append(indexed, id)
		}
	}
	if _, err := w.relabel(ctx, a, indexed); err != nil {
		return false, err
	}
	n, err := w.fetchAndStore(ctx, a, missing, false)
	next := resp.NextPageToken
	if next == "" || err != nil {
		next = s.PageToken
	}
	if serr := w.c.store.SaveSyncPage(context.WithoutCancel(ctx), w.accountID, s.RunSince, next, n); serr != nil {
		err = errors.Join(err, serr)
	}
	return resp.NextPageToken == "" && err == nil, err
}

// gone returns the native IDs of the indexed messages that the resync did
// not list and that Gmail no longer has. A message missing from the
// listing is looked up, since it can still be in the mailbox (Gmail lists
// no spam or trash, the window no older mail, and mail arrives while the
// listing runs), and then gets the labels Gmail has for it.
func (w *worker) gone(ctx context.Context, a api) ([]string, error) {
	unlisted, err := w.c.store.ResyncUnlisted(ctx, w.accountID)
	if err != nil {
		return nil, err
	}
	have, err := w.relabel(ctx, a, unlisted)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(unlisted, func(id string) bool { return have[id] }), nil
}

// relabel looks messages up (format=minimal) and gives the indexed ones
// the labels Gmail has for them, storeBatch at a time in one write. It
// returns the IDs Gmail still has; after an error, only of those looked
// up before it.
func (w *worker) relabel(ctx context.Context, a api, ids []string) (map[string]bool, error) {
	have := make(map[string]bool, len(ids))
	for chunk := range slices.Chunk(ids, storeBatch) {
		found, fetchErr := fetchAll(ctx, chunk, func(ctx context.Context, id string) (*gm.Message, error) { return a.GetMessage(ctx, id, "minimal") })
		if len(found) > 0 {
			err := w.c.store.Batch(ctx, func(b *email.Batch) error {
				for _, m := range found {
					have[m.Id] = true
					if _, err := b.SetLabels(ctx, w.messageID(m), m.LabelIds); err != nil && !errors.Is(err, email.ErrNotFound) {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return have, err
			}
		}
		if fetchErr != nil {
			return have, fetchErr
		}
	}
	return have, nil
}

// storeBatch is how many fetched messages are indexed in one write.
const storeBatch = 100

// fetchAndStore fetches messages (format=full) concurrently and indexes
// them, storeBatch at a time in one write. Messages deleted meanwhile are
// skipped. It returns how many were stored.
func (w *worker) fetchAndStore(ctx context.Context, a api, ids []string, incoming bool) (int, error) {
	stored := 0
	for len(ids) > 0 {
		chunk := ids[:min(len(ids), storeBatch)]
		ids = ids[len(chunk):]
		found, fetchErr := fetchAll(ctx, chunk, func(ctx context.Context, id string) (email.Message, error) {
			m, err := a.GetMessage(ctx, id, "full")
			if err != nil {
				return email.Message{}, err
			}
			return convert(ctx, w.accountID, m, func(ctx context.Context, att string) ([]byte, error) { return a.Attachment(ctx, id, att) }), nil
		})
		// What was fetched is kept even when another fetch failed.
		if len(found) > 0 {
			if err := w.c.store.Batch(ctx, func(b *email.Batch) error {
				for _, m := range found {
					if _, err := b.PutMessage(ctx, m); err != nil {
						return err
					}
					if incoming {
						if err := b.RecordArrival(ctx, m.ID, w.owner); err != nil {
							return err
						}
					}
				}
				return nil
			}); err != nil {
				return stored, err
			}
			stored += len(found)
		}
		if fetchErr != nil {
			return stored, fetchErr
		}
	}
	return stored, nil
}

// fetchAll calls fetch for every ID with fetchWorkers at a time and
// returns the results found, in the order of ids, never nil: an ID Gmail no
// longer has is left out (and so are those not fetched after an error).
// The first error stops the remaining fetches; it is returned with what was
// fetched, as is the context's error when ctx ends first.
func fetchAll[T any](ctx context.Context, ids []string, fetch func(ctx context.Context, id string) (T, error)) ([]T, error) {
	out := make([]*T, len(ids))
	jobs := make(chan int)
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for range min(fetchWorkers, len(ids)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				v, err := fetch(ctx, ids[i])
				mu.Lock()
				switch {
				case err == nil:
					out[i] = &v
				case google.IsNotFound(err):
				case firstErr == nil:
					firstErr = err
				}
				mu.Unlock()
			}
		}()
	}
	for i := range ids {
		mu.Lock()
		failed := firstErr != nil
		mu.Unlock()
		if failed || ctx.Err() != nil {
			break
		}
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	if firstErr == nil && ctx.Err() != nil {
		firstErr = ctx.Err()
	}
	found := make([]T, 0, len(ids))
	for _, v := range out {
		if v != nil {
			found = append(found, *v)
		}
	}
	return found, firstErr
}

// --- history ---

func (w *worker) historyLoop(ctx context.Context, a api) error {
	lastLabels := clock.Now()
	for {
		if !clock.Sleep(ctx, w.c.every) {
			return nil
		}
		if err := w.pollHistory(ctx, a); err != nil {
			return err
		}
		if clock.Since(lastLabels) > labelRefresh {
			if err := w.syncLabels(ctx, a); err != nil {
				return err
			}
			lastLabels = clock.Now()
		}
	}
}

// pollHistory applies the mailbox changes since the saved history ID. When
// Gmail no longer has that history (404), the window is listed again.
func (w *worker) pollHistory(ctx context.Context, a api) error {
	s, _, err := w.c.get(ctx, w.accountID)
	if err != nil {
		return err
	}
	var latest uint64
	pending := map[string]bool{} // native IDs to fetch
	var order []string
	page := ""
	for {
		resp, err := a.History(ctx, s.HistoryID, page)
		if google.IsNotFound(err) {
			return w.lostHistory(ctx, a)
		}
		if err != nil {
			return err
		}
		if err := w.applyHistory(ctx, resp.History, pending, &order); err != nil {
			return err
		}
		latest = resp.HistoryId
		if resp.NextPageToken == "" {
			break
		}
		page = resp.NextPageToken
	}
	var ids []string
	for _, id := range order {
		if pending[id] {
			ids = append(ids, id)
		}
	}
	if _, err := w.fetchAndStore(ctx, a, ids, true); err != nil {
		return err
	}
	if latest == 0 {
		latest = s.HistoryID
	}
	return w.c.setHistoryID(ctx, w.accountID, latest)
}

func (w *worker) messageID(m *gm.Message) string {
	return email.MessageID(email.ThreadID(w.accountID, m.ThreadId), m.Id)
}

// applyHistory applies one page of history records in one write. New
// messages are queued in pending (fetched after the whole history is
// read); label changes and deletions are applied to indexed messages
// right away.
func (w *worker) applyHistory(ctx context.Context, hs []*gm.History, pending map[string]bool, order *[]string) error {
	if len(hs) == 0 {
		return nil // a quiet mailbox: no write
	}
	var added []string
	for _, h := range hs {
		for _, ma := range h.MessagesAdded {
			if ma.Message != nil {
				added = append(added, ma.Message.Id)
			}
		}
	}
	known, err := w.c.store.KnownNativeIDs(ctx, w.accountID, added)
	if err != nil {
		return err
	}
	return w.c.store.Batch(ctx, func(b *email.Batch) error {
		for _, h := range hs {
			if err := w.applyRecord(ctx, b, h, known, pending, order); err != nil {
				return err
			}
		}
		return nil
	})
}

// applyRecord applies one history record; known holds the indexed native
// IDs of the page's new messages.
func (w *worker) applyRecord(ctx context.Context, b *email.Batch, h *gm.History, known, pending map[string]bool, order *[]string) error {
	fresh, err := b.BeginTagHistory(ctx, w.accountID, w.owner, h.Id)
	if err != nil {
		return err
	}
	for _, ma := range h.MessagesAdded {
		if ma.Message == nil {
			continue
		}
		if known[ma.Message.Id] {
			pending[ma.Message.Id] = false
			if err := b.RecordArrival(ctx, w.messageID(ma.Message), w.owner); err != nil {
				return err
			}
		} else if !pending[ma.Message.Id] {
			pending[ma.Message.Id] = true
			*order = append(*order, ma.Message.Id)
		}
	}
	for _, md := range h.MessagesDeleted {
		if md.Message == nil {
			continue
		}
		delete(pending, md.Message.Id)
		if _, err := b.DeleteMessage(ctx, w.messageID(md.Message)); err != nil {
			return err
		}
	}
	if fresh {
		adds := map[string][]string{}
		var ids []string
		for _, la := range h.LabelsAdded {
			if la.Message == nil {
				continue
			}
			if _, newInBatch := pending[la.Message.Id]; newInBatch {
				continue
			}
			id := w.messageID(la.Message)
			if _, ok := adds[id]; !ok {
				ids = append(ids, id)
			}
			adds[id] = append(adds[id], la.LabelIds...)
		}
		for _, id := range ids {
			if err := b.ObserveTagAddition(ctx, w.accountID, id, w.owner, adds[id]); err != nil {
				return err
			}
		}
	}
	for _, la := range h.LabelsAdded {
		if la.Message == nil || pending[la.Message.Id] {
			continue
		}
		if _, err := b.ModifyLabels(ctx, w.messageID(la.Message), la.LabelIds, nil); err != nil && !errors.Is(err, email.ErrNotFound) {
			return err
		}
	}
	for _, lr := range h.LabelsRemoved {
		if lr.Message == nil || pending[lr.Message.Id] {
			continue
		}
		if _, err := b.ModifyLabels(ctx, w.messageID(lr.Message), nil, lr.LabelIds); err != nil && !errors.Is(err, email.ErrNotFound) {
			return err
		}
	}
	return nil
}

// lostHistory follows changes from Gmail's current history ID on, and has
// the window listed again (a resync), which finds what changed meanwhile.
func (w *worker) lostHistory(ctx context.Context, a api) error {
	w.c.log.Warn("gmail: change history expired; listing the sync window again", "account", w.alias)
	prof, err := a.Profile(ctx)
	if err != nil {
		return err
	}
	// The backfill, which owns the sync run, drops the one in progress
	// and starts the resync.
	if err := w.c.resetCoverage(ctx, w.accountID, prof.HistoryId); err != nil {
		return err
	}
	w.m.Wake()
	return nil
}

// --- live reads for the tools ---

func (c *Connector) liveAPI(a email.Account) (api, error) {
	m := c.mailbox(a.Alias)
	if m == nil {
		return nil, fmt.Errorf("account %s is not logged in", a.Alias)
	}
	cli := m.State().liveClient()
	if cli == nil {
		st, detail := m.Status()
		return nil, fmt.Errorf("account %s is not connected (%s: %s)", a.Alias, st, detail)
	}
	return cli, nil
}

func (c *Connector) serverSearch(ctx context.Context, a email.Account, q string, limit int, page string) ([]email.ServerHit, string, error) {
	cli, err := c.liveAPI(a)
	if err != nil {
		return nil, "", err
	}
	resp, err := cli.ListThreads(ctx, q, int64(limit), page)
	if err != nil {
		return nil, "", err
	}
	// Threads not in the index are fetched fetchWorkers at a time.
	ids := make([]string, len(resp.Threads))
	snippets := make(map[string]string, len(resp.Threads))
	for i, t := range resp.Threads {
		ids[i], snippets[t.Id] = t.Id, t.Snippet
	}
	hits, err := fetchAll(ctx, ids, func(ctx context.Context, native string) (email.ServerHit, error) {
		id := email.ThreadID(a.ID, native)
		if th, err := c.store.GetThread(ctx, id); err == nil {
			return email.ServerHit{Thread: th, InIndex: true}, nil
		}
		full, err := cli.GetThread(ctx, native, "metadata", "From", "To", "Cc", "Subject", "Date")
		if err != nil {
			return email.ServerHit{}, err
		}
		msgs := make([]email.Message, 0, len(full.Messages))
		for _, m := range full.Messages {
			msgs = append(msgs, convert(ctx, a.ID, m, nil))
		}
		th := email.SummarizeThread(id, a.ID, native, msgs)
		if th.Snippet == "" {
			th.Snippet = email.CleanSnippet(html.UnescapeString(snippets[native]))
		}
		return email.ServerHit{Thread: th}, nil
	})
	if err != nil {
		return nil, "", err
	}
	return hits, resp.NextPageToken, nil
}

func (c *Connector) fetchThread(ctx context.Context, a email.Account, nativeID string) ([]email.Message, error) {
	cli, err := c.liveAPI(a)
	if err != nil {
		return nil, err
	}
	t, err := cli.GetThread(ctx, nativeID, "full")
	if google.IsNotFound(err) {
		return nil, errors.New("no such thread in Gmail")
	}
	if err != nil {
		return nil, err
	}
	out := make([]email.Message, 0, len(t.Messages))
	for _, m := range t.Messages {
		out = append(out, convert(ctx, a.ID, m, func(ctx context.Context, att string) ([]byte, error) { return cli.Attachment(ctx, m.Id, att) }))
	}
	return out, nil
}

func (c *Connector) fetchExtras(ctx context.Context, a email.Account, nativeID string, wantHTML, wantRaw bool) (email.Extras, error) {
	var ex email.Extras
	cli, err := c.liveAPI(a)
	if err != nil {
		return ex, err
	}
	if wantHTML {
		m, err := cli.GetMessage(ctx, nativeID, "full")
		if err != nil {
			return ex, err
		}
		ex.HTML, ex.Inline = htmlOf(ctx, m, func(ctx context.Context, att string) ([]byte, error) { return cli.Attachment(ctx, nativeID, att) })
	}
	if wantRaw {
		m, err := cli.GetMessage(ctx, nativeID, "raw")
		if err != nil {
			return ex, err
		}
		b, err := decodeData(m.Raw)
		if err != nil {
			return ex, fmt.Errorf("decoding the raw message: %w", err)
		}
		ex.Raw = string(b)
	}
	return ex, nil
}

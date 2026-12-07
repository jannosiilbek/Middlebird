package messaging

import (
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// --- embedder ---

// Embedder turns texts into vectors.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// ErrTooLong means a text is longer than the embedding model's context;
// Ollama's truncate does not cover every model (bge-m3 answers HTTP 413).
var ErrTooLong = errors.New("text longer than the model's context")

// embedFitting embeds texts, shortening the ones that are too long for the
// model: the batch is retried one text at a time, and a text that is still
// too long is halved until it fits. One long email so never stalls a space.
func embedFitting(ctx context.Context, emb Embedder, texts []string) ([][]float32, error) {
	vecs, err := emb.Embed(ctx, texts)
	if !errors.Is(err, ErrTooLong) {
		return vecs, err
	}
	vecs = make([][]float32, len(texts))
	for i, t := range texts {
		for {
			v, err := emb.Embed(ctx, []string{t})
			if err == nil {
				vecs[i] = v[0]
				break
			}
			r := []rune(t)
			if !errors.Is(err, ErrTooLong) || len(r) < 2 {
				return nil, err
			}
			t = string(r[:len(r)/2]) // the start says what it is about
		}
	}
	return vecs, nil
}

// HashEmbedder is a deterministic embedder for tests and sim mode: a
// bag-of-words vector of hashed lower-case words, so texts sharing words
// are near each other. Fail makes every call fail.
type HashEmbedder struct{ Fail bool }

// Embed implements Embedder.
func (h HashEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if h.Fail {
		return nil, errors.New("model not running")
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, 64)
		for _, f := range strings.Fields(strings.ToLower(t)) {
			w := fnv.New32a()
			_, _ = w.Write([]byte(strings.Trim(f, ".,:?!")))
			v[w.Sum32()%64]++
		}
		out[i] = v
	}
	return out, nil
}

// ollamaEmbedder calls Ollama's /api/embed.
type ollamaEmbedder struct {
	url, model string
	client     *http.Client
}

func newOllama(m SpaceModel) *ollamaEmbedder {
	u := m.URL
	if u == "" {
		u = "http://127.0.0.1:11434"
	}
	return &ollamaEmbedder{url: strings.TrimRight(u, "/"), model: m.Name, client: &http.Client{Timeout: 5 * time.Minute}}
}

func (o *ollamaEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	body, _ := json.Marshal(map[string]any{"model": o.model, "input": texts, "truncate": true, "keep_alive": "30m"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.url+"/api/embed", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding model %s is not reachable at %s (is Ollama running?): %w", o.model, o.url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Embeddings [][]float32 `json:"embeddings"`
		Error      string      `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("embedding model %s: %w", o.model, err)
	}
	if resp.StatusCode == http.StatusRequestEntityTooLarge || strings.Contains(out.Error, "context length") {
		return nil, fmt.Errorf("embedding model %s: %s: %w", o.model, out.Error, ErrTooLong)
	}
	if out.Error != "" || resp.StatusCode != http.StatusOK {
		return nil, api.Unavailable("embedding model %s: %s (HTTP %d)", o.model, out.Error, resp.StatusCode)
	}
	if len(out.Embeddings) != len(texts) {
		return nil, fmt.Errorf("embedding model %s returned %d vectors for %d texts", o.model, len(out.Embeddings), len(texts))
	}
	return out.Embeddings, nil
}

// quantize normalises v and stores it as int8 with one scale factor.
func quantize(v []float32) ([]byte, float32) {
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	norm = math.Sqrt(norm)
	if norm == 0 {
		return make([]byte, len(v)), 0
	}
	var maxAbs float64
	for _, x := range v {
		maxAbs = max(maxAbs, math.Abs(float64(x)/norm))
	}
	scale := maxAbs / 127
	out := make([]byte, len(v))
	for i, x := range v {
		out[i] = byte(int8(math.Round(float64(x) / norm / scale))) // #nosec G115 -- |value| <= 127 by construction; stored as its two's-complement byte
	}
	return out, float32(scale)
}

func normalized(v []float32) []float32 {
	var n float64
	for _, x := range v {
		n += float64(x) * float64(x)
	}
	n = math.Sqrt(n)
	out := make([]float32, len(v))
	if n == 0 {
		return out
	}
	for i, x := range v {
		out[i] = float32(float64(x) / n)
	}
	return out
}

// --- items ---

// itemSpan is what an item covers: messages of one conversation from
// firstID to lastID, their senders and whether the user wrote any.
type itemSpan struct {
	id, conv        string
	firstTs, lastTs int64
	firstID, lastID string
	senders         []string
	fromMe          bool
}

type spaceItem struct {
	itemSpan
	text, hash string
}

type itemMsg struct {
	id, sender, name string
	ts               int64
	fromMe           bool
	text             string
}

// messageItemMax bounds the text of one message item, so long emails
// embed quickly and within the model's context.
const messageItemMax = 6000

func textHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// buildItems turns one conversation's messages (oldest first) into the
// space's items. It is deterministic, so unchanged history yields the same
// items and only new or edited ones are embedded again.
func buildItems(sp SpaceConfig, conv, convName string, msgs []itemMsg) []spaceItem {
	var out []spaceItem
	label := func(m itemMsg) string {
		switch {
		case m.fromMe:
			return "Me"
		case m.name != "":
			return m.name
		default:
			return "Someone"
		}
	}
	switch sp.Unit {
	case UnitMessage:
		for _, m := range msgs {
			if len([]rune(m.text)) < sp.MinChars {
				continue
			}
			t := label(m) + " in " + convName + ": " + m.text
			if r := []rune(t); len(r) > messageItemMax {
				t = string(r[:messageItemMax]) // long emails: the start says what they are about
			}
			out = append(out, spaceItem{itemSpan{id: "m:" + m.id, conv: conv, firstTs: m.ts, lastTs: m.ts, firstID: m.id, lastID: m.id,
				senders: []string{m.sender}, fromMe: m.fromMe}, t, textHash(t)})
		}
	case UnitWindow:
		gap := sp.maxGap().Milliseconds()
		var cur []itemMsg
		size := 0
		flush := func() {
			if len(cur) == 0 {
				return
			}
			var b strings.Builder
			b.WriteString(convName)
			var senders []string
			fromMe := false
			for _, m := range cur {
				b.WriteString("\n" + label(m) + ": " + m.text)
				if m.fromMe {
					fromMe = true
				} else if !slices.Contains(senders, m.sender) {
					senders = append(senders, m.sender)
				}
			}
			t := b.String()
			out = append(out, spaceItem{itemSpan{id: "w:" + cur[0].id, conv: conv, firstTs: cur[0].ts, lastTs: cur[len(cur)-1].ts,
				firstID: cur[0].id, lastID: cur[len(cur)-1].id, senders: senders, fromMe: fromMe}, t, textHash(t)})
		}
		for _, m := range msgs {
			if len(cur) > 0 {
				pause := m.ts-cur[len(cur)-1].ts > gap
				if pause || size+len(m.text) > sp.Window.MaxChars {
					flush()
					keep := []itemMsg{}
					if !pause && sp.Window.Overlap > 0 && len(cur) > sp.Window.Overlap {
						keep = append(keep, cur[len(cur)-sp.Window.Overlap:]...)
					}
					cur, size = keep, 0
					for _, k := range cur {
						size += len(k.text)
					}
				}
			}
			cur = append(cur, m)
			size += len(m.text)
		}
		flush()
	}
	return out
}

// --- in-memory index ---

type vecItem struct {
	itemSpan
	network string
	q       []int8
	scale   float32
}

type spaceIndex struct {
	mu    sync.RWMutex
	items map[string]*vecItem
	dims  int
	// byConv holds each conversation's items by first message time, for
	// finding the item that contains a message.
	byConv map[string]*convItems
}

// convItems are one conversation's items sorted by firstTs; maxLast[i] is
// the latest lastTs of items[:i+1].
type convItems struct {
	items   []*vecItem
	maxLast []int64
}

func newSpaceIndex() *spaceIndex {
	return &spaceIndex{items: map[string]*vecItem{}, byConv: map[string]*convItems{}}
}

func itemOrder(a, b *vecItem) int {
	if c := cmp.Compare(a.firstTs, b.firstTs); c != 0 {
		return c
	}
	return strings.Compare(a.id, b.id)
}

// sortConvs builds byConv from items, after a bulk load.
func (x *spaceIndex) sortConvs() {
	x.byConv = map[string]*convItems{}
	for _, it := range x.items {
		c := x.byConv[it.conv]
		if c == nil {
			c = &convItems{}
			x.byConv[it.conv] = c
		}
		c.items = append(c.items, it)
	}
	for _, c := range x.byConv {
		slices.SortFunc(c.items, itemOrder)
		c.maxLast = make([]int64, len(c.items))
		c.fixMaxLast(0)
	}
}

// fixMaxLast recomputes maxLast from position i on.
func (c *convItems) fixMaxLast(i int) {
	for ; i < len(c.items); i++ {
		c.maxLast[i] = c.items[i].lastTs
		if i > 0 {
			c.maxLast[i] = max(c.maxLast[i], c.maxLast[i-1])
		}
	}
}

func (c *convItems) insert(it *vecItem) {
	i, _ := slices.BinarySearchFunc(c.items, it, itemOrder)
	c.items = slices.Insert(c.items, i, it)
	c.maxLast = slices.Insert(c.maxLast, i, 0)
	c.fixMaxLast(i)
}

func (c *convItems) delete(it *vecItem) {
	if i, ok := slices.BinarySearchFunc(c.items, it, itemOrder); ok {
		c.items = slices.Delete(c.items, i, i+1)
		c.maxLast = slices.Delete(c.maxLast, i, i+1)
		c.fixMaxLast(i)
	}
}

// containing returns the smallest ID of the items that cover ts, or "".
func (c *convItems) containing(ts int64) string {
	best := ""
	// Items from n on start after ts; walk back while one can still end at
	// or after ts.
	n, _ := slices.BinarySearchFunc(c.items, ts, func(it *vecItem, ts int64) int {
		if it.firstTs <= ts {
			return -1
		}
		return 1
	})
	for i := n - 1; i >= 0 && c.maxLast[i] >= ts; i-- {
		if it := c.items[i]; it.lastTs >= ts && (best == "" || it.id < best) {
			best = it.id
		}
	}
	return best
}

func (x *spaceIndex) put(it *vecItem) {
	x.mu.Lock()
	if old := x.items[it.id]; old != nil {
		x.byConv[old.conv].delete(old)
	}
	x.items[it.id] = it
	x.dims = len(it.q)
	c := x.byConv[it.conv]
	if c == nil {
		c = &convItems{}
		x.byConv[it.conv] = c
	}
	c.insert(it)
	x.mu.Unlock()
}

func (x *spaceIndex) remove(id string) {
	x.mu.Lock()
	if old := x.items[id]; old != nil {
		x.byConv[old.conv].delete(old)
		delete(x.items, id)
	}
	x.mu.Unlock()
}

// --- engine ---

// SpaceStatus describes a space for agents and the CLI.
type SpaceStatus struct {
	SpaceConfig
	Status   string // ready, building, unavailable
	Detail   string
	Items    int // embedded items
	Pending  int // changed messages not embedded yet
	Dims     int
	Embedded time.Time
}

// Semantic keeps embedding spaces up to date with the index and searches
// them. One background loop serves all spaces.
type Semantic struct {
	s      *Store
	log    *slog.Logger
	spaces []SpaceConfig
	emb    map[string]Embedder
	idx    map[string]*spaceIndex

	mu     sync.Mutex
	status map[string]*SpaceStatus
	// built holds, per space and conversation, the newest change already
	// turned into items, so a watermark held back by a busy chat does not
	// rebuild every other conversation on each run.
	built map[string]map[string]convMark
	bg    connector.Background

	// The stored vectors are loaded once (see load); started is set by
	// Start, whose loop loads them in the background.
	loadOnce sync.Once
	loadErr  error
	started  atomic.Bool
}

// convMark is how far a conversation's items were built: the newest
// change_seq they include and the conversation name they were built with.
type convMark struct {
	seq  int64
	name string
}

// settle is how long a conversation must be quiet before its newest
// messages are embedded, so a burst of chat is embedded once.
const settle = 2 * time.Minute

// NewSemantic sets up the spaces on s; their stored vectors are loaded by
// Start in the background, or else by the first Update, Spaces or search.
// embed makes each space's embedder; nil uses the space's configured model
// (Ollama).
func NewSemantic(_ context.Context, s *Store, spaces []SpaceConfig, log *slog.Logger, embed func(SpaceConfig) Embedder) (*Semantic, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	e := &Semantic{s: s, log: log, emb: map[string]Embedder{}, idx: map[string]*spaceIndex{}, status: map[string]*SpaceStatus{}, built: map[string]map[string]convMark{}}
	for _, sp := range spaces {
		if err := sp.normalize(); err != nil {
			return nil, err
		}
		e.spaces = append(e.spaces, sp)
		if embed != nil {
			e.emb[sp.ID] = embed(sp)
		} else {
			e.emb[sp.ID] = newOllama(sp.Model)
		}
		e.idx[sp.ID] = newSpaceIndex()
		e.built[sp.ID] = map[string]convMark{}
		e.status[sp.ID] = &SpaceStatus{SpaceConfig: sp, Status: "building"}
	}
	return e, nil
}

// load prepares every space once: see prepare. A space that fails to load
// is unavailable.
func (e *Semantic) load(ctx context.Context) error {
	e.loadOnce.Do(func() {
		for _, sp := range e.spaces {
			if err := e.prepare(ctx, sp); err != nil {
				e.setStatus(sp.ID, func(st *SpaceStatus) { st.Status, st.Detail = "unavailable", err.Error() })
				e.loadErr = fmt.Errorf("embedding space %s: %w", sp.ID, err)
				return
			}
		}
	})
	return e.loadErr
}

// loadNow loads the stored vectors before a read when no background loop
// does it (the CLI); with Start, reads see what is loaded so far, as
// while a space is building.
func (e *Semantic) loadNow(ctx context.Context) error {
	if e.started.Load() {
		return nil
	}
	return e.load(ctx)
}

// prepare resets a space whose definition changed and loads its vectors.
func (e *Semantic) prepare(ctx context.Context, sp SpaceConfig) error {
	h := sp.hash()
	var prev string
	err := e.s.db.QueryRowContext(ctx, `SELECT config_hash FROM embedding_spaces WHERE id = ?`, sp.ID).Scan(&prev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if prev != h {
		if err := e.s.sh.Tx(ctx, func(tx *sql.Tx) error {
			for _, q := range []string{
				`DELETE FROM space_items WHERE space_id = ?1`,
				`DELETE FROM meta WHERE key = 'space:' || ?1 || ':seq'`,
				`INSERT INTO embedding_spaces (id, config_hash, updated_at) VALUES (?1, ?2, ?3)
					ON CONFLICT (id) DO UPDATE SET config_hash = excluded.config_hash, dims = 0, updated_at = excluded.updated_at`,
			} {
				if _, err := tx.ExecContext(ctx, q, sp.ID, h, clock.Now().UnixMilli()); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	rows, err := e.s.db.QueryContext(ctx, `SELECT item_id, conversation_id, first_ts, last_ts, first_id, last_id, senders, from_me, vec, scale
		FROM space_items WHERE space_id = ? AND vec IS NOT NULL`, sp.ID)
	items := map[string]*vecItem{}
	dims := 0
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		it := &vecItem{}
		var senders string
		var fromMe int
		var vec []byte
		if err := r.Scan(&it.id, &it.conv, &it.firstTs, &it.lastTs, &it.firstID, &it.lastID, &senders, &fromMe, &vec, &it.scale); err != nil {
			return err
		}
		it.network, it.fromMe = NetworkOf(it.conv), fromMe == 1
		if senders != "" {
			it.senders = strings.Split(senders, "\n")
		}
		it.q = bytesToInt8(vec)
		items[it.id] = it
		dims = len(it.q)
		return nil
	})
	if err != nil {
		return err
	}
	x := e.idx[sp.ID]
	x.mu.Lock()
	x.items, x.dims = items, dims
	x.sortConvs()
	x.mu.Unlock()
	e.setStatus(sp.ID, func(st *SpaceStatus) { st.Items, st.Dims = len(items), dims })
	return nil
}

func bytesToInt8(b []byte) []int8 {
	out := make([]int8, len(b))
	for i, v := range b {
		out[i] = int8(v) // #nosec G115 -- reinterprets the stored two's-complement byte
	}
	return out
}

// Start runs the background loop until Stop.
func (e *Semantic) Start() {
	e.started.Store(true)
	e.bg.Go(context.Background(), func(ctx context.Context) {
		if err := e.load(ctx); err != nil && ctx.Err() == nil {
			e.log.Warn("loading the embedding spaces failed", "err", err)
		}
		t := clock.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			for _, sp := range e.spaces {
				if err := e.Update(ctx, sp.ID); err != nil && ctx.Err() == nil {
					e.log.Warn("embedding space update failed", "space", sp.ID, "err", err)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C():
			}
		}
	})
}

// Stop ends the background loop.
func (e *Semantic) Stop() {
	e.bg.Stop()
}

func (e *Semantic) setStatus(id string, f func(st *SpaceStatus)) {
	e.mu.Lock()
	f(e.status[id])
	e.mu.Unlock()
}

// Update brings one space up to date with the index: it rebuilds the items
// of every conversation that changed since the last run and embeds the new
// and changed ones.
func (e *Semantic) Update(ctx context.Context, spaceID string) error {
	sp, err := e.SpaceByID(spaceID)
	if err != nil {
		return err
	}
	if err := e.load(ctx); err != nil {
		return err
	}
	key := "space:" + sp.ID + ":seq"
	var wm int64
	v, err := e.s.Meta(ctx, key)
	if err != nil {
		return err
	}
	_, _ = fmt.Sscan(v, &wm)
	var maxSeq int64
	if err := e.s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(change_seq), 0) FROM messages`).Scan(&maxSeq); err != nil {
		return err
	}
	if maxSeq <= wm {
		e.setStatus(sp.ID, func(st *SpaceStatus) {
			if st.Status == "building" {
				st.Status = "ready"
			}
		})
		return nil
	}
	// Conversations changed since the watermark, with the newest change.
	rows, err := e.s.db.QueryContext(ctx, `SELECT m.conversation_id, MIN(m.change_seq), MAX(m.change_seq), MAX(m.ts), COALESCE(c.name, '') FROM messages m
		LEFT JOIN conversations c ON c.id = m.conversation_id WHERE m.change_seq > ? GROUP BY m.conversation_id`, wm)
	type dirty struct {
		conv, name string
		minSeq     int64
		maxSeq     int64
		newest     int64
	}
	var convs []dirty
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var d dirty
		if err := r.Scan(&d.conv, &d.minSeq, &d.maxSeq, &d.newest, &d.name); err != nil {
			return err
		}
		if sp.Covers(NetworkOf(d.conv)) {
			convs = append(convs, d)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Oldest change first, so the watermark can be saved as the pass goes:
	// a long pass (a whole mailbox) keeps its progress across restarts.
	slices.SortFunc(convs, func(a, b dirty) int { return cmp.Compare(a.minSeq, b.minSeq) })
	next := maxSeq
	cutoff := clock.Now().Add(-settle).UnixMilli()
	pending := 0
	for i, d := range convs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if i > 0 && i%1000 == 0 {
			if err := e.s.SetMeta(ctx, key, fmt.Sprint(min(next, d.minSeq-1))); err != nil {
				return err
			}
		}
		if d.newest > cutoff {
			next = min(next, d.minSeq-1) // come back once the chat is quiet
			continue
		}
		e.mu.Lock()
		mark, seen := e.built[sp.ID][d.conv]
		e.mu.Unlock()
		if seen && mark.name == d.name && mark.seq >= d.maxSeq {
			continue // built already, while the watermark waits for another chat
		}
		since := int64(0)
		if seen && mark.name == d.name && sp.Unit == UnitMessage {
			since = mark.seq // message items don't depend on each other
		}
		n, err := e.updateConversation(ctx, sp, d.conv, d.name, since)
		if err != nil {
			e.setStatus(sp.ID, func(st *SpaceStatus) { st.Status, st.Detail = "unavailable", err.Error() })
			return err
		}
		e.mu.Lock()
		e.built[sp.ID][d.conv] = convMark{seq: d.maxSeq, name: d.name}
		e.mu.Unlock()
		pending += n
	}
	// Conversations wholly at or below the watermark are not looked at again
	// until they change.
	e.mu.Lock()
	maps.DeleteFunc(e.built[sp.ID], func(_ string, m convMark) bool { return m.seq <= next })
	e.mu.Unlock()
	if err := e.s.SetMeta(ctx, key, fmt.Sprint(next)); err != nil {
		return err
	}
	x := e.idx[sp.ID]
	x.mu.RLock()
	n, dims := len(x.items), x.dims
	x.mu.RUnlock()
	e.setStatus(sp.ID, func(st *SpaceStatus) {
		st.Items, st.Dims, st.Detail = n, dims, ""
		st.Status = "ready"
		if next < maxSeq {
			st.Detail = "the newest messages are embedded once their chat has been quiet for 2 minutes"
		}
		if pending > 0 {
			st.Embedded = clock.Now()
		}
	})
	return nil
}

// updateConversation rebuilds one conversation's items and embeds the
// changed ones. It returns how many it embedded. With since > 0 (message
// spaces only) it rebuilds just the items of messages changed after since.
func (e *Semantic) updateConversation(ctx context.Context, sp SpaceConfig, conv, convName string, since int64) (int, error) {
	where := `m.conversation_id = ? AND m.deleted = 0 AND m.text != ''`
	args := []any{conv}
	if since > 0 {
		// Deleted and emptied messages are read too, so their items go.
		where, args = `m.conversation_id = ? AND m.change_seq > ?`, append(args, since)
	}
	rows, err := e.s.db.QueryContext(ctx, `SELECT m.id, m.sender_id, COALESCE(NULLIF(pe.name, ''), m.sender_name), m.ts, m.from_me, m.text, m.deleted
		FROM messages m LEFT JOIN people pe ON pe.id = m.sender_id
		WHERE `+where+` ORDER BY m.ts, m.seq`, args...) // #nosec G202 -- constant fragments only
	var msgs []itemMsg
	var changed []string // item IDs of every message read, with since
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var m itemMsg
		var fromMe, deleted int
		if err := r.Scan(&m.id, &m.sender, &m.name, &m.ts, &fromMe, &m.text, &deleted); err != nil {
			return err
		}
		m.fromMe = fromMe == 1
		changed = append(changed, "m:"+m.id)
		if deleted == 0 && m.text != "" {
			msgs = append(msgs, m)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	want := buildItems(sp, conv, convName, msgs)
	have := map[string]string{}
	scanHave := func(r *sql.Rows) error {
		var id, h string
		if err := r.Scan(&id, &h); err != nil {
			return err
		}
		have[id] = h
		return nil
	}
	if since > 0 {
		for ids := range slices.Chunk(changed, 500) {
			rows, err = e.s.db.QueryContext(ctx, `SELECT item_id, text_hash FROM space_items WHERE space_id = ? AND item_id IN (`+sqlindex.Placeholders(len(ids))+`) AND vec IS NOT NULL`, // #nosec G202 -- placeholders only
				append([]any{sp.ID}, sqlindex.Args(ids)...)...)
			if err := sqlindex.Each(rows, err, scanHave); err != nil {
				return 0, err
			}
		}
	} else {
		// SQLite otherwise walks the whole space by its primary key prefix.
		rows, err = e.s.db.QueryContext(ctx, `SELECT item_id, text_hash FROM space_items INDEXED BY space_items_by_conversation
			WHERE space_id = ? AND conversation_id = ? AND vec IS NOT NULL`, sp.ID, conv)
		if err := sqlindex.Each(rows, err, scanHave); err != nil {
			return 0, err
		}
	}
	keep := map[string]bool{}
	var todo []spaceItem
	for _, it := range want {
		keep[it.id] = true
		if have[it.id] != it.hash {
			todo = append(todo, it)
		}
	}
	// Remove items that no longer exist (deleted or regrouped messages).
	var gone []string
	for id := range have {
		if !keep[id] {
			gone = append(gone, id)
		}
	}
	if len(gone) > 0 {
		if err := e.s.sh.Tx(ctx, func(tx *sql.Tx) error {
			for _, id := range gone {
				if _, err := tx.ExecContext(ctx, `DELETE FROM space_items WHERE space_id = ? AND item_id = ?`, sp.ID, id); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return 0, err
		}
		for _, id := range gone {
			e.idx[sp.ID].remove(id)
		}
	}
	const batch = 32
	for i := 0; i < len(todo); i += batch {
		chunk := todo[i:min(i+batch, len(todo))]
		texts := make([]string, len(chunk))
		for j, it := range chunk {
			texts[j] = sp.Model.DocPrefix + it.text
		}
		vecs, err := embedFitting(ctx, e.emb[sp.ID], texts)
		if err != nil {
			return 0, err
		}
		added := make([]*vecItem, 0, len(chunk))
		if err := e.s.sh.Tx(ctx, func(tx *sql.Tx) error {
			added = added[:0]
			for j, it := range chunk {
				q, scale := quantize(vecs[j])
				if _, err := tx.ExecContext(ctx, `INSERT INTO space_items (space_id, item_id, conversation_id, first_ts, last_ts, first_id, last_id, senders, from_me, text, text_hash, vec, scale)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
					ON CONFLICT (space_id, item_id) DO UPDATE SET first_ts = excluded.first_ts, last_ts = excluded.last_ts, first_id = excluded.first_id,
						last_id = excluded.last_id, senders = excluded.senders, from_me = excluded.from_me, text = excluded.text, text_hash = excluded.text_hash,
						vec = excluded.vec, scale = excluded.scale`,
					sp.ID, it.id, conv, it.firstTs, it.lastTs, it.firstID, it.lastID, strings.Join(it.senders, "\n"), sqlindex.B2I(it.fromMe), it.text, it.hash, q, scale); err != nil {
					return err
				}
				added = append(added, &vecItem{itemSpan: it.itemSpan, network: NetworkOf(conv), q: bytesToInt8(q), scale: scale})
			}
			_, err := tx.ExecContext(ctx, `UPDATE embedding_spaces SET dims = ?, updated_at = ? WHERE id = ?`, len(vecs[0]), clock.Now().UnixMilli(), sp.ID)
			return err
		}); err != nil {
			return 0, err
		}
		// The in-memory index follows only what was committed.
		for _, it := range added {
			e.idx[sp.ID].put(it)
		}
	}
	return len(todo), nil
}

// Spaces reports every space with its state.
func (e *Semantic) Spaces(ctx context.Context) []SpaceStatus { return e.spaceStates(ctx, true) }

// Unavailable returns the first space that cannot be searched, if any;
// unlike Spaces it does not count the messages waiting to be embedded.
func (e *Semantic) Unavailable(ctx context.Context) (SpaceStatus, bool) {
	for _, st := range e.spaceStates(ctx, false) {
		if st.Status == "unavailable" {
			return st, true
		}
	}
	return SpaceStatus{}, false
}

// spaceStates is every space's state, with Pending counted when pending.
func (e *Semantic) spaceStates(ctx context.Context, pending bool) []SpaceStatus {
	_ = e.loadNow(ctx) // a failure shows as an unavailable space
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]SpaceStatus, 0, len(e.spaces))
	for _, sp := range e.spaces {
		st := *e.status[sp.ID]
		if pending {
			// Messages changed after the space's watermark are not embedded yet.
			_ = e.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE change_seq > COALESCE((SELECT CAST(value AS INTEGER) FROM meta WHERE key = 'space:' || ? || ':seq'), 0)`,
				sp.ID).Scan(&st.Pending)
		}
		out = append(out, st)
	}
	return out
}

// Space returns a space's definition.
func (e *Semantic) Space(id string) (SpaceConfig, bool) {
	for _, sp := range e.spaces {
		if sp.ID == id {
			return sp, true
		}
	}
	return SpaceConfig{}, false
}

// SpaceByID is Space with a not-found error that lists the spaces.
func (e *Semantic) SpaceByID(id string) (SpaceConfig, error) {
	if sp, ok := e.Space(id); ok {
		return sp, nil
	}
	var ids []string
	for _, s := range e.spaces {
		ids = append(ids, s.ID+" ("+s.Title+")")
	}
	return SpaceConfig{}, api.NotFound("unknown embedding space %q; available: %s", id, strings.Join(ids, ", "))
}

// Defaults returns the IDs of the default spaces.
func (e *Semantic) Defaults() []string {
	var out []string
	for _, sp := range e.spaces {
		if sp.Default {
			out = append(out, sp.ID)
		}
	}
	return out
}

// SpaceOrDefault selects an explicit space ID or the first configured default.
// The caller validates explicit IDs as part of its search.
func (e *Semantic) SpaceOrDefault(id string) (string, error) {
	if id != "" {
		return id, nil
	}
	if defaults := e.Defaults(); len(defaults) > 0 {
		return defaults[0], nil
	}
	return "", api.Precondition("no default embedding space configured; specify a space or set default: true for a space in index/spaces.yaml")
}

// SemanticHit is one item found by meaning.
type SemanticHit struct {
	Space          string
	ItemID         string
	ConversationID string
	Network        string
	FirstID        string
	LastID         string
	First, Last    time.Time
	Score          float64
	Text           string
}

// SemanticQuery selects what a semantic search may return.
type SemanticQuery struct {
	MessageFilter
	Text string
	K    int
}

// Search finds the items of one space closest in meaning to q.Text.
func (e *Semantic) Search(ctx context.Context, spaceID string, q SemanticQuery) ([]SemanticHit, error) {
	sp, err := e.SpaceByID(spaceID)
	if err != nil {
		return nil, err
	}
	vecs, err := e.emb[sp.ID].Embed(ctx, []string{sp.Model.QueryPrefix + q.Text})
	if err != nil {
		return nil, err
	}
	return e.searchVector(ctx, sp, normalized(vecs[0]), q, "")
}

// ItemVector returns the stored vector of the item of spaceID that contains
// message (conversation conv, time ts), and the item's ID.
func (e *Semantic) ItemVector(spaceID, messageID, conv string, ts int64) ([]float32, string, bool) {
	x := e.idx[spaceID]
	if x == nil {
		return nil, "", false
	}
	id := e.ContainingItem(spaceID, conv, ts)
	x.mu.RLock()
	defer x.mu.RUnlock()
	if it := x.items["m:"+messageID]; it != nil {
		id = it.id
	}
	it := x.items[id]
	if it == nil {
		return nil, "", false
	}
	v := make([]float32, len(it.q))
	for i, b := range it.q {
		v[i] = float32(b) * it.scale
	}
	return normalized(v), id, true
}

// SearchSimilar finds the items of a space closest to vec, leaving out the
// item exclude.
func (e *Semantic) SearchSimilar(ctx context.Context, spaceID string, vec []float32, q SemanticQuery, exclude string) ([]SemanticHit, error) {
	sp, err := e.SpaceByID(spaceID)
	if err != nil {
		return nil, err
	}
	return e.searchVector(ctx, sp, vec, q, exclude)
}

func (e *Semantic) searchVector(ctx context.Context, sp SpaceConfig, qv []float32, q SemanticQuery, exclude string) ([]SemanticHit, error) {
	if err := e.loadNow(ctx); err != nil {
		return nil, err
	}
	var direct, inGroups map[string]bool
	var handles map[string]bool
	if q.With != nil {
		direct, inGroups, handles = map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, c := range q.With.Direct {
			direct[c] = true
		}
		for _, c := range q.With.Groups {
			inGroups[c] = true
		}
		for _, h := range q.With.Handles {
			handles[h] = true
		}
	}
	inScope, err := q.Conversations.matcher(ctx, e.s)
	if err != nil {
		return nil, err
	}
	after, before := sqlindex.MS(q.After), sqlindex.MS(q.Before)
	k := q.K
	if k <= 0 {
		k = 20
	}
	// The k best so far, worst first.
	top := &scoredHeap{}
	x := e.idx[sp.ID]
	x.mu.RLock()
	for _, it := range x.items {
		if len(it.q) != len(qv) || it.id == exclude {
			continue
		}
		if !inScope(it.conv, it.network) {
			continue
		}
		if q.ConversationID != "" && it.conv != q.ConversationID || it.conv == q.ExceptConversation {
			continue
		}
		if after != 0 && it.lastTs <= after || before != 0 && it.firstTs >= before {
			continue
		}
		if q.FromMe != nil && sp.Unit == UnitMessage && it.fromMe != *q.FromMe {
			continue
		}
		if q.With != nil {
			ok := direct[it.conv] || (q.IncludeGroups && inGroups[it.conv])
			for _, s := range it.senders {
				ok = ok || handles[s]
			}
			if !ok {
				continue
			}
		}
		var dot float32
		for i, v := range it.q {
			dot += qv[i] * float32(v)
		}
		sc := scored{it, float64(dot * it.scale)}
		switch {
		case top.Len() < k:
			heap.Push(top, sc)
		case sc.score > (*top)[0].score:
			(*top)[0] = sc
			heap.Fix(top, 0)
		}
	}
	x.mu.RUnlock()
	cands := make([]scored, top.Len())
	for i := len(cands) - 1; i >= 0; i-- {
		cands[i] = heap.Pop(top).(scored)
	}
	out := make([]SemanticHit, 0, len(cands))
	for _, c := range cands {
		h := SemanticHit{Space: sp.ID, ItemID: c.it.id, ConversationID: c.it.conv, Network: c.it.network, FirstID: c.it.firstID, LastID: c.it.lastID,
			First: sqlindex.FromMS(c.it.firstTs), Last: sqlindex.FromMS(c.it.lastTs), Score: c.score}
		_ = e.s.db.QueryRowContext(ctx, `SELECT text FROM space_items WHERE space_id = ? AND item_id = ?`, sp.ID, c.it.id).Scan(&h.Text)
		out = append(out, h)
	}
	return out, nil
}

type scored struct {
	it    *vecItem
	score float64
}

// scoredHeap is a min-heap of scored items by score.
type scoredHeap []scored

func (h scoredHeap) Len() int           { return len(h) }
func (h scoredHeap) Less(i, j int) bool { return h[i].score < h[j].score }
func (h scoredHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *scoredHeap) Push(x any)        { *h = append(*h, x.(scored)) }
func (h *scoredHeap) Pop() any {
	old := *h
	v := old[len(old)-1]
	*h = old[:len(old)-1]
	return v
}

// ContainingItem finds the item of a space that contains a message, for
// fusing keyword and semantic results. It returns "" when none does.
func (e *Semantic) ContainingItem(spaceID, conv string, ts int64) string {
	x := e.idx[spaceID]
	if x == nil {
		return ""
	}
	x.mu.RLock()
	defer x.mu.RUnlock()
	if c := x.byConv[conv]; c != nil {
		return c.containing(ts)
	}
	return ""
}

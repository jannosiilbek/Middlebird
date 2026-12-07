package messaging

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Linking: which handles are one person. Handles that share a phone number
// or email address are one person; so are the user's own handles. An
// address-book card is a handle too (see SetContactCards), so a card joins
// the chat handles that carry its numbers and addresses. A full name joins
// two people only in the narrow case nameEdges describes. The user's
// confirmed and rejected links always win over automatic ones.

// LinkStats summarises a linker run.
type LinkStats struct {
	Handles  int
	Persons  int
	Linked   int  // persons with handles on more than one network
	Possible int  // name-only suggestions
	Full     bool // every handle, not a neighbourhood
	Took     time.Duration
}

type linkHandle struct {
	id, network, name string
	full              string    // fullName(name)
	derived           [2]string // derivedIdentifiers(id): kind ("" for none), value
	rank              int
	card              bool        // an address-book card
	idents            [][2]string // kind, value
	prev              string      // person before this run (auto link)
	prevByName        bool        // that link was by name
	prevEvidence      string
	confirmed         string // person the user confirmed, if any
	isolated          bool   // split off by the user: automatic matches don't apply
	rejected          map[string]bool
	me                bool
	talks             bool // in a one-to-one chat, or an email thread the user wrote in
}

// Tiers of a person. A contact is someone the user deals with: a person
// with an address-book card the user saved, a one-to-one chat or an email
// thread the user wrote in, or a link the user confirmed (and the user).
// Everyone else, such as people only seen in groups, senders of mail the
// user never answered and Google's automatic "other contacts", is an
// acquaintance: kept, linked and findable, but not listed
// among contacts by default.
const (
	TierContact      = "contact"
	TierAcquaintance = "acquaintance"
)

// written reports whether h is a card the user wrote: one a provider made
// by itself (Google's other contacts, from mail the user exchanged) has the
// name the sender chose, so it names and vouches no more than a chat
// handle does (see ContactCard.Suggested).
func (h *linkHandle) written() bool { return h.card && h.rank == RankContact }

type edge struct {
	a, b       int
	method     string
	confidence float64
	evidence   string
}

// RelinkPeople recomputes every link: a repair (middlebird contacts relink),
// and what the linker does when the rules changed (linkRules). Otherwise
// the linker relinks only what changed (see KeepLinked).
func (s *Store) RelinkPeople(ctx context.Context) (LinkStats, error) {
	return s.link(ctx, true)
}

// linkQueued relinks the queued handles and their neighbourhoods, or
// everything when the rules changed or the neighbourhood is too big to be
// worth it. It does nothing when nothing is queued.
func (s *Store) linkQueued(ctx context.Context) (LinkStats, error) {
	// Checked on the read pool first, so an idle poll takes no write lock;
	// link re-reads both in its transaction.
	var queued bool
	var rules string
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM link_queue), COALESCE((SELECT value FROM meta WHERE key = ?), '')`, linkRulesKey).Scan(&queued, &rules); err != nil {
		return LinkStats{}, err
	}
	if !queued && rules == linkRules {
		return LinkStats{}, nil
	}
	return s.link(ctx, false)
}

// linkRules names the linking rules; changing them (linkEdges, nameEdges,
// groupHandles, writeLinks) needs a new value, so the next run is a full
// one. linkRulesKey holds the rules the stored links were made with.
const (
	linkRules    = "4"
	linkRulesKey = "people:rules"
	// maxNeighbourhood is the most handles an incremental run takes on;
	// beyond it a full run is about as cheap.
	maxNeighbourhood = 5000
)

func (s *Store) link(ctx context.Context, full bool) (LinkStats, error) {
	start := time.Now()
	var st LinkStats
	err := s.sh.Tx(ctx, func(tx *sql.Tx) error {
		var sc *linkScope // nil: every handle
		if !full {
			rules, err := sqlindex.KV(ctx, tx, "meta", linkRulesKey)
			if err != nil {
				return err
			}
			queued, err := sqlindex.QueryStrings(ctx, tx, `SELECT handle_id FROM link_queue ORDER BY handle_id`)
			if err != nil {
				return err
			}
			if rules == linkRules {
				if len(queued) == 0 {
					return nil
				}
				if sc, err = neighbourhood(ctx, tx, queued); err != nil {
					return err
				}
			}
		}
		if sc == nil {
			// Every sender, member and direct partner is a handle (writers
			// add them as they go; this repairs what they missed). A group or
			// channel posting as itself is no person: it keeps no link.
			direct := `INSERT OR IGNORE INTO people (id) SELECT id FROM conversations WHERE type = 'direct'`
			opaque := opaqueNetworks()
			if len(opaque) > 0 {
				// #nosec G202 -- only placeholders are concatenated.
				direct += ` AND network NOT IN (` + sqlindex.Placeholders(len(opaque)) + `)`
			}
			if _, err := tx.ExecContext(ctx, direct, sqlindex.Args(opaque)...); err != nil {
				return err
			}
			for _, q := range []string{
				`INSERT OR IGNORE INTO people (id) SELECT DISTINCT sender_id FROM messages WHERE sender_id != ''`,
				`INSERT OR IGNORE INTO people (id) SELECT DISTINCT person_id FROM participants`,
				`DELETE FROM person_links WHERE handle_id IN (SELECT id FROM conversations c WHERE ` + notPerson + `)`,
				`DELETE FROM me_handles WHERE handle_id IN (SELECT id FROM conversations c WHERE ` + notPerson + `)`,
			} {
				if _, err := tx.ExecContext(ctx, q); err != nil {
					return err
				}
			}
			if err := renormalizeIdentifiers(ctx, tx); err != nil {
				return err
			}
		}
		hs, err := loadLinkHandles(ctx, tx, sc)
		if err != nil {
			return err
		}
		st.Handles, st.Full = len(hs), sc == nil
		edges := linkEdges(hs)
		edges = append(edges, nameEdges(hs, edges)...)
		assign := groupHandles(hs, edges, sc.taken(ctx, tx))
		if err := writeLinks(ctx, tx, hs, edges, assign, sc, &st); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM link_queue`); err != nil {
			return err
		}
		return sqlindex.SetKV(ctx, tx, "meta", linkRulesKey, linkRules)
	})
	st.Took = time.Since(start)
	return st, err
}

// linkScope is the part of the handles an incremental run relinks: the
// queued handles and every handle the rules could join them to, or that
// shared a person with them. A nil scope is every handle.
type linkScope struct {
	handles []string        // sorted; includes queued handles that are gone
	persons map[string]bool // the persons their links point to
}

// neighbourhood closes the queued handles under everything that links
// handles: shared phone numbers and emails, the same full name (the new
// and the stored one), the same person (any link status) and, for the
// user's handles, the user's other handles. So the rules, run on the
// scope alone, decide what a run over every handle would. It returns nil
// when the scope gets bigger than maxNeighbourhood.
func neighbourhood(ctx context.Context, tx *sql.Tx, queued []string) (*linkScope, error) {
	sc := &linkScope{persons: map[string]bool{}}
	seen := map[string]bool{}
	var frontier []string
	add := func(ids []string) {
		for _, id := range ids {
			if id != "" && !seen[id] {
				seen[id] = true
				frontier = append(frontier, id)
			}
		}
	}
	add(queued)
	mine := false
	for len(frontier) > 0 {
		if len(seen) > maxNeighbourhood {
			return nil, nil
		}
		ids := sqlindex.JSON(frontier)
		frontier = nil
		var names, values []string
		rows, err := tx.QueryContext(ctx, `SELECT p.id, p.name, p.full_name, EXISTS (SELECT 1 FROM messages m WHERE m.sender_id = p.id AND m.from_me = 1)
			FROM people p WHERE p.id IN (SELECT value FROM json_each(?))`, ids)
		var isMe bool
		if err := sqlindex.Each(rows, err, func(r *sql.Rows) error {
			var id, name, stored string
			var me bool
			if err := r.Scan(&id, &name, &stored, &me); err != nil {
				return err
			}
			for _, f := range []string{fullName(name), stored} {
				if f != "" {
					names = append(names, f)
				}
			}
			if k, v := derivedIdentifiers(id); k == IdentPhone || k == IdentEmail {
				values = append(values, k+"\t"+v)
			}
			isMe = isMe || me
			return nil
		}); err != nil {
			return nil, err
		}
		own, err := sqlindex.QueryStrings(ctx, tx, `SELECT kind || char(9) || value FROM identifiers
			WHERE handle_id IN (SELECT value FROM json_each(?)) AND kind IN ('phone', 'email')`, ids)
		if err != nil {
			return nil, err
		}
		values = append(values, own...)
		persons, err := sqlindex.QueryStrings(ctx, tx, `SELECT DISTINCT person_id FROM person_links WHERE handle_id IN (SELECT value FROM json_each(?))`, ids)
		if err != nil {
			return nil, err
		}
		var newPersons []string
		for _, p := range persons {
			if !sc.persons[p] {
				sc.persons[p] = true
				newPersons = append(newPersons, p)
			}
		}
		for _, q := range []struct {
			query string
			arg   []string
		}{
			// Each value is kind TAB value; the join seeks identifiers_by_value.
			{`SELECT i.handle_id FROM json_each(?) j JOIN identifiers i ON i.kind = substr(j.value, 1, instr(j.value, char(9)) - 1)
				AND i.value = substr(j.value, instr(j.value, char(9)) + 1)`, values},
			{`SELECT handle_id FROM person_links WHERE person_id IN (SELECT value FROM json_each(?))`, newPersons},
			{`SELECT id FROM people WHERE full_name IN (SELECT value FROM json_each(?))`, names},
		} {
			if len(q.arg) == 0 {
				continue
			}
			got, err := sqlindex.QueryStrings(ctx, tx, q.query, sqlindex.JSON(q.arg))
			if err != nil {
				return nil, err
			}
			add(got)
		}
		if isMe && !mine {
			mine = true
			got, err := sqlindex.QueryStrings(ctx, tx, `SELECT handle_id FROM me_handles`)
			if err != nil {
				return nil, err
			}
			add(got)
		}
	}
	sc.handles = slices.Sorted(maps.Keys(seen))
	return sc, nil
}

// notPerson is the condition on a conversation c that its ID, used as a
// handle (a Telegram channel posting in its own name), is not a person.
const notPerson = `c.type IN ('group', 'channel')`

// renormalizeIdentifiers rewrites stored identifiers that the current
// normalizers read differently, and drops those they no longer accept
// (an invalid phone number), so a stricter rule reaches stored values on
// the next full run.
func renormalizeIdentifiers(ctx context.Context, tx *sql.Tx) error {
	type ident struct{ handle, kind, value, source string }
	var fix []ident
	rows, err := tx.QueryContext(ctx, `SELECT handle_id, kind, value, source FROM identifiers WHERE kind IN ('phone', 'email')`)
	if err := sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var i ident
		if err := r.Scan(&i.handle, &i.kind, &i.value, &i.source); err != nil {
			return err
		}
		if NormalizeIdentifier(i.kind, i.value) != i.value {
			fix = append(fix, i)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, i := range fix {
		if _, err := tx.ExecContext(ctx, `DELETE FROM identifiers WHERE handle_id = ? AND kind = ? AND value = ?`, i.handle, i.kind, i.value); err != nil {
			return err
		}
		if v := NormalizeIdentifier(i.kind, i.value); v != "" {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO identifiers (handle_id, kind, value, source) VALUES (?, ?, ?, ?)`, i.handle, i.kind, v, i.source); err != nil {
				return err
			}
		}
	}
	return nil
}

// in is a condition that col (a handle ID column) is in the scope, with
// its argument.
func (sc *linkScope) in(col string) (string, []any) {
	if sc == nil {
		return "1", nil
	}
	return col + " IN (SELECT value FROM json_each(?))", []any{sqlindex.JSON(sc.handles)}
}

// taken reports whether a new person ID is already some person's outside
// the scope; nil for a full run, which sees every person.
func (sc *linkScope) taken(ctx context.Context, tx *sql.Tx) func(string) bool {
	if sc == nil {
		return nil
	}
	return func(id string) bool {
		if sc.persons[id] {
			return false
		}
		var n int
		err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons WHERE id = ?`, id).Scan(&n)
		return err != nil || n > 0
	}
}

func loadLinkHandles(ctx context.Context, tx *sql.Tx, sc *linkScope) ([]*linkHandle, error) {
	var hs []*linkHandle
	idx := map[string]int{}
	cond, args := sc.in("id")
	// #nosec G202 -- only constant SQL fragments are concatenated.
	rows, err := tx.QueryContext(ctx, `SELECT id, name, name_rank, card FROM people
		WHERE `+cond+` AND NOT EXISTS (SELECT 1 FROM conversations c WHERE c.id = people.id AND `+notPerson+`) ORDER BY id`, args...)
	if err := sqlindex.Each(rows, err, func(r *sql.Rows) error {
		h := &linkHandle{rejected: map[string]bool{}}
		if err := r.Scan(&h.id, &h.name, &h.rank, &h.card); err != nil {
			return err
		}
		h.network, h.full = NetworkOf(h.id), fullName(h.name)
		if k, v := derivedIdentifiers(h.id); k != "" {
			h.derived = [2]string{k, v}
			h.idents = append(h.idents, h.derived)
		}
		idx[h.id] = len(hs)
		hs = append(hs, h)
		return nil
	}); err != nil {
		return nil, err
	}
	cond, args = sc.in("handle_id")
	// #nosec G202 -- only constant SQL fragments are concatenated.
	rows, err = tx.QueryContext(ctx, `SELECT handle_id, kind, value FROM identifiers WHERE `+cond+` ORDER BY handle_id, kind, value`, args...)
	if err := sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var id, k, v string
		if err := r.Scan(&id, &k, &v); err != nil {
			return err
		}
		if i, ok := idx[id]; ok && !slices.Contains(hs[i].idents, [2]string{k, v}) {
			hs[i].idents = append(hs[i].idents, [2]string{k, v})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// #nosec G202 -- only constant SQL fragments are concatenated.
	// The user's choices name persons that may have retired since; they
	// apply to the person the retired one lives on as.
	rows, err = tx.QueryContext(ctx, `SELECT handle_id, CASE WHEN status = 'auto' THEN person_id
			ELSE COALESCE((SELECT new_id FROM person_aliases WHERE old_id = person_id), person_id) END, status, method, evidence FROM person_links
		WHERE status IN ('confirmed', 'auto', 'rejected') AND `+cond, args...)
	if err := sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var id, p, status, method, evidence string
		if err := r.Scan(&id, &p, &status, &method, &evidence); err != nil {
			return err
		}
		i, ok := idx[id]
		if !ok {
			return nil
		}
		switch status {
		case LinkConfirmed:
			hs[i].confirmed = p
			hs[i].isolated = method == "split"
		case LinkAuto:
			hs[i].prev, hs[i].prevByName, hs[i].prevEvidence = p, method == "name", evidence
		case LinkRejected:
			hs[i].rejected[p] = true
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// Who talks with the user: the partner of a one-to-one chat, or a member
	// of one or of an email thread the user wrote in. A message deleted
	// later still counts, here as for the user's handles below, so
	// deleting one changes no link.
	tcond, targs := sc.in("p.id")
	// #nosec G202 -- only constant SQL fragments are concatenated.
	talking, err := sqlindex.QueryStrings(ctx, tx, `SELECT id FROM people p WHERE `+tcond+` AND (
		EXISTS (SELECT 1 FROM conversations c WHERE c.id = p.id AND c.type = 'direct')
		OR EXISTS (SELECT 1 FROM participants pa JOIN conversations c ON c.id = pa.conversation_id WHERE pa.person_id = p.id
			AND (c.type = 'direct' OR c.type = 'email' AND EXISTS (SELECT 1 FROM messages m WHERE m.conversation_id = c.id AND m.from_me = 1))))`, targs...)
	if err != nil {
		return nil, err
	}
	for _, id := range talking {
		if i, ok := idx[id]; ok {
			hs[i].talks = true
		}
	}
	// The user's handles: those that sent messages from the user.
	mineQuery := `SELECT DISTINCT sender_id FROM messages WHERE from_me = 1`
	if sc != nil {
		mineQuery = `SELECT value FROM json_each(?) WHERE EXISTS (SELECT 1 FROM messages WHERE sender_id = value AND from_me = 1)`
	}
	mine, err := sqlindex.QueryStrings(ctx, tx, mineQuery, args...)
	if err != nil {
		return nil, err
	}
	for _, id := range mine {
		if i, ok := idx[id]; ok {
			hs[i].me = true
		}
	}
	return hs, nil
}

// linkEdges joins handles (address-book cards among them) that share a
// phone number or email address, and the user's own handles. Two kinds of
// value join no one, as they are not one person's:
//   - a value on the user's cards of three or more people (an office
//     number): full names that share no word (see people);
//   - a value of the user's own on a card that also holds values of someone
//     else (a "Home" card with the user's email and a partner's phone): the
//     card joins the user only when all its values are the user's, or it
//     carries the full name the user goes by on a network (the user's own
//     card, with addresses never written from).
func linkEdges(hs []*linkHandle) (edges []edge) {
	byValue := map[[2]string][]int{}
	mine := map[[2]string]bool{}
	myNames := map[string]bool{}
	for i, h := range hs {
		if h.me && !h.card {
			if f := h.full; f != "" {
				myNames[f] = true
			}
		}
		for _, iv := range h.idents {
			if iv[0] == IdentPhone || iv[0] == IdentEmail {
				byValue[iv] = append(byValue[iv], i)
				if h.me {
					mine[iv] = true
				}
			}
		}
	}
	isMine := func(h *linkHandle) bool {
		if myNames[h.full] {
			return true
		}
		for _, iv := range h.idents {
			if (iv[0] == IdentPhone || iv[0] == IdentEmail) && !mine[iv] {
				return false
			}
		}
		return true
	}
	for _, iv := range slices.SortedFunc(maps.Keys(byValue), func(a, b [2]string) int { return strings.Compare(a[0]+":"+a[1], b[0]+":"+b[1]) }) {
		list := byValue[iv]
		var names []string
		for _, i := range list {
			if f := hs[i].full; f != "" && hs[i].written() {
				names = append(names, f)
			}
		}
		if people(names) >= 3 {
			continue
		}
		if mine[iv] {
			list = slices.DeleteFunc(slices.Clone(list), func(i int) bool { return hs[i].card && !isMine(hs[i]) })
		}
		if len(list) < 2 {
			continue
		}
		// Anchor on a chat handle where there is one, so every card with the
		// value joins the chat handle that has it.
		anchor := list[0]
		for _, i := range list {
			if !hs[i].card {
				anchor = i
				break
			}
		}
		for _, j := range list {
			if j == anchor {
				continue
			}
			edges = append(edges, edge{anchor, j, iv[0], 0.95, iv[1]})
		}
	}
	// The user's own handles are one person.
	first := -1
	for i, h := range hs {
		if h.me {
			if first < 0 {
				first = i
			} else {
				edges = append(edges, edge{first, i, "self", 1, "sent by the user"})
			}
		}
	}
	return edges
}

// people counts the people full names stand for: names that share a word
// ("Alex Rivera", "Sam Alex") may be one person's, so only names
// without a word in common, directly or through another, count apart.
func people(names []string) int {
	parent := map[string]string{}
	find := func(w string) string {
		for parent[w] != w {
			w = parent[w]
		}
		return w
	}
	n := 0
	for _, name := range names {
		var root string
		for _, w := range strings.Fields(name) {
			if _, ok := parent[w]; !ok {
				parent[w] = w
				n++
			}
			if r := find(w); root == "" {
				root = r
			} else if r != root {
				parent[r] = root
				n--
			}
		}
	}
	return n
}

// nameConfidence is the confidence of a link by full name alone.
const nameConfidence = 0.75

// placeholderNames are names networks give accounts they hide; they say
// nothing about who is behind them.
var placeholderNames = map[string]bool{
	"deleted account": true, "facebook user": true, "instagram user": true, "linkedin member": true,
	"whatsapp user": true, "telegram user": true, "unknown user": true, "private user": true,
}

// fullName folds a name for matching; empty unless two or more of its
// words have letters (a masked number such as +37∙∙∙∙12 is no name) and
// it is not a placeholder.
func fullName(name string) string {
	f := FoldName(name)
	words := 0
	for _, w := range strings.Fields(f) {
		if strings.IndexFunc(w, unicode.IsLetter) >= 0 {
			words++
		}
	}
	if words < 2 || placeholderNames[f] {
		return ""
	}
	return f
}

// personName is the name a person goes by. Address-book cards are the
// names the user wrote down, so a card name wins: a full name over a single
// word (a nickname such as "Mom" on one card, "Jane Doe" on the others),
// then the name on the most cards, then the first card. Without a card it
// is the best-ranked handle name, the longest of equals. Telegram calls the
// user's own chat "Saved Messages".
func personName(hs []*linkHandle, members []int) string {
	type score struct{ full, cards int }
	cards := map[string]*score{}
	var order []string
	var name string
	bestRank := -1
	for _, i := range members {
		h := hs[i]
		switch {
		case h.name == "" || h.name == "Saved Messages":
		case h.written():
			s := cards[h.name]
			if s == nil {
				s = &score{}
				if h.full != "" {
					s.full = 1
				}
				cards[h.name] = s
				order = append(order, h.name)
			}
			s.cards++
		case h.rank > bestRank || (h.rank == bestRank && len(h.name) > len(name)):
			name, bestRank = h.name, h.rank
		}
	}
	var best *score
	for _, n := range order {
		if s := cards[n]; best == nil || s.full > best.full || (s.full == best.full && s.cards > best.cards) {
			name, best = n, s
		}
	}
	return name
}

// nameEdges joins people by full name, in one narrow case: exactly two
// people (handles grouped by edges) carry the name, one of them has an
// address-book card with that name (a name the user wrote down, not one a
// stranger chose), the other has no phone number or email at all (a
// Messenger or LinkedIn account, which never share one), both read
// replies, neither is the user or split out by the user, the user rejected
// neither for the other, and joined they would not hold two handles on one
// network. A name link once made is kept (see sticky) until the user
// splits or rejects it, so a stranger with the same name joining a group
// later does not undo it.
func nameEdges(hs []*linkHandle, edges []edge) []edge {
	out := sticky(hs)
	find := unite(hs, append(slices.Clone(edges), out...))
	type group struct {
		members    []int
		names      map[string]bool // full names of its handles
		cardNames  map[string]bool // full names of the cards the user wrote
		cards      bool            // has a card
		nets       map[string]bool // chat networks
		persons    map[string]bool // persons its handles were or are linked to
		identified bool            // has a phone or email
		eligible   bool
	}
	groups := map[int]*group{}
	var roots []int
	for i, h := range hs {
		r := find(i)
		g := groups[r]
		if g == nil {
			g = &group{names: map[string]bool{}, cardNames: map[string]bool{}, nets: map[string]bool{}, persons: map[string]bool{}, eligible: true}
			groups[r] = g
			roots = append(roots, r)
		}
		g.members = append(g.members, i)
		if f := h.full; f != "" {
			g.names[f] = true
			if h.written() {
				g.cardNames[f] = true
			}
		}
		g.cards = g.cards || h.card
		if !h.card {
			g.nets[h.network] = true
			g.eligible = g.eligible && ReadsReplies(h.id)
		}
		g.eligible = g.eligible && !h.me && !h.isolated
		for _, iv := range h.idents {
			g.identified = g.identified || iv[0] == IdentPhone || iv[0] == IdentEmail
		}
		for _, p := range []string{h.prev, h.confirmed} {
			if p != "" {
				g.persons[p] = true
			}
		}
	}
	byName := map[string][]int{}
	for _, r := range roots {
		for f := range groups[r].names {
			byName[f] = append(byName[f], r)
		}
	}
	rejects := func(a, b *group) bool {
		for _, i := range a.members {
			for p := range hs[i].rejected {
				if b.persons[p] {
					return true
				}
			}
		}
		return false
	}
	// Join edge by edge, checking networks on what is joined so far.
	nets := map[int]map[string]bool{}
	for _, r := range roots {
		nets[r] = maps.Clone(groups[r].nets)
	}
	joined := make([]int, len(hs)) // root -> current root of its join
	for i := range joined {
		joined[i] = i
	}
	top := func(r int) int {
		for joined[r] != r {
			r = joined[r]
		}
		return r
	}
	for _, f := range slices.Sorted(maps.Keys(byName)) {
		rs := byName[f]
		if len(rs) != 2 {
			continue // one person, or a name more people carry
		}
		a, b := groups[rs[0]], groups[rs[1]]
		if !a.cardNames[f] {
			a, b = b, a
			rs[0], rs[1] = rs[1], rs[0]
		}
		if !a.cardNames[f] || b.identified || b.cards || !a.eligible || !b.eligible || rejects(a, b) || rejects(b, a) {
			continue
		}
		ta, tb := top(rs[0]), top(rs[1])
		if ta == tb || sharesNetwork(nets[ta], nets[tb]) {
			continue
		}
		maps.Copy(nets[ta], nets[tb])
		joined[tb] = ta
		out = append(out, edge{a.members[0], b.members[0], "name", nameConfidence, f})
	}
	return out
}

// sticky keeps the name links of the last run: each handle linked by name
// is joined again to the first handle of the same person, unless the user
// rejected that person for it.
func sticky(hs []*linkHandle) []edge {
	anchor := map[string]int{} // person -> its first handle
	for i, h := range hs {
		if h.prev != "" && !hasKey(anchor, h.prev) {
			anchor[h.prev] = i
		}
	}
	var out []edge
	for i, h := range hs {
		if !h.prevByName || h.rejected[h.prev] {
			continue
		}
		if j := anchor[h.prev]; j != i {
			out = append(out, edge{j, i, "name", nameConfidence, h.prevEvidence})
		}
	}
	return out
}

// unite joins the handles of edges, unless the user's choices say
// otherwise, and returns each handle's group root. The choices bind whole
// groups, not just an edge's two ends, so no chain of automatic matches
// joins two persons the user confirmed apart, carries a handle to a person
// the user rejected for it, or joins a handle the user split off to
// anything not confirmed with it.
func unite(hs []*linkHandle, edges []edge) func(int) int {
	parent := make([]int, len(hs))
	confirmed := make([]string, len(hs))         // by root
	rejected := make([]map[string]bool, len(hs)) // by root
	isolated := make([]bool, len(hs))            // by root
	for i, h := range hs {
		parent[i], confirmed[i], rejected[i], isolated[i] = i, h.confirmed, h.rejected, h.isolated
	}
	find := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	for _, e := range edges {
		a, b := find(e.a), find(e.b)
		switch {
		case a == b:
			continue
		case (isolated[a] || isolated[b]) && confirmed[a] != confirmed[b]:
			continue
		case confirmed[a] != "" && confirmed[b] != "" && confirmed[a] != confirmed[b]:
			continue
		case rejected[a][confirmed[b]] || rejected[b][confirmed[a]]:
			continue
		}
		parent[a] = b
		confirmed[b] = cmp.Or(confirmed[b], confirmed[a])
		isolated[b] = isolated[b] || isolated[a]
		if len(rejected[a]) > 0 {
			rejected[b] = maps.Clone(rejected[b])
			if rejected[b] == nil {
				rejected[b] = map[string]bool{}
			}
			maps.Copy(rejected[b], rejected[a])
		}
	}
	return find
}

// groupHandles assigns every handle a person ID. A new ID is never one
// that taken (nil: none) reports in use elsewhere, nor one a handle of the
// run was linked to: an ID that retires lives on as an alias, so it must
// never come to mean someone else.
func groupHandles(hs []*linkHandle, edges []edge, taken func(string) bool) []string {
	find := unite(hs, edges)
	held := map[string]bool{}
	for _, h := range hs {
		held[h.prev], held[h.confirmed] = true, true
	}
	isTaken := taken
	taken = func(id string) bool { return held[id] || isTaken != nil && isTaken(id) }
	groups := map[int][]int{}
	for i := range hs {
		r := find(i)
		groups[r] = append(groups[r], i)
	}
	roots := make([]int, 0, len(groups))
	for r := range groups {
		roots = append(roots, r)
	}
	// Bigger groups pick their person ID first, so stable IDs go to them.
	sort.Slice(roots, func(i, j int) bool {
		gi, gj := groups[roots[i]], groups[roots[j]]
		if len(gi) != len(gj) {
			return len(gi) > len(gj)
		}
		return hs[gi[0]].id < hs[gj[0]].id
	})
	assign := make([]string, len(hs))
	used := map[string]bool{}
	for _, r := range roots {
		g := groups[r]
		var confirmed []string
		for _, i := range g {
			if c := hs[i].confirmed; c != "" && !slices.Contains(confirmed, c) {
				confirmed = append(confirmed, c)
			}
		}
		// unite never puts two confirmed persons in one group.
		pid := ""
		if len(confirmed) > 0 {
			pid = confirmed[0]
		} else {
			votes := map[string]int{}
			for _, i := range g {
				if p := hs[i].prev; p != "" && !used[p] {
					votes[p]++
				}
			}
			best := 0
			for p, n := range votes {
				if n > best || (n == best && p < pid) {
					pid, best = p, n
				}
			}
		}
		if pid == "" {
			pid = newPersonID(hs[g[0]].id, used, taken)
		}
		used[pid] = true
		for _, i := range g {
			if assign[i] == "" {
				if hs[i].rejected[pid] {
					assign[i] = newPersonID(hs[i].id, used, taken)
					used[assign[i]] = true
					continue
				}
				assign[i] = pid
			}
		}
	}
	return assign
}

func newPersonID(seed string, used map[string]bool, taken func(string) bool) string {
	for n := 0; ; n++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s#%d", seed, n)))
		id := "p_" + hex.EncodeToString(sum[:6])
		if !used[id] && (taken == nil || !taken(id)) {
			return id
		}
	}
}

// writeLinks stores the outcome for the handles of sc (nil: all): their
// links, persons and aliases, which of them are the user's (me_handles),
// and what the next incremental run looks them up by (full_name, and the
// identifiers their IDs carry).
func writeLinks(ctx context.Context, tx *sql.Tx, hs []*linkHandle, edges []edge, assign []string, sc *linkScope, st *LinkStats) error {
	now := clock.Now().UnixMilli()
	// Evidence per handle: the strongest edge that joined it.
	ev := make([]edge, len(hs))
	for _, e := range edges {
		for _, i := range []int{e.a, e.b} {
			if assign[e.a] == assign[e.b] && e.confidence > ev[i].confidence {
				ev[i] = e
			}
		}
	}
	// The automatic links (auto and possible) are recomputed; the user's
	// (confirmed and rejected) stay, and an automatic link never replaces
	// one. Only links that differ from the stored ones are written.
	type linkKey struct{ handle, person string }
	type linkRow struct {
		status, method string
		confidence     float64
		evidence       string
	}
	have := map[linkKey]linkRow{}
	cond, args := sc.in("handle_id")
	// #nosec G202 -- only constant SQL fragments are concatenated.
	rows, err := tx.QueryContext(ctx, `SELECT handle_id, person_id, status, method, confidence, evidence FROM person_links WHERE `+cond, args...)
	if err := sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var k linkKey
		var l linkRow
		if err := r.Scan(&k.handle, &k.person, &l.status, &l.method, &l.confidence, &l.evidence); err != nil {
			return err
		}
		have[k] = l
		return nil
	}); err != nil {
		return err
	}
	automatic := func(status string) bool { return status == LinkAuto || status == LinkPossible }
	want := map[linkKey]linkRow{}
	var order []linkKey
	addLink := func(k linkKey, l linkRow) {
		if cur, ok := have[k]; ok && !automatic(cur.status) {
			return
		}
		if !hasKey(want, k) {
			want[k] = l
			order = append(order, k)
		}
	}
	members := map[string][]int{}
	for i, h := range hs {
		p := assign[i]
		members[p] = append(members[p], i)
		if h.confirmed == p {
			continue
		}
		method, conf, evidence := "single", 1.0, ""
		if ev[i].method != "" {
			method, conf, evidence = ev[i].method, ev[i].confidence, ev[i].evidence
		}
		addLink(linkKey{h.id, p}, linkRow{LinkAuto, method, conf, evidence})
	}
	type pinfo struct {
		name  string
		names map[string]bool // full names of the person and its handles
		me    bool
		nets  map[string]bool // chat networks
		tier  string
	}
	infos := map[string]*pinfo{}
	for _, p := range slices.Sorted(maps.Keys(members)) {
		pi := &pinfo{name: personName(hs, members[p]), nets: map[string]bool{}, names: map[string]bool{}, tier: TierAcquaintance}
		for _, i := range members[p] {
			h := hs[i]
			if !h.card {
				pi.nets[h.network] = true
			}
			pi.me = pi.me || h.me
			if h.me || h.written() || h.talks || h.confirmed == p {
				pi.tier = TierContact
			}
			if f := h.full; f != "" {
				pi.names[f] = true
			}
		}
		infos[p] = pi
		st.Persons++
		if len(pi.nets) > 1 {
			st.Linked++
		}
	}
	// Suggestions: the same full name on persons that don't share a
	// network, never for the user.
	suggested := map[[2]string]bool{}
	possible := func(a, b, method, evidence string, conf float64) {
		if a == b || suggested[[2]string{a, b}] || infos[a].me || infos[b].me {
			return
		}
		suggested[[2]string{a, b}] = true
		for _, i := range members[a] {
			if !hs[i].rejected[b] {
				addLink(linkKey{hs[i].id, b}, linkRow{LinkPossible, method, conf, evidence})
				st.Possible++
			}
		}
	}
	byName := map[string][]string{}
	for _, p := range slices.Sorted(maps.Keys(infos)) {
		for f := range infos[p].names {
			byName[f] = append(byName[f], p)
		}
	}
	for _, f := range slices.Sorted(maps.Keys(byName)) {
		ps := byName[f]
		if len(ps) < 2 || len(ps) > 4 {
			continue // a common name shared by many people is no evidence
		}
		for _, a := range ps {
			for _, b := range ps {
				if a != b && !sharesNetwork(infos[a].nets, infos[b].nets) {
					possible(a, b, "name", infos[a].name, 0.6)
				}
			}
		}
	}
	for k, l := range have {
		if automatic(l.status) && !hasKey(want, k) {
			if _, err := tx.ExecContext(ctx, `DELETE FROM person_links WHERE handle_id = ? AND person_id = ?`, k.handle, k.person); err != nil {
				return err
			}
		}
	}
	for _, k := range order {
		l := want[k]
		if cur, ok := have[k]; ok && cur == l {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_links (handle_id, person_id, status, method, confidence, evidence, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (handle_id, person_id) DO UPDATE SET status = excluded.status, method = excluded.method, confidence = excluded.confidence,
				evidence = excluded.evidence, updated_at = excluded.updated_at`, k.handle, k.person, l.status, l.method, l.confidence, l.evidence, now); err != nil {
			return err
		}
	}
	// A person that is gone lives on as an alias of the person most of its
	// handles went to.
	moved := map[string]map[string]int{}
	for i, h := range hs {
		if h.prev != "" && infos[h.prev] == nil {
			if moved[h.prev] == nil {
				moved[h.prev] = map[string]int{}
			}
			moved[h.prev][assign[i]]++
		}
	}
	for _, old := range slices.Sorted(maps.Keys(moved)) {
		to, best := "", 0
		for _, p := range slices.Sorted(maps.Keys(moved[old])) {
			if n := moved[old][p]; n > best {
				to, best = p, n
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_aliases (old_id, new_id) VALUES (?, ?) ON CONFLICT (old_id) DO UPDATE SET new_id = excluded.new_id`, old, to); err != nil {
			return err
		}
	}
	// A live person is no one's alias, and a person without handles is gone.
	if _, err := tx.ExecContext(ctx, `DELETE FROM person_aliases WHERE old_id IN (SELECT value FROM json_each(?))`, sqlindex.JSON(slices.Collect(maps.Keys(infos)))); err != nil {
		return err
	}
	gone := `DELETE FROM persons WHERE NOT EXISTS (SELECT 1 FROM person_links l WHERE l.person_id = persons.id AND l.status IN ('confirmed', 'auto'))`
	var goneArgs []any
	if sc != nil {
		gone += ` AND id IN (SELECT value FROM json_each(?))`
		goneArgs = append(goneArgs, sqlindex.JSON(slices.Collect(maps.Keys(sc.persons))))
	}
	if _, err := tx.ExecContext(ctx, gone, goneArgs...); err != nil {
		return err
	}
	for p, pi := range infos {
		if _, err := tx.ExecContext(ctx, `INSERT INTO persons (id, name, is_me, tier, updated_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET name = excluded.name, is_me = excluded.is_me, tier = excluded.tier, updated_at = excluded.updated_at
			WHERE persons.name != excluded.name OR persons.is_me != excluded.is_me OR persons.tier != excluded.tier`, p, pi.name, sqlindex.B2I(pi.me), pi.tier, now); err != nil {
			return err
		}
	}
	// #nosec G202 -- only constant SQL fragments are concatenated.
	if _, err := tx.ExecContext(ctx, `DELETE FROM me_handles WHERE `+cond, args...); err != nil {
		return err
	}
	for i, h := range hs {
		if infos[assign[i]].me {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO me_handles (handle_id) VALUES (?)`, h.id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE people SET full_name = ? WHERE id = ? AND full_name != ?`, h.full, h.id, h.full); err != nil {
			return err
		}
		if h.derived[0] != "" {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO identifiers (handle_id, kind, value, source) VALUES (?, ?, ?, ?)`, h.id, h.derived[0], h.derived[1], h.network); err != nil {
				return err
			}
		}
	}
	return nil
}

func sharesNetwork(a, b map[string]bool) bool {
	for n := range a {
		if b[n] {
			return true
		}
	}
	return false
}

// linkPoll is how often KeepLinked looks for queued handles.
const linkPoll = 5 * time.Second

// KeepLinked keeps person links current in the background until ctx ends:
// every linkPoll it relinks the handles writers queued (see queueLink).
// Lookups only read the links, so a read never pays for linking; manual
// link changes (ChangeLinks) link at once.
func (s *Store) KeepLinked(ctx context.Context, log *slog.Logger) {
	for {
		if st, err := s.linkQueued(ctx); err != nil && ctx.Err() == nil {
			log.Warn("linking people failed", "err", err)
		} else if st.Full {
			log.Info("relinked every handle (rules changed or a large neighbourhood)", "handles", st.Handles, "took", st.Took)
		} else if st.Handles > 0 {
			log.Debug("linked people", "handles", st.Handles, "took", st.Took)
		}
		if !clock.Sleep(ctx, linkPoll) {
			return
		}
	}
}

package messaging

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// People across networks. A handle is one identity on one network (a row
// of the people table, e.g. whatsapp:3725…@s.whatsapp.net). A person is the
// human behind one or more handles. Every handle belongs to exactly one
// person through a confirmed or auto link; possible links are name-only
// suggestions, and rejected links are the user's "not the same person",
// which the linker never proposes again.

// Link statuses.
const (
	LinkConfirmed = "confirmed"
	LinkAuto      = "auto"
	LinkPossible  = "possible"
	LinkRejected  = "rejected"
)

const peopleSchema = `
CREATE TABLE IF NOT EXISTS identifiers (
	handle_id TEXT NOT NULL,
	kind      TEXT NOT NULL,
	value     TEXT NOT NULL,
	source    TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (handle_id, kind, value)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS identifiers_by_value ON identifiers (kind, value);
CREATE TABLE IF NOT EXISTS persons (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL DEFAULT '',
	is_me      INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS person_links (
	handle_id  TEXT NOT NULL,
	person_id  TEXT NOT NULL,
	status     TEXT NOT NULL,
	method     TEXT NOT NULL,
	confidence REAL NOT NULL,
	evidence   TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (handle_id, person_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS person_links_by_person ON person_links (person_id);
CREATE TABLE IF NOT EXISTS contact_cards (
	card_id TEXT NOT NULL,
	name    TEXT NOT NULL DEFAULT '',
	kind    TEXT NOT NULL,
	value   TEXT NOT NULL,
	PRIMARY KEY (card_id, kind, value)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS contact_cards_by_value ON contact_cards (kind, value);
`

// HandleIDs lists the handles (not cards) whose IDs start with prefix
// and end with suffix, such as WhatsApp's LID handles ("whatsapp:", "@lid").
func (s *Store) HandleIDs(ctx context.Context, prefix, suffix string) ([]string, error) {
	return sqlindex.QueryStrings(ctx, s.db, `SELECT id FROM people WHERE card = 0 AND id LIKE ? ESCAPE '\' ORDER BY id`,
		sqlindex.LikeEscape(prefix)+"%"+sqlindex.LikeEscape(suffix))
}

// AddIdentifier records that handleID has a phone number, email address or
// username, as reported by its connector. Invalid values are ignored.
func (s *Store) AddIdentifier(ctx context.Context, handleID, kind, value, source string) error {
	if NormalizeIdentifier(kind, value) == "" || handleID == "" {
		return nil
	}
	return s.Batch(ctx, func(b *Batch) error { return b.AddIdentifier(ctx, handleID, kind, value, source) })
}

// AddIdentifier records that handleID has a phone number, email address or
// username, as reported by its connector. Invalid values are ignored.
func (b *Batch) AddIdentifier(ctx context.Context, handleID, kind, value, source string) error {
	v := NormalizeIdentifier(kind, value)
	if v == "" || handleID == "" {
		return nil
	}
	res, err := b.tx.ExecContext(ctx, `INSERT OR IGNORE INTO identifiers (handle_id, kind, value, source) VALUES (?, ?, ?, ?)`, handleID, kind, v, source)
	return queueLinkIf(ctx, b.tx, res, err, handleID)
}

// Linking reads handles (people rows, message senders, members and direct
// partners), their names and identifiers, address-book cards and manual
// links. A writer that changes any of them for a handle queues the handle
// in link_queue, in the same transaction; the linker relinks only the
// queued handles and their neighbourhood (see KeepLinked). A message from
// a known sender, or a name or identifier already known, queues nothing.

// queueLink queues handles whose link inputs changed.
func queueLink(ctx context.Context, tx *sql.Tx, ids ...string) error {
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO link_queue (handle_id) VALUES (?)`, id); err != nil {
			return err
		}
	}
	return nil
}

// queueLinkIf queues handle id when a statement's result (res, err as it
// returned them) changed a row.
func queueLinkIf(ctx context.Context, tx *sql.Tx, res sql.Result, err error, id string) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return queueLink(ctx, tx, id)
	}
	return nil
}

// ContactCard is one address-book entry of a contact-source account.
type ContactCard struct {
	// ID is unique and stable within the account.
	ID   string
	Name string
	// Organization is the card's company or organisation.
	Organization string
	Phones       []string
	Emails       []string
	// Suggested marks a card the provider made by itself from mail the
	// user exchanged (Google's other contacts), not one the user saved: its
	// name is the one the sender chose, so it ranks as such (RankPushName)
	// and does not make its person a contact.
	Suggested bool
}

// CardID is the handle ID of card id in a contact-source account.
func CardID(accountID, id string) string { return accountID + "/" + id }

// SetContactCards replaces the cards of one contact-source account
// (<source>:<account>, e.g. applecontacts:3F2A…). Each card is a handle,
// named like the card, with the card's organisation and its phones and
// emails as identifiers.
func (b *Batch) SetContactCards(ctx context.Context, accountID string, cards []ContactCard) error {
	want := map[string]*storedCard{}
	for _, c := range cards {
		id := CardID(accountID, c.ID)
		w := want[id]
		if w == nil {
			w = &storedCard{name: c.Name, org: strings.TrimSpace(c.Organization), rank: RankContact}
			if c.Suggested {
				w.rank = RankPushName
			}
			want[id] = w
		}
		add := func(kind, raw string) {
			if v := NormalizeIdentifier(kind, raw); v != "" && !slices.Contains(w.idents, Identifier{kind, v}) {
				w.idents = append(w.idents, Identifier{kind, v})
			}
		}
		for _, p := range c.Phones {
			add(IdentPhone, p)
		}
		for _, e := range c.Emails {
			add(IdentEmail, e)
		}
		slices.SortFunc(w.idents, func(a, b Identifier) int { return strings.Compare(a.Kind+":"+a.Value, b.Kind+":"+b.Value) })
	}
	have, err := b.cards(ctx, sqlindex.LikeEscape(accountID+"/")+"%")
	if err != nil {
		return err
	}
	for id := range have {
		if want[id] == nil {
			if err := b.dropCard(ctx, id); err != nil {
				return err
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(want)) {
		w := want[id]
		h, ok := have[id]
		if ok && h.name == w.name && h.rank == w.rank && slices.Equal(h.idents, w.idents) {
			if h.org != w.org { // not a linking input
				if err := stateExec(ctx, b.tx, `UPDATE people SET organization = ? WHERE id = ?`, w.org, id); err != nil {
					return err
				}
			}
			continue
		}
		if err := queueLink(ctx, b.tx, id); err != nil {
			return err
		}
		if _, err := b.tx.ExecContext(ctx, `INSERT INTO people (id, name, name_rank, card, organization) VALUES (?, ?, ?, 1, ?)
			ON CONFLICT (id) DO UPDATE SET name = excluded.name, name_rank = excluded.name_rank, card = 1, organization = excluded.organization`, id, w.name, w.rank, w.org); err != nil {
			return err
		}
		if _, err := b.tx.ExecContext(ctx, `DELETE FROM identifiers WHERE handle_id = ?`, id); err != nil {
			return err
		}
		for _, i := range w.idents {
			if _, err := b.tx.ExecContext(ctx, `INSERT INTO identifiers (handle_id, kind, value, source) VALUES (?, ?, ?, ?)`, id, i.Kind, i.Value, NetworkOf(id)); err != nil {
				return err
			}
		}
	}
	return nil
}

// KeepContactAccounts removes the cards of source's accounts other than
// keep (account IDs): accounts the source no longer has. Call it only
// after reading every account the source has.
func (b *Batch) KeepContactAccounts(ctx context.Context, source string, keep []string) error {
	have, err := b.cards(ctx, sqlindex.LikeEscape(source+":")+"%")
	if err != nil {
		return err
	}
	if _, err := b.tx.ExecContext(ctx, `DELETE FROM accounts WHERE source = ? AND id NOT IN (`+sqlindex.Placeholders(len(keep)+1)+`)`, // #nosec G202 -- placeholders only
		append([]any{source, ""}, sqlindex.Args(keep)...)...); err != nil {
		return err
	}
	for id := range have {
		acct, _, _ := strings.Cut(id, "/")
		if !slices.Contains(keep, acct) {
			if err := b.dropCard(ctx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// ReplaceContactCards stores the account and its complete card snapshot
// together. A failed replacement leaves the previous snapshot intact.
func (s *Store) ReplaceContactCards(ctx context.Context, account sources.Account, cards []ContactCard) error {
	return s.Batch(ctx, func(b *Batch) error {
		if err := sqlindex.PutAccount(ctx, b.tx, account); err != nil {
			return err
		}
		return b.SetContactCards(ctx, account.ID, cards)
	})
}

// ContactAccounts returns the accounts of the contact sources, by ID.
func (s *Store) ContactAccounts(ctx context.Context) ([]sources.Account, error) {
	return sqlindex.Accounts(ctx, s.db)
}

// CardCounts returns how many cards each contact-source account has.
func (s *Store) CardCounts(ctx context.Context) (map[string]int, error) {
	out := map[string]int{}
	rows, err := s.db.QueryContext(ctx, `SELECT substr(id, 1, instr(id, '/') - 1), COUNT(*) FROM people WHERE card = 1 GROUP BY 1`)
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var a string
		var n int
		if err := r.Scan(&a, &n); err != nil {
			return err
		}
		out[a] = n
		return nil
	})
	return out, err
}

type storedCard struct {
	name, org string
	rank      int
	idents    []Identifier
}

// cards returns the card handles whose IDs match the LIKE pattern.
func (b *Batch) cards(ctx context.Context, pattern string) (map[string]*storedCard, error) {
	out := map[string]*storedCard{}
	rows, err := b.tx.QueryContext(ctx, `SELECT p.id, p.name, p.name_rank, p.organization, COALESCE(i.kind, ''), COALESCE(i.value, '') FROM people p
		LEFT JOIN identifiers i ON i.handle_id = p.id
		WHERE p.card = 1 AND p.id LIKE ? ESCAPE '\' ORDER BY p.id, i.kind, i.value`, pattern)
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var id, name, org, k, v string
		var rank int
		if err := r.Scan(&id, &name, &rank, &org, &k, &v); err != nil {
			return err
		}
		c := out[id]
		if c == nil {
			c = &storedCard{name: name, org: org, rank: rank}
			out[id] = c
		}
		if k != "" {
			c.idents = append(c.idents, Identifier{k, v})
		}
		return nil
	})
	return out, err
}

// dropCard deletes a card; the linker then drops its links.
func (b *Batch) dropCard(ctx context.Context, id string) error {
	if err := queueLink(ctx, b.tx, id); err != nil {
		return err
	}
	for _, q := range []string{`DELETE FROM identifiers WHERE handle_id = ?`, `DELETE FROM people WHERE id = ?`} {
		if _, err := b.tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

func hasKey[K comparable, V any](m map[K]V, k K) bool {
	_, ok := m[k]
	return ok
}

// LinkAction is a manual change to how handles map to persons.
type LinkAction string

// Link actions.
const (
	// LinkMerge puts the handles under one person (the first handle's, or
	// PersonID when given) and confirms it.
	LinkMerge LinkAction = "merge"
	// LinkSplit takes the handles out of their person into a person of their own.
	LinkSplit LinkAction = "split"
	// LinkReject records that the handles are not PersonID.
	LinkReject LinkAction = "reject"
	// LinkReset forgets manual decisions about the handles.
	LinkReset LinkAction = "reset"
)

// ChangeLinks applies a manual decision and relinks what it touches. It returns the person
// IDs the handles belong to afterwards.
func (s *Store) ChangeLinks(ctx context.Context, action LinkAction, handleIDs []string, personID string) (map[string]string, error) {
	if len(handleIDs) == 0 {
		return nil, api.Invalid("give at least one handle ID")
	}
	now := clock.Now().UnixMilli()
	err := s.sh.Tx(ctx, func(tx *sql.Tx) error {
		for _, h := range handleIDs {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM people WHERE id = ?`, h).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return api.NotFound("handle %q not found", h)
			}
		}
		if personID != "" {
			// A retired ID (from an older answer, or one another store
			// kept) means the person it lives on as; an unknown one is an
			// error, never a new person.
			p, err := resolvePerson(ctx, tx, personID)
			if err != nil {
				return err
			}
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons WHERE id = ?`, p).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return api.NotFound("contact %q not found", personID)
			}
			personID = p
		}
		current := func(h string) (string, error) { return personOfHandle(ctx, tx, h) }
		// unconfirm turns a handle's confirmed link back into an automatic
		// one: the linker then still knows the person it was in, so that
		// person, if it retires, lives on as an alias.
		unconfirm := func(h string) error {
			for _, q := range []string{
				`DELETE FROM person_links WHERE handle_id = ?1 AND status = 'auto' AND EXISTS (SELECT 1 FROM person_links c WHERE c.handle_id = ?1 AND c.status = 'confirmed')`,
				`UPDATE person_links SET status = 'auto', method = 'single' WHERE handle_id = ? AND status = 'confirmed'`,
			} {
				if _, err := tx.ExecContext(ctx, q, h); err != nil {
					return err
				}
			}
			return nil
		}
		set := func(h, p, status, method string) error {
			if status != LinkRejected {
				if err := unconfirm(h); err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO person_links (handle_id, person_id, status, method, confidence, updated_at) VALUES (?, ?, ?, ?, 1, ?)
				ON CONFLICT (handle_id, person_id) DO UPDATE SET status = excluded.status, method = excluded.method, confidence = 1, updated_at = excluded.updated_at`, h, p, status, method, now)
			return err
		}
		switch action {
		case LinkMerge:
			target := personID
			if target == "" {
				p, err := current(handleIDs[0])
				if err != nil {
					return err
				}
				target = p
			}
			if target == "" {
				target = newPersonID(handleIDs[0], map[string]bool{}, nil)
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO persons (id, updated_at) VALUES (?, ?)`, target, now); err != nil {
				return err
			}
			for _, h := range handleIDs {
				if _, err := tx.ExecContext(ctx, `DELETE FROM person_links WHERE handle_id = ? AND person_id = ? AND status = 'rejected'`, h, target); err != nil {
					return err
				}
				if err := set(h, target, LinkConfirmed, "manual"); err != nil {
					return err
				}
			}
		case LinkSplit:
			own := newPersonID(handleIDs[0]+"#split", map[string]bool{}, nil)
			for _, h := range handleIDs {
				p, err := current(h)
				if err != nil {
					return err
				}
				if p != "" && p != own {
					if err := set(h, p, LinkRejected, "manual"); err != nil {
						return err
					}
				}
				if err := set(h, own, LinkConfirmed, "split"); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO persons (id, updated_at) VALUES (?, ?)`, own, now); err != nil {
				return err
			}
		case LinkReject:
			if personID == "" {
				return api.Invalid("reject needs person_id: the person these handles are not")
			}
			for _, h := range handleIDs {
				if _, err := tx.ExecContext(ctx, `DELETE FROM person_links WHERE handle_id = ? AND person_id = ? AND status = 'confirmed'`, h, personID); err != nil {
					return err
				}
				if err := set(h, personID, LinkRejected, "manual"); err != nil {
					return err
				}
			}
		case LinkReset:
			for _, h := range handleIDs {
				if err := unconfirm(h); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM person_links WHERE handle_id = ? AND status = 'rejected'`, h); err != nil {
					return err
				}
			}
		default:
			return api.Invalid("unknown action %q; use merge, split, reject or reset", action)
		}
		return queueLink(ctx, tx, handleIDs...)
	})
	if err != nil {
		return nil, err
	}
	if _, err := s.linkQueued(ctx); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, h := range handleIDs {
		p, err := personOfHandle(ctx, s.db, h)
		if err != nil {
			return nil, err
		}
		out[h] = p
	}
	return out, nil
}

// --- lookup ---

// Handle is one identity of a person on one network.
type Handle struct {
	ID          string
	Network     string
	Name        string
	Identifiers []Identifier
	Status      string // confirmed or auto
	Method      string // manual, split, phone, email, name, self or single
	Confidence  float64
	// Card is true for an address-book card (see SetContactCards).
	Card bool
}

// Identifier is a phone number, email or username of a handle.
type Identifier struct {
	Kind  string
	Value string
}

// PossibleMatch is a person that might be the same human, by name only.
type PossibleMatch struct {
	PersonID string
	Name     string
	Networks []string
}

// Person is a human across networks.
type Person struct {
	ID   string
	Name string
	IsMe bool
	// Tier is TierContact or TierAcquaintance.
	Tier string
	// Organization is the one the user set, else the first linked card's.
	Organization string
	Handles      []Handle
	Possible     []PossibleMatch
}

// hit is how well a person matched a lookup.
type hit struct {
	score   float64
	matched string
}

// matchPeople scores the persons that a name (accent-, case- and
// typo-tolerant), phone number (any format), email, username, handle ID or
// person ID matches, through their handles on the networks allowed passes.
func (s *Store) matchPeople(ctx context.Context, text string, allowed func(network string) bool) (map[string]hit, error) {
	persons := map[string]hit{}
	addPerson := func(p string, sc float64, matched string) {
		if p != "" && sc > persons[p].score {
			persons[p] = hit{sc, matched}
		}
	}
	personOf := func(handle string) string {
		p, _ := personOfHandle(ctx, s.db, handle)
		return p
	}
	// Exact IDs.
	if strings.HasPrefix(text, "p_") {
		id, err := s.ResolvePerson(ctx, text)
		if err != nil {
			return nil, err
		}
		addPerson(id, 1, "id")
	} else if isHandleID(text) {
		if allowed(NetworkOf(text)) {
			addPerson(personOf(text), 1, "id")
		}
	}
	// Phone, email, username.
	idents := map[string]string{}
	if strings.Contains(text, "@") && !strings.HasPrefix(text, "@") {
		if e := NormalizeEmail(text); e != "" {
			idents[IdentEmail] = e
		}
	} else if strings.HasPrefix(text, "@") {
		idents[IdentUsername] = NormalizeIdentifier(IdentUsername, text)
	} else if p := NormalizePhone(text); p != "" && strings.Trim(text, "+0123456789 ()-.") == "" {
		idents[IdentPhone] = p
	}
	for kind, v := range idents {
		hs, err := s.handlesWithIdentifier(ctx, kind, v)
		if err != nil {
			return nil, err
		}
		for _, h := range hs {
			if allowed(NetworkOf(h)) {
				addPerson(personOf(h), 1, kind)
			}
		}
		if kind == IdentPhone {
			// Local formats that didn't normalise the same way: the last 8 digits.
			digits := strings.TrimLeft(v, "+")
			if len(digits) >= 8 {
				hs, err := s.handlesWithPhoneSuffix(ctx, digits[len(digits)-8:])
				if err != nil {
					return nil, err
				}
				for _, h := range hs {
					if allowed(NetworkOf(h)) {
						addPerson(personOf(h), 0.8, kind)
					}
				}
			}
		}
	}
	if len(idents) > 0 {
		return persons, nil
	}
	// Names of persons and of their handles.
	folded := FoldName(strings.TrimPrefix(text, "@"))
	rows, err := s.db.QueryContext(ctx, `SELECT l.person_id, pe.id, pe.name, COALESCE(ps.name, '') FROM people pe
		JOIN person_links l ON l.handle_id = pe.id AND l.status IN ('confirmed', 'auto')
		LEFT JOIN persons ps ON ps.id = l.person_id`)
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var pid, hid, hname, pname string
		if err := r.Scan(&pid, &hid, &hname, &pname); err != nil {
			return err
		}
		if !allowed(NetworkOf(hid)) {
			return nil
		}
		if sc := max(nameScore(folded, FoldName(hname)), nameScore(folded, FoldName(pname))); sc > 0 {
			addPerson(pid, sc, "name")
		}
		return nil
	})
	return persons, err
}

func (s *Store) handlesWithIdentifier(ctx context.Context, kind, value string) ([]string, error) {
	// The linker stores the identifiers handle IDs carry too.
	return sqlindex.QueryStrings(ctx, s.db, `SELECT handle_id FROM identifiers WHERE kind = ? AND value = ?`, kind, value)
}

func (s *Store) handlesWithPhoneSuffix(ctx context.Context, suffix string) ([]string, error) {
	return sqlindex.QueryStrings(ctx, s.db, `SELECT handle_id FROM identifiers WHERE kind = 'phone' AND value LIKE ?`, "%"+suffix)
}

// GetPerson returns a person with its handles (only on networks, when
// given) and possible name matches.
func (s *Store) GetPerson(ctx context.Context, id string, networks []string) (Person, error) {
	id, err := s.ResolvePerson(ctx, id)
	p := Person{ID: id}
	if err != nil {
		return p, err
	}
	var me int
	err = s.db.QueryRowContext(ctx, `SELECT name, is_me, tier FROM persons WHERE id = ?`, id).Scan(&p.Name, &me, &p.Tier)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	p.IsMe = me == 1
	if p.Organization, err = s.organization(ctx, id); err != nil {
		return p, err
	}
	allowed := func(network string) bool { return len(networks) == 0 || slices.Contains(networks, network) }
	rows, err := s.db.QueryContext(ctx, `SELECT l.handle_id, COALESCE(pe.name, ''), l.status, l.method, l.confidence, COALESCE(pe.card, 0) FROM person_links l
		LEFT JOIN people pe ON pe.id = l.handle_id WHERE l.person_id = ? AND l.status IN ('confirmed', 'auto') ORDER BY l.handle_id`, id)
	if err := sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var h Handle
		if err := r.Scan(&h.ID, &h.Name, &h.Status, &h.Method, &h.Confidence, &h.Card); err != nil {
			return err
		}
		h.Network = NetworkOf(h.ID)
		if allowed(h.Network) {
			p.Handles = append(p.Handles, h)
		}
		return nil
	}); err != nil {
		return p, err
	}
	byHandle := map[string]int{}
	for i := range p.Handles {
		h := &p.Handles[i]
		byHandle[h.ID] = i
		if k, v := derivedIdentifiers(h.ID); k != "" {
			h.Identifiers = append(h.Identifiers, Identifier{k, v})
		}
	}
	for chunk := range slices.Chunk(slices.Collect(maps.Keys(byHandle)), 500) {
		// #nosec G202 -- only placeholders are concatenated.
		rows, err := s.db.QueryContext(ctx, `SELECT handle_id, kind, value FROM identifiers WHERE handle_id IN (`+sqlindex.Placeholders(len(chunk))+`)
			ORDER BY handle_id, kind, value`, sqlindex.Args(chunk)...)
		if err := sqlindex.Each(rows, err, func(r *sql.Rows) error {
			var id string
			var idf Identifier
			if err := r.Scan(&id, &idf.Kind, &idf.Value); err != nil {
				return err
			}
			if h := &p.Handles[byHandle[id]]; !slices.Contains(h.Identifiers, idf) {
				h.Identifiers = append(h.Identifiers, idf)
			}
			return nil
		}); err != nil {
			return p, err
		}
	}
	rows, err = s.db.QueryContext(ctx, `SELECT DISTINCT l.person_id, COALESCE(ps.name, '') FROM person_links l JOIN person_links mine ON mine.handle_id = l.handle_id
		LEFT JOIN persons ps ON ps.id = l.person_id
		WHERE mine.person_id = ? AND mine.status IN ('confirmed', 'auto') AND l.status = 'possible'`, id)
	if p.Possible, err = sqlindex.Collect(rows, err, func(r sqlindex.Scanner) (PossibleMatch, error) {
		var m PossibleMatch
		err := r.Scan(&m.PersonID, &m.Name)
		return m, err
	}); err != nil {
		return p, err
	}
	for i := range p.Possible {
		nets, err := s.personNetworks(ctx, p.Possible[i].PersonID)
		if err != nil {
			return p, err
		}
		p.Possible[i].Networks = nets
	}
	return p, nil
}

// ResolvePerson follows the aliases of a person ID that a merge retired
// to the person it became; any other ID comes back as it is.
func (s *Store) ResolvePerson(ctx context.Context, id string) (string, error) {
	return resolvePerson(ctx, s.db, id)
}

// Only confirmed and automatic links establish identity. If both exist, use
// the confirmed link even when that person's record is missing.
const preferredPersonLink = `status IN ('confirmed', 'auto') ORDER BY status = 'confirmed' DESC LIMIT 1`

// personOfHandle is the person a handle is linked to, or "" when it is
// not (a group or channel posting as itself).
func personOfHandle(ctx context.Context, q sqlindex.RowQuerier, handle string) (string, error) {
	var p string
	err := q.QueryRowContext(ctx, `SELECT person_id FROM person_links WHERE handle_id = ? AND `+preferredPersonLink, handle).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return p, err
}

func resolvePerson(ctx context.Context, q sqlindex.RowQuerier, id string) (string, error) {
	for range 8 {
		var next string
		err := q.QueryRowContext(ctx, `SELECT a.new_id FROM person_aliases a WHERE a.old_id = ? AND NOT EXISTS (SELECT 1 FROM persons WHERE id = a.old_id)`, id).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			return id, nil
		}
		if err != nil {
			return id, err
		}
		id = next
	}
	return id, nil
}

func (s *Store) personNetworks(ctx context.Context, personID string) ([]string, error) {
	hs, err := sqlindex.QueryStrings(ctx, s.db, `SELECT handle_id FROM person_links WHERE person_id = ? AND status IN ('confirmed', 'auto')`, personID)
	if err != nil {
		return nil, err
	}
	var nets []string
	for _, h := range hs {
		if n := NetworkOf(h); !slices.Contains(nets, n) {
			nets = append(nets, n)
		}
	}
	sort.Strings(nets)
	return nets, nil
}

// --- conversations with a person ---

// PersonScope is the set of handles and conversations a contact filter
// selects.
type PersonScope struct {
	Person  Person
	Handles []string
	// Direct are one-to-one conversations with the person.
	Direct []string
	// Groups are group conversations the person is a member of.
	Groups []string
}

// ScopeFor resolves a person (ID, handle, name, phone, email) to their
// handles and conversations on networks (all when empty). An ambiguous name
// is an error listing the candidates.
func (s *Store) ScopeFor(ctx context.Context, person string, networks []string) (PersonScope, error) {
	var sc PersonScope
	ms, err := s.FindPeople(ctx, PeopleQuery{Text: person, Networks: networks, Limit: 5})
	if err != nil {
		return sc, err
	}
	if len(ms) == 0 {
		return sc, api.NotFound("no person matches %q; try another spelling, a phone number or an email", person)
	}
	if len(ms) > 1 && ms[1].Score >= ms[0].Score && ms[0].Matched == "name" {
		var names []string
		for _, m := range ms {
			names = append(names, fmt.Sprintf("%s (%s)", m.Name, m.ID))
		}
		return sc, api.Invalid("%q matches several people: %s; pass one of the person IDs", person, strings.Join(names, ", "))
	}
	sc.Person = ms[0].Person
	return sc, s.scope(ctx, &sc)
}

// ScopeOf is the scope of a person already looked up (with FindPeople or
// GetPerson on the same networks): their handles and conversations.
func (s *Store) ScopeOf(ctx context.Context, p Person) (PersonScope, error) {
	sc := PersonScope{Person: p}
	return sc, s.scope(ctx, &sc)
}

// scope fills in the handles and conversations of sc's person.
func (s *Store) scope(ctx context.Context, sc *PersonScope) error {
	for _, h := range sc.Person.Handles {
		sc.Handles = append(sc.Handles, h.ID)
	}
	if len(sc.Handles) == 0 {
		return nil
	}
	in, args := sqlindex.Placeholders(len(sc.Handles)), sqlindex.Args(sc.Handles)
	// #nosec G202 -- only placeholders are concatenated.
	rows, err := s.db.QueryContext(ctx, `SELECT id, type FROM conversations WHERE (type = 'direct' AND id IN (`+in+`))
		OR id IN (SELECT conversation_id FROM participants WHERE person_id IN (`+in+`))`, append(args, args...)...)
	return sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var id, typ string
		if err := r.Scan(&id, &typ); err != nil {
			return err
		}
		// An email thread the person is on is a conversation with them, like
		// a direct chat.
		if typ == string(Direct) || typ == string(Email) {
			sc.Direct = append(sc.Direct, id)
		} else {
			sc.Groups = append(sc.Groups, id)
		}
		return nil
	})
}

// Activity is how much the user and a person have written to each other.
type Activity struct {
	Messages int
	Last     time.Time
}

// ActivityWith counts the messages a person scope selects (their own
// messages and both sides of their one-to-one chats and email threads)
// and finds the newest.
func (s *Store) ActivityWith(ctx context.Context, sc PersonScope) (Activity, error) {
	if len(sc.Handles) == 0 {
		return Activity{}, nil
	}
	vals := strings.TrimSuffix(strings.Repeat("(?, ''),", len(sc.Handles)), ",")
	acts, err := s.activities(ctx, `VALUES `+vals, sqlindex.Args(sc.Handles))
	return acts[""], err
}

// activities counts, per person, the messages ActivityWith counts. handles
// is a query of (handle_id, person_id) rows.
func (s *Store) activities(ctx context.Context, handles string, args []any) (map[string]Activity, error) {
	out := map[string]Activity{}
	// The conversations with a handle are its one-to-one chats, and direct
	// chats and email threads it is a member of; UNION drops messages a
	// person both sent and has in such a conversation.
	// #nosec G202 -- handles is a constant SQL fragment of placeholders.
	rows, err := s.db.QueryContext(ctx, `WITH h (handle_id, person_id) AS (`+handles+`),
		conv (person_id, id) AS (
			SELECT h.person_id, c.id FROM h JOIN conversations c ON c.id = h.handle_id WHERE c.type = 'direct'
			UNION SELECT h.person_id, c.id FROM h JOIN participants p ON p.person_id = h.handle_id
				JOIN conversations c ON c.id = p.conversation_id WHERE c.type IN ('direct', 'email')),
		pm (person_id, seq, ts) AS (
			SELECT h.person_id, m.seq, m.ts FROM h JOIN messages m ON m.sender_id = h.handle_id WHERE m.deleted = 0
			UNION SELECT conv.person_id, m.seq, m.ts FROM conv JOIN messages m ON m.conversation_id = conv.id WHERE m.deleted = 0)
		SELECT person_id, COUNT(*), MAX(ts) FROM pm GROUP BY person_id`, args...)
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var p string
		var a Activity
		var last int64
		if err := r.Scan(&p, &a.Messages, &last); err != nil {
			return err
		}
		a.Last = sqlindex.FromMS(last)
		out[p] = a
		return nil
	})
	return out, err
}

// Orders of ListPeople.
const (
	SortRecent   = "recent"   // most recent contact first, never contacted last
	SortMessages = "messages" // most messages first
	SortName     = "name"     // by name
)

// PeopleQuery filters ListPeople.
type PeopleQuery struct {
	// Text, when set, keeps only the persons it matches (a name, phone
	// number, email, @username, handle ID or person ID; see matchPeople),
	// best match first, and the user among them.
	Text string
	// Networks limits which handles are seen and matched; empty means all.
	Networks []string
	// Having keeps the persons with a handle on at least one network of
	// each set.
	Having [][]string
	// After and Before bound the last contact; either leaves out persons
	// never in contact.
	After, Before time.Time
	// Sort is SortRecent (the default), SortMessages or SortName; with Text
	// it orders equally good matches.
	Sort string
	// Automated selects people none of whose handles reads replies (see
	// ReadsReplies): true only them, false none of them, nil both.
	Automated *bool
	// Tier keeps only persons of that tier (TierContact or
	// TierAcquaintance); empty means both.
	Tier   string
	Limit  int
	Cursor string
}

// PersonMatch is a ListPeople result.
type PersonMatch struct {
	Person
	Activity
	// Automated is true if none of the person's handles reads replies.
	Automated bool
	// Score (0 to 1) and Matched (name, phone, email, username or id) say
	// how the person matched Text.
	Score   float64
	Matched string
}

// ListPeople lists persons with handles on q.Networks, other than the
// user unless q.Text names them, and the cursor of the next page.
func (s *Store) ListPeople(ctx context.Context, q PeopleQuery) ([]PersonMatch, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	limit := sqlindex.ClampLimit(q.Limit, 20, 100)
	allowed := func(network string) bool { return len(q.Networks) == 0 || slices.Contains(q.Networks, network) }
	from := ` FROM person_links l JOIN persons ps ON ps.id = l.person_id WHERE l.status IN ('confirmed', 'auto')`
	var args []any
	var hits map[string]hit
	if text := strings.TrimSpace(q.Text); text != "" {
		if hits, err = s.matchPeople(ctx, text, allowed); err != nil || len(hits) == 0 {
			return nil, "", err
		}
		ids := slices.Sorted(maps.Keys(hits))
		from += ` AND l.person_id IN (` + sqlindex.Placeholders(len(ids)) + `)`
		args = sqlindex.Args(ids)
	} else {
		from += ` AND ps.is_me = 0`
	}
	if q.Tier != "" {
		from += ` AND ps.tier = ?`
		args = append(args, q.Tier)
	}
	if len(q.Networks) > 0 {
		from += ` AND substr(l.handle_id, 1, instr(l.handle_id, ':') - 1) IN (` + sqlindex.Placeholders(len(q.Networks)) + `)`
		args = append(args, sqlindex.Args(q.Networks)...)
	}
	type cand struct {
		id, name string
		nets     []string
		human    bool
		Activity
	}
	cands := map[string]*cand{}
	// #nosec G202 -- only placeholders are concatenated.
	rows, err := s.db.QueryContext(ctx, `SELECT l.handle_id, l.person_id, ps.name`+from, args...)
	if err := sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var h, p, name string
		if err := r.Scan(&h, &p, &name); err != nil {
			return err
		}
		c := cands[p]
		if c == nil {
			c = &cand{id: p, name: FoldName(name)}
			cands[p] = c
		}
		c.nets = append(c.nets, NetworkOf(h))
		c.human = c.human || ReadsReplies(h)
		return nil
	}); err != nil {
		return nil, "", err
	}
	acts, err := s.activities(ctx, `SELECT l.handle_id, l.person_id`+from, args)
	if err != nil {
		return nil, "", err
	}
	var list []*cand
	for id, c := range cands {
		c.Activity = acts[id]
		if !q.After.IsZero() && !c.Last.After(q.After) || !q.Before.IsZero() && (c.Last.IsZero() || !c.Last.Before(q.Before)) {
			continue
		}
		if q.Automated != nil && *q.Automated == c.human {
			continue
		}
		if slices.ContainsFunc(q.Having, func(set []string) bool {
			return !slices.ContainsFunc(c.nets, func(n string) bool { return slices.Contains(set, n) })
		}) {
			continue
		}
		list = append(list, c)
	}
	var order func(a, b *cand) int
	switch q.Sort {
	case "", SortRecent:
		order = func(a, b *cand) int { return b.Last.Compare(a.Last) }
	case SortMessages:
		order = func(a, b *cand) int { return b.Messages - a.Messages }
	case SortName:
		order = func(a, b *cand) int { return strings.Compare(a.name, b.name) }
	default:
		return nil, "", api.Invalid("unknown sort %q; use %s, %s or %s", q.Sort, SortRecent, SortMessages, SortName)
	}
	slices.SortFunc(list, func(a, b *cand) int {
		if hits != nil && hits[a.id].score != hits[b.id].score {
			return cmp.Compare(hits[b.id].score, hits[a.id].score)
		}
		return cmp.Or(order(a, b), b.Last.Compare(a.Last), strings.Compare(a.name, b.name), strings.Compare(a.id, b.id))
	})
	next := ""
	list = list[min(cur.O, len(list)):]
	if len(list) > limit {
		list = list[:limit]
		next = sqlindex.Cursor{O: cur.O + limit}.Encode()
	}
	out := make([]PersonMatch, 0, len(list))
	for _, c := range list {
		p, err := s.GetPerson(ctx, c.id, q.Networks)
		if err != nil {
			return nil, "", err
		}
		out = append(out, PersonMatch{Person: p, Activity: c.Activity, Automated: !c.human, Score: hits[c.id].score, Matched: hits[c.id].matched})
	}
	return out, next, nil
}

// FindPeople is ListPeople for a lookup: it needs q.Text, and returns one
// page of the best matches.
func (s *Store) FindPeople(ctx context.Context, q PeopleQuery) ([]PersonMatch, error) {
	if strings.TrimSpace(q.Text) == "" {
		return nil, api.Invalid("give a name, phone number, email address or handle to look for")
	}
	q.Cursor = ""
	ms, _, err := s.ListPeople(ctx, q)
	return ms, err
}

// isHandleID reports whether s looks like a namespaced ID (network:rest).
func isHandleID(s string) bool {
	net, rest, ok := strings.Cut(s, ":")
	if !ok || rest == "" || net == "" {
		return false
	}
	for _, r := range net {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return true
}

// --- organisations ---

// organization is a person's organisation: the one the user set (also
// under an ID a merge retired into this one), else the first linked
// card's.
func (s *Store) organization(ctx context.Context, personID string) (string, error) {
	var org string
	err := s.db.QueryRowContext(ctx, `SELECT organization FROM (
			SELECT organization, 0 AS pref, person_id AS k FROM person_details
				WHERE (person_id = ?1 OR person_id IN (SELECT old_id FROM person_aliases WHERE new_id = ?1)) AND organization != ''
			UNION ALL
			SELECT pe.organization, 1, l.handle_id FROM person_links l JOIN people pe ON pe.id = l.handle_id
				WHERE l.person_id = ?1 AND l.status IN ('confirmed', 'auto') AND pe.card = 1 AND pe.organization != '')
		ORDER BY pref, k != ?1, k LIMIT 1`, personID).Scan(&org)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return org, err
}

// SetOrganization sets the organisation the user gave a person; empty
// goes back to the one from their address-book cards.
func (s *Store) SetOrganization(ctx context.Context, personID, org string) error {
	id, err := s.ResolvePerson(ctx, personID)
	if err != nil {
		return err
	}
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM persons WHERE id = ?)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	return s.Batch(ctx, func(b *Batch) error {
		if err := stateExec(ctx, b.tx, `DELETE FROM person_details WHERE person_id = ? OR person_id IN (SELECT old_id FROM person_aliases WHERE new_id = ?)`, id, id); err != nil {
			return err
		}
		if org = strings.TrimSpace(org); org == "" {
			return nil
		}
		return stateExec(ctx, b.tx, `INSERT INTO person_details (person_id, organization) VALUES (?, ?)`, id, org)
	})
}

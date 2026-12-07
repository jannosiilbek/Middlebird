package attention

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// The attention filter: an ordered list of rules every new message meets
// before any model reads it. The first enabled rule whose conditions all
// hold decides; no match sends the message to the attention agent.

// Filter actions.
const (
	// ActionSkip skips the message: no agent reads it.
	ActionSkip = "skip"
	// ActionReview sends it to the agent, whatever later rules say.
	ActionReview = "review"
)

// Actions are the filter actions.
var Actions = []string{ActionSkip, ActionReview}

// Condition operators. A condition's values are any-of: is holds when the
// field equals one of them, contains when it contains one, matches when a
// value (an RE2 expression) matches; is_not and not_contains are their
// negations. Text compares without case.
const (
	OpIs          = "is"
	OpIsNot       = "is_not"
	OpContains    = "contains"
	OpNotContains = "not_contains"
	OpMatches     = "matches"
)

// Ops are the condition operators.
var Ops = []string{OpIs, OpIsNot, OpContains, OpNotContains, OpMatches}

// Field types, which say the operators a field takes.
const (
	// TypeText takes every operator.
	TypeText = "text"
	// TypeChoice is one of the field's choices; it takes is and is_not.
	TypeChoice = "choice"
	// TypeFlag is true or false; it takes is.
	TypeFlag = "flag"
)

// opsOf are the operators of each field type.
var opsOf = map[string][]string{
	TypeText:   Ops,
	TypeChoice: {OpIs, OpIsNot},
	TypeFlag:   {OpIs},
}

// Bounds of a rule.
const (
	MaxConditions = 10
	MaxValues     = 50
	MaxValueChars = 500
	MaxTitleChars = 120
)

// Filter is one rule of the attention filter.
type Filter struct {
	ID, Title string
	// Action is ActionSkip or ActionReview.
	Action string
	// Conditions must all hold.
	Conditions []Condition
	// Enabled: a disabled rule decides nothing (its preview shows what it
	// would).
	Enabled  bool
	Position int
	Created  time.Time
	Updated  time.Time
}

// Condition is one test of a rule.
type Condition struct {
	Field  string   `json:"field"`
	Op     string   `json:"op"`
	Values []string `json:"values"`
}

// Field is what a condition tests of a message.
type Field struct {
	Name, Title, Type string
	// Choices are a choice field's values.
	Choices []string
	// About says what it holds. Applies, when set, says which messages
	// have it: a condition on it holds for no other.
	About, Applies string
	// of is the message's values of the field, false when it does not
	// apply.
	of func(m *subject) ([]string, bool)
}

// Ops are the operators the field takes.
func (f Field) Ops() []string { return opsOf[f.Type] }

// subject is a message as the filter sees it: its facts and, for email,
// the names of its labels.
type subject struct {
	messaging.MessageFacts
	labelNames []string
}

func text(v func(m *subject) string) func(*subject) ([]string, bool) {
	return func(m *subject) ([]string, bool) { return []string{v(m)}, true }
}

func flag(v func(m *subject) bool) func(*subject) ([]string, bool) {
	return func(m *subject) ([]string, bool) { return []string{strconv.FormatBool(v(m))}, true }
}

// known is a value only some messages have: the others do not have the
// field.
func known(v func(m *subject) string) func(*subject) ([]string, bool) {
	return func(m *subject) ([]string, bool) { x := v(m); return []string{x}, x != "" }
}

// mail is a field of email.
func mail(v func(m *subject) []string) func(*subject) ([]string, bool) {
	return func(m *subject) ([]string, bool) { return v(m), m.Type == messaging.Email }
}

func strs[T ~string](xs []T) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = string(x)
	}
	return out
}

// Fields are what conditions test, in the order clients show them.
var Fields = []Field{
	{Name: "source", Title: "Source", Type: TypeChoice, Choices: messaging.NetworkOrder,
		About: "The network the message came on.", of: text(func(m *subject) string { return m.Network })},
	{Name: "account", Title: "Account", Type: TypeText,
		About: "The account it came to: the network for a chat, the mailbox for email (gmail:work).", of: text(func(m *subject) string { return m.Account })},
	{Name: "conversation", Title: "Conversation", Type: TypeText,
		About: "The conversation's ID.", of: text(func(m *subject) string { return m.ConversationID })},
	{Name: "type", Title: "Conversation type", Type: TypeChoice, Choices: strs(messaging.ConversationTypes),
		About: "direct, group, channel or email.", of: text(func(m *subject) string { return string(m.Type) })},
	{Name: "kind", Title: "Message kind", Type: TypeChoice, Choices: strs(messaging.Kinds),
		About: "What the message holds: text, image, voice, document and so on.", of: text(func(m *subject) string { return string(m.Kind) })},
	{Name: "sender", Title: "Sender", Type: TypeText,
		About: "The sender's handle, e.g. gmail:ann@example.com or whatsapp:12025550153@s.whatsapp.net.", of: text(func(m *subject) string { return m.SenderID })},
	{Name: "sender_name", Title: "Sender name", Type: TypeText,
		About: "The sender's display name.", of: text(func(m *subject) string { return m.SenderName })},
	{Name: "domain", Title: "Sender domain", Type: TypeText, Applies: "senders with an email address",
		About: "The domain of the sender's email address, e.g. example.com.", of: known(func(m *subject) string { return m.Domain })},
	{Name: "contact", Title: "Contact", Type: TypeText, Applies: "senders linked to a contact",
		About: "The sender's contact ID (p_…); merged contacts keep matching.", of: known(func(m *subject) string { return m.Contact })},
	{Name: "tier", Title: "Contact tier", Type: TypeChoice, Choices: []string{messaging.TierContact, messaging.TierAcquaintance, messaging.TierNone},
		About: "contact: someone the user deals with; acquaintance: only seen in groups or unanswered mail; none: a sender linked to no contact.",
		of:    text(func(m *subject) string { return m.Tier })},
	{Name: "automated", Title: "Automated sender", Type: TypeFlag,
		About: "The sender reads no replies: a no-reply address or a notification service.", of: flag(func(m *subject) bool { return m.Automated })},
	{Name: "addressed", Title: "Addressed to me", Type: TypeFlag,
		About: "The message replies to the user or names them; an email also when it lists one of their addresses in To, so mail they are only copied on (Cc, Bcc, a list) is not. Always true in direct chats.",
		of:    flag(func(m *subject) bool { return m.Addressed })},
	{Name: "subject", Title: "Subject", Type: TypeText, Applies: "email",
		About: "The email's subject line.", of: mail(func(m *subject) []string { return []string{m.Subject} })},
	{Name: "recipients", Title: "Recipients", Type: TypeText, Applies: "email",
		About: "The email's To, Cc and Bcc addresses, e.g. board@example.com; with addressed is false, mail sent to a shared or forwarded address the user is not named on.",
		of:    mail(func(m *subject) []string { return m.Recipients })},
	{Name: "labels", Title: "Labels", Type: TypeText, Applies: "email",
		About: "The email's Gmail labels, each by its name and its ID: SPAM, TRASH, CATEGORY_PROMOTIONS, CATEGORY_SOCIAL, CATEGORY_UPDATES, " +
			"CATEGORY_FORUMS or the user's own. is holds when the email has one of the values, is_not when it has none.",
		of: mail(func(m *subject) []string { return append(slices.Clone(m.Labels), m.labelNames...) })},
	{Name: "text", Title: "Text", Type: TypeText,
		About: "The message body, or a media caption.", of: text(func(m *subject) string { return m.Text })},
	{Name: "archived", Title: "Archived", Type: TypeFlag,
		About: "The conversation is archived (an email thread: out of the inbox).", of: flag(func(m *subject) bool { return m.Archived })},
}

// FieldNamed returns the field named name.
func FieldNamed(name string) (Field, bool) {
	i := slices.IndexFunc(Fields, func(f Field) bool { return f.Name == name })
	if i < 0 {
		return Field{}, false
	}
	return Fields[i], true
}

func fieldNames() string {
	names := make([]string, len(Fields))
	for i, f := range Fields {
		names[i] = f.Name
	}
	return strings.Join(names, ", ")
}

// --- checking what clients write ---

// Check validates conditions a client wrote and returns them cleaned up:
// values trimmed, choices and flags in their own spelling. Labels must
// exist on an email account (or be Gmail's own), unless the operator
// looks for a part of one.
func Check(ctx context.Context, mails *email.Store, conds []Condition) ([]Condition, error) {
	if len(conds) == 0 {
		return nil, api.Invalid("a rule needs at least one condition")
	}
	if len(conds) > MaxConditions {
		return nil, api.Invalid("a rule takes at most %d conditions; make another rule for an alternative", MaxConditions)
	}
	out := make([]Condition, len(conds))
	for i, c := range conds {
		f, ok := FieldNamed(c.Field)
		if !ok {
			return nil, api.Invalid("condition %d: unknown field %q; use %s", i+1, c.Field, fieldNames())
		}
		if !slices.Contains(f.Ops(), c.Op) {
			return nil, api.Invalid("condition %d: %s takes %s, not %q", i+1, f.Name, strings.Join(f.Ops(), ", "), c.Op)
		}
		if len(c.Values) > MaxValues {
			return nil, api.Invalid("condition %d: give %s 1 to %d values", i+1, f.Name, MaxValues)
		}
		var vs []string
		for _, v := range c.Values {
			if v = strings.TrimSpace(v); v == "" {
				continue
			}
			if len([]rune(v)) > MaxValueChars {
				return nil, api.Invalid("condition %d: a value is longer than %d characters", i+1, MaxValueChars)
			}
			v, err := checkValue(ctx, mails, f, c.Op, v)
			if err != nil {
				return nil, api.Invalid("condition %d: %v", i+1, err)
			}
			if !slices.Contains(vs, v) {
				vs = append(vs, v)
			}
		}
		if len(vs) == 0 {
			return nil, api.Invalid("condition %d: give %s 1 to %d values", i+1, f.Name, MaxValues)
		}
		if f.Type == TypeFlag && len(vs) != 1 {
			return nil, api.Invalid("condition %d: %s is true or false, not both", i+1, f.Name)
		}
		out[i] = Condition{Field: f.Name, Op: c.Op, Values: vs}
	}
	return out, nil
}

// checkValue checks one value of a condition on f with op.
func checkValue(ctx context.Context, mails *email.Store, f Field, op, v string) (string, error) {
	switch {
	case f.Type == TypeFlag:
		b, err := strconv.ParseBool(v)
		if err != nil {
			return "", fmt.Errorf("%s is true or false, not %q", f.Name, v)
		}
		return strconv.FormatBool(b), nil
	case f.Type == TypeChoice:
		i := slices.IndexFunc(f.Choices, func(c string) bool { return strings.EqualFold(c, v) })
		if i < 0 {
			return "", fmt.Errorf("%s is one of %s, not %q", f.Name, strings.Join(f.Choices, ", "), v)
		}
		return f.Choices[i], nil
	case op == OpMatches:
		if _, err := regexp.Compile("(?i)" + v); err != nil {
			return "", fmt.Errorf("%q is not a regular expression (RE2): %w", v, err)
		}
	case f.Name == "labels" && (op == OpIs || op == OpIsNot):
		var errs []error
		for _, n := range messaging.EmailNetworks {
			if _, err := mails.ResolveLabel(ctx, n, "", v); err == nil {
				return v, nil
			} else {
				errs = append(errs, err)
			}
		}
		return "", errors.Join(errs...)
	}
	return v, nil
}

// --- testing messages ---

// cond is a condition ready to test.
type cond struct {
	field Field
	op    string
	// values are lowercased; res are compiled for matches.
	values []string
	res    []*regexp.Regexp
}

func (c cond) holds(m *subject) bool {
	vals, ok := c.field.of(m)
	if !ok {
		return false
	}
	switch c.op {
	case OpIs:
		return c.any(vals, func(v, x string) bool { return v == x })
	case OpIsNot:
		return !c.any(vals, func(v, x string) bool { return v == x })
	case OpContains:
		return c.any(vals, strings.Contains)
	case OpNotContains:
		return !c.any(vals, strings.Contains)
	case OpMatches:
		return slices.ContainsFunc(vals, func(v string) bool {
			return slices.ContainsFunc(c.res, func(re *regexp.Regexp) bool { return re.MatchString(v) })
		})
	}
	return false
}

// any reports whether test holds for a value of the message's and one of
// the condition's, both lowercased.
func (c cond) any(vals []string, test func(v, x string) bool) bool {
	for _, v := range vals {
		v = strings.ToLower(v)
		if slices.ContainsFunc(c.values, func(x string) bool { return test(v, x) }) {
			return true
		}
	}
	return false
}

// rule is a filter ready to test messages.
type rule struct {
	Filter
	conds []cond
	// err says why the rule cannot be tested; it then matches nothing.
	err error
}

// compile readies f; contact values follow merges, so a rule about a
// contact keeps matching once the contact merged into another.
func compile(ctx context.Context, ix *messaging.Store, f Filter) rule {
	r := rule{Filter: f}
	for _, c := range f.Conditions {
		fd, ok := FieldNamed(c.Field)
		if !ok || !slices.Contains(fd.Ops(), c.Op) {
			r.err = fmt.Errorf("rule %s: %s %s is not a condition", f.ID, c.Field, c.Op)
			return r
		}
		x := cond{field: fd, op: c.Op}
		for _, v := range c.Values {
			if fd.Name == "contact" {
				id, err := ix.ResolvePerson(ctx, v)
				if err != nil {
					r.err = err
					return r
				}
				v = id
			}
			if c.Op == OpMatches {
				re, err := regexp.Compile("(?i)" + v)
				if err != nil {
					r.err = fmt.Errorf("rule %s: %w", f.ID, err)
					return r
				}
				x.res = append(x.res, re)
			}
			x.values = append(x.values, strings.ToLower(v))
		}
		r.conds = append(r.conds, x)
	}
	return r
}

// matches reports whether every condition of r holds for m.
func (r rule) matches(m *subject) bool {
	if r.err != nil || len(r.conds) == 0 {
		return false
	}
	for _, c := range r.conds {
		if !c.holds(m) {
			return false
		}
	}
	return true
}

// --- the store's rules ---

const filterCols = `id, title, action, conditions, enabled, position, created_ts, updated_ts`

func scanFilter(r sqlindex.Scanner) (Filter, error) {
	var f Filter
	var conds string
	var created, updated int64
	if err := r.Scan(&f.ID, &f.Title, &f.Action, &conds, &f.Enabled, &f.Position, &created, &updated); err != nil {
		return f, err
	}
	f.Created, f.Updated = sqlindex.FromMS(created), sqlindex.FromMS(updated)
	return f, json.Unmarshal([]byte(conds), &f.Conditions)
}

// Filters returns the rules in order, only the enabled ones when enabled.
func (s *Store) Filters(ctx context.Context, enabled bool) ([]Filter, error) {
	q := `SELECT ` + filterCols + ` FROM filters`
	if enabled {
		q += ` WHERE enabled = 1`
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY position, created_ts`)
	return sqlindex.Collect(rows, err, scanFilter)
}

// Filter returns rule id.
func (s *Store) Filter(ctx context.Context, id string) (Filter, error) {
	return filterIn(ctx, s.db, id)
}

func filterIn(ctx context.Context, q sqlindex.RowQuerier, id string) (Filter, error) {
	f, err := scanFilter(q.QueryRowContext(ctx, `SELECT `+filterCols+` FROM filters WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return f, ErrNotFound
	}
	return f, err
}

// CreateFilter adds rule f at position, the top when nil: there it
// decides before every other rule.
func (s *Store) CreateFilter(ctx context.Context, f Filter, position *int) (Filter, error) {
	to := 0
	if position != nil {
		to = *position
	}
	if err := s.write(ctx, func(t *txn) error { return t.insertFilter(ctx, &f, to) }); err != nil {
		return Filter{}, err
	}
	return s.Filter(ctx, f.ID)
}

// insertFilter adds rule f, giving it its ID, at position to: the rules
// from there on move down one.
func (t *txn) insertFilter(ctx context.Context, f *Filter, to int) error {
	f.ID = sqlindex.NewID("f_", 5)
	ts := now()
	if _, err := t.ExecContext(ctx, `INSERT INTO filters (id, title, action, conditions, enabled, position, created_ts, updated_ts)
		VALUES (?, ?, ?, ?, ?, -1, ?, ?)`, f.ID, f.Title, f.Action, sqlindex.JSON(f.Conditions), sqlindex.B2I(f.Enabled), ts, ts); err != nil {
		return err
	}
	if err := sqlindex.Reorder(ctx, t.Tx, "filters", "1 = 1", nil, f.ID, to); err != nil {
		return err
	}
	return t.bump(ctx)
}

// FilterChange changes a rule; nil fields stay as they are.
type FilterChange struct {
	Title, Action *string
	Conditions    *[]Condition
	Enabled       *bool
	// Position moves the rule there, shifting the others.
	Position *int
}

// UpdateFilter changes rule id.
func (s *Store) UpdateFilter(ctx context.Context, id string, c FilterChange) (Filter, error) {
	err := s.write(ctx, func(t *txn) error {
		f, err := filterIn(ctx, t, id)
		if err != nil {
			return err
		}
		set(&f.Title, c.Title)
		set(&f.Action, c.Action)
		set(&f.Conditions, c.Conditions)
		set(&f.Enabled, c.Enabled)
		if _, err := t.ExecContext(ctx, `UPDATE filters SET title = ?, action = ?, conditions = ?, enabled = ?, updated_ts = ? WHERE id = ?`,
			f.Title, f.Action, sqlindex.JSON(f.Conditions), sqlindex.B2I(f.Enabled), now(), id); err != nil {
			return err
		}
		if c.Position != nil {
			if err := sqlindex.Reorder(ctx, t.Tx, "filters", "1 = 1", nil, id, *c.Position); err != nil {
				return err
			}
		}
		return t.bump(ctx)
	})
	if err != nil {
		return Filter{}, err
	}
	return s.Filter(ctx, id)
}

// DeleteFilter removes rule id and returns it as it was. The reviews it
// decided keep its title as their reason.
func (s *Store) DeleteFilter(ctx context.Context, id string) (Filter, error) {
	var f Filter
	err := s.write(ctx, func(t *txn) error {
		var err error
		if f, err = filterIn(ctx, t, id); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM filters WHERE id = ?`, id); err != nil {
			return err
		}
		if err := sqlindex.Reorder(ctx, t.Tx, "filters", "1 = 1", nil, "", 0); err != nil {
			return err
		}
		return t.bump(ctx)
	})
	return f, err
}

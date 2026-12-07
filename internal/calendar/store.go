package calendar

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ErrNotFound is returned when an account, calendar or event does not exist.
var ErrNotFound = errors.New("not found")

// IndexFile is the calendar index's file name.
const IndexFile = "calendar.db"

const schema = sqlindex.MetaSchema + sqlindex.AccountsSchema + `
CREATE TABLE IF NOT EXISTS calendars (
	id         TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	native_id  TEXT NOT NULL,
	title      TEXT NOT NULL,
	color      TEXT NOT NULL DEFAULT '',
	is_default INTEGER NOT NULL DEFAULT 0,
	writable   INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS calendars_by_account ON calendars (account_id);
CREATE TABLE IF NOT EXISTS events (
	seq          INTEGER PRIMARY KEY AUTOINCREMENT,
	id           TEXT NOT NULL UNIQUE,
	account_id   TEXT NOT NULL,
	calendar_id  TEXT NOT NULL,
	native_id    TEXT NOT NULL,
	series_id    TEXT NOT NULL DEFAULT '',
	recurrence   TEXT NOT NULL DEFAULT '',
	title        TEXT NOT NULL DEFAULT '',
	description  TEXT NOT NULL DEFAULT '',
	location     TEXT NOT NULL DEFAULT '',
	url          TEXT NOT NULL DEFAULT '',
	meeting_url  TEXT NOT NULL DEFAULT '',
	all_day      INTEGER NOT NULL DEFAULT 0,
	start_ts     INTEGER NOT NULL,
	end_ts       INTEGER NOT NULL,
	start_date   TEXT NOT NULL DEFAULT '',
	end_date     TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL DEFAULT 'confirmed',
	free         INTEGER NOT NULL DEFAULT 0,
	my_response  TEXT NOT NULL DEFAULT '',
	attendees    TEXT NOT NULL DEFAULT '[]',
	people       TEXT NOT NULL DEFAULT '',
	created_ts   INTEGER NOT NULL DEFAULT 0,
	updated_ts   INTEGER NOT NULL DEFAULT 0,
	deleted      INTEGER NOT NULL DEFAULT 0,
	change_seq   INTEGER NOT NULL,
	change_kind  TEXT NOT NULL DEFAULT 'new'
);
CREATE INDEX IF NOT EXISTS events_by_calendar ON events (calendar_id, start_ts);
CREATE INDEX IF NOT EXISTS events_by_start ON events (start_ts, end_ts);
CREATE INDEX IF NOT EXISTS events_by_account ON events (account_id);
CREATE INDEX IF NOT EXISTS events_by_series ON events (series_id);
CREATE INDEX IF NOT EXISTS events_by_change ON events (change_seq);
CREATE TABLE IF NOT EXISTS event_emails (
	event_id TEXT NOT NULL,
	email    TEXT NOT NULL,
	name     TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (email, event_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS event_emails_by_event ON event_emails (event_id);
CREATE VIRTUAL TABLE IF NOT EXISTS events_fts USING fts5 (
	title, description, location, people,
	content='events', content_rowid='seq', tokenize='unicode61 remove_diacritics 2'
);
CREATE TRIGGER IF NOT EXISTS events_ai AFTER INSERT ON events BEGIN
	INSERT INTO events_fts (rowid, title, description, location, people) VALUES (new.seq, new.title, new.description, new.location, new.people);
END;
CREATE TRIGGER IF NOT EXISTS events_ad AFTER DELETE ON events BEGIN
	INSERT INTO events_fts (events_fts, rowid, title, description, location, people) VALUES ('delete', old.seq, old.title, old.description, old.location, old.people);
END;
CREATE TRIGGER IF NOT EXISTS events_au AFTER UPDATE OF title, description, location, people ON events BEGIN
	INSERT INTO events_fts (events_fts, rowid, title, description, location, people) VALUES ('delete', old.seq, old.title, old.description, old.location, old.people);
	INSERT INTO events_fts (rowid, title, description, location, people) VALUES (new.seq, new.title, new.description, new.location, new.people);
END;
`

// migrations are the index's schema versions (see sqlindex.Migrate).
var migrations = []string{
	// 1: the original schema (files created before versioning already
	// have it, and every statement is idempotent).
	schema,
}

// Store is the local calendar index, backed by one SQLite file that every
// source and the calendar connector open.
type Store struct {
	db  *sql.DB          // reads; sh.Read
	sh  *sqlindex.Shared // the file's write connection and lock
	now func() time.Time
	// Loc is the user's time zone, for all-day events and dates.
	Loc *time.Location
}

// Open opens (creating if needed) the store at path with owner-only
// permissions. Stores opened on the same path in one process share their
// connections and write lock.
func Open(ctx context.Context, path string) (*Store, error) {
	return wrap(sqlindex.OpenShared(ctx, path, migrations))
}

// OpenFor opens the calendar index shared by the connectors, from a connector's
// data dir (<data dir>/connectors/<id>).
func OpenFor(ctx context.Context, connectorDir string) (*Store, error) {
	return Open(ctx, sqlindex.IndexPath(sqlindex.DataDirOf(connectorDir), IndexFile))
}

// OpenMemory opens a throwaway in-memory store, for tests.
func OpenMemory(ctx context.Context) (*Store, error) {
	return wrap(sqlindex.OpenSharedMemory(ctx, migrations))
}

func wrap(sh *sqlindex.Shared, err error) (*Store, error) {
	if err != nil {
		return nil, err
	}
	return &Store{db: sh.Read, sh: sh, now: clock.Now, Loc: connector.UserZone()}, nil
}

// ChangeSeq grows with every change to the store's events.
func (s *Store) ChangeSeq(ctx context.Context) (int64, error) { return sqlindex.ChangeSeq(ctx, s.db) }

// Close releases the store. The underlying database closes when the last
// store using it is closed.
func (s *Store) Close() error { return s.sh.Close() }

// --- writes (sources) ---

// PutAccount records an account.
func (s *Store) PutAccount(ctx context.Context, a Account) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error { return sqlindex.PutAccount(ctx, tx, a) })
}

// ReplaceCalendars sets an account's calendars. Events of calendars that
// disappeared are deleted.
func (s *Store) ReplaceCalendars(ctx context.Context, accountID string, cals []Calendar) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error {
		keep := map[string]bool{}
		for _, c := range cals {
			keep[c.ID] = true
			if _, err := tx.ExecContext(ctx, `INSERT INTO calendars (id, account_id, native_id, title, color, is_default, writable) VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (id) DO UPDATE SET title = excluded.title, color = excluded.color, is_default = excluded.is_default, writable = excluded.writable`,
				c.ID, accountID, c.NativeID, c.Title, c.Color, sqlindex.B2I(c.Default), sqlindex.B2I(c.Writable)); err != nil {
				return err
			}
		}
		old, err := sqlindex.QueryStrings(ctx, tx, `SELECT id FROM calendars WHERE account_id = ?`, accountID)
		if err != nil {
			return err
		}
		for _, id := range old {
			if keep[id] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM calendars WHERE id = ?`, id); err != nil {
				return err
			}
			if err := deleteWhere(ctx, tx, `calendar_id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// PutEvent stores an event as its source now has it and returns it with
// its change sequence. Unchanged events keep their sequence, so polling
// clients only see real changes.
func (s *Store) PutEvent(ctx context.Context, e Event) (Event, error) {
	err := s.sh.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		e, err = s.putEvent(ctx, tx, e)
		return err
	})
	return e, err
}

// SyncEvents stores events from an incremental sync; events with Deleted
// set are deleted.
func (s *Store) SyncEvents(ctx context.Context, events []Event) error {
	if len(events) == 0 {
		return nil
	}
	return s.sh.Tx(ctx, func(tx *sql.Tx) error {
		for _, e := range events {
			if e.Deleted {
				if err := deleteWhere(ctx, tx, `id = ?`, e.ID); err != nil {
					return err
				}
				continue
			}
			if _, err := s.putEvent(ctx, tx, e); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReplaceEvents stores a full snapshot of a calendar's events overlapping
// [from, to): events of the calendar in that span that it does not contain
// are deleted.
func (s *Store) ReplaceEvents(ctx context.Context, calendarID string, from, to time.Time, events []Event) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error {
		keep := map[string]bool{}
		for _, e := range events {
			keep[e.ID] = true
			if _, err := s.putEvent(ctx, tx, e); err != nil {
				return err
			}
		}
		old, err := sqlindex.QueryStrings(ctx, tx, `SELECT id FROM events WHERE calendar_id = ? AND deleted = 0 AND end_ts > ? AND start_ts < ?`,
			calendarID, sqlindex.MS(from), sqlindex.MS(to))
		if err != nil {
			return err
		}
		for _, id := range old {
			if !keep[id] {
				if err := deleteWhere(ctx, tx, `id = ?`, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// DeleteEvent marks an event deleted (kept as a tombstone for Updates).
func (s *Store) DeleteEvent(ctx context.Context, id string) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error { return deleteWhere(ctx, tx, `id = ?`, id) })
}

// DeleteSeries marks every occurrence of a series deleted.
func (s *Store) DeleteSeries(ctx context.Context, seriesID string) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error { return deleteWhere(ctx, tx, `series_id = ?`, seriesID) })
}

// RemoveAccount drops an account that is gone from its source: its events
// are deleted (get_updates reports them), then its calendars and the account.
func (s *Store) RemoveAccount(ctx context.Context, accountID string) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error {
		if err := deleteWhere(ctx, tx, "account_id = ?", accountID); err != nil {
			return err
		}
		for _, q := range []string{`DELETE FROM event_emails WHERE event_id IN (SELECT id FROM events WHERE account_id = ?)`,
			`DELETE FROM calendars WHERE account_id = ?`, `DELETE FROM accounts WHERE id = ?`} {
			if _, err := tx.ExecContext(ctx, q, accountID); err != nil {
				return err
			}
		}
		return nil
	})
}

// deleteWhere tombstones the live events matching cond (one argument).
func deleteWhere(ctx context.Context, tx *sql.Tx, cond string, arg string) error {
	ids, err := sqlindex.QueryStrings(ctx, tx, `SELECT id FROM events WHERE deleted = 0 AND `+cond, arg) // #nosec G202 -- cond is a constant
	if err != nil || len(ids) == 0 {
		return err
	}
	seq, err := sqlindex.NextChangeSeq(ctx, tx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE events SET deleted = 1, change_seq = ?, change_kind = ? WHERE id = ?`, seq, ChangeDeleted, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM event_emails WHERE event_id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

func attendeesJSON(as []Attendee) string {
	if len(as) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(as)
	return string(b)
}

// peopleText is what full-text search finds an event's people by.
func peopleText(as []Attendee) string {
	var parts []string
	for _, a := range as {
		parts = append(parts, strings.TrimSpace(a.Name+" "+a.Email))
	}
	return strings.Join(parts, "\n")
}

func (s *Store) putEvent(ctx context.Context, tx *sql.Tx, e Event) (Event, error) {
	if e.UpdatedAt.IsZero() {
		e.UpdatedAt = s.now().UTC()
	}
	if e.Status == "" {
		e.Status = StatusConfirmed
	}
	for i := range e.Attendees {
		e.Attendees[i].Email = strings.ToLower(strings.TrimSpace(e.Attendees[i].Email))
	}
	old, err := scanEvent(tx.QueryRowContext(ctx, `SELECT `+eventCols+` FROM events WHERE id = ?`, e.ID))
	exists := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return e, err
	}
	kind := ChangeNew
	if exists && !old.Deleted {
		if sameContent(old, e) {
			if sqlindex.MS(old.UpdatedAt) != sqlindex.MS(e.UpdatedAt) {
				_, err = tx.ExecContext(ctx, `UPDATE events SET updated_ts = ? WHERE id = ?`, sqlindex.MS(e.UpdatedAt), e.ID)
			}
			e.ChangeSeq, e.ChangeKind = old.ChangeSeq, old.ChangeKind
			return e, err
		}
		kind = ChangeUpdated
	}
	seq, err := sqlindex.NextChangeSeq(ctx, tx)
	if err != nil {
		return e, err
	}
	w := e.When
	_, err = tx.ExecContext(ctx, `INSERT INTO events (id, account_id, calendar_id, native_id, series_id, recurrence, title, description, location, url, meeting_url,
			all_day, start_ts, end_ts, start_date, end_date, status, free, my_response, attendees, people, created_ts, updated_ts, deleted, change_seq, change_kind)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
		ON CONFLICT (id) DO UPDATE SET account_id = excluded.account_id, calendar_id = excluded.calendar_id, native_id = excluded.native_id,
			series_id = excluded.series_id, recurrence = excluded.recurrence, title = excluded.title, description = excluded.description,
			location = excluded.location, url = excluded.url, meeting_url = excluded.meeting_url, all_day = excluded.all_day,
			start_ts = excluded.start_ts, end_ts = excluded.end_ts, start_date = excluded.start_date, end_date = excluded.end_date,
			status = excluded.status, free = excluded.free, my_response = excluded.my_response, attendees = excluded.attendees,
			people = excluded.people, created_ts = excluded.created_ts, updated_ts = excluded.updated_ts, deleted = 0,
			change_seq = excluded.change_seq, change_kind = excluded.change_kind`,
		e.ID, e.AccountID, e.CalendarID, e.NativeID, e.SeriesID, e.Recurrence, e.Title, e.Description, e.Location, e.URL, e.MeetingURL,
		sqlindex.B2I(w.AllDay), sqlindex.MS(w.Start), sqlindex.MS(w.End), w.StartDate, w.EndDate, e.Status, sqlindex.B2I(e.Free), e.MyResponse,
		attendeesJSON(e.Attendees), peopleText(e.Attendees), sqlindex.MS(e.CreatedAt), sqlindex.MS(e.UpdatedAt), seq, kind)
	if err != nil {
		return e, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM event_emails WHERE event_id = ?`, e.ID); err != nil {
		return e, err
	}
	for _, a := range e.Attendees {
		if a.Email == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO event_emails (event_id, email, name) VALUES (?, ?, ?)`, e.ID, a.Email, a.Name); err != nil {
			return e, err
		}
	}
	e.Deleted, e.ChangeSeq, e.ChangeKind = false, seq, kind
	return e, nil
}

// sameContent reports whether an event's user-visible fields are unchanged.
func sameContent(a, b Event) bool {
	return a.CalendarID == b.CalendarID && a.SeriesID == b.SeriesID && a.Recurrence == b.Recurrence && a.Title == b.Title &&
		a.Description == b.Description && a.Location == b.Location && a.URL == b.URL && a.MeetingURL == b.MeetingURL &&
		a.When.AllDay == b.When.AllDay && sqlindex.MS(a.When.Start) == sqlindex.MS(b.When.Start) && sqlindex.MS(a.When.End) == sqlindex.MS(b.When.End) &&
		a.When.StartDate == b.When.StartDate && a.When.EndDate == b.When.EndDate && a.Status == b.Status && a.Free == b.Free &&
		a.MyResponse == b.MyResponse && attendeesJSON(a.Attendees) == attendeesJSON(b.Attendees)
}

// --- reads ---

const eventCols = `id, account_id, calendar_id, native_id, series_id, recurrence, title, description, location, url, meeting_url,
	all_day, start_ts, end_ts, start_date, end_date, status, free, my_response, attendees, created_ts, updated_ts, deleted, change_seq, change_kind`

// eventColsE is eventCols qualified with the alias e.
var eventColsE = sqlindex.PrefixCols("e.", eventCols)

type scanner = sqlindex.Scanner

func scanEvent(r scanner) (Event, error) {
	var e Event
	var start, end, created, updated int64
	var attendees string
	err := r.Scan(&e.ID, &e.AccountID, &e.CalendarID, &e.NativeID, &e.SeriesID, &e.Recurrence, &e.Title, &e.Description, &e.Location, &e.URL, &e.MeetingURL,
		&e.When.AllDay, &start, &end, &e.When.StartDate, &e.When.EndDate, &e.Status, &e.Free, &e.MyResponse, &attendees, &created, &updated,
		&e.Deleted, &e.ChangeSeq, &e.ChangeKind)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNotFound
	}
	if err != nil {
		return e, err
	}
	e.When.Start, e.When.End = sqlindex.FromMS(start), sqlindex.FromMS(end)
	e.CreatedAt, e.UpdatedAt = sqlindex.FromMS(created), sqlindex.FromMS(updated)
	if attendees != "" && attendees != "[]" {
		_ = json.Unmarshal([]byte(attendees), &e.Attendees)
	}
	return e, nil
}

// Accounts returns every account in the index, by ID.
func (s *Store) Accounts(ctx context.Context) ([]Account, error) { return sqlindex.Accounts(ctx, s.db) }

const calendarCols = `id, account_id, native_id, title, color, is_default, writable`

func scanCalendar(r scanner) (Calendar, error) {
	var c Calendar
	err := r.Scan(&c.ID, &c.AccountID, &c.NativeID, &c.Title, &c.Color, &c.Default, &c.Writable)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

func (s *Store) calendars(ctx context.Context, q string, args ...any) ([]Calendar, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+calendarCols+` FROM calendars WHERE `+q, args...) // #nosec G202 -- q is a constant
	return sqlindex.Collect(rows, err, scanCalendar)
}

// Calendars returns the calendars of an account, default first, then
// writable ones, then by title.
func (s *Store) Calendars(ctx context.Context, accountID string) ([]Calendar, error) {
	return s.calendars(ctx, `account_id = ? ORDER BY is_default DESC, writable DESC, title COLLATE NOCASE`, accountID)
}

// SeriesRules maps the native IDs of an account's series to their repeat
// rules, as indexed, leaving out series without one.
func (s *Store) SeriesRules(ctx context.Context, accountID string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT series_id, max(recurrence) FROM events
		WHERE account_id = ? AND series_id <> '' AND recurrence <> '' GROUP BY series_id`, accountID)
	out := map[string]string{}
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var id, rule string
		if err := r.Scan(&id, &rule); err != nil {
			return err
		}
		p, _ := ParseID(id)
		out[p.Event] = rule
		return nil
	})
	return out, err
}

// GetCalendar returns one calendar.
func (s *Store) GetCalendar(ctx context.Context, id string) (Calendar, error) {
	return scanCalendar(s.db.QueryRowContext(ctx, `SELECT `+calendarCols+` FROM calendars WHERE id = ?`, id))
}

// FindCalendars matches titles case-insensitively within allowedSources,
// further limited to accountIDs when supplied.
func (s *Store) FindCalendars(ctx context.Context, title string, allowedSources, accountIDs []string) ([]Calendar, error) {
	if len(allowedSources) == 0 {
		return nil, nil
	}
	where, args := []string{`lower(title) = lower(?)`}, []any{strings.TrimSpace(title)}
	sqlindex.SourcePrefix(&where, &args, "account_id", allowedSources)
	sqlindex.In(&where, &args, "account_id", accountIDs)
	return s.calendars(ctx, strings.Join(where, " AND ")+` ORDER BY account_id`, args...)
}

// GetEvent returns one event, including deleted ones.
func (s *Store) GetEvent(ctx context.Context, id string) (Event, error) {
	return scanEvent(s.db.QueryRowContext(ctx, `SELECT `+eventCols+` FROM events WHERE id = ?`, id))
}

// Orders for EventQuery.
const (
	OrderStart     = "start"      // earliest first
	OrderStartDesc = "start_desc" // latest first
	OrderRelevance = "relevance"  // best text match first (with Text)
)

// EventQuery selects events.
type EventQuery struct {
	// Text is a full-text query over title, description, location and
	// attendees; every word must match as a prefix.
	Text string
	// Sources, AccountIDs and CalendarIDs narrow the search; empty means
	// all.
	Sources     []string
	AccountIDs  []string
	CalendarIDs []string
	// After and Before select events overlapping [After, Before).
	After, Before time.Time
	// Emails: only events one of these addresses is invited to or
	// organises.
	Emails []string
	// SeriesID: only occurrences of this series.
	SeriesID string
	// IncludeDeclined keeps events the user declined.
	IncludeDeclined bool
	// BusyOnly leaves out events marked free (they do not block time).
	BusyOnly bool
	// Order is OrderStart (default), OrderStartDesc or OrderRelevance.
	Order  string
	Limit  int
	Cursor string
}

func (q EventQuery) filter() ([]string, []any) {
	where := []string{"e.deleted = 0", "e.status <> '" + StatusCancelled + "'"}
	var args []any
	sqlindex.In(&where, &args, "e.calendar_id", q.CalendarIDs)
	sqlindex.In(&where, &args, "e.account_id", q.AccountIDs)
	sqlindex.SourcePrefix(&where, &args, "e.account_id", q.Sources)
	if q.SeriesID != "" {
		where = append(where, "e.series_id = ?")
		args = append(args, q.SeriesID)
	}
	sqlindex.TimeCond(&where, &args, "e.end_ts > ?", q.After)
	sqlindex.TimeCond(&where, &args, "e.start_ts < ?", q.Before)
	if len(q.Emails) > 0 {
		where = append(where, `e.id IN (SELECT event_id FROM event_emails WHERE email IN (`+sqlindex.Placeholders(len(q.Emails))+`))`)
		for _, m := range q.Emails {
			args = append(args, strings.ToLower(m))
		}
	}
	if !q.IncludeDeclined {
		where = append(where, "e.my_response <> '"+ResponseDeclined+"'")
	}
	if q.BusyOnly {
		where = append(where, "e.free = 0")
	}
	return where, args
}

// Events returns the events q selects and the cursor for the next page (""
// on the last page).
func (s *Store) Events(ctx context.Context, q EventQuery) ([]Event, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	where, args := q.filter()
	from := "events e"
	var order string
	switch q.Order {
	case "", OrderStart:
		order = "e.start_ts, e.end_ts, e.seq"
	case OrderStartDesc:
		order = "e.start_ts DESC, e.end_ts DESC, e.seq DESC"
	case OrderRelevance:
		if q.Text == "" {
			return nil, "", errors.New("order relevance needs a query")
		}
	default:
		return nil, "", fmt.Errorf("unknown order %q", q.Order)
	}
	if q.Text != "" {
		fq := sqlindex.FTSQuery(q.Text)
		if fq == "" {
			return []Event{}, "", nil
		}
		from = "events_fts JOIN events e ON e.seq = events_fts.rowid"
		where = append(where, "events_fts MATCH ?")
		args = append(args, fq)
		if q.Order == OrderRelevance {
			order = "bm25(events_fts, 5.0, 1.0, 2.0, 2.0), e.start_ts DESC"
		}
	}
	args = append(args, limit+1, cur.O)
	rows, err := s.db.QueryContext(ctx, `SELECT `+eventColsE+` FROM `+from+` WHERE `+strings.Join(where, " AND ")+ // #nosec G202 -- constant fragments
		` ORDER BY `+order+` LIMIT ? OFFSET ?`, args...)
	events, err := sqlindex.CollectAll(rows, err, scanEvent)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(events) > limit {
		events = events[:limit]
		next = sqlindex.Cursor{O: cur.O + limit}.Encode()
	}
	return events, next, nil
}

// UpdatesQuery selects changes for Updates.
type UpdatesQuery = sqlindex.UpdatesQuery

var eventFeed = sqlindex.Feed[Event]{Table: "events", Alias: "e", Cols: eventColsE, Scan: scanEvent, Seq: func(x Event) int64 { return x.ChangeSeq }}

// Updates returns events created, changed or deleted after the cursor,
// oldest change first, with the cursor for next time and whether more are
// waiting.
func (s *Store) Updates(ctx context.Context, q UpdatesQuery) ([]Event, string, bool, error) {
	return eventFeed.Updates(ctx, s.db, q)
}

// Address is an email address seen on events, with a name it had.
type Address struct{ Email, Name string }

// Addresses returns every attendee address in the index with the longest
// name it was given.
func (s *Store) Addresses(ctx context.Context) ([]Address, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT email, max(name) FROM event_emails GROUP BY email`)
	return sqlindex.Collect(rows, err, func(r scanner) (Address, error) {
		var a Address
		err := r.Scan(&a.Email, &a.Name)
		return a, err
	})
}

// Span is a stretch of time.
type Span struct{ Start, End time.Time }

// Busy returns the merged stretches of [from, to) that q's events block
// (declined and free events left out).
func (s *Store) Busy(ctx context.Context, q EventQuery, from, to time.Time) ([]Span, error) {
	q.After, q.Before, q.IncludeDeclined, q.BusyOnly, q.Text, q.Cursor = from, to, false, true, "", ""
	where, args := q.filter()
	rows, err := s.db.QueryContext(ctx, `SELECT e.start_ts, e.end_ts FROM events e WHERE `+strings.Join(where, " AND ")+` ORDER BY e.start_ts`, args...) // #nosec G202 -- constant fragments
	spans, err := sqlindex.Collect(rows, err, func(r scanner) (Span, error) {
		var a, b int64
		err := r.Scan(&a, &b)
		return Span{sqlindex.FromMS(a), sqlindex.FromMS(b)}, err
	})
	if err != nil {
		return nil, err
	}
	return MergeSpans(spans, from, to), nil
}

// MergeSpans clips spans to [from, to) and merges overlapping ones.
func MergeSpans(spans []Span, from, to time.Time) []Span {
	slices.SortFunc(spans, func(a, b Span) int { return a.Start.Compare(b.Start) })
	var out []Span
	for _, sp := range spans {
		if sp.Start.Before(from) {
			sp.Start = from
		}
		if sp.End.After(to) {
			sp.End = to
		}
		if !sp.End.After(sp.Start) {
			continue
		}
		if n := len(out); n > 0 && !sp.Start.After(out[n-1].End) {
			if sp.End.After(out[n-1].End) {
				out[n-1].End = sp.End
			}
			continue
		}
		out = append(out, sp)
	}
	return out
}

// FreeSlots returns the stretches of at least minLen in [from, to) that
// busy leaves open, within the hours [dayStart, dayEnd) of each day in loc
// (minutes after midnight; dayEnd 0 means the whole day).
func FreeSlots(busy []Span, from, to time.Time, minLen time.Duration, dayStart, dayEnd int, loc *time.Location) []Span {
	var out []Span
	day := time.Date(from.In(loc).Year(), from.In(loc).Month(), from.In(loc).Day(), 0, 0, 0, 0, loc)
	for ; day.Before(to); day = day.AddDate(0, 0, 1) {
		ws := day.Add(time.Duration(dayStart) * time.Minute)
		we := day.AddDate(0, 0, 1)
		if dayEnd > 0 {
			we = day.Add(time.Duration(dayEnd) * time.Minute)
		}
		if ws.Before(from) {
			ws = from
		}
		if we.After(to) {
			we = to
		}
		cur := ws
		for _, b := range busy {
			if !b.End.After(cur) || !b.Start.Before(we) {
				continue
			}
			if b.Start.Sub(cur) >= minLen {
				out = append(out, Span{cur, b.Start})
			}
			if b.End.After(cur) {
				cur = b.End
			}
		}
		if we.Sub(cur) >= minLen {
			out = append(out, Span{cur, we})
		}
	}
	return out
}

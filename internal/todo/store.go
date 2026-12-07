package todo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// ErrNotFound is returned when an account, list or task does not exist.
var ErrNotFound = errors.New("not found")

// IndexFile is the task index's file name.
const IndexFile = "todo.db"

const schema = sqlindex.MetaSchema + sqlindex.AccountsSchema + `
CREATE TABLE IF NOT EXISTS lists (
	id         TEXT PRIMARY KEY,
	account_id TEXT NOT NULL,
	native_id  TEXT NOT NULL,
	title      TEXT NOT NULL,
	is_default INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS lists_by_account ON lists (account_id);
CREATE TABLE IF NOT EXISTS tasks (
	seq          INTEGER PRIMARY KEY AUTOINCREMENT,
	id           TEXT NOT NULL UNIQUE,
	account_id   TEXT NOT NULL,
	list_id      TEXT NOT NULL,
	native_id    TEXT NOT NULL,
	parent_id    TEXT NOT NULL DEFAULT '',
	title        TEXT NOT NULL DEFAULT '',
	notes        TEXT NOT NULL DEFAULT '',
	url          TEXT NOT NULL DEFAULT '',
	due_date     TEXT NOT NULL DEFAULT '',
	due_at       INTEGER NOT NULL DEFAULT 0,
	due_sort     INTEGER,
	priority     INTEGER NOT NULL DEFAULT 0,
	completed    INTEGER NOT NULL DEFAULT 0,
	completed_ts INTEGER NOT NULL DEFAULT 0,
	created_ts   INTEGER NOT NULL DEFAULT 0,
	updated_ts   INTEGER NOT NULL DEFAULT 0,
	position     TEXT NOT NULL DEFAULT '',
	deleted      INTEGER NOT NULL DEFAULT 0,
	change_seq   INTEGER NOT NULL,
	change_kind  TEXT NOT NULL DEFAULT 'new'
);
CREATE INDEX IF NOT EXISTS tasks_by_list ON tasks (list_id, completed, due_sort);
CREATE INDEX IF NOT EXISTS tasks_by_account ON tasks (account_id);
CREATE INDEX IF NOT EXISTS tasks_by_parent ON tasks (parent_id);
CREATE INDEX IF NOT EXISTS tasks_by_change ON tasks (change_seq);
CREATE VIRTUAL TABLE IF NOT EXISTS tasks_fts USING fts5 (
	title, notes,
	content='tasks', content_rowid='seq', tokenize='unicode61 remove_diacritics 2'
);
CREATE TRIGGER IF NOT EXISTS tasks_ai AFTER INSERT ON tasks BEGIN
	INSERT INTO tasks_fts (rowid, title, notes) VALUES (new.seq, new.title, new.notes);
END;
CREATE TRIGGER IF NOT EXISTS tasks_ad AFTER DELETE ON tasks BEGIN
	INSERT INTO tasks_fts (tasks_fts, rowid, title, notes) VALUES ('delete', old.seq, old.title, old.notes);
END;
CREATE TRIGGER IF NOT EXISTS tasks_au AFTER UPDATE OF title, notes ON tasks BEGIN
	INSERT INTO tasks_fts (tasks_fts, rowid, title, notes) VALUES ('delete', old.seq, old.title, old.notes);
	INSERT INTO tasks_fts (rowid, title, notes) VALUES (new.seq, new.title, new.notes);
END;
`

// migrations are the index's schema versions (see sqlindex.Migrate).
var migrations = []string{
	// 1: the original schema (files created before versioning already
	// have it, and every statement is idempotent).
	schema,
	// 2: the message each task was made from, which task apps cannot store.
	`CREATE TABLE IF NOT EXISTS task_from (
		task_id         TEXT PRIMARY KEY,
		conversation_id TEXT NOT NULL,
		message_id      TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS task_from_by_conversation ON task_from (conversation_id);`,
}

// Store is the local task index, backed by one SQLite file that every
// source and the todo connector open.
type Store struct {
	db  *sql.DB          // reads; sh.Read
	sh  *sqlindex.Shared // the file's write connection and lock
	now func() time.Time
	// Loc is the user's time zone, for date-only due dates.
	Loc *time.Location
}

// Open opens (creating if needed) the store at path with owner-only
// permissions. Stores opened on the same path in one process share their
// connections and write lock.
func Open(ctx context.Context, path string) (*Store, error) {
	return wrap(sqlindex.OpenShared(ctx, path, migrations))
}

// OpenFor opens the task index shared by the connectors, from a connector's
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

// ChangeSeq grows with every change to the store's tasks.
func (s *Store) ChangeSeq(ctx context.Context) (int64, error) { return sqlindex.ChangeSeq(ctx, s.db) }

// Close releases the store. The underlying database closes when the last
// store using it is closed.
func (s *Store) Close() error { return s.sh.Close() }

// --- writes (sources) ---

// PutAccount records an account.
func (s *Store) PutAccount(ctx context.Context, a Account) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error { return sqlindex.PutAccount(ctx, tx, a) })
}

// RemoveAccount drops an account that is gone from its source: its tasks
// are deleted (get_updates reports them), then its lists and the account.
func (s *Store) RemoveAccount(ctx context.Context, accountID string) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error {
		ids, err := sqlindex.QueryStrings(ctx, tx, `SELECT id FROM tasks WHERE account_id = ? AND deleted = 0`, accountID)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := deleteTask(ctx, tx, id); err != nil {
				return err
			}
		}
		for _, q := range []string{`DELETE FROM lists WHERE account_id = ?`, `DELETE FROM accounts WHERE id = ?`} {
			if _, err := tx.ExecContext(ctx, q, accountID); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReplaceLists sets an account's lists. Tasks of lists that disappeared are
// deleted.
func (s *Store) ReplaceLists(ctx context.Context, accountID string, lists []List) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error {
		keep := map[string]bool{}
		for _, l := range lists {
			keep[l.ID] = true
			if _, err := tx.ExecContext(ctx, `INSERT INTO lists (id, account_id, native_id, title, is_default) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (id) DO UPDATE SET title = excluded.title, is_default = excluded.is_default`,
				l.ID, accountID, l.NativeID, l.Title, sqlindex.B2I(l.Default)); err != nil {
				return err
			}
		}
		old, err := sqlindex.QueryStrings(ctx, tx, `SELECT id FROM lists WHERE account_id = ?`, accountID)
		if err != nil {
			return err
		}
		for _, id := range old {
			if keep[id] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM lists WHERE id = ?`, id); err != nil {
				return err
			}
			ids, err := sqlindex.QueryStrings(ctx, tx, `SELECT id FROM tasks WHERE list_id = ? AND deleted = 0`, id)
			if err != nil {
				return err
			}
			for _, tid := range ids {
				if err := deleteTask(ctx, tx, tid); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// PutTask stores a task as its source now has it and returns it with its
// change sequence. Unchanged tasks keep their sequence, so polling clients
// only see real changes.
func (s *Store) PutTask(ctx context.Context, t Task) (Task, error) {
	err := s.sh.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		t, err = s.putTask(ctx, tx, t)
		return err
	})
	return t, err
}

// SyncTasks stores tasks from an incremental sync; tasks with Deleted set
// are deleted.
func (s *Store) SyncTasks(ctx context.Context, tasks []Task) error {
	if len(tasks) == 0 {
		return nil
	}
	return s.sh.Tx(ctx, func(tx *sql.Tx) error {
		for _, t := range tasks {
			if t.Deleted {
				if err := deleteTask(ctx, tx, t.ID); err != nil {
					return err
				}
				continue
			}
			if _, err := s.putTask(ctx, tx, t); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReplaceTasks stores a full snapshot of an account's tasks: tasks it does
// not contain are deleted.
func (s *Store) ReplaceTasks(ctx context.Context, accountID string, tasks []Task) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error {
		keep := map[string]bool{}
		for _, t := range tasks {
			keep[t.ID] = true
			if _, err := s.putTask(ctx, tx, t); err != nil {
				return err
			}
		}
		old, err := sqlindex.QueryStrings(ctx, tx, `SELECT id FROM tasks WHERE account_id = ? AND deleted = 0`, accountID)
		if err != nil {
			return err
		}
		for _, id := range old {
			if !keep[id] {
				if err := deleteTask(ctx, tx, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// DeleteTask marks a task deleted (kept as a tombstone for Updates).
func (s *Store) DeleteTask(ctx context.Context, id string) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error { return deleteTask(ctx, tx, id) })
}

func deleteTask(ctx context.Context, tx *sql.Tx, id string) error {
	var deleted bool
	err := tx.QueryRowContext(ctx, `SELECT deleted FROM tasks WHERE id = ?`, id).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) || deleted {
		return nil
	}
	if err != nil {
		return err
	}
	seq, err := sqlindex.NextChangeSeq(ctx, tx)
	if err != nil {
		return err
	}
	// Subtasks go with their parent, as at every source.
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET deleted = 1, change_seq = ?, change_kind = ? WHERE id = ? OR (parent_id = ? AND deleted = 0)`,
		seq, ChangeDeleted, id, id); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM task_from WHERE task_id = ?`, id)
	return err
}

// SetFrom records the message task id was made from; an empty
// ConversationID forgets it.
func (s *Store) SetFrom(ctx context.Context, id string, f From) error {
	return s.sh.Tx(ctx, func(tx *sql.Tx) error {
		if f.ConversationID == "" {
			_, err := tx.ExecContext(ctx, `DELETE FROM task_from WHERE task_id = ?`, id)
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO task_from (task_id, conversation_id, message_id) VALUES (?, ?, ?)
			ON CONFLICT (task_id) DO UPDATE SET conversation_id = excluded.conversation_id, message_id = excluded.message_id`,
			id, f.ConversationID, f.MessageID)
		return err
	})
}

// From is the message task id was made from, if Middlebird knows it.
func (s *Store) From(ctx context.Context, id string) (From, bool, error) {
	var f From
	err := s.db.QueryRowContext(ctx, `SELECT conversation_id, message_id FROM task_from WHERE task_id = ?`, id).Scan(&f.ConversationID, &f.MessageID)
	ok, err := sqlindex.Found(err)
	return f, ok, err
}

func (s *Store) putTask(ctx context.Context, tx *sql.Tx, t Task) (Task, error) {
	if t.UpdatedAt.IsZero() {
		t.UpdatedAt = s.now().UTC()
	}
	old, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, t.ID))
	exists := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return t, err
	}
	kind := ChangeNew
	if exists && !old.Deleted {
		if sameContent(old, t) {
			if sqlindex.MS(old.UpdatedAt) != sqlindex.MS(t.UpdatedAt) || old.Position != t.Position {
				_, err = tx.ExecContext(ctx, `UPDATE tasks SET updated_ts = ?, position = ? WHERE id = ?`, sqlindex.MS(t.UpdatedAt), t.Position, t.ID)
			}
			t.ChangeSeq, t.ChangeKind = old.ChangeSeq, old.ChangeKind
			return t, err
		}
		switch {
		case t.Completed && !old.Completed:
			kind = ChangeCompleted
		case !t.Completed && old.Completed:
			kind = ChangeReopened
		default:
			kind = ChangeUpdated
		}
	}
	seq, err := sqlindex.NextChangeSeq(ctx, tx)
	if err != nil {
		return t, err
	}
	var dueSort any
	if !t.Due.IsZero() {
		dueSort = sqlindex.MS(t.Due.Start(s.Loc))
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO tasks (id, account_id, list_id, native_id, parent_id, title, notes, url, due_date, due_at, due_sort,
			priority, completed, completed_ts, created_ts, updated_ts, position, deleted, change_seq, change_kind)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
		ON CONFLICT (id) DO UPDATE SET account_id = excluded.account_id, list_id = excluded.list_id, native_id = excluded.native_id,
			parent_id = excluded.parent_id, title = excluded.title, notes = excluded.notes, url = excluded.url, due_date = excluded.due_date,
			due_at = excluded.due_at, due_sort = excluded.due_sort, priority = excluded.priority, completed = excluded.completed,
			completed_ts = excluded.completed_ts, created_ts = excluded.created_ts, updated_ts = excluded.updated_ts, position = excluded.position,
			deleted = 0, change_seq = excluded.change_seq, change_kind = excluded.change_kind`,
		t.ID, t.AccountID, t.ListID, t.NativeID, t.ParentID, t.Title, t.Notes, t.URL, t.Due.Date, sqlindex.MS(t.Due.At), dueSort,
		t.Priority, sqlindex.B2I(t.Completed), sqlindex.MS(t.CompletedAt), sqlindex.MS(t.CreatedAt), sqlindex.MS(t.UpdatedAt), t.Position, seq, kind)
	t.Deleted, t.ChangeSeq, t.ChangeKind = false, seq, kind
	return t, err
}

// sameContent reports whether a task's user-visible fields are unchanged.
func sameContent(a, b Task) bool {
	return a.ListID == b.ListID && a.ParentID == b.ParentID && a.Title == b.Title && a.Notes == b.Notes && a.URL == b.URL &&
		a.Due.Date == b.Due.Date && sqlindex.MS(a.Due.At) == sqlindex.MS(b.Due.At) && a.Priority == b.Priority && a.Completed == b.Completed &&
		sqlindex.MS(a.CompletedAt) == sqlindex.MS(b.CompletedAt)
}

// --- reads ---

const taskCols = `id, account_id, list_id, native_id, parent_id, title, notes, url, due_date, due_at, priority,
	completed, completed_ts, created_ts, updated_ts, position, deleted, change_seq, change_kind`

// taskColsT is taskCols qualified with the alias t.
var taskColsT = sqlindex.PrefixCols("t.", taskCols)

type scanner = sqlindex.Scanner

func scanTask(r scanner) (Task, error) {
	var t Task
	var dueAt, compTS, createdTS, updatedTS int64
	err := r.Scan(&t.ID, &t.AccountID, &t.ListID, &t.NativeID, &t.ParentID, &t.Title, &t.Notes, &t.URL, &t.Due.Date, &dueAt, &t.Priority,
		&t.Completed, &compTS, &createdTS, &updatedTS, &t.Position, &t.Deleted, &t.ChangeSeq, &t.ChangeKind)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	t.Due.At, t.CompletedAt, t.CreatedAt, t.UpdatedAt = sqlindex.FromMS(dueAt), sqlindex.FromMS(compTS), sqlindex.FromMS(createdTS), sqlindex.FromMS(updatedTS)
	return t, err
}

// Accounts returns every account in the index, by ID.
func (s *Store) Accounts(ctx context.Context) ([]Account, error) { return sqlindex.Accounts(ctx, s.db) }

// ListSummary is a list with its task counts.
type ListSummary struct {
	List
	Open, Overdue int
}

// Lists returns the lists of an account, default first, then by title.
func (s *Store) Lists(ctx context.Context, accountID string) ([]ListSummary, error) {
	now := s.now()
	rows, err := s.db.QueryContext(ctx, `SELECT l.id, l.account_id, l.native_id, l.title, l.is_default,
			(SELECT count(*) FROM tasks t WHERE t.list_id = l.id AND t.deleted = 0 AND t.completed = 0),
			(SELECT count(*) FROM tasks t WHERE t.list_id = l.id AND t.deleted = 0 AND t.completed = 0 AND `+overdueSQL+`)
		FROM lists l WHERE l.account_id = ? ORDER BY l.is_default DESC, l.title COLLATE NOCASE`,
		sqlindex.MS(now), now.In(s.Loc).Format(time.DateOnly), accountID)
	return sqlindex.Collect(rows, err, func(r scanner) (ListSummary, error) {
		var l ListSummary
		err := r.Scan(&l.ID, &l.AccountID, &l.NativeID, &l.Title, &l.Default, &l.Open, &l.Overdue)
		return l, err
	})
}

const listCols = `id, account_id, native_id, title, is_default`

func scanList(r scanner) (List, error) {
	var l List
	err := r.Scan(&l.ID, &l.AccountID, &l.NativeID, &l.Title, &l.Default)
	if errors.Is(err, sql.ErrNoRows) {
		return l, ErrNotFound
	}
	return l, err
}

// GetList returns one list.
func (s *Store) GetList(ctx context.Context, id string) (List, error) {
	return scanList(s.db.QueryRowContext(ctx, `SELECT `+listCols+` FROM lists WHERE id = ?`, id))
}

// FindLists matches titles case-insensitively within allowedSources,
// further limited to accountIDs when supplied.
func (s *Store) FindLists(ctx context.Context, title string, allowedSources, accountIDs []string) ([]List, error) {
	if len(allowedSources) == 0 {
		return nil, nil
	}
	where, args := []string{`lower(title) = lower(?)`}, []any{strings.TrimSpace(title)}
	sqlindex.SourcePrefix(&where, &args, "account_id", allowedSources)
	sqlindex.In(&where, &args, "account_id", accountIDs)
	rows, err := s.db.QueryContext(ctx, `SELECT `+listCols+` FROM lists WHERE `+strings.Join(where, " AND ")+` ORDER BY account_id`, args...) // #nosec G202 -- constant fragments
	return sqlindex.Collect(rows, err, scanList)
}

// GetTask returns one task, including deleted ones.
func (s *Store) GetTask(ctx context.Context, id string) (Task, error) {
	return scanTask(s.db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, id))
}

// Subtasks returns a task's subtasks in source order.
func (s *Store) Subtasks(ctx context.Context, parentID string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE parent_id = ? AND deleted = 0 ORDER BY completed, position, title`, parentID)
	return sqlindex.CollectAll(rows, err, scanTask)
}

// Task statuses for TaskQuery.
const (
	StatusOpen      = "open"
	StatusCompleted = "completed"
	StatusAll       = "all"
)

// Orders for TaskQuery.
const (
	OrderDue     = "due"     // soonest due first, undated last
	OrderUpdated = "updated" // most recently changed first
	OrderCreated = "created" // newest first
)

// overdueSQL needs two args: now in ms and today's date.
const overdueSQL = `t.due_date <> '' AND ((t.due_at > 0 AND t.due_at < ?) OR (t.due_at = 0 AND t.due_date < ?))`

// TaskQuery selects tasks.
type TaskQuery struct {
	// Text is a full-text query over title and notes; every word must match
	// as a prefix. With Text, results are ranked by relevance.
	Text string
	// Sources, AccountIDs and ListIDs narrow the search; empty means all.
	Sources    []string
	AccountIDs []string
	ListIDs    []string
	// ParentID: only subtasks of this task.
	ParentID string
	// FromConversation: only tasks made from this conversation.
	FromConversation string
	// Status is StatusOpen (default), StatusCompleted or StatusAll.
	Status string
	// DueAfter and DueBefore bound the due date (tasks without one are
	// left out when either is set).
	DueAfter, DueBefore time.Time
	Overdue             bool
	// Order is OrderDue (default) or OrderUpdated or OrderCreated; ignored
	// with Text.
	Order  string
	Limit  int
	Cursor string
}

// Tasks returns the tasks q selects and the cursor for the next page ("" on
// the last page).
func (s *Store) Tasks(ctx context.Context, q TaskQuery) ([]Task, string, error) {
	cur, err := sqlindex.DecodeCursor(q.Cursor)
	if err != nil {
		return nil, "", err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	now := s.now()
	where := []string{"t.deleted = 0"}
	var args []any
	sqlindex.In(&where, &args, "t.list_id", q.ListIDs)
	sqlindex.In(&where, &args, "t.account_id", q.AccountIDs)
	sqlindex.SourcePrefix(&where, &args, "t.account_id", q.Sources)
	if q.ParentID != "" {
		where = append(where, "t.parent_id = ?")
		args = append(args, q.ParentID)
	}
	if q.FromConversation != "" {
		where = append(where, "t.id IN (SELECT task_id FROM task_from WHERE conversation_id = ?)")
		args = append(args, q.FromConversation)
	}
	switch q.Status {
	case "", StatusOpen:
		where = append(where, "t.completed = 0")
	case StatusCompleted:
		where = append(where, "t.completed = 1")
	case StatusAll:
	default:
		return nil, "", fmt.Errorf("unknown status %q", q.Status)
	}
	sqlindex.TimeCond(&where, &args, "t.due_sort >= ?", q.DueAfter)
	sqlindex.TimeCond(&where, &args, "t.due_sort < ?", q.DueBefore)
	if q.Overdue {
		where = append(where, "t.completed = 0 AND "+overdueSQL)
		args = append(args, sqlindex.MS(now), now.In(s.Loc).Format(time.DateOnly))
	}
	from := "tasks t"
	var order string
	if fq := sqlindex.FTSQuery(q.Text); q.Text != "" {
		if fq == "" {
			return []Task{}, "", nil
		}
		from = "tasks_fts JOIN tasks t ON t.seq = tasks_fts.rowid"
		where = append(where, "tasks_fts MATCH ?")
		args = append(args, fq)
		order = "bm25(tasks_fts, 5.0, 1.0), t.seq"
	} else {
		switch q.Order {
		case "", OrderDue:
			order = "t.completed, t.due_sort IS NULL, t.due_sort, t.priority = 0, t.priority, t.position, t.seq"
		case OrderUpdated:
			order = "t.updated_ts DESC, t.seq DESC"
		case OrderCreated:
			order = "t.created_ts DESC, t.seq DESC"
		default:
			return nil, "", fmt.Errorf("unknown order %q", q.Order)
		}
	}
	args = append(args, limit+1, cur.O)
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskColsT+` FROM `+from+` WHERE `+strings.Join(where, " AND ")+ // #nosec G202 -- constant fragments
		` ORDER BY `+order+` LIMIT ? OFFSET ?`, args...)
	tasks, err := sqlindex.CollectAll(rows, err, scanTask)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(tasks) > limit {
		tasks = tasks[:limit]
		next = sqlindex.Cursor{O: cur.O + limit}.Encode()
	}
	return tasks, next, nil
}

// UpdatesQuery selects changes for Updates.
type UpdatesQuery = sqlindex.UpdatesQuery

var taskFeed = sqlindex.Feed[Task]{Table: "tasks", Alias: "t", Cols: taskColsT, Scan: scanTask, Seq: func(x Task) int64 { return x.ChangeSeq }}

// Updates returns tasks created, changed, completed or deleted after the
// cursor, oldest change first, with the cursor for next time and whether
// more are waiting.
func (s *Store) Updates(ctx context.Context, q UpdatesQuery) ([]Task, string, bool, error) {
	return taskFeed.Updates(ctx, s.db, q)
}

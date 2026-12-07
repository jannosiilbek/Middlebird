// Package wakit is the whatsmeow plumbing shared by the connectors built on
// it: WhatsApp, and Messenger's end-to-end encrypted chats.
package wakit

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// OpenStore opens (creating it if needed) whatsmeow's device store at path
// and upgrades its schema. name describes the store in errors, e.g.
// "whatsapp session store".
func OpenStore(ctx context.Context, path, name string) (*sqlstore.Container, error) {
	if err := sqlindex.Create(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=fullfsync(1)&_pragma=checkpoint_fullfsync(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	container := sqlstore.NewWithDB(db, "sqlite3", nil)
	if err := container.Upgrade(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("upgrade %s: %w", name, err)
	}
	return container, nil
}

// Logger adapts slog to whatsmeow's logger. whatsmeow's debug and info
// output can include message metadata, so only warnings and errors pass.
func Logger(l *slog.Logger) waLog.Logger { return slogAdapter{l: l.With("lib", "whatsmeow")} }

type slogAdapter struct{ l *slog.Logger }

func (a slogAdapter) Warnf(msg string, args ...any)  { a.log(slog.LevelWarn, msg, args) }
func (a slogAdapter) Errorf(msg string, args ...any) { a.log(slog.LevelError, msg, args) }
func (a slogAdapter) Infof(string, ...any)           {}
func (a slogAdapter) Debugf(string, ...any)          {}
func (a slogAdapter) Sub(module string) waLog.Logger {
	return slogAdapter{l: a.l.With("module", module)}
}

func (a slogAdapter) log(level slog.Level, msg string, args []any) {
	a.l.Log(context.Background(), level, fmt.Sprintf(msg, args...))
}

package applecontacts

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

const book = `
CREATE TABLE ZABCDRECORD (Z_PK INTEGER PRIMARY KEY, Z_ENT INTEGER, ZUNIQUEID TEXT, ZNAME TEXT, ZFIRSTNAME TEXT, ZLASTNAME TEXT, ZNICKNAME TEXT, ZORGANIZATION TEXT);
CREATE TABLE ZABCDPHONENUMBER (Z_PK INTEGER PRIMARY KEY, ZOWNER INTEGER, ZFULLNUMBER TEXT);
CREATE TABLE ZABCDEMAILADDRESS (Z_PK INTEGER PRIMARY KEY, ZOWNER INTEGER, ZADDRESS TEXT);
CREATE TABLE Z_PRIMARYKEY (Z_ENT INTEGER, Z_NAME TEXT);
`

func writeBook(t *testing.T, home, uuid string, cards map[string]string) {
	t.Helper()
	dir := filepath.Join(home, "Library", "Application Support", "AddressBook", "Sources", uuid)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "AddressBook-v22.abcddb")
	_ = os.Remove(p)
	db, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(book); err != nil {
		t.Fatal(err)
	}
	pk := 0
	for name, phone := range cards {
		pk++
		if _, err := db.Exec(`INSERT INTO ZABCDRECORD (Z_PK, ZUNIQUEID, ZFIRSTNAME) VALUES (?, ?, ?)`, pk, name+":ABPerson", name); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO ZABCDPHONENUMBER (ZOWNER, ZFULLNUMBER) VALUES (?, ?)`, pk, phone); err != nil {
			t.Fatal(err)
		}
	}
}

func cards(t *testing.T, s *messaging.Store) []string {
	t.Helper()
	counts, err := s.CardCounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for a, n := range counts {
		for range n {
			out = append(out, a)
		}
	}
	slices.Sort(out)
	return out
}

func TestSyncKeepsWhatItCannotRead(t *testing.T) {
	ctx := context.Background()
	home, data := t.TempDir(), t.TempDir()
	idx, err := messaging.Open(ctx, messaging.IndexPath(data))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	writeBook(t, home, "AAA", map[string]string{"Mari": "+1 202 555 0144", "Jaan": "+1 202 555 0145"})
	writeBook(t, home, "BBB", map[string]string{"Eve": "+1 202 555 0146"})
	c := New()
	c.home, c.every = home, 1<<62
	if err := c.Start(ctx, connector.Env{DataDir: filepath.Join(data, "connectors", ID), Logger: slog.New(slog.DiscardHandler)}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop(ctx) }()
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := cards(t, idx); !slices.Equal(got, []string{"applecontacts:AAA", "applecontacts:AAA", "applecontacts:BBB"}) {
		t.Fatalf("cards = %v", got)
	}
	// An unreadable book keeps its cards and reports the error.
	bad := filepath.Join(home, "Library", "Application Support", "AddressBook", "Sources", "BBB", "AddressBook-v22.abcddb")
	if err := os.WriteFile(bad, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := cards(t, idx); len(got) != 3 {
		t.Fatalf("after a failed read = %v", got)
	}
	sts := c.Status(ctx)
	if len(sts) != 2 || sts[1].State != sources.AccountError {
		t.Errorf("status = %+v", sts)
	}
	// A book that is gone leaves once every remaining book was read.
	if err := os.RemoveAll(filepath.Dir(bad)); err != nil {
		t.Fatal(err)
	}
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := cards(t, idx); !slices.Equal(got, []string{"applecontacts:AAA", "applecontacts:AAA"}) {
		t.Errorf("after removing an account = %v", got)
	}
	// No readable address book at all changes nothing.
	c.home = t.TempDir()
	if err := c.sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := cards(t, idx); len(got) != 2 || c.Health(ctx).Status != connector.StatusDegraded {
		t.Errorf("without access = %v, %+v", got, c.Health(ctx))
	}
}

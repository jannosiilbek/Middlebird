// Package addressbook reads the macOS address book (Contacts) from its
// SQLite files, which Full Disk Access covers, so it needs neither cgo nor
// a separate Contacts permission. Every account Contacts syncs (iCloud,
// Google, Exchange, …) has its own file under Sources/<UUID>; cards on the
// Mac only are in the top-level file. Account names come from the macOS
// account list (Library/Accounts), whose account IDs name those folders.
package addressbook

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// LocalID is the ID of the account of cards kept on this Mac only.
const LocalID = "local"

// Account is one address-book file.
type Account struct {
	// ID is the Sources folder name (a UUID), or LocalID. It is stable while
	// the account stays in Contacts.
	ID   string
	Path string
	// Name is the macOS account's name (iCloud, a Google address), from the
	// system account list, when it has the account.
	Name string
}

// Accounts returns the address-book files under home that exist. When the
// Sources folder exists but cannot be listed (no Full Disk Access), it
// returns the files it found with the error, so that a caller never takes
// the accounts it cannot see for gone.
func Accounts(ctx context.Context, home string) ([]Account, error) {
	out, err := paths(home)
	if err != nil {
		return out, err
	}
	names := systemAccountNames(ctx, home)
	seen := map[string]int{}
	for i := range out {
		out[i].Name = names[out[i].ID]
		seen[out[i].Name]++
	}
	for i, a := range out { // one Apple ID can sync several address books
		if a.Name != "" && seen[a.Name] > 1 {
			out[i].Name += " " + a.ID[:min(8, len(a.ID))]
		}
	}
	return out, nil
}

// paths returns the address-book files under home that exist, without
// their names (see Accounts).
func paths(home string) ([]Account, error) {
	base := filepath.Join(home, "Library", "Application Support", "AddressBook")
	var out []Account
	if p := filepath.Join(base, "AddressBook-v22.abcddb"); exists(p) {
		out = append(out, Account{ID: LocalID, Path: p})
	}
	dirs, err := os.ReadDir(filepath.Join(base, "Sources"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return out, err
	}
	for _, d := range dirs {
		if p := filepath.Join(base, "Sources", d.Name(), "AddressBook-v22.abcddb"); d.IsDir() && exists(p) {
			out = append(out, Account{ID: d.Name(), Path: p})
		}
	}
	return out, nil
}

// Find returns the address-book file of account id under home, without
// its name. It returns messaging.ErrNotFound when there is none.
func Find(home, id string) (Account, error) {
	as, err := paths(home)
	for _, a := range as {
		if a.ID == id {
			return a, nil
		}
	}
	if err != nil {
		return Account{}, err
	}
	return Account{}, messaging.ErrNotFound
}

// systemAccountNames maps macOS account IDs, which name the Sources
// folders, to the accounts' names: the description of the top account
// (iCloud, Google, …) with its user name. Best effort: nil when the list
// cannot be read.
func systemAccountNames(ctx context.Context, home string) map[string]string {
	p := filepath.Join(home, "Library", "Accounts", "Accounts4.sqlite")
	if !exists(p) {
		return nil
	}
	db, err := sqlindex.OpenReadOnly(p)
	if err != nil {
		return nil
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(ctx, `WITH RECURSIVE up (id, pk, parent, depth) AS (
			SELECT ZIDENTIFIER, Z_PK, ZPARENTACCOUNT, 0 FROM ZACCOUNT WHERE ZIDENTIFIER IS NOT NULL
			UNION ALL SELECT up.id, a.Z_PK, a.ZPARENTACCOUNT, up.depth + 1 FROM up JOIN ZACCOUNT a ON a.Z_PK = up.parent WHERE up.depth < 5)
		SELECT up.id, COALESCE(a.ZACCOUNTDESCRIPTION, ''), COALESCE(a.ZUSERNAME, '') FROM up JOIN ZACCOUNT a ON a.Z_PK = up.pk
		WHERE up.parent IS NULL OR NOT EXISTS (SELECT 1 FROM ZACCOUNT b WHERE b.Z_PK = up.parent)`)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var id, desc, user string
		if rows.Scan(&id, &desc, &user) != nil {
			return nil
		}
		name, user := strings.TrimSpace(desc), strings.TrimSpace(user)
		switch {
		case name == "":
			name = user
		case user != "" && !strings.EqualFold(user, name):
			name += " (" + user + ")"
		}
		if name != "" {
			out[id] = name
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// Book is what one address-book file holds.
type Book struct {
	// Name is the account's name in Contacts (iCloud, a Google address),
	// when the file records one.
	Name string
	// Cards are the entries with a phone number or email address.
	Cards []messaging.ContactCard
}

// cardName is a card's display name: first and last name, else nickname,
// else organisation; cardOrg is its organisation.
const (
	cardName = `TRIM(COALESCE(NULLIF(TRIM(COALESCE(r.ZFIRSTNAME, '') || ' ' || COALESCE(r.ZLASTNAME, '')), ''), r.ZNICKNAME, r.ZORGANIZATION, ''))`
	cardOrg  = `TRIM(COALESCE(r.ZORGANIZATION, ''))`
)

// Read reads an address-book file, read-only. Card IDs are the cards' own
// unique IDs, which survive edits and syncs.
func Read(ctx context.Context, a Account) (Book, error) {
	var b Book
	db, err := sqlindex.OpenReadOnly(a.Path)
	if err != nil {
		return b, err
	}
	defer func() { _ = db.Close() }()
	// Cards are keyed by their unique ID where the file has one (it has on
	// every macOS since 10.7), else by row number.
	key := "'pk' || r.Z_PK"
	cols, err := recordColumns(ctx, db)
	if err != nil {
		return b, fmt.Errorf("read %s: %w", a.ID, err)
	}
	if cols["ZUNIQUEID"] {
		key = "COALESCE(r.ZUNIQUEID, 'pk' || r.Z_PK)"
	}
	cards := map[string]*messaging.ContactCard{}
	var order []string
	read := func(table, column string, add func(c *messaging.ContactCard, v string)) error {
		// #nosec G202 -- key, table and column are constants.
		rows, err := db.QueryContext(ctx, `SELECT `+key+`, `+cardName+`, `+cardOrg+`, x.`+column+` FROM `+table+` x
			JOIN ZABCDRECORD r ON r.Z_PK = x.ZOWNER WHERE x.`+column+` IS NOT NULL ORDER BY r.Z_PK`)
		if err != nil {
			return fmt.Errorf("read %s: %w", a.ID, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, name, org, v string
			if err := rows.Scan(&id, &name, &org, &v); err != nil {
				return err
			}
			c := cards[id]
			if c == nil {
				c = &messaging.ContactCard{ID: strings.TrimSuffix(id, ":ABPerson"), Name: name, Organization: org}
				cards[id] = c
				order = append(order, id)
			}
			add(c, v)
		}
		return rows.Err()
	}
	if err := read("ZABCDPHONENUMBER", "ZFULLNUMBER", func(c *messaging.ContactCard, v string) { c.Phones = append(c.Phones, v) }); err != nil {
		return b, err
	}
	if err := read("ZABCDEMAILADDRESS", "ZADDRESS", func(c *messaging.ContactCard, v string) { c.Emails = append(c.Emails, v) }); err != nil {
		return b, err
	}
	for _, id := range order {
		b.Cards = append(b.Cards, *cards[id])
	}
	// The account's name, where the file keeps one (container records).
	_ = db.QueryRowContext(ctx, `SELECT ZNAME FROM ZABCDRECORD WHERE Z_ENT = (SELECT Z_ENT FROM Z_PRIMARYKEY WHERE Z_NAME = 'ABCDContainer')
		AND COALESCE(ZNAME, '') != '' LIMIT 1`).Scan(&b.Name)
	return b, nil
}

// Photo returns the image of card id (a Card ID from Read) in account a:
// its thumbnail, else its full image. Contacts keeps an image in the row,
// marked with a leading 1, or in a file of the account's external-data
// folder named by the UUID after a leading 2. It returns
// messaging.ErrNotFound when the card has no image.
func Photo(ctx context.Context, a Account, id string) ([]byte, error) {
	db, err := sqlindex.OpenReadOnly(a.Path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	has, err := recordColumns(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", a.ID, err)
	}
	match := "'pk' || Z_PK = ?1"
	if has["ZUNIQUEID"] {
		match = "ZUNIQUEID IN (?1, ?1 || ':ABPerson') OR (ZUNIQUEID IS NULL AND " + match + ")"
	}
	for _, c := range []string{"ZTHUMBNAILIMAGEDATA", "ZIMAGEDATA"} {
		if !has[c] {
			continue
		}
		var v []byte
		// #nosec G202 -- c and match are constants.
		err := db.QueryRowContext(ctx, `SELECT `+c+` FROM ZABCDRECORD WHERE (`+match+`) AND `+c+` IS NOT NULL LIMIT 1`, id).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", a.ID, err)
		}
		if data, err := decodeImage(a, v); err != nil || len(data) > 0 {
			return data, err
		}
	}
	return nil, messaging.ErrNotFound
}

// recordColumns returns the set of ZABCDRECORD's columns, which differ
// between macOS versions.
func recordColumns(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	names, err := sqlindex.QueryStrings(ctx, db, "SELECT name FROM pragma_table_info('ZABCDRECORD')")
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out, nil
}

// decodeImage decodes a Core Data image column (see Photo).
func decodeImage(a Account, v []byte) ([]byte, error) {
	if len(v) == 0 {
		return nil, nil
	}
	switch v[0] {
	case 1:
		return v[1:], nil
	case 2:
		name := strings.TrimRight(string(v[1:]), "\x00")
		if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
			return nil, nil
		}
		data, err := os.ReadFile(filepath.Join(filepath.Dir(a.Path), ".AddressBook-v22_SUPPORT", "_EXTERNAL_DATA", name)) // #nosec G304 -- a plain file name in the account's folder
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return data, err
	}
	return v, nil
}

package addressbook

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

func TestRead(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "Library", "Application Support", "AddressBook", "Sources", "3F2A")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "AddressBook-v22.abcddb"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE Z_PRIMARYKEY (Z_ENT INTEGER, Z_NAME TEXT);
		INSERT INTO Z_PRIMARYKEY VALUES (19, 'ABCDContainer'), (22, 'ABCDContact');
		CREATE TABLE ZABCDRECORD (Z_PK INTEGER PRIMARY KEY, Z_ENT INTEGER, ZUNIQUEID TEXT, ZNAME TEXT, ZFIRSTNAME TEXT, ZLASTNAME TEXT, ZNICKNAME TEXT, ZORGANIZATION TEXT);
		CREATE TABLE ZABCDPHONENUMBER (Z_PK INTEGER PRIMARY KEY, ZOWNER INTEGER, ZFULLNUMBER TEXT);
		CREATE TABLE ZABCDEMAILADDRESS (Z_PK INTEGER PRIMARY KEY, ZOWNER INTEGER, ZADDRESS TEXT);
		INSERT INTO ZABCDRECORD VALUES (1, 19, 'C1', 'iCloud', NULL, NULL, NULL, NULL), (2, 22, 'AB12:ABPerson', NULL, 'Mari', 'Example', NULL, NULL),
			(3, 22, 'CD34:ABPerson', NULL, NULL, NULL, NULL, 'Jane Corp'), (4, 22, 'EF56:ABPerson', NULL, 'No', 'Numbers', NULL, NULL);
		INSERT INTO ZABCDPHONENUMBER VALUES (1, 2, '+12025550161'), (2, 2, '+1 202 555 0143');
		INSERT INTO ZABCDEMAILADDRESS VALUES (1, 3, 'Jane@Example.com'), (2, 2, 'mari@example.com');`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	accounts := filepath.Join(home, "Library", "Accounts")
	if err := os.MkdirAll(accounts, 0o700); err != nil {
		t.Fatal(err)
	}
	if db, err = sql.Open("sqlite", "file:"+filepath.Join(accounts, "Accounts4.sqlite")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE ZACCOUNT (Z_PK INTEGER PRIMARY KEY, ZIDENTIFIER TEXT, ZACCOUNTDESCRIPTION TEXT, ZUSERNAME TEXT, ZPARENTACCOUNT INTEGER);
		INSERT INTO ZACCOUNT VALUES (1, 'TOP', 'iCloud', 'mari@cloud.example', NULL), (2, '3F2A', 'CardDAV', NULL, 1), (3, '9B1C0D2E3F', 'CardDAV', NULL, 1);`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	as, err := Accounts(context.Background(), home)
	if err != nil || len(as) != 1 || as[0].ID != "3F2A" || as[0].Name != "iCloud (mari@cloud.example)" {
		t.Fatalf("accounts = %+v, %v", as, err)
	}
	// A second address book of the same Apple ID gets its ID in the name.
	second := filepath.Join(home, "Library", "Application Support", "AddressBook", "Sources", "9B1C0D2E3F")
	if err := os.MkdirAll(second, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second, "AddressBook-v22.abcddb"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if two, err := Accounts(context.Background(), home); err != nil || len(two) != 2 ||
		two[0].Name != "iCloud (mari@cloud.example) 3F2A" || two[1].Name != "iCloud (mari@cloud.example) 9B1C0D2E" {
		t.Fatalf("accounts = %+v, %v", two, err)
	}
	b, err := Read(context.Background(), as[0])
	if err != nil {
		t.Fatal(err)
	}
	if b.Name != "iCloud" || len(b.Cards) != 2 {
		t.Fatalf("book = %+v", b)
	}
	if c := b.Cards[0]; c.ID != "AB12" || c.Name != "Mari Example" || len(c.Phones) != 2 || len(c.Emails) != 1 {
		t.Errorf("mari = %+v", c)
	}
	if c := b.Cards[1]; c.ID != "CD34" || c.Name != "Jane Corp" {
		t.Errorf("jane = %+v", c)
	}
	if _, err := Read(context.Background(), Account{ID: "gone", Path: filepath.Join(home, "nope.abcddb")}); err == nil {
		t.Error("a missing file must be an error, not an empty book")
	}
}

func TestPhoto(t *testing.T) {
	dir := t.TempDir()
	a := Account{ID: "3F2A", Path: filepath.Join(dir, "AddressBook-v22.abcddb")}
	db, err := sql.Open("sqlite", "file:"+a.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE ZABCDRECORD (Z_PK INTEGER PRIMARY KEY, ZUNIQUEID TEXT, ZTHUMBNAILIMAGEDATA BLOB, ZIMAGEDATA BLOB);
		INSERT INTO ZABCDRECORD VALUES (1, 'AB12:ABPerson', X'01FFD8FF', NULL), (2, 'CD34:ABPerson', NULL, X'02696D6700'),
			(3, NULL, X'89504E47', NULL), (4, 'EF56:ABPerson', NULL, NULL), (5, 'GH78:ABPerson', NULL, X'022E2E2F6574632F70617373776400');`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	ext := filepath.Join(dir, ".AddressBook-v22_SUPPORT", "_EXTERNAL_DATA")
	if err := os.MkdirAll(ext, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ext, "img"), []byte("external"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for id, want := range map[string]string{"AB12": "\xff\xd8\xff", "CD34": "external", "pk3": "\x89PNG"} {
		if got, err := Photo(ctx, a, id); err != nil || string(got) != want {
			t.Errorf("photo %s = %q, %v; want %q", id, got, err, want)
		}
	}
	for _, id := range []string{"EF56", "GH78", "nobody"} {
		if got, err := Photo(ctx, a, id); !errors.Is(err, messaging.ErrNotFound) {
			t.Errorf("photo %s = %q, %v; want not found", id, got, err)
		}
	}
}

package outlook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jannosiilbek/Middlebird/internal/atomicfile"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"golang.org/x/oauth2"
)

func guid(s string) bool { return len(s) == 36 && uuid.Validate(s) == nil }

func (app publicApp) valid() bool {
	return guid(app.ClientID) && (app.Tenant == "common" || app.Tenant == "organizations" || app.Tenant == "consumers" || guid(app.Tenant))
}

// Configure selects the Entra public-client app for subsequent logins.
// Existing grants stay bound to the app and authority that issued them.
func Configure(s secrets.Store, clientID, tenant string) error {
	if tenant == "" {
		tenant = "common"
	}
	app := publicApp{ClientID: strings.TrimSpace(clientID), Tenant: strings.ToLower(strings.TrimSpace(tenant))}
	if !app.valid() {
		return errors.New("supply an application client ID (GUID) and a tenant GUID, common, organizations or consumers")
	}
	return saveSecret(s, appKey, app)
}

func (app publicApp) config(write, send bool) *oauth2.Config {
	scope := "Mail.Read"
	if write {
		scope = "Mail.ReadWrite"
	}
	scopes := []string{"offline_access", "User.Read", scope}
	if send {
		scopes = append(scopes, "Mail.Send")
	}
	base := "https://login.microsoftonline.com/" + app.Tenant + "/oauth2/v2.0/"
	return &oauth2.Config{ClientID: app.ClientID, Endpoint: oauth2.Endpoint{
		DeviceAuthURL: base + "devicecode", TokenURL: base + "token", AuthStyle: oauth2.AuthStyleInParams,
	}, Scopes: scopes}
}

// Login authorizes a mailbox through Microsoft's delegated device flow.
// The account alias cannot be redirected to another mailbox on relogin.
func Login(ctx context.Context, dir string, s secrets.Store, alias string, write, send bool, out io.Writer) error {
	if !email.ValidAlias(alias) {
		return errors.New("choose a lowercase Outlook alias of 1–32 letters, digits, hyphens or underscores, starting with a letter or digit")
	}
	var app publicApp
	if err := readSecret(s, appKey, &app); errors.Is(err, secrets.ErrNotFound) {
		return errors.New("configure the public app with middlebird outlook setup first")
	} else if err != nil {
		return err
	}
	if !app.valid() {
		return errors.New("invalid Outlook public app configuration; run middlebird outlook setup")
	}
	hc := authHTTP(ctx)
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, oauth2.HTTPClient, hc), 16*time.Minute)
	defer cancel()
	conf := app.config(write, send)
	device, err := conf.DeviceAuth(ctx)
	if err != nil {
		return authFailure(ctx, "starting device login", err)
	}
	if device.DeviceCode == "" || device.UserCode == "" || device.VerificationURI == "" || device.Interval < 0 || device.Interval > 900 {
		return errors.New("invalid device authorization response from Microsoft")
	}
	if _, err := fmt.Fprintf(out, "To authorize Outlook account %q, visit %s and enter %s.\n", alias, device.VerificationURI, device.UserCode); err != nil {
		return err
	}
	tok, err := conf.DeviceAccessToken(ctx, device)
	if err != nil {
		return authFailure(ctx, "device login", err)
	}
	if err := checkToken(tok, write, send); err != nil {
		return err
	}
	if tok.RefreshToken == "" {
		return errors.New("missing offline refresh grant from Microsoft")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://graph.microsoft.com/v1.0/me?$select=id,mail,userPrincipalName", nil)
	if err != nil {
		return err
	}
	tok.SetAuthHeader(req)
	resp, err := hc.Do(req)
	if err != nil {
		return errors.New("could not read the signed-in Microsoft identity")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the Microsoft identity lookup returned HTTP %d", resp.StatusCode)
	}
	var me struct{ ID, Mail, UserPrincipalName string }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&me); err != nil || me.ID == "" || len(me.ID) > 256 {
		return errors.New("incomplete user profile from Microsoft")
	}
	var address string
	for _, candidate := range []string{me.Mail, me.UserPrincipalName} {
		candidate = strings.TrimSpace(candidate)
		if a, err := mail.ParseAddress(candidate); err == nil && a.Name == "" && a.Address == candidate {
			address = strings.ToLower(a.Address)
			break
		}
	}
	if address == "" {
		return errors.New("missing mailbox address in the Microsoft profile")
	}
	lock, err := lockAccount(ctx, dir, alias)
	if err != nil {
		return err
	}
	defer lock.Release()
	if old, err := loadGrant(s, alias); err == nil && old.Owner != me.ID {
		return errors.New("this Outlook alias belongs to a different Microsoft identity; choose a different alias")
	} else if err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return err
	}
	ownerFile := filepath.Join(accountDir(dir, alias), "owner")
	sum := sha256.Sum256([]byte(me.ID))
	owner := hex.EncodeToString(sum[:])
	data, err := os.ReadFile(ownerFile) // #nosec G304 -- alias validated before constructing path
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := atomicfile.Write(ownerFile, []byte(owner)); err != nil {
			return err
		}
	case err != nil:
		return err
	case string(data) != owner:
		return errors.New("this Outlook alias belongs to a different Microsoft identity; choose a different alias")
	}
	generation, err := uuid.NewRandom()
	if err != nil {
		return err
	}
	g := grant{Account: Account{Alias: alias, Owner: me.ID, Email: address, Write: write, Send: send},
		App: app, Generation: generation.String(), Refresh: tok.RefreshToken}
	return saveSecret(s, grantKey(alias), g)
}

// Logout removes the local delegated grant. The owner binding stays with the
// alias to prevent another mailbox inheriting its index and subscriptions.
func Logout(dir string, s secrets.Store, alias string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	lock, err := lockAccount(ctx, dir, alias)
	if err != nil {
		return err
	}
	defer lock.Release()
	return s.Delete(grantKey(alias))
}

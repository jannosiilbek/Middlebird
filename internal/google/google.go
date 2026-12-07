// Package google is what Middlebird's Google connectors share: one OAuth client
// (a "Desktop app" client, usually gog's), one browser login per Google
// account that grants every scope Middlebird uses, the account registry and
// refresh tokens in the Keychain, and rate-limited, retrying API calls.
//
// Gmail, Google Tasks, Google Calendar and Google Contacts all read the accounts logged in
// here, so the user logs in once per account (`middlebird gmail login --alias
// <name>`). The
// Keychain items keep their original gmail/ names so logins made before
// Tasks existed keep working.
package google

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
	googleoauth "golang.org/x/oauth2/google"
	"google.golang.org/api/googleapi"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

// Keychain items, all under the "middlebird" service.
const (
	SecretClient   = "gmail/client"   // OAuth client: {"client_id","client_secret"}
	SecretAccounts = "gmail/accounts" // logged-in accounts: [{"alias","email","login_at","scopes"}]
	SecretTokenPfx = "gmail/token/"   // + alias: the account's refresh token
)

// OAuth scopes Middlebird asks for at login.
const (
	// ScopeGmail is Gmail's read, send, draft and label-change scope (all but
	// permanent deletion), which the Gmail read and write tools need.
	ScopeGmail = "https://www.googleapis.com/auth/gmail.modify"
	// ScopeTasks reads and changes Google Tasks.
	ScopeTasks = "https://www.googleapis.com/auth/tasks"
	// ScopeCalendar reads and changes Google Calendar (calendars and events).
	ScopeCalendar = "https://www.googleapis.com/auth/calendar"
	// ScopeContacts reads Google Contacts (read-only).
	ScopeContacts = "https://www.googleapis.com/auth/contacts.readonly"
	// ScopeOtherContacts reads "Other contacts": the people Gmail saved
	// from mail the user exchanged (read-only).
	ScopeOtherContacts = "https://www.googleapis.com/auth/contacts.other.readonly"
)

// LoginScopes is what every login asks for, so one login per account
// serves all Google connectors.
var LoginScopes = []string{ScopeGmail, ScopeTasks, ScopeCalendar, ScopeContacts, ScopeOtherContacts}

// LoginCommand is the command that logs an account in (again).
func LoginCommand(alias string) string { return "middlebird gmail login --alias " + alias }

// Client is the Google OAuth client (a "Desktop app" client).
type Client struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

// OAuth returns the client's OAuth config for LoginScopes.
func (c Client) OAuth(redirect string) *oauth2.Config {
	return &oauth2.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret, Endpoint: googleoauth.Endpoint, Scopes: LoginScopes, RedirectURL: redirect}
}

// ErrNoClient means `middlebird gmail setup` has not been run.
var ErrNoClient = errors.New("no Google OAuth client is set up: run `middlebird gmail setup`")

// LoadClient reads the OAuth client from s.
func LoadClient(s secrets.Store) (Client, error) {
	raw, err := s.Get(SecretClient)
	if errors.Is(err, secrets.ErrNotFound) {
		return Client{}, ErrNoClient
	}
	if err != nil {
		return Client{}, err
	}
	var c Client
	if err := json.Unmarshal([]byte(raw), &c); err != nil || c.ClientID == "" {
		return Client{}, fmt.Errorf("the stored Google OAuth client is unreadable; run `middlebird gmail setup` again")
	}
	return c, nil
}

// Account is one logged-in Google account in the Keychain registry.
type Account struct {
	Alias   string    `json:"alias"`
	Email   string    `json:"email"`
	LoginAt time.Time `json:"login_at"`
	// Scopes Google granted at login; empty for logins made before Middlebird
	// recorded them.
	Scopes []string `json:"scopes,omitempty"`
}

// Granted reports whether the login granted scope. Logins that did not
// record their scopes are assumed to have granted it; the API then tells.
func (a Account) Granted(scope string) bool {
	return len(a.Scopes) == 0 || slices.Contains(a.Scopes, scope)
}

// LoadAccounts reads the logged-in accounts.
func LoadAccounts(s secrets.Store) ([]Account, error) {
	raw, err := s.Get(SecretAccounts)
	if errors.Is(err, secrets.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var as []Account
	if err := json.Unmarshal([]byte(raw), &as); err != nil {
		return nil, fmt.Errorf("the stored Google account list is unreadable: %w", err)
	}
	return as, nil
}

// SaveAccounts writes the logged-in accounts, sorted by alias.
func SaveAccounts(s secrets.Store, as []Account) error {
	slices.SortFunc(as, func(a, b Account) int { return strings.Compare(a.Alias, b.Alias) })
	b, _ := json.Marshal(as)
	return s.Set(SecretAccounts, string(b))
}

// LoadToken reads an account's refresh token.
func LoadToken(s secrets.Store, alias string) (*oauth2.Token, error) {
	raw, err := s.Get(SecretTokenPfx + alias)
	if err != nil {
		return nil, err
	}
	var t oauth2.Token
	if err := json.Unmarshal([]byte(raw), &t); err != nil || t.RefreshToken == "" {
		return nil, fmt.Errorf("the stored token for %s is unreadable; run `%s` again", alias, LoginCommand(alias))
	}
	return &t, nil
}

// TokenSource returns a refreshing token source for an account.
func TokenSource(s secrets.Store, c Client, alias string) (oauth2.TokenSource, error) {
	tok, err := LoadToken(s, alias)
	if err != nil {
		return nil, err
	}
	return oauth2.ReuseTokenSource(nil, c.OAuth("").TokenSource(context.Background(), tok)), nil
}

// HTTPClient returns an authorised HTTP client for an API client library.
func HTTPClient(ctx context.Context, ts oauth2.TokenSource) *http.Client {
	hc := oauth2.NewClient(ctx, ts)
	hc.Timeout = 2 * time.Minute
	return hc
}

// Authorize returns an account's authorised HTTP client for an API client
// library.
func Authorize(ctx context.Context, s secrets.Store, c Client, alias string) (*http.Client, error) {
	ts, err := TokenSource(s, c, alias)
	if err != nil {
		return nil, err
	}
	return HTTPClient(ctx, ts), nil
}

// --- setup ---

// GogCredentialsPath is where gog (gogcli) keeps its OAuth client.
func GogCredentialsPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "gogcli", "credentials.json")
}

// ParseClientFile reads an OAuth client file: Google's download format
// ({"installed": {...}} or {"web": {...}}) or a flat {"client_id",
// "client_secret"} as gog writes it.
func ParseClientFile(b []byte) (Client, error) {
	var doc struct {
		Client
		Installed *Client `json:"installed"`
		Web       *Client `json:"web"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return Client{}, fmt.Errorf("not a JSON OAuth client file: %w", err)
	}
	c := doc.Client
	switch {
	case doc.Installed != nil:
		c = *doc.Installed
	case doc.Web != nil:
		c = *doc.Web
	}
	if c.ClientID == "" {
		return Client{}, errors.New("the file has no client_id")
	}
	return c, nil
}

// SetupOptions configures Setup.
type SetupOptions struct {
	// Path of the client file; empty means gog's credentials.json.
	Path    string
	Secrets secrets.Store
	// GogSecret looks up gog's client secret (gog keeps it in the Keychain,
	// not in the file); nil skips that.
	GogSecret func() (string, error)
	// AskSecret asks the user for the client secret as a last resort.
	AskSecret func() (string, error)
	Out       io.Writer
}

// Setup imports an OAuth client into the Keychain.
func Setup(o SetupOptions) error {
	path := o.Path
	if path == "" {
		path = GogCredentialsPath()
	}
	b, err := os.ReadFile(path) // #nosec G304 -- a path the local user chose
	if err != nil {
		return fmt.Errorf("read %s: %w (download a Desktop OAuth client JSON from Google Cloud Console and pass its path)", path, err)
	}
	c, err := ParseClientFile(b)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if c.ClientSecret == "" && o.GogSecret != nil {
		_, _ = fmt.Fprintln(o.Out, "The file has no client secret; reading gog's client secret from the Keychain (macOS may ask you to allow this).")
		if s, err := o.GogSecret(); err == nil && s != "" {
			c.ClientSecret = s
		} else if err != nil {
			_, _ = fmt.Fprintf(o.Out, "Could not read it: %v\n", err)
		}
	}
	if c.ClientSecret == "" && o.AskSecret != nil {
		if c.ClientSecret, err = o.AskSecret(); err != nil {
			return err
		}
	}
	c.ClientSecret = strings.TrimSpace(c.ClientSecret)
	if c.ClientSecret == "" {
		return errors.New("no client secret: Google's token endpoint requires it even for Desktop clients")
	}
	raw, _ := json.Marshal(c) // #nosec G117 -- stored in the Keychain
	if err := o.Secrets.Set(SecretClient, string(raw)); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(o.Out, "Stored OAuth client %s… in the Keychain. Next: `%s`.\n", c.ClientID[:min(len(c.ClientID), 12)], LoginCommand("<name>"))
	return nil
}

// GogClientSecret returns the client secret gog stored in the Keychain for
// its default client. get reads a Keychain item by service and account.
// Only the client secret is read, never gog's tokens.
func GogClientSecret(get func(service, account string) (string, error)) (string, error) {
	v, err := get("gogcli", "client/default/client-secret")
	if err != nil {
		return "", err
	}
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "{") {
		var c Client
		if json.Unmarshal([]byte(v), &c) == nil {
			return c.ClientSecret, nil
		}
	}
	return v, nil
}

// --- login ---

// LoginOptions configures Login.
type LoginOptions struct {
	Alias   string
	Hint    string // optional email address to preselect in Google's chooser
	Secrets secrets.Store
	Out     io.Writer
	// Identify returns the logged-in account's email address and a one-line
	// summary for the user (e.g. the mailbox size). Required.
	Identify func(ctx context.Context, ts oauth2.TokenSource) (email, summary string, err error)
	// OpenBrowser opens the consent URL; nil uses the OS default.
	OpenBrowser func(url string) error
	Timeout     time.Duration
}

// Login runs Google's OAuth consent in the browser (loopback redirect with
// PKCE) for LoginScopes and stores the account's refresh token in the
// Keychain. Running Google connectors pick the login up within 15 seconds.
func Login(ctx context.Context, o LoginOptions) error {
	if !email.ValidAlias(o.Alias) {
		return fmt.Errorf("alias %q is not valid: use lowercase letters, digits, - and _ (e.g. work or personal)", o.Alias)
	}
	client, err := LoadClient(o.Secrets)
	if err != nil {
		return err
	}
	accounts, err := LoadAccounts(o.Secrets)
	if err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	redirect := fmt.Sprintf("http://127.0.0.1:%d/", ln.Addr().(*net.TCPAddr).Port)
	cfg := client.OAuth(redirect)
	verifier := oauth2.GenerateVerifier()
	stateTok := randomHex(16)
	opts := []oauth2.AuthCodeOption{oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", "select_account consent"), oauth2.S256ChallengeOption(verifier)}
	if o.Hint != "" {
		opts = append(opts, oauth2.SetAuthURLParam("login_hint", o.Hint))
	}
	authURL := cfg.AuthCodeURL(stateTok, opts...)

	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/" || (q.Get("code") == "" && q.Get("error") == "") {
			http.NotFound(w, r)
			return
		}
		var res result
		switch {
		case q.Get("state") != stateTok:
			res.err = errors.New("the browser returned a different login request (state mismatch); try again")
		case q.Get("error") != "":
			res.err = fmt.Errorf("access was not granted: %s", q.Get("error"))
		default:
			res.code = q.Get("code")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		msg := "Middlebird is now connected to this Google account. You can close this tab."
		if res.err != nil {
			msg = "Login failed: " + res.err.Error()
		}
		_, _ = fmt.Fprintf(w, "<!doctype html><meta charset=utf-8><title>Middlebird</title><body style=\"font:16px system-ui;margin:3em\"><p>%s</p>", html.EscapeString(msg))
		select {
		case done <- res:
		default:
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	_, _ = fmt.Fprintf(o.Out, "Opening Google's consent page in your browser. If it does not open, visit:\n\n%s\n\n", authURL)
	_, _ = fmt.Fprintf(o.Out, "Choose the account for %q and allow access (Middlebird asks for Gmail read and label access, Google Tasks and Google Calendar).\n", o.Alias)
	openBrowser := o.OpenBrowser
	if openBrowser == nil {
		openBrowser = func(u string) error { return defaultOpenBrowser(ctx, u) }
	}
	if err := openBrowser(authURL); err != nil {
		_, _ = fmt.Fprintf(o.Out, "(could not open the browser: %v)\n", err)
	}
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	var res result
	select {
	case res = <-done:
	case <-time.After(timeout):
		return errors.New("timed out waiting for the browser; run the command again")
	case <-ctx.Done():
		return ctx.Err()
	}
	if res.err != nil {
		return res.err
	}
	tok, err := cfg.Exchange(ctx, res.code, oauth2.VerifierOption(verifier))
	if err != nil {
		return fmt.Errorf("exchanging the authorization code failed: %w", err)
	}
	if d := RefreshLifetime(tok); d > 0 {
		_, _ = fmt.Fprintf(o.Out, "Warning: Google limits this login to %s, which it does for OAuth apps in \"Testing\" mode.\n"+
			"Publish the app (Google Cloud Console → Google Auth Platform → Audience → Publish app) or log in again before then.\n",
			d.Round(time.Hour))
	}
	if tok.RefreshToken == "" {
		return errors.New("no refresh token was returned; remove Middlebird's access at https://myaccount.google.com/permissions and log in again")
	}
	granted := GrantedScopes(tok)
	addr, summary, err := o.Identify(ctx, cfg.TokenSource(ctx, tok))
	if err != nil {
		return err
	}
	addr = strings.ToLower(addr)
	for _, e := range accounts {
		if strings.EqualFold(e.Email, addr) && e.Alias != o.Alias {
			return fmt.Errorf("%s is already logged in as %q; use `%s` to renew it", addr, e.Alias, LoginCommand(e.Alias))
		}
	}
	raw, _ := json.Marshal(&oauth2.Token{RefreshToken: tok.RefreshToken, TokenType: tok.TokenType}) // #nosec G117 -- stored in the Keychain
	if err := o.Secrets.Set(SecretTokenPfx+o.Alias, string(raw)); err != nil {
		return err
	}
	accounts = slices.DeleteFunc(accounts, func(e Account) bool { return e.Alias == o.Alias })
	accounts = append(accounts, Account{Alias: o.Alias, Email: addr, LoginAt: time.Now().UTC(), Scopes: granted})
	if err := SaveAccounts(o.Secrets, accounts); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(o.Out, "Logged in %s as %q (%s).\n", addr, o.Alias, summary)
	for _, s := range LoginScopes {
		if len(granted) > 0 && !slices.Contains(granted, s) {
			_, _ = fmt.Fprintf(o.Out, "Note: access to %s was not granted (its box was unticked); the connector that needs it reports this account as not authorised.\n", s)
		}
	}
	return nil
}

// GrantedScopes returns the scopes the token response says were granted.
func GrantedScopes(tok *oauth2.Token) []string {
	s, _ := tok.Extra("scope").(string)
	return strings.Fields(s)
}

// RefreshLifetime returns how long Google lets the refresh token live, or 0
// if it does not limit it (it sends refresh_token_expires_in only for
// time-limited grants, e.g. apps in Testing mode: 7 days).
func RefreshLifetime(tok *oauth2.Token) time.Duration {
	switch v := tok.Extra("refresh_token_expires_in").(type) {
	case float64:
		return time.Duration(v) * time.Second
	case json.Number:
		n, _ := v.Int64()
		return time.Duration(n) * time.Second
	}
	return 0
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func defaultOpenBrowser(ctx context.Context, u string) error {
	if runtime.GOOS != "darwin" {
		return errors.New("open the URL yourself")
	}
	return exec.CommandContext(ctx, "open", u).Run() // #nosec G204 -- u is Google's consent URL built above
}

// Logout removes an account's token (revoking it at Google) and its registry
// entry. It does not touch any connector's index.
func Logout(ctx context.Context, s secrets.Store, alias string, hc *http.Client) error {
	accounts, err := LoadAccounts(s)
	if err != nil {
		return err
	}
	found := false
	accounts = slices.DeleteFunc(accounts, func(e Account) bool {
		found = found || e.Alias == alias
		return e.Alias == alias
	})
	tok, terr := LoadToken(s, alias)
	if !found && terr != nil {
		return fmt.Errorf("no Google account %q is logged in", alias)
	}
	if terr == nil && hc != nil {
		// Best effort: tell Google to drop the grant.
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/revoke", strings.NewReader(url.Values{"token": {tok.RefreshToken}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if resp, err := hc.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}
	if err := s.Delete(SecretTokenPfx + alias); err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return err
	}
	return SaveAccounts(s, accounts)
}

// --- API calls ---

// Pace is the pace of a Google API that allows perSecond calls (or quota
// units) per second per user, with burst back to back. Google answers
// throttling with 429 or 403 rateLimitExceeded, sometimes with Retry-After
// or "Retry after <time>"; without either Middlebird pauses the account for a
// minute, doubling up to half an hour while it repeats.
func Pace(perSecond float64, burst int) connector.Pace {
	return connector.Pace{
		Every: time.Duration(float64(time.Second) / perSecond), Burst: burst,
		Cooldown: time.Minute, MaxCooldown: 30 * time.Minute, Limited: RateLimited,
	}
}

// Call waits for units of quota at p, then runs f, retrying server errors
// and timeouts with exponential backoff, and throttling once Google's
// pause is over if that is within a minute (see connector.Pacer.Wait).
func Call[T any](ctx context.Context, p *connector.Pacer, units int, f func() (T, error)) (T, error) {
	backoff := time.Second
	for attempt := 0; ; attempt++ {
		v, err := connector.Paced(ctx, p, units, f)
		if err == nil || attempt >= 5 || ctx.Err() != nil {
			return v, err
		}
		if l, limited := connector.AsLimited(err); limited {
			if clock.Until(l.Until) > connector.BlockLimit {
				return v, err
			}
			continue // the next Wait sits out the pause
		}
		if !Retryable(err) {
			return v, err
		}
		if !clock.Sleep(ctx, backoff) {
			return v, ctx.Err()
		}
		backoff *= 2
	}
}

// AllPages reads a fresh Google SDK list request through its Do method. The
// caller sets the context and filters once. Each page uses the same quota and
// retry policy, including retries of a continuation token.
func AllPages[R, T any](ctx context.Context, p *connector.Pacer, do func(...googleapi.CallOption) (R, error), items func(R) ([]T, string)) ([]T, error) {
	var out []T
	var options []googleapi.CallOption
	for {
		r, err := Call(ctx, p, 1, func() (R, error) { return do(options...) })
		if err != nil {
			return nil, err
		}
		got, next := items(r)
		out = append(out, got...)
		if next == "" {
			return out, nil
		}
		options = []googleapi.CallOption{googleapi.QueryParameter("pageToken", next)}
	}
}

// RateLimited reports whether err is Google throttling the user (429, or
// 403 with a rate-limit reason) and the wait Google asked for, if any.
func RateLimited(err error) (bool, time.Duration) {
	var ge *googleapi.Error
	if !errors.As(err, &ge) {
		return false, 0
	}
	limited := ge.Code == http.StatusTooManyRequests
	if ge.Code == http.StatusForbidden {
		for _, e := range ge.Errors {
			if strings.Contains(strings.ToLower(e.Reason), "ratelimitexceeded") {
				limited = true
			}
		}
	}
	if !limited {
		return false, 0
	}
	return true, retryAfter(ge.Header.Get("Retry-After"), ge.Message, clock.Now())
}

// retryAfterText finds Gmail's "Retry after 2026-10-29T16:40:00.123Z".
var retryAfterText = regexp.MustCompile(`(?i)retry after (\d{4}-\d\d-\d\dT[0-9:.]+Z)`)

// retryAfter reads the wait from a Retry-After header (seconds or an HTTP
// date) or Gmail's message text; 0 when neither says.
func retryAfter(header, message string, now time.Time) time.Duration {
	if header != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil {
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(header); err == nil {
			return max(t.Sub(now), 0)
		}
	}
	if m := retryAfterText.FindStringSubmatch(message); m != nil {
		if t, err := time.Parse(time.RFC3339Nano, m[1]); err == nil {
			return max(t.Sub(now), 0)
		}
	}
	return 0
}

// Retryable reports whether err is a server error or a timeout, which Call
// retries (throttling is handled by the Pacer, see RateLimited).
func Retryable(err error) bool {
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		return ge.Code >= 500
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// IsNotFound reports whether Google answered 404.
func IsNotFound(err error) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == http.StatusNotFound
}

// IsAuthError reports whether Google rejected the refresh token
// (invalid_grant: revoked, expired, password changed) or the client.
func IsAuthError(err error) bool {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		return re.ErrorCode == "invalid_grant" || re.ErrorCode == "invalid_client" || re.ErrorCode == "unauthorized_client"
	}
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == http.StatusUnauthorized
}

// IsScopeError reports whether the login lacks the scope an API needs, or
// the API is not enabled in the OAuth client's Google Cloud project.
func IsScopeError(err error) bool {
	var ge *googleapi.Error
	if !errors.As(err, &ge) || ge.Code != http.StatusForbidden {
		return false
	}
	for _, e := range ge.Errors {
		if e.Reason == "insufficientPermissions" || e.Reason == "accessNotConfigured" {
			return true
		}
	}
	return strings.Contains(ge.Message, "insufficient authentication scopes") || strings.Contains(ge.Message, "has not been used in project")
}

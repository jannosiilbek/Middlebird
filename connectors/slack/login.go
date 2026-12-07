package slack

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/secrets"
	sdk "github.com/slack-go/slack"
	"golang.org/x/oauth2"
)

const desktopAddr = "127.0.0.1:18674"

// Login grants user scopes for a single workspace. The callback never prints tokens.
func Login(ctx context.Context, dir string, s secrets.Store, channels []string, all, write bool, out io.Writer, open func(string) error) error {
	return login(ctx, dir, s, channels, all, write, out, open, desktopAddr, "https://slack.com/api/")
}

func login(ctx context.Context, dir string, s secrets.Store, channels []string, all, write bool, out io.Writer, open func(string) error, addr, endpoint string) error {
	if all && len(channels) > 0 {
		return errors.New("choose --all-conversations or --channel")
	}
	if !all && (len(channels) == 0 || len(channels) > 32) {
		return errors.New("choose --all-conversations or select 1 to 32 Slack conversation IDs with --channel")
	}
	for _, ch := range channels {
		if !channelID.MatchString(ch) {
			return fmt.Errorf("invalid Slack conversation ID %q", ch)
		}
	}
	var app settings
	if err := getSecret(s, settingsKey, &app); err != nil {
		return fmt.Errorf("run middlebird slack setup first: %w", err)
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", addr)
	if err != nil {
		return err
	}
	host := fmt.Sprintf("localhost:%d", ln.Addr().(*net.TCPAddr).Port)
	redirect := "http://" + host + "/slack/callback"
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	scopes := []string{"channels:history", "groups:history", "im:history", "mpim:history"}
	if all {
		scopes = append(scopes, "channels:read", "groups:read", "im:read", "mpim:read")
	}
	if write {
		scopes = append(scopes, "chat:write")
	}
	verifier, state := oauth2.GenerateVerifier(), rand.Text()
	type callback struct {
		code string
		err  error
	}
	done := make(chan callback, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /slack/callback", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Cache-Control", "no-store")
		if r.Host != host || r.URL.Query().Get("state") != state {
			http.Error(rw, "Invalid OAuth callback.", http.StatusBadRequest)
			return
		}
		v := callback{code: r.URL.Query().Get("code")}
		if v.code == "" {
			v.err = errors.New("authorization declined or interrupted by Slack")
		}
		select {
		case done <- v:
		default:
		}
		_, _ = io.WriteString(rw, "Return to Middlebird to finish connecting Slack.")
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	defer func() { _ = srv.Close() }()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			select {
			case done <- callback{err: err}:
			default:
			}
		}
	}()
	q := url.Values{"client_id": {app.ClientID}, "user_scope": {strings.Join(scopes, ",")}, "redirect_uri": {redirect}, "state": {state}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"}}
	u := "https://slack.com/oauth/v2/authorize?" + q.Encode()
	if err := open(u); err != nil {
		_, _ = fmt.Fprintln(out, "Open this Slack consent URL in your browser:", u)
	}
	var result callback
	select {
	case <-ctx.Done():
		return ctx.Err()
	case result = <-done:
	}
	if result.err != nil {
		return result.err
	}
	resp, err := sdk.GetOAuthV2ResponseContext(ctx, httpClient, app.ClientID, "", result.code, redirect, sdk.OAuthOptionCodeVerifier(verifier), sdk.OAuthOptionAPIURL(endpoint))
	if err != nil {
		return err
	}
	user := resp.AuthedUser
	if user.TokenType != "user" || resp.IsEnterpriseInstall {
		return errors.New("authorize a workspace user, not an org-wide installation")
	}
	granted := strings.Split(user.Scope, ",")
	for _, scope := range scopes {
		if !slices.Contains(granted, scope) {
			return fmt.Errorf("missing Slack user scope %s", scope)
		}
	}
	w := workspace{AllConversations: all, AllowSend: write, Team: resp.Team.ID, Name: resp.Team.Name, User: user.ID, AppID: resp.AppID, ClientID: app.ClientID, Token: user.AccessToken, Refresh: user.RefreshToken, Scope: user.Scope, Channels: channels}
	if user.ExpiresIn > 0 {
		w.Expires = time.Now().Add(time.Duration(user.ExpiresIn) * time.Second)
	}
	if err := saveLogin(dir, s, w); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Connected %s (%s) as %s for %s.\n", w.Name, w.account(), w.User, w.coverage())
	return err
}

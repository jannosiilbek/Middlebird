// Package slack connects approved Slack user installations over Socket Mode.
package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/atomicfile"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	sdk "github.com/slack-go/slack"
)

// ID is the inbox source and conversation namespace.
const ID = "slack"
const settingsKey = "slack/app"

var channelID = regexp.MustCompile("^[CDG][A-Z0-9]{1,63}$")
var userID = regexp.MustCompile("^[UW][A-Z0-9]{1,63}$")

type settings struct{ ClientID, AppToken string }
type workspace struct {
	AllConversations                  bool // False for existing, explicitly selected workspaces.
	AllowSend                         bool
	Disabled                          bool
	Team, User, Name, AppID, ClientID string
	Channels                          []string
	Token, Refresh, Scope             string
	Expires                           time.Time
}

func (w workspace) coverage() string {
	if w.AllConversations {
		return "all conversations this member belongs to"
	}
	return fmt.Sprintf("%d selected conversations", len(w.Channels))
}

func (w workspace) account() string { return ID + ":" + w.Team }
func (w workspace) handle() string  { return w.account() + "/" + w.User }
func (w workspace) writable() bool {
	return w.AllowSend && slices.Contains(strings.Split(w.Scope, ","), "chat:write")
}

func putSecret(s secrets.Store, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.Set(key, string(data))
}
func getSecret(s secrets.Store, key string, v any) error {
	data, err := s.Get(key)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(data), v)
}

// Configure stores credentials for this private Socket Mode app.
func Configure(s secrets.Store, clientID, token string) error {
	if clientID == "" || !strings.HasPrefix(token, "xapp-") {
		return errors.New("provide a Slack client ID and an app-level Socket Mode token")
	}
	var old settings
	if err := getSecret(s, settingsKey, &old); err == nil && old.ClientID != clientID {
		return errors.New("this Middlebird installation is configured for a different Slack app")
	} else if err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return err
	}
	return putSecret(s, settingsKey, settings{clientID, token})
}

func teamDir(dir, team string) string { return filepath.Join(dir, "workspaces", team) }
func teamKey(team string) string      { return "slack/workspace/" + team }
func teamIDs(dir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dir, "workspaces"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var teams []string
	for _, e := range entries {
		if e.IsDir() && messaging.SlackTeamID(e.Name()) {
			if _, err := os.Stat(filepath.Join(teamDir(dir, e.Name()), "active")); err == nil {
				teams = append(teams, e.Name())
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
	}
	return teams, nil
}
func load(s secrets.Store, team string) (workspace, error) {
	var w workspace
	if !messaging.SlackTeamID(team) {
		return w, errors.New("invalid Slack team ID")
	}
	if err := getSecret(s, teamKey(team), &w); err != nil {
		return w, err
	}
	if w.Team != team || !userID.MatchString(w.User) || w.Token == "" || w.AppID == "" {
		return workspace{}, errors.New("invalid Slack workspace authorization")
	}
	return w, nil
}
func saveLogin(dir string, s secrets.Store, w workspace) error {
	if !messaging.SlackTeamID(w.Team) || !userID.MatchString(w.User) || w.Token == "" || w.AppID == "" {
		return errors.New("missing workspace user authorization from Slack")
	}
	lock, err := flock.AcquireDir(teamDir(dir, w.Team), flock.ErrLocked)
	if err != nil {
		return err
	}
	defer lock.Release()
	old, err := load(s, w.Team)
	if err == nil && (old.User != w.User || old.AppID != w.AppID) {
		return errors.New("disconnect the previous Slack identity before replacing it")
	}
	if err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return err
	}
	if err == nil && !w.AllConversations {
		if old.AllConversations {
			return errors.New("disconnect and clear the workspace before narrowing its conversation coverage")
		}
		for _, ch := range old.Channels {
			if !slices.Contains(w.Channels, ch) {
				return errors.New("disconnect and clear the workspace before narrowing its selected conversations")
			}
		}
	}
	if err = putSecret(s, teamKey(w.Team), w); err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(teamDir(dir, w.Team), "active"), []byte("1\n"))
}

// authorized refreshes only the workspace that needs it. CLI login and refresh serialize
// rotating credentials using the same per-workspace lock.
func authorized(ctx context.Context, dir string, s secrets.Store, team string) (workspace, error) {
	w, err := load(s, team)
	if w.Disabled {
		return workspace{}, errors.New("access revoked; reconnect this Slack workspace")
	}
	if err != nil || w.Expires.IsZero() || time.Until(w.Expires) > 2*time.Minute {
		return w, err
	}
	lock, err := flock.AcquireDir(teamDir(dir, team), flock.ErrLocked)
	if err != nil {
		return workspace{}, err
	}
	defer lock.Release()
	w, err = load(s, team)
	if w.Disabled {
		return workspace{}, errors.New("access revoked; reconnect this Slack workspace")
	}
	if err != nil || w.Expires.IsZero() || time.Until(w.Expires) > 2*time.Minute {
		return w, err
	}
	if w.Refresh == "" {
		return workspace{}, errors.New("authorization expired; reconnect this Slack workspace")
	}
	r, err := sdk.RefreshOAuthV2TokenContext(ctx, httpClient, w.ClientID, "", w.Refresh)
	if err != nil {
		return workspace{}, fmt.Errorf("refresh Slack workspace %s: %w", team, err)
	}
	if r.TokenType != "user" || r.AccessToken == "" || r.RefreshToken == "" || r.ExpiresIn <= 0 || r.Team.ID != "" && r.Team.ID != team || r.AuthedUser.ID != "" && r.AuthedUser.ID != w.User {
		return workspace{}, errors.New("unexpected Slack user token refresh")
	}
	w.Token, w.Refresh, w.Expires = r.AccessToken, r.RefreshToken, time.Now().Add(time.Duration(r.ExpiresIn)*time.Second)
	if r.Scope != "" {
		w.Scope = r.Scope
	}
	if err = putSecret(s, teamKey(team), w); err != nil {
		return workspace{}, err
	}
	return w, nil
}

var httpClient = &http.Client{Timeout: 20 * time.Second}

// Disconnect removes local access and cached conversations for one workspace.
// The daemon lock excludes ingestion while the account is being removed.
func Disconnect(ctx context.Context, dir string, s secrets.Store, team string) error {
	if !messaging.SlackTeamID(team) {
		return errors.New("invalid Slack team ID")
	}
	lock, err := flock.AcquireDir(dir, errors.New("stop middlebird serve before disconnecting a Slack workspace"))
	if err != nil {
		return err
	}
	defer lock.Release()
	settingsLock, err := flock.AcquireDir(teamDir(dir, team), flock.ErrLocked)
	if err != nil {
		return err
	}
	defer settingsLock.Release()
	store, err := messaging.OpenNetwork(ctx, dir, ID)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	account := ID + ":" + team
	prefix := account + "/"
	if err = store.Batch(ctx, func(b *messaging.Batch) error {
		if err := b.DeleteConversations(ctx, prefix); err != nil {
			return err
		}
		tx := b.Tx()
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO link_queue(handle_id) SELECT id FROM people WHERE instr(id,?)=1", prefix); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM people WHERE instr(id,?)=1", prefix); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE inbox_subscriptions SET stopped='workspace disconnected' WHERE account=? AND stopped=''", account); err != nil {
			return err
		}
		idem := messaging.IdempotencyMetaKey("send", account, "")
		_, err := tx.ExecContext(ctx, "DELETE FROM meta WHERE instr(key,?)=1 OR instr(key,?)=1 OR instr(key,?)=1 OR instr(key,?)=1", prefix, idem, ID+":"+prefix, ID+":"+idem)
		return err
	}); err != nil {
		return err
	}
	if err = s.Delete(teamKey(team)); err != nil && !errors.Is(err, secrets.ErrNotFound) {
		return err
	}
	err = os.Remove(filepath.Join(teamDir(dir, team), "active"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (c *Connector) disable(w workspace) error {
	lock, err := flock.AcquireDir(teamDir(c.dir, w.Team), flock.ErrLocked)
	if err != nil {
		return err
	}
	defer lock.Release()
	current, err := load(c.keys, w.Team)
	if err != nil {
		return err
	}
	if current.Token != w.Token {
		return nil
	}
	current.Disabled = true
	return putSecret(c.keys, teamKey(w.Team), current)
}

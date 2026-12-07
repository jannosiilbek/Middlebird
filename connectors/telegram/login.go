package telegram

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/prompt"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/mdp/qrterminal/v3"
)

// --- credentials ---

var apiHashRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

func loadCredentials(s secrets.Store) (int, string, error) {
	if s == nil {
		return 0, "", errors.New("no secret store")
	}
	idStr, err := s.Get(secretAPIID)
	if err != nil {
		return 0, "", fmt.Errorf("api_id: %w", err)
	}
	hash, err := s.Get(secretAPIHash)
	if err != nil {
		return 0, "", fmt.Errorf("api_hash: %w", err)
	}
	id, err := strconv.Atoi(idStr)
	if err != nil {
		return 0, "", fmt.Errorf("api_id is not a number")
	}
	return id, hash, nil
}

// Setup asks for the API credentials from my.telegram.org and stores them
// in the secret store (macOS Keychain).
func Setup(s secrets.Store, p *prompt.Prompter) error {
	_, _ = fmt.Fprintln(p.Out, "Create an app at https://my.telegram.org → API development tools (any title, platform Desktop),\nthen enter its credentials. They are stored in the macOS Keychain, not in any file.")
	idStr, err := p.Line("api_id: ")
	if err != nil {
		return err
	}
	if _, err := strconv.Atoi(idStr); err != nil || idStr == "" {
		return errors.New("api_id must be a number")
	}
	hash, err := p.Secret("api_hash (input hidden): ")
	if err != nil {
		return err
	}
	hash = strings.ToLower(hash)
	if !apiHashRE.MatchString(hash) {
		return errors.New("api_hash must be 32 hexadecimal characters")
	}
	if err := s.Set(secretAPIID, idStr); err != nil {
		return fmt.Errorf("store api_id in keychain: %w", err)
	}
	if err := s.Set(secretAPIHash, hash); err != nil {
		return fmt.Errorf("store api_hash in keychain: %w", err)
	}
	_, _ = fmt.Fprintln(p.Out, "Saved. Next: middlebird telegram login")
	return nil
}

// --- login ---

// LoginOptions configures Login.
type LoginOptions struct {
	DataDir string
	Secrets secrets.Store
	Prompt  *prompt.Prompter
	// Phone selects login by phone number and code instead of QR. "-" means
	// ask interactively.
	Phone string
}

// Login signs Middlebird in to the user's Telegram account, interactively in the
// user's own terminal: by QR code (default; scan in Telegram → Settings →
// Devices → Link Desktop Device) or by phone number and login code. A 2FA
// password is asked for when the account has one. The session is stored in
// the Keychain, where a running `middlebird serve` picks it up.
func Login(ctx context.Context, o LoginOptions) error {
	appID, appHash, err := loadCredentials(o.Secrets)
	if err != nil {
		return fmt.Errorf("telegram is not set up (%w); run `middlebird telegram setup` first", err)
	}
	lock, err := flock.AcquireDir(o.DataDir, ErrLocked)
	if err != nil {
		return err
	}
	defer lock.Release()
	sess := newSessionStorage(o.Secrets, o.DataDir)
	p := o.Prompt

	d := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(d)
	client := newClient(appID, appHash, sess, d)
	return client.Run(ctx, func(ctx context.Context) error {
		st, err := client.Auth().Status(ctx)
		if err != nil {
			return err
		}
		if st.Authorized {
			_, _ = fmt.Fprintf(p.Out, "Already logged in as %s. Use `middlebird telegram logout` first to switch accounts.\n", userName(st.User))
			return nil
		}
		if o.Phone != "" {
			phone := o.Phone
			if phone == "-" {
				phone = ""
			}
			flow := auth.NewFlow(termAuth{p: p, phone: phone}, auth.SendCodeOptions{})
			if err := flow.Run(ctx, client.Auth()); err != nil {
				return fmt.Errorf("login failed: %w", err)
			}
		} else {
			_, err := client.QR().Auth(ctx, loggedIn, func(_ context.Context, t qrlogin.Token) error {
				_, _ = fmt.Fprintln(p.Out, "\nIn Telegram on your phone: Settings → Devices → Link Desktop Device, then scan:")
				qrterminal.GenerateHalfBlock(t.URL(), qrterminal.L, p.Out)
				_, _ = fmt.Fprintf(p.Out, "(code refreshes automatically; expires %s)\n", t.Expires().Local().Format("15:04:05"))
				return nil
			})
			if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
				pwd, perr := p.Secret("Two-step verification password (input hidden): ")
				if perr != nil {
					return perr
				}
				_, err = client.Auth().Password(ctx, pwd)
			}
			if err != nil {
				return fmt.Errorf("login failed: %w", err)
			}
		}
		self, err := client.Self(ctx)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(p.Out, "Logged in as %s. A running `middlebird serve` connects within %d seconds; otherwise start it.\n",
			userName(self), int(newLoginPoll.Seconds()))
		return nil
	})
}

// termAuth answers gotd's login flow from the terminal.
type termAuth struct {
	p     *prompt.Prompter
	phone string
}

func (a termAuth) Phone(context.Context) (string, error) {
	if a.phone != "" {
		return a.phone, nil
	}
	return a.p.Line("Phone number (international format, e.g. +12025550123): ")
}

func (a termAuth) Password(context.Context) (string, error) {
	return a.p.Secret("Two-step verification password (input hidden): ")
}

func (a termAuth) Code(_ context.Context, sent *tg.AuthSentCode) (string, error) {
	where := "in the Telegram app on another device"
	if _, ok := sent.Type.(*tg.AuthSentCodeTypeSMS); ok {
		where = "by SMS"
	}
	return a.p.Line(fmt.Sprintf("Login code (sent %s): ", where))
}

func (a termAuth) AcceptTermsOfService(context.Context, tg.HelpTermsOfService) error {
	return errors.New("this phone number needs to accept Telegram's terms first; sign in once in an official Telegram app")
}

func (a termAuth) SignUp(context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errors.New("no Telegram account exists for this phone number; Middlebird does not create accounts")
}

// --- logout and offline status ---

// Logout ends the session on Telegram's side (when possible) and deletes it
// locally; with deleteMessages it also deletes the local index.
func Logout(ctx context.Context, dataDir string, s secrets.Store, deleteMessages bool) error {
	return messaging.Logout(ctx, dataDir, ID, ErrLocked, deleteMessages, func() error {
		sess := newSessionStorage(s, dataDir)
		if appID, appHash, err := loadCredentials(s); err == nil && sess.Has() {
			client := newClient(appID, appHash, sess, nil)
			_ = client.Run(ctx, func(ctx context.Context) error {
				_, err := client.API().AuthLogOut(ctx)
				return err
			})
		}
		return sess.Delete()
	}, stateFile)
}

// ReadStatus reports setup, login and index state without connecting, so it
// works while `middlebird serve` is running.
func ReadStatus(ctx context.Context, dataDir string, s secrets.Store) (messaging.AccountStatus, error) {
	c := New()
	return messaging.ReadAccount(ctx, dataDir, c.net, func(msgs *messaging.Store) (func(), error) {
		st, err := openState(ctx, filepath.Join(dataDir, stateFile))
		if err != nil {
			return nil, err
		}
		c.msgs, c.st = msgs, st
		c.loadPersisted(ctx)
		_, _, credErr := loadCredentials(s)
		c.SetStatus(func(r *runState) { r.configured, r.loggedIn = credErr == nil, newSessionStorage(s, dataDir).Has() })
		return func() { _ = st.Close() }, nil
	})
}

package messenger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/prompt"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/bloks"
	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
	"maunium.net/go/mautrix/bridgev2"
)

// LoginOptions configures Login.
type LoginOptions struct {
	DataDir string
	Secrets secrets.Store
	Prompt  *prompt.Prompter
	Logger  *slog.Logger
}

// Login logs in to Messenger interactively in the user's own terminal, the
// way the Messenger Android app does: email or phone and password, then
// whatever Facebook asks for (a 2FA code, approving the login on another
// device). It registers Middlebird as a device for encrypted chats and, if the
// account has a secure storage PIN, offers to restore encrypted chat
// history. Already logged in, it only offers the PIN step. The session is
// stored in the Keychain, where a running `middlebird serve` picks it up.
func Login(ctx context.Context, o LoginOptions) error {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(o.DataDir, 0o700); err != nil {
		return err
	}
	c := New()
	c.log = o.Logger
	c.secrets = o.Secrets
	if err := c.open(ctx, o.DataDir); err != nil {
		return err
	}
	defer c.release()
	p := o.Prompt

	sess, err := c.sessions.load()
	fresh := false
	switch {
	case err == nil:
		if sess.historyEnabled() {
			_, _ = fmt.Fprintf(p.Out, "Already logged in as %s, with encrypted history. Use `middlebird messenger logout` first to switch accounts.\n", sess.Name)
			return nil
		}
		_, _ = fmt.Fprintf(p.Out, "Already logged in as %s. Encrypted chat history is not restored yet.\n", sess.Name)
	case errors.Is(err, errNoSession):
		if sess, err = c.passwordLogin(ctx, p); err != nil {
			return err
		}
		fresh = true
	default:
		return err
	}
	c.setSession(sess)

	// Load the inbox, register the encrypted-chat device and connect it,
	// which history enrollment needs.
	cli := c.newClient(sess)
	user, _, err := cli.LoadMessagesPage(ctx)
	if err != nil && errors.Is(loadErr(err), errLoggedOut) && !fresh {
		// The stored session was ended by Facebook: start over with a
		// password login instead of making the user log out first.
		_, _ = fmt.Fprintln(p.Out, "Facebook no longer accepts the stored session, so you need to log in again.")
		if derr := c.sessions.Delete(); derr != nil {
			return derr
		}
		if sess, err = c.passwordLogin(ctx, p); err != nil {
			return err
		}
		c.setSession(sess)
		cli = c.newClient(sess)
		user, _, err = cli.LoadMessagesPage(ctx)
	}
	if err != nil {
		if errors.Is(loadErr(err), errCheckpoint) {
			return fmt.Errorf("facebook wants you to confirm a security check first: open facebook.com or the Messenger app, complete it, then run this again (%w)", err)
		}
		return fmt.Errorf("loading Messenger failed: %w", err)
	}
	c.self.Store(user.GetFBID())
	if err := c.updateSession(func(s *session) { s.Cookies, s.UserID, s.Name = cli.GetCookies(), user.GetFBID(), user.GetName() }); err != nil {
		return fmt.Errorf("saving the session failed: %w", err)
	}
	_ = c.st.SetKV(ctx, kvSelf, strconv.FormatInt(user.GetFBID(), 10))
	_, _ = fmt.Fprintf(p.Out, "Logged in as %s.\n", user.GetName())

	wa, err := c.loginE2EE(ctx, cli)
	if err != nil {
		_, _ = fmt.Fprintf(p.Out, "Encrypted chats could not be set up yet (%v); `middlebird serve` will retry.\n", err)
	} else {
		defer wa.Disconnect()
		dev, err := enrollHistory(ctx, cli, wa, user.GetFBID(), func(msg string) (string, error) {
			if msg != "" {
				_, _ = fmt.Fprintln(p.Out, msg)
			} else {
				_, _ = fmt.Fprintln(p.Out, "\nTo also index older encrypted chats, enter your Messenger secure storage PIN (the 6-digit PIN you set for end-to-end encrypted chat backups).")
			}
			return p.Secret("Secure storage PIN (input hidden; press Enter to skip): ")
		})
		switch {
		case err != nil:
			_, _ = fmt.Fprintf(p.Out, "Encrypted history was not restored: %v\n", err)
		case dev != nil:
			if err := c.updateSession(func(s *session) { s.HistoryDevice = dev }); err != nil {
				return fmt.Errorf("saving the history device failed: %w", err)
			}
			_, _ = fmt.Fprintln(p.Out, "Encrypted chat history restored; it is fetched as you read older messages.")
		default:
			_, _ = fmt.Fprintln(p.Out, "Skipped. Encrypted chats are indexed from now on; run `middlebird messenger login` again (with `middlebird serve` stopped) to add history later.")
		}
	}
	_, _ = fmt.Fprintf(p.Out, "A running `middlebird serve` connects within %d seconds; otherwise start it.\n", int(newLoginPoll.Seconds()))
	return nil
}

// passwordLogin runs Messenger's native login steps against the terminal.
func (c *Connector) passwordLogin(ctx context.Context, p *prompt.Prompter) (*session, error) {
	cli := messagix.NewClient(&cookies.Cookies{Platform: platform}, zlog(c.log), &messagix.Config{})
	_, _ = fmt.Fprintln(p.Out, "Log in with your Facebook account. Everything you type stays on this Mac. Press Ctrl-C at any prompt to stop.")
	newCookies, err := runLoginSteps(ctx, p, c.dir, cli.MessengerLite)
	if err != nil {
		return nil, err
	}
	sess := &session{Platform: platform, Cookies: newCookies, NativeSession: cli.MessengerLite.GetNativeSession(), UserID: newCookies.GetUserID()}
	if err := c.sessions.store(sess); err != nil {
		return nil, fmt.Errorf("saving the session failed: %w", err)
	}
	return sess, nil
}

// loginStepper is the part of messagix's login flow Middlebird drives.
type loginStepper interface {
	DoLoginSteps(ctx context.Context, userInput map[string]string) (*bridgev2.LoginStep, *cookies.Cookies, error)
	CancelLoginStep(ctx context.Context) error
}

// maxStepRepeats is how often the same login step may come back before
// Middlebird gives up, instead of prompting forever.
const maxStepRepeats = 3

// runLoginSteps answers Facebook's login steps until it hands out cookies.
func runLoginSteps(ctx context.Context, p *prompt.Prompter, dir string, s loginStepper) (*cookies.Cookies, error) {
	var input map[string]string
	lastStep, repeats := "", 0
	for {
		step, newCookies, err := s.DoLoginSteps(ctx, input)
		if err != nil {
			if errors.As(err, &bloks.CheckpointError{}) {
				return nil, fmt.Errorf("facebook wants you to confirm a security check: open facebook.com or the Messenger app, complete it, then run this again (%w)", err)
			}
			return nil, fmt.Errorf("login failed: %w", err)
		}
		if step == nil {
			p.Debugf("login finished")
			return newCookies, nil
		}
		p.Debugf("step id=%q type=%s %s", step.StepID, step.Type, describeFields(step))
		if step.StepID != "" && step.StepID == lastStep {
			repeats++
		} else {
			lastStep, repeats = step.StepID, 0
		}
		if repeats >= maxStepRepeats {
			return nil, fmt.Errorf("facebook asked for the same step %d times without accepting the answer; nothing more was sent. "+
				"If no code arrived, run `middlebird messenger login` again and choose another way to get the code (Text message or Email); "+
				"add --debug to see each step", repeats+1)
		}
		if repeats > 0 && step.Type == bridgev2.LoginStepTypeUserInput {
			_, _ = fmt.Fprintln(p.Out, "\n(Facebook is asking again: the previous answer was not accepted.)")
		}
		input, err = answer(p, dir, step)
		if errors.Is(err, errGoBack) {
			if cerr := s.CancelLoginStep(ctx); cerr != nil {
				_, _ = fmt.Fprintf(p.Out, "Cannot go back from this step (%v). Press Ctrl-C to stop and run login again.\n", cerr)
			} else {
				_, _ = fmt.Fprintln(p.Out, "Going back to the list of ways to confirm your login…")
				lastStep, repeats = "", 0
			}
			input = nil
			continue
		}
		if err != nil {
			return nil, err
		}
	}
}

func describeFields(step *bridgev2.LoginStep) string {
	if step.UserInputParams == nil {
		return "fields=[]"
	}
	var parts []string
	for _, f := range step.UserInputParams.Fields {
		parts = append(parts, f.ID+":"+string(f.Type))
	}
	return fmt.Sprintf("fields=%v can_go_back=%t", parts, step.UserInputParams.CanCancel)
}

// errGoBack means the user asked to pick another verification method.
var errGoBack = errors.New("go back")

func isCodeField(t bridgev2.LoginInputFieldType) bool {
	return t == bridgev2.LoginInputFieldType2FACode || t == bridgev2.LoginInputFieldTypeToken
}

// answer shows a login step and collects its fields.
func answer(p *prompt.Prompter, dir string, step *bridgev2.LoginStep) (map[string]string, error) {
	if step.Instructions != "" {
		_, _ = fmt.Fprintf(p.Out, "\n%s\n", step.Instructions)
	}
	switch step.Type {
	case bridgev2.LoginStepTypeDisplayAndWait:
		_, _ = fmt.Fprintln(p.Out, "Waiting…")
		return nil, nil
	case bridgev2.LoginStepTypeUserInput:
	default:
		return nil, fmt.Errorf("unsupported login step %q", step.Type)
	}
	params := step.UserInputParams
	for _, a := range params.Attachments {
		path := filepath.Join(dir, "login-"+filepath.Base(a.FileName))
		if err := os.WriteFile(path, a.Content, 0o600); err == nil {
			_, _ = fmt.Fprintf(p.Out, "Open %s to see it.\n", path)
		}
	}
	input := map[string]string{}
	for _, f := range params.Fields {
		label := f.Name
		if f.Description != "" {
			label += " (" + f.Description + ")"
		}
		var v string
		var err error
		switch {
		case isCodeField(f.Type):
			v, err = askCode(p, label, params.CanCancel)
		case f.Type == bridgev2.LoginInputFieldTypePassword:
			v, err = p.Secret(label + " (input hidden): ")
		case f.Type == bridgev2.LoginInputFieldTypeSelect:
			for i, o := range f.Options {
				_, _ = fmt.Fprintf(p.Out, "  %d) %s\n", i+1, o)
			}
			v, err = p.Line(label + " (number): ")
			if n, nerr := strconv.Atoi(v); nerr == nil && n >= 1 && n <= len(f.Options) {
				v = f.Options[n-1]
			}
		default:
			v, err = p.Line(label + ": ")
		}
		if err != nil {
			return nil, err
		}
		if v == "" && f.DefaultValue != "" {
			v = f.DefaultValue
		}
		if f.Validate != nil {
			if v, err = f.Validate(v); err != nil {
				return nil, err
			}
		}
		input[f.ID] = v
	}
	return input, nil
}

// loginE2EE registers the encrypted-chat device and connects it.
func (c *Connector) loginE2EE(ctx context.Context, cli *messagix.Client) (*whatsmeow.Client, error) {
	if err := c.ensureDevice(ctx, cli); err != nil {
		return nil, err
	}
	wa, err := cli.PrepareE2EEClient()
	if err != nil {
		return nil, err
	}
	connected := make(chan struct{}, 1)
	wa.AddEventHandler(func(evt any) {
		if _, ok := evt.(*events.Connected); ok {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	})
	if err := wa.Connect(); err != nil {
		return nil, err
	}
	select {
	case <-connected:
		return wa, nil
	case <-time.After(time.Minute):
		wa.Disconnect()
		return nil, errors.New("timed out connecting")
	case <-ctx.Done():
		wa.Disconnect()
		return nil, ctx.Err()
	}
}

// --- logout and offline status ---

// Logout deletes the session, Middlebird's encrypted-chat device keys and the
// Messenger state locally; with deleteMessages it also deletes the local
// index. Like mautrix-meta, it makes no request to Facebook: the login
// itself is ended under Facebook's "Where you're logged in" list. Stop
// `middlebird serve` first.
func Logout(ctx context.Context, dataDir string, s secrets.Store, deleteMessages bool) error {
	return messaging.Logout(ctx, dataDir, ID, ErrLocked, deleteMessages, newSessionStorage(s, dataDir).Delete, stateFile, devicesFile)
}

// ReadStatus reports login and index state without connecting, so it works
// while `middlebird serve` is running.
func ReadStatus(ctx context.Context, dataDir string, s secrets.Store) (messaging.AccountStatus, error) {
	c := New()
	return messaging.ReadAccount(ctx, dataDir, c.net, func(msgs *messaging.Store) (func(), error) {
		st, err := openState(ctx, filepath.Join(dataDir, stateFile))
		if err != nil {
			return nil, err
		}
		c.msgs, c.st = msgs, st
		c.loadPersisted(ctx)
		if sess, err := newSessionStorage(s, dataDir).load(); err == nil {
			c.SetStatus(func(r *runState) { r.loggedIn, r.history, r.displayName = true, sess.historyEnabled(), sess.Name })
		}
		return func() { _ = st.Close() }, nil
	})
}

// askCode reads a one-time code. Codes are short-lived, so they are shown
// as typed (fewer typos). An empty answer is never submitted: Facebook
// would just ask again without saying why.
func askCode(p *prompt.Prompter, label string, canGoBack bool) (string, error) {
	hint := ": "
	if canGoBack {
		hint = " (or type back for another way to get it): "
	}
	for tries := 0; tries < 3; tries++ {
		v, err := p.Line(label + hint)
		if err != nil {
			return "", err
		}
		switch {
		case strings.EqualFold(v, "back") && canGoBack:
			return "", errGoBack
		case v != "":
			return strings.ReplaceAll(v, " ", ""), nil
		}
		if canGoBack {
			_, _ = fmt.Fprintln(p.Out, "No code entered. If it did not arrive, type back to choose another way (Text message or Email), or press Ctrl-C to stop.")
		} else {
			_, _ = fmt.Fprintln(p.Out, "No code entered. If it did not arrive, press Ctrl-C and run login again.")
		}
	}
	if canGoBack {
		return "", errGoBack
	}
	return "", errors.New("no code entered")
}

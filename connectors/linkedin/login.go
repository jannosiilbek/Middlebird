package linkedin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/prompt"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

// --- parsing "Copy as cURL" ---

// curlRequest is what Middlebird needs from a request copied out of the browser.
type curlRequest struct {
	URL     string
	Headers map[string]string // lower-case names
	Cookie  string
}

// parseCurl reads a command copied with Chrome's (or Firefox's or Safari's)
// "Copy as cURL": the URL, the -H headers and the -b cookies.
func parseCurl(s string) (curlRequest, error) {
	words, err := shellWords(s)
	if err != nil {
		return curlRequest{}, err
	}
	if len(words) == 0 || words[0] != "curl" {
		return curlRequest{}, errors.New("that is not a cURL command: in Chrome's Network tab, right-click a request and choose Copy → Copy as cURL")
	}
	r := curlRequest{Headers: map[string]string{}}
	for i := 1; i < len(words); i++ {
		w := words[i]
		next := func() string {
			if i+1 < len(words) {
				i++
				return words[i]
			}
			return ""
		}
		switch {
		case w == "-H" || w == "--header":
			name, value, ok := strings.Cut(next(), ":")
			if ok {
				r.Headers[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(value)
			}
		case w == "-b" || w == "--cookie":
			r.Cookie = next()
		case w == "--url":
			r.URL = next()
		case strings.HasPrefix(w, "http://") || strings.HasPrefix(w, "https://"):
			r.URL = w
		case w == "-X" || w == "--request" || w == "--data-raw" || w == "--data" || w == "--data-binary" || w == "-d" || w == "-A" || w == "--user-agent" || w == "-e" || w == "--referer":
			next()
		}
	}
	if r.Cookie == "" {
		r.Cookie = r.Headers["cookie"]
	}
	return r, nil
}

// shellWords splits a POSIX shell command line as bash would for the
// quoting browsers use: '…', "…", $'…' and backslash escapes, with
// backslash-newline line continuations.
func shellWords(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	flush := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	for i := 0; i < len(s); {
		ch := s[i]
		switch {
		case ch == '\\' && i+1 < len(s) && (s[i+1] == '\n' || s[i+1] == '\r'):
			i += 2
			if i < len(s) && s[i-1] == '\r' && s[i] == '\n' {
				i++
			}
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			flush()
			i++
		case ch == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated ' quote in the cURL command (was it copied completely?)")
			}
			cur.WriteString(s[i+1 : i+1+end])
			inWord, i = true, i+end+2
		case ch == '$' && i+1 < len(s) && s[i+1] == '\'':
			n, err := ansiCQuoted(s[i+2:], &cur)
			if err != nil {
				return nil, err
			}
			inWord, i = true, i+2+n
		case ch == '"':
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`\n", s[i+1]) >= 0 {
					i++
					if s[i] == '\n' {
						continue
					}
				}
				cur.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, errors.New(`unterminated " quote in the cURL command (was it copied completely?)`)
			}
			inWord, i = true, i+1
		case ch == '\\' && i+1 < len(s):
			cur.WriteByte(s[i+1])
			inWord, i = true, i+2
		default:
			cur.WriteByte(ch)
			inWord, i = true, i+1
		}
	}
	flush()
	return words, nil
}

// ansiCQuoted decodes the body of a $'…' string up to its closing quote and
// returns how many bytes it consumed (including the quote).
func ansiCQuoted(s string, out *strings.Builder) (int, error) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			return i + 1, nil
		case '\\':
			if i+1 >= len(s) {
				break
			}
			i++
			switch c := s[i]; c {
			case 'n':
				out.WriteByte('\n')
			case 't':
				out.WriteByte('\t')
			case 'r':
				out.WriteByte('\r')
			case 'x', 'u', 'U':
				digits := map[byte]int{'x': 2, 'u': 4, 'U': 8}[c]
				j := i + 1
				for j < len(s) && j < i+1+digits && isHex(s[j]) {
					j++
				}
				if j == i+1 {
					out.WriteByte('\\')
					out.WriteByte(c)
					continue
				}
				v, _ := strconv.ParseUint(s[i+1:j], 16, 32)
				if c == 'x' {
					out.WriteByte(byte(v)) // #nosec G115 -- at most 2 hex digits
				} else {
					out.WriteRune(rune(v)) // #nosec G115 -- at most 8 hex digits
				}
				i = j - 1
			default:
				out.WriteByte(c) // \\, \', \"
			}
		default:
			out.WriteByte(s[i])
		}
	}
	return 0, errors.New("unterminated $' quote in the cURL command (was it copied completely?)")
}

func isHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

var gStateRE = regexp.MustCompile(`g_state=\{.*?\};?\s*`)

// sessionFromCurl builds a session from a copied request and checks that it
// is a logged-in linkedin.com request.
func sessionFromCurl(s string) (session, error) {
	r, err := parseCurl(s)
	if err != nil {
		return session{}, err
	}
	if u, err := url.Parse(r.URL); err != nil || !strings.HasSuffix(u.Hostname(), "linkedin.com") {
		return session{}, errors.New("the copied request is not to www.linkedin.com: copy one from the Network tab while linkedin.com/messaging is open")
	}
	// LinkedIn's Google sign-in cookie holds JSON that Go's cookie parser rejects.
	cookie := strings.TrimSpace(gStateRE.ReplaceAllString(r.Cookie, ""))
	cookies, err := http.ParseCookie(cookie)
	if err != nil {
		return session{}, fmt.Errorf("the cookies in the copied request could not be read: %w", err)
	}
	have := map[string]bool{}
	for _, c := range cookies {
		have[c.Name] = c.Value != ""
	}
	if !have["li_at"] || !have[linkedingo.LinkedInCookieJSESSIONID] {
		return session{}, errors.New("the copied request has no LinkedIn login cookies (li_at and JSESSIONID): make sure you are logged in, and copy a request to www.linkedin.com (not to a CDN or tracking host)")
	}
	sess := session{Cookie: cookie, XLITrack: r.Headers["x-li-track"], PageInstance: r.Headers["x-li-page-instance"]}
	for _, h := range browserHeaderNames {
		if v := r.Headers[h]; v != "" {
			if sess.BrowserHeaders == nil {
				sess.BrowserHeaders = map[string]string{}
			}
			sess.BrowserHeaders[h] = v
		}
	}
	return sess, nil
}

// --- login ---

// LoginOptions configures Login.
type LoginOptions struct {
	DataDir string
	Secrets secrets.Store
	Prompt  *prompt.Prompter
	// Stdin reads the cURL command from Prompt.In (until EOF) instead of the
	// macOS clipboard.
	Stdin bool
	// newClient is replaced in tests.
	newClient func(session) (api, error)
}

// Login stores a LinkedIn session taken from the user's own browser. The
// user copies any request to linkedin.com "as cURL" in Chrome's developer
// tools; Middlebird reads it from the clipboard (never from a flag or chat),
// checks it against LinkedIn, saves the cookies in the Keychain and clears
// the clipboard. A running `middlebird serve` picks the new session up by itself.
func Login(ctx context.Context, o LoginOptions) error {
	p := o.Prompt
	var raw string
	if o.Stdin {
		b, err := io.ReadAll(io.LimitReader(p.In, 1<<20))
		if err != nil {
			return err
		}
		raw = string(b)
	} else {
		_, _ = fmt.Fprint(p.Out, `Middlebird uses your own logged-in LinkedIn browser session.

  1. In Chrome, open https://www.linkedin.com/messaging/ (logged in).
  2. Open Developer Tools (Option-Command-I), go to the Network tab and type
     graphql in the filter box. Click any conversation so requests appear.
  3. Right-click one of the requests, then Copy → Copy as cURL.

`)
		if _, err := p.Line("Press Enter once it is copied (Middlebird reads it from the clipboard)... "); err != nil {
			return err
		}
		out, err := exec.CommandContext(ctx, "pbpaste").Output()
		if err != nil {
			return fmt.Errorf("reading the clipboard failed (%w); pipe the command in instead: pbpaste | middlebird linkedin login --stdin", err)
		}
		raw = string(out)
	}
	if !utf8.ValidString(raw) {
		return errors.New("the copied text is not valid text")
	}
	sess, err := sessionFromCurl(raw)
	if err != nil {
		return err
	}
	newClient := o.newClient
	if newClient == nil {
		newClient = func(s session) (api, error) {
			c, _, err := s.newClient(context.Background(), "", linkedingo.Handlers{})
			return safeAPI{c: c}, err
		}
	}
	cli, err := newClient(sess)
	if err != nil {
		return err
	}
	profile, err := cli.GetCurrentUserProfile(ctx)
	if isAuthError(err) {
		return errors.New("LinkedIn did not accept these cookies (the session may be logged out); log in to linkedin.com in Chrome and copy a fresh request")
	}
	if err != nil {
		return fmt.Errorf("checking the session with LinkedIn failed: %w", err)
	}
	sess.ProfileID = profile.MiniProfile.EntityURN.ID()
	sess.Name = strings.TrimSpace(profile.MiniProfile.FirstName + " " + profile.MiniProfile.LastName)
	if sess.ProfileID == "" {
		return errors.New("LinkedIn did not return your profile ID; copy a fresh request and try again")
	}
	if err := os.MkdirAll(o.DataDir, 0o700); err != nil {
		return err
	}
	if _, err := newSessionStorage(o.Secrets, o.DataDir).store(sess); err != nil {
		return fmt.Errorf("saving the session failed: %w", err)
	}
	if !o.Stdin {
		clearClipboard(ctx, raw)
	}
	_, _ = fmt.Fprintf(p.Out, "Logged in as %s. The session is stored in the Keychain and the clipboard was cleared.\n"+
		"A running `middlebird serve` connects within %d seconds; otherwise start it.\n", sess.Name, int(sessionPoll.Seconds()))
	return nil
}

// clearClipboard empties the clipboard if it still holds the copied
// session, so the cookies do not linger there.
func clearClipboard(ctx context.Context, copied string) {
	out, err := exec.CommandContext(ctx, "pbpaste").Output()
	if err != nil || string(out) != copied {
		return
	}
	cmd := exec.CommandContext(ctx, "pbcopy")
	cmd.Stdin = strings.NewReader("")
	_ = cmd.Run()
}

// --- logout and offline status ---

// Logout deletes the stored session and Middlebird's LinkedIn state; with
// deleteMessages also the local index. It does not log the browser session
// out on LinkedIn's side: Middlebird shares it with the user's browser.
func Logout(ctx context.Context, dataDir string, s secrets.Store, deleteMessages bool) error {
	return messaging.Logout(ctx, dataDir, ID, ErrLocked, deleteMessages, newSessionStorage(s, dataDir).Delete, stateFile)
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
		c.msgs, c.st, c.sess = msgs, st, newSessionStorage(s, dataDir)
		c.loadPersisted(ctx)
		c.SetStatus(func(r *runState) { r.loggedIn = c.sess.has() })
		return func() { _ = st.Close() }, nil
	})
}

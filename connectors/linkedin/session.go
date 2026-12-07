package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

// session is what Middlebird keeps to act as the user's logged-in browser: the
// linkedin.com cookies (li_at and JSESSIONID are the essential ones), two
// LinkedIn headers from the same browser, and the browser's own identity
// headers, so requests carry the user agent the cookies were issued to.
type session struct {
	Cookie         string            `json:"cookie"`
	XLITrack       string            `json:"x_li_track,omitempty"`
	PageInstance   string            `json:"x_li_page_instance,omitempty"`
	BrowserHeaders map[string]string `json:"browser_headers,omitempty"`
	ProfileID      string            `json:"profile_id"`
	Name           string            `json:"name,omitempty"`
}

// browserHeaderNames are the headers that identify the browser.
var browserHeaderNames = []string{"user-agent", "sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-platform", "sec-ch-prefers-color-scheme"}

// newClient builds a linkedingo client for the session, sending the user's
// own browser headers when the copied request had them.
func (s session) newClient(ctx context.Context, token string, h linkedingo.Handlers) (*linkedingo.Client, *linkedingo.StringCookieJar, error) {
	jar, err := s.jar()
	if err != nil {
		return nil, nil, err
	}
	c := linkedingo.NewClient(ctx, linkedingo.NewURN(s.ProfileID), jar, s.PageInstance, s.XLITrack, token, h)
	if s.BrowserHeaders["user-agent"] != "" {
		hdr := http.Header{}
		for k, v := range s.BrowserHeaders {
			hdr.Set(k, v)
		}
		c.SetBrowserHeaders(hdr)
	}
	return c, jar, nil
}

func (s session) jar() (*linkedingo.StringCookieJar, error) {
	return linkedingo.NewJarFromCookieHeader(s.Cookie)
}

// cookieHeader serialises a jar's linkedin.com cookies as a Cookie header.
func cookieHeader(j *linkedingo.StringCookieJar) string {
	var parts []string
	for _, c := range j.Cookies(linkedingo.CookieBaseURL) {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// sessionStorage keeps the session in its secrets.SessionBlob: the macOS
// Keychain, or (LinkedIn sets many cookies) a 0600 file in the connector's
// data directory if the Keychain rejects the item as too large.
type sessionStorage struct{ secrets.Blob }

func newSessionStorage(s secrets.Store, dir string) sessionStorage {
	return sessionStorage{secrets.SessionBlob(s, ID, dir)}
}

// load returns the session and its raw serialisation (to detect changes),
// or ok=false if there is none.
func (s sessionStorage) load() (sess session, raw string, ok bool, err error) {
	b, err := s.Get()
	if errors.Is(err, secrets.ErrNotFound) {
		return sess, "", false, nil
	}
	if err != nil {
		return sess, "", false, err
	}
	if err := json.Unmarshal(b, &sess); err != nil {
		return sess, "", false, errors.New("the stored LinkedIn session is unreadable; run `middlebird linkedin login` again")
	}
	return sess, string(b), sess.Cookie != "", nil
}

func (s sessionStorage) store(sess session) (string, error) {
	b, err := json.Marshal(sess)
	if err != nil {
		return "", err
	}
	return string(b), s.Set(b)
}

// has reports whether a usable session is stored.
func (s sessionStorage) has() bool {
	_, _, ok, _ := s.load()
	return ok
}

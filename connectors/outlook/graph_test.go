package outlook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
)

func graphFixture(t *testing.T, h http.HandlerFunc) *graphClient {
	t.Helper()
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	g := newGraphClient(s.Client())
	g.baseURL = s.URL
	return g
}

const exampleMessage = `{"id":"M+1=","conversationId":"T=","internetMessageId":"<m1@test.invalid>",
"subject":"Fixture","from":{"emailAddress":{"name":"Ada","address":"ada@test.invalid"}},
"toRecipients":[{"emailAddress":{"address":"one@test.invalid"}}],"ccRecipients":[{"emailAddress":{"address":"two@test.invalid"}}],
"bccRecipients":[],"replyTo":[{"emailAddress":{"address":"reply@test.invalid"}}],
"body":{"contentType":"html","content":"<p>Hello</p>"},"bodyPreview":"Hel",
"receivedDateTime":"2026-01-02T03:04:05Z","sentDateTime":"2026-01-02T03:04:00Z",
"isRead":true,"isDraft":false,"hasAttachments":true}`

func TestGraphDelta(t *testing.T) {
	const token = "opaque+/="
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, folder := range []string{"inbox", "sentitems"} {
		t.Run(folder, func(t *testing.T) {
			var calls atomic.Int32
			g := graphFixture(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Prefer"), `IdType="ImmutableId"`) {
					t.Errorf("request %d lost method or immutable ID preference", n)
				}
				q := r.URL.Query()
				root := "https://" + r.Host
				switch n {
				case 1:
					if r.URL.Path != "/v1.0/me/mailFolders/"+folder+"/messages/delta" || q.Get("$filter") != "receivedDateTime ge 2026-01-01T00:00:00Z" || q.Get("$select") != graphSelect || !strings.Contains(r.Header.Get("Prefer"), "odata.maxpagesize=25") {
						t.Error("wrong initial folder, projection or bounds")
					}
					_, _ = io.WriteString(w, `{"value":[`+exampleMessage+`,{"id":"gone","@removed":{"reason":"deleted"}}],"@odata.nextLink":"`+root+`/v1.0/me/mailfolders('folder=')/messages/delta?$skiptoken=opaque%2B%2F%3D"}`)
				case 2:
					if r.URL.Path != "/v1.0/me/mailfolders('folder=')/messages/delta" || q.Get("$skiptoken") != token || q.Has("$filter") {
						t.Error("continuation URL was rewritten")
					}
					_, _ = io.WriteString(w, `{"value":[{"id":"M+1=","isRead":true},{"id":"moved"}],"@odata.deltaLink":"`+root+`/v1.0/me/mailFolders/folder=/messages/delta?$deltatoken=end"}`)
				case 3, 4:
					id := "M+1="
					if n == 4 {
						id = "moved"
					}
					if r.URL.Path != "/v1.0/me/mailFolders/"+folder+"/messages/"+id || q.Get("$select") != graphSelect {
						t.Errorf("unexpected hydration request %s", r.URL.Path)
					}
					if n == 4 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_, _ = io.WriteString(w, exampleMessage)
				default:
					t.Error("unexpected request")
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			first, err := g.Delta(t.Context(), folder, "", start)
			if err != nil || len(first.Messages) != 2 || first.NextLink == "" || first.DeltaLink != "" {
				t.Fatalf("first page: %+v %v", first, err)
			}
			m := first.Messages[0]
			if m.ID != "M+1=" || m.ConversationID != "T=" || m.InternetMessageID != "<m1@test.invalid>" || m.Subject != "Fixture" || strings.TrimSpace(m.Body) != "Hello" || m.Snippet != "Hel" || m.From.Email != "ada@test.invalid" || m.To[0].Email != "one@test.invalid" || m.Cc[0].Email != "two@test.invalid" || m.ReplyTo[0].Email != "reply@test.invalid" || !m.HasAttachments || !m.IsRead || m.IsDraft || m.ReceivedAt.Sub(m.SentAt) != 5*time.Second || !first.Messages[1].Removed {
				t.Fatalf("wrong projected message: %+v", m)
			}
			second, err := g.Delta(t.Context(), folder, first.NextLink, time.Time{})
			if err != nil || len(second.Messages) != 2 || !reflect.DeepEqual(second.Messages[0], m) || second.Messages[1].ID != "moved" || !second.Messages[1].Removed || second.NextLink != "" || second.DeltaLink == "" || calls.Load() != 4 {
				t.Fatalf("continuation: %+v, %v", second, err)
			}
		})
	}
}

func TestGraphLinkAndExpiry(t *testing.T) {
	var calls atomic.Int32
	g := graphFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Query().Get("$deltatoken") {
		case "expired":
			w.WriteHeader(http.StatusGone)
		case "invalid":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"SyncStateNotFound"}}`)
		case "denied":
			w.WriteHeader(http.StatusForbidden)
		default:
			_, _ = io.WriteString(w, `{"value":[],"@odata.deltaLink":"https://other.invalid/v1.0/me/mailFolders/inbox/messages/delta?$deltatoken=x"}`)
		}
	})
	const path = "/v1.0/me/mailFolders/inbox/messages/delta?$deltatoken="
	for _, bad := range []string{"https://other.invalid" + path + "s", strings.Replace(g.baseURL, "://", "://name@", 1) + path + "s", strings.Replace(g.baseURL, "https:", "http:", 1) + path + "s", g.baseURL + "/v1.0/me/sendMail?x=x", g.baseURL + path + "s#fragment"} {
		if _, err := g.Delta(t.Context(), "inbox", bad, time.Time{}); err == nil {
			t.Error("accepted a URL outside the continuation boundary")
		}
	}
	if calls.Load() != 0 {
		t.Error("made a request for an invalid continuation")
	}
	for _, v := range []string{"expired", "invalid", "denied", "returned-link"} {
		_, err := g.Delta(t.Context(), "inbox", g.baseURL+path+v, time.Time{})
		if err == nil || errors.Is(err, errDeltaExpired) != (v == "expired" || v == "invalid") {
			t.Errorf("%s: %v", v, err)
		}
	}
}

func TestGraphWrites(t *testing.T) {
	var calls atomic.Int32
	g := graphFixture(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if !strings.Contains(r.Header.Get("Prefer"), `IdType="ImmutableId"`) {
			t.Error("missing immutable ID preference")
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		var got, want any
		var expected string
		switch n {
		case 1:
			if r.Method != http.MethodPost || r.URL.Path != "/v1.0/me/sendMail" {
				t.Error("wrong send route")
			}
			expected = `{"message":{"subject":"Hello","body":{"contentType":"Text","content":"Hi"},"toRecipients":[{"emailAddress":{"name":"A","address":"a@test.invalid"}}],"ccRecipients":[],"bccRecipients":[{"emailAddress":{"name":"","address":"b@test.invalid"}}]}}`
		case 2:
			if r.Method != http.MethodPost || r.URL.Path != "/v1.0/me/messages/M+1=/reply" {
				t.Error("wrong reply route")
			}
			expected = `{"comment":"Response"}`
		case 3:
			if r.Method != http.MethodPatch || r.URL.Path != "/v1.0/me/messages/M+1=" {
				t.Error("wrong mark-read route")
			}
			expected = `{"isRead":false}`
		default:
			t.Error("unexpected write")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if json.Unmarshal(data, &got) != nil || json.Unmarshal([]byte(expected), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("wrong write body: %s", data)
		}
		switch n {
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		case 3:
			_, _ = io.WriteString(w, "{}")
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	})
	ctx := t.Context()
	if err := g.Send(ctx, []email.Address{{Name: "A", Email: "a@test.invalid"}}, nil, []email.Address{{Email: "b@test.invalid"}}, "Hello", "Hi"); err != nil {
		t.Fatal(err)
	}
	var ge *graphHTTPError
	if err := g.Reply(ctx, "M+1=", "Response"); !errors.As(err, &ge) || ge.Status != http.StatusBadGateway {
		t.Fatalf("ambiguous response: %v", err)
	}
	if err := g.MarkRead(ctx, "M+1=", false); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Error("write replayed")
	}
}

func TestGraphThrottleAndRedirect(t *testing.T) {
	var calls atomic.Int32
	g := graphFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == http.MethodPost {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Retry-After", "180")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"TooManyRequests","message":"hidden fixture"}}`)
	})
	if err := g.Reply(t.Context(), "id", "fixture"); err == nil || calls.Load() != 1 {
		t.Fatal("write redirected or accepted")
	}
	_, err := g.Delta(t.Context(), "inbox", "", time.Now())
	l, ok := connector.AsLimited(err)
	if !ok || time.Until(l.Until) < 175*time.Second || strings.Contains(err.Error(), "hidden fixture") {
		t.Fatalf("cooldown = %v", err)
	}
	if err := g.MarkRead(t.Context(), "id", true); err == nil || calls.Load() != 2 {
		t.Fatal("new write ignored per-account cooldown")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.Delta(ctx, "inbox", "", time.Now()); err == nil {
		t.Fatal("canceled read succeeded")
	}
}

func TestGraphDeltaRetriesSameCursor(t *testing.T) {
	const cursor = "/v1.0/me/mailFolders/folder%2FID/messages/delta?$skiptoken=opaque%2B%2F"
	var calls atomic.Int32
	g := graphFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI != cursor {
			t.Errorf("continuation changed on request: %s", r.RequestURI)
		}
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			_, _ = io.WriteString(w, `{"value":[],"@odata.deltaLink":"https://`+r.Host+`/v1.0/me/mailfolders/folder%2FID/messages/delta?$deltatoken=end"}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	start := time.Now()
	page, err := g.Delta(t.Context(), "inbox", g.baseURL+cursor, time.Time{})
	if err != nil || page.DeltaLink == "" || calls.Load() != 2 || time.Since(start) < time.Second {
		t.Fatalf("throttled continuation: %+v, %v, %d calls", page, err, calls.Load())
	}
}

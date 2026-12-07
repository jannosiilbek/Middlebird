// Package outlook integrates Microsoft Graph mail with the shared inbox.
package outlook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
)

const graphOrigin = "https://graph.microsoft.com"
const graphSelect = "id,conversationId,internetMessageId,subject,body,bodyPreview,from,toRecipients,ccRecipients,bccRecipients,replyTo,receivedDateTime,sentDateTime,isRead,isDraft,hasAttachments"

var errDeltaExpired = errors.New("the Outlook folder change token expired")

// Graph returns both slash and OData-key forms, including resolved folder IDs.
// Match the escaped path before replaying a link from a response or checkpoint.
var escapedFolderSlash = strings.NewReplacer("%2f", "_", "%2F", "_")
var graphDeltaPath = regexp.MustCompile(`(?i)^/v1\.0/me/mailfolders(?:/[a-z0-9_+=-]+|\('[a-z0-9_+=-]+'\))/messages/delta$`)

type graphClient struct {
	http    *http.Client
	baseURL string
	pace    *connector.Pacer
}

func newGraphClient(hc *http.Client) *graphClient {
	// Even a same-site redirect is unnecessary for these endpoints. In
	// particular, an OAuth transport can attach a fresh bearer on each hop.
	client := &http.Client{Transport: hc.Transport, Timeout: hc.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	if client.Timeout == 0 {
		client.Timeout = time.Minute
	}
	p := connector.Pace{Every: 100 * time.Millisecond, Burst: 4, Cooldown: 30 * time.Second, MaxCooldown: 30 * time.Minute,
		Limited: func(err error) (bool, time.Duration) {
			var e *graphHTTPError
			if errors.As(err, &e) && (e.Status == http.StatusTooManyRequests || (e.Status == http.StatusServiceUnavailable && e.RetryAfter > 0)) {
				return true, e.RetryAfter
			}
			return false, 0
		},
	}
	return &graphClient{http: client, baseURL: graphOrigin, pace: p.NewPacer("Outlook Graph", nil)}
}

type graphMessage struct {
	ID, ConversationID, InternetMessageID    string
	Subject, Body, Snippet                   string
	From                                     email.Address
	To, Cc, Bcc, ReplyTo                     []email.Address
	ReceivedAt, SentAt                       time.Time
	IsRead, IsDraft, HasAttachments, Removed bool
}

type deltaPage struct {
	Messages            []graphMessage
	NextLink, DeltaLink string
}

// Delta reads exactly one folder page. Only the initial request sets the
// received-date window. Graph limits filtered delta to 5,000 messages.
func (g *graphClient) Delta(ctx context.Context, folder, cursor string, since time.Time) (deltaPage, error) {
	if folder != "inbox" && folder != "sentitems" {
		return deltaPage{}, errors.New("unsupported Outlook delta folder")
	}
	target := cursor
	folderPath := g.baseURL + "/v1.0/me/mailFolders/" + folder
	if cursor == "" {
		if since.IsZero() {
			return deltaPage{}, errors.New("an Outlook baseline requires a start time")
		}
		q := url.Values{"$select": {graphSelect}, "$filter": {"receivedDateTime ge " + since.UTC().Format(time.RFC3339)}}
		target = folderPath + "/messages/delta?" + q.Encode()
	} else if !g.validLink(cursor) {
		return deltaPage{}, errors.New("invalid Outlook delta continuation")
	}
	var page struct {
		Value []json.RawMessage `json:"value"`
		Next  string            `json:"@odata.nextLink"`
		Delta string            `json:"@odata.deltaLink"`
	}
	if err := g.read(ctx, target, &page); err != nil {
		var ge *graphHTTPError
		if cursor != "" && errors.As(err, &ge) && (ge.Status == http.StatusGone ||
			((ge.Status == http.StatusBadRequest || ge.Status == http.StatusNotFound) && strings.EqualFold(ge.Code, "SyncStateNotFound"))) {
			return deltaPage{}, errDeltaExpired
		}
		return deltaPage{}, err
	}
	if page.Value == nil || (page.Next == "") == (page.Delta == "") ||
		(page.Next != "" && (page.Next == cursor || !g.validLink(page.Next))) || (page.Delta != "" && !g.validLink(page.Delta)) {
		return deltaPage{}, errors.New("invalid Outlook delta page or continuation")
	}
	out := deltaPage{NextLink: page.Next, DeltaLink: page.Delta}
	for _, raw := range page.Value {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return deltaPage{}, err
		}
		var id string
		if err := json.Unmarshal(fields["id"], &id); err != nil || !validMessageID(id) {
			return deltaPage{}, errors.New("invalid Outlook message ID in delta")
		}
		if _, gone := fields["@removed"]; gone {
			out.Messages = append(out.Messages, graphMessage{ID: id, Removed: true})
			continue
		}
		// On update Graph can return just the changed properties. Resolve
		// missing data in the tracked folder so a move during sync cannot
		// accidentally import a message from another folder.
		for _, field := range strings.Split(graphSelect, ",") {
			if _, present := fields[field]; !present {
				err := g.read(ctx, folderPath+"/messages/"+url.PathEscape(id)+"?$select="+url.QueryEscape(graphSelect), &raw)
				var ge *graphHTTPError
				if errors.As(err, &ge) && ge.Status == http.StatusNotFound {
					raw = nil
				} else if err != nil {
					return deltaPage{}, err
				}
				break
			}
		}
		if raw == nil {
			out.Messages = append(out.Messages, graphMessage{ID: id, Removed: true})
			continue
		}
		msg, err := decodeGraphMessage(raw, id)
		if err != nil {
			return deltaPage{}, err
		}
		out.Messages = append(out.Messages, msg)
	}
	return out, nil
}

func (g *graphClient) validLink(link string) bool {
	u, err := url.Parse(link)
	if err != nil || u.User != nil || u.Fragment != "" || u.RawQuery == "" ||
		u.Scheme+"://"+u.Host != g.baseURL {
		return false
	}
	// Permit escaped opaque base64 characters in the folder ID, never a
	// relative segment, other Graph route, mailbox, origin or protocol.
	path, err := url.PathUnescape(escapedFolderSlash.Replace(u.EscapedPath()))
	return err == nil && graphDeltaPath.MatchString(path)
}

func validMessageID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "\r\n\\")
}

type graphAddress struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type graphRecipient struct {
	EmailAddress graphAddress `json:"emailAddress"`
}

func (r graphRecipient) local() email.Address {
	return email.Address{Name: r.EmailAddress.Name, Email: r.EmailAddress.Address}
}

func localRecipients(rs []graphRecipient) []email.Address {
	var out []email.Address
	for _, r := range rs {
		out = append(out, r.local())
	}
	return out
}

func decodeGraphMessage(raw json.RawMessage, id string) (graphMessage, error) {
	var v struct {
		ID, ConversationID, InternetMessageID, Subject, BodyPreview string
		From                                                        graphRecipient
		ToRecipients, CcRecipients, BccRecipients, ReplyTo          []graphRecipient
		Body                                                        struct{ ContentType, Content string }
		ReceivedDateTime, SentDateTime                              time.Time
		IsRead, IsDraft, HasAttachments                             bool
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return graphMessage{}, err
	}
	if v.ID != id || v.ConversationID == "" || (v.SentDateTime.IsZero() && v.ReceivedDateTime.IsZero()) {
		return graphMessage{}, errors.New("incomplete Outlook message or unexpected immutable ID")
	}
	body := v.Body.Content
	if strings.EqualFold(v.Body.ContentType, "html") {
		body = email.HTMLToText(body)
	}
	return graphMessage{ID: id, ConversationID: v.ConversationID, InternetMessageID: v.InternetMessageID,
		Subject: v.Subject, Body: body, Snippet: v.BodyPreview, From: v.From.local(),
		To: localRecipients(v.ToRecipients), Cc: localRecipients(v.CcRecipients), Bcc: localRecipients(v.BccRecipients), ReplyTo: localRecipients(v.ReplyTo),
		ReceivedAt: v.ReceivedDateTime, SentAt: v.SentDateTime, IsRead: v.IsRead, IsDraft: v.IsDraft, HasAttachments: v.HasAttachments}, nil
}

// Reads can retry one transient failure. The pacer honors the mailbox's
// shared Retry-After, including on the next independently initiated call.
func (g *graphClient) read(ctx context.Context, target string, out any) error {
	err := g.request(ctx, http.MethodGet, target, nil, out)
	var ge *graphHTTPError
	if limited, ok := connector.AsLimited(err); ok {
		if clock.Until(limited.Until) > connector.BlockLimit {
			return err
		}
	} else if !errors.As(err, &ge) || ge.Status < 500 {
		return err
	} else if !clock.Sleep(ctx, time.Second) {
		return ctx.Err()
	}
	return g.request(ctx, http.MethodGet, target, nil, out)
}

type graphHTTPError struct {
	Status     int
	Code       string
	RetryAfter time.Duration
}

func (e *graphHTTPError) Error() string {
	return fmt.Sprintf("Outlook Graph returned HTTP %d (%s)", e.Status, e.Code)
}

// Receipt reservations can be released when the mail request could not
// have reached Graph. Transport failures after dispatch remain ambiguous.
var errNotSubmitted = errors.New("request was not submitted to Outlook")

func beforeSubmission(err error) error {
	return fmt.Errorf("%w: %w", errNotSubmitted, err)
}

func (g *graphClient) request(ctx context.Context, method, target string, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return beforeSubmission(err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		return beforeSubmission(errors.New("invalid Outlook request"))
	}
	req.Header.Set("Prefer", `IdType="ImmutableId", outlook.body-content-type="text", odata.maxpagesize=25`)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := g.pace.Wait(ctx, 1); err != nil {
		return beforeSubmission(err)
	}
	return g.pace.Observe(g.do(req, out))
}

func (g *graphClient) do(req *http.Request, out any) error {
	resp, err := g.http.Do(req)
	if err != nil {
		// url.Error includes the full request URL, which may contain a
		// mailbox delta token. Do not copy it into health reports or logs.
		var ue *url.Error
		if errors.As(err, &ue) {
			return fmt.Errorf("request to Outlook Graph failed: %w", ue.Err)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var envelope struct{ Error struct{ Code string } }
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&envelope)
		e := &graphHTTPError{Status: resp.StatusCode, Code: envelope.Error.Code}
		h := resp.Header.Get("Retry-After")
		if n, err := strconv.ParseUint(h, 10, 31); err == nil {
			e.RetryAfter = time.Duration(n) * time.Second
		} else if date, err := http.ParseTime(h); err == nil {
			e.RetryAfter = clock.Until(date)
		}
		return e
	}
	if out != nil {
		const maxBytes = 64 << 20
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			return err
		}
		if len(data) > maxBytes {
			return errors.New("the Outlook response exceeds the size limit")
		}
		return json.Unmarshal(data, out)
	}
	return nil
}

func (g *graphClient) Reply(ctx context.Context, id, text string) error {
	if !validMessageID(id) {
		return errors.New("invalid Outlook reply message ID")
	}
	return g.request(ctx, http.MethodPost, g.baseURL+"/v1.0/me/messages/"+url.PathEscape(id)+"/reply", map[string]string{"comment": text}, nil)
}

func (g *graphClient) MarkRead(ctx context.Context, id string, read bool) error {
	if !validMessageID(id) {
		return errors.New("invalid Outlook message ID")
	}
	return g.request(ctx, http.MethodPatch, g.baseURL+"/v1.0/me/messages/"+url.PathEscape(id), map[string]bool{"isRead": read}, nil)
}

func (g *graphClient) Send(ctx context.Context, to, cc, bcc []email.Address, subject, text string) error {
	if len(to)+len(cc)+len(bcc) == 0 {
		return errors.New("sending Outlook mail requires at least one recipient")
	}
	recipients := func(in []email.Address) []graphRecipient {
		out := make([]graphRecipient, 0, len(in))
		for _, addr := range in {
			out = append(out, graphRecipient{EmailAddress: graphAddress{Name: addr.Name, Address: addr.Email}})
		}
		return out
	}
	msg := map[string]any{"subject": subject, "body": map[string]string{"contentType": "Text", "content": text},
		"toRecipients": recipients(to), "ccRecipients": recipients(cc), "bccRecipients": recipients(bcc)}
	return g.request(ctx, http.MethodPost, g.baseURL+"/v1.0/me/sendMail", map[string]any{"message": msg}, nil)
}

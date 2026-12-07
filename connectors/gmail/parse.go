package gmail

import (
	"context"
	"html"
	"mime"
	"net/mail"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/email"
	gm "google.golang.org/api/gmail/v1"
)

// fetchPart downloads a body part Gmail returned by attachment ID (it does
// that for large text parts). nil disables fetching.
type fetchPart func(ctx context.Context, attachmentID string) ([]byte, error)

// convert turns a messages.get (format=full or metadata) response into the
// email model: headers, plain-text body (text/plain preferred, else HTML
// converted to text) and attachment metadata. HTML itself is not kept.
func convert(ctx context.Context, accountID string, m *gm.Message, fetch fetchPart) email.Message {
	threadID := email.ThreadID(accountID, m.ThreadId)
	out := email.Message{
		ID: email.MessageID(threadID, m.Id), ThreadID: threadID, AccountID: accountID, NativeID: m.Id,
		Snippet: email.CleanSnippet(html.UnescapeString(m.Snippet)), Labels: m.LabelIds, SizeBytes: m.SizeEstimate,
	}
	out.Unread, out.Starred = email.LabelFlags(m.LabelIds)
	if m.InternalDate > 0 {
		out.Date = time.UnixMilli(m.InternalDate).UTC()
	}
	if m.Payload == nil {
		return out
	}
	h := headerMap(m.Payload.Headers)
	out.From = first(email.ParseAddresses(h.get("From")))
	out.To = email.ParseAddresses(h.get("To"))
	out.Cc = email.ParseAddresses(h.get("Cc"))
	out.Bcc = email.ParseAddresses(h.get("Bcc"))
	out.ReplyTo = email.ParseAddresses(h.get("Reply-To"))
	out.Subject = strings.TrimSpace(email.DecodeHeader(h.get("Subject")))
	out.MessageIDHeader = strings.TrimSpace(h.get("Message-ID"))
	out.InReplyTo = strings.TrimSpace(h.get("In-Reply-To"))
	out.References = strings.Join(strings.Fields(h.get("References")), " ")
	if out.Date.IsZero() {
		if d, err := mail.ParseDate(h.get("Date")); err == nil {
			out.Date = d.UTC()
		}
	}
	w := walker{ctx: ctx, fetch: fetch}
	body, fromHTML := w.body(m.Payload, false)
	out.Body, out.BodyFromHTML = strings.TrimSpace(body), fromHTML
	out.Attachments = w.attachments
	return out
}

type headers map[string]string

func headerMap(hs []*gm.MessagePartHeader) headers {
	out := headers{}
	for _, h := range hs {
		k := strings.ToLower(h.Name)
		if _, ok := out[k]; !ok {
			out[k] = h.Value
		}
	}
	return out
}

func (h headers) get(name string) string { return h[strings.ToLower(name)] }

func first(as []email.Address) email.Address {
	if len(as) == 0 {
		return email.Address{}
	}
	return as[0]
}

// walker extracts the readable body of a MIME tree and collects attachment
// metadata on the way.
type walker struct {
	ctx         context.Context
	fetch       fetchPart
	attachments []email.Attachment
	htmlOut     *strings.Builder // when set, collects the raw HTML parts instead
}

func (w *walker) isAttachment(p *gm.MessagePart) bool {
	h := headerMap(p.Headers)
	disp, _, _ := mime.ParseMediaType(h.get("Content-Disposition"))
	return p.Filename != "" || disp == "attachment"
}

func (w *walker) addAttachment(p *gm.MessagePart) {
	h := headerMap(p.Headers)
	disp, _, _ := mime.ParseMediaType(h.get("Content-Disposition"))
	var size int64
	if p.Body != nil {
		size = p.Body.Size
	}
	w.attachments = append(w.attachments, email.Attachment{
		FileName: email.DecodeHeader(p.Filename), MIMEType: strings.ToLower(p.MimeType), SizeBytes: size,
		Inline: disp != "attachment" && h.get("Content-ID") != "", ContentID: strings.Trim(strings.TrimSpace(h.get("Content-ID")), "<>"),
	})
}

// body returns the readable text of p and whether it came from HTML.
func (w *walker) body(p *gm.MessagePart, inAlternative bool) (string, bool) {
	mt := strings.ToLower(p.MimeType)
	switch {
	case strings.HasPrefix(mt, "multipart/alternative"):
		return w.alternative(p.Parts)
	case strings.HasPrefix(mt, "multipart/"):
		var parts []string
		fromHTML := false
		for _, c := range p.Parts {
			t, h := w.body(c, false)
			if strings.TrimSpace(t) != "" {
				parts = append(parts, strings.TrimSpace(t))
				fromHTML = fromHTML || h
			}
		}
		return strings.Join(parts, "\n\n"), fromHTML
	case mt == "message/rfc822" && len(p.Parts) > 0:
		// A forwarded message as an attachment: show its text after a header.
		h := headerMap(p.Parts[0].Headers)
		t, fromHTML := w.body(p.Parts[0], false)
		head := "---------- Attached message ----------"
		if h.get("From") != "" {
			head += "\nFrom: " + email.DecodeHeader(h.get("From"))
		}
		if h.get("Subject") != "" {
			head += "\nSubject: " + email.DecodeHeader(h.get("Subject"))
		}
		return head + "\n\n" + t, fromHTML
	case w.isAttachment(p):
		w.addAttachment(p)
		return "", false
	case mt == "text/plain" || mt == "text/html":
		data := w.data(p)
		if mt == "text/html" {
			if w.htmlOut != nil {
				w.htmlOut.WriteString(data)
			}
			return email.HTMLToText(data), true
		}
		return email.NormalizeText(data), false
	default:
		if p.Body != nil && (p.Body.AttachmentId != "" || p.Body.Size > 0) && !inAlternative {
			w.addAttachment(p)
		}
		return "", false
	}
}

// alternative picks text/plain if it has content, else the richest other
// alternative (usually HTML). Attachments are only recorded once.
func (w *walker) alternative(parts []*gm.MessagePart) (string, bool) {
	var plain, rich string
	richHTML := false
	for _, c := range parts {
		t, fromHTML := w.body(c, true)
		if strings.TrimSpace(t) == "" {
			continue
		}
		if !fromHTML && plain == "" {
			plain = t
		} else if fromHTML || rich == "" {
			rich, richHTML = t, fromHTML
		}
	}
	if plain != "" && !placeholderText(plain) {
		return plain, false
	}
	if rich != "" {
		return rich, richHTML
	}
	return plain, false
}

// placeholderText detects text parts that only tell you to view the HTML.
func placeholderText(s string) bool {
	if len(s) > 300 {
		return false
	}
	l := strings.ToLower(s)
	for _, p := range []string{"html-compatible", "html compatible", "view this email in your browser", "requires html", "html version", "does not support html"} {
		if strings.Contains(l, p) {
			return true
		}
	}
	return false
}

// data returns a text part's content decoded to UTF-8.
func (w *walker) data(p *gm.MessagePart) string {
	if p.Body == nil {
		return ""
	}
	var b []byte
	switch {
	case p.Body.Data != "":
		b, _ = decodeData(p.Body.Data)
	case p.Body.AttachmentId != "" && w.fetch != nil:
		b, _ = w.fetch(w.ctx, p.Body.AttachmentId)
	}
	_, params, _ := mime.ParseMediaType(headerMap(p.Headers).get("Content-Type"))
	return email.DecodeCharset(b, params["charset"])
}

// htmlOf returns the concatenated HTML parts of a full message and the
// attachment index of each part they can refer to by Content-ID.
func htmlOf(ctx context.Context, m *gm.Message, fetch fetchPart) (string, map[string]int) {
	if m.Payload == nil {
		return "", nil
	}
	var b strings.Builder
	w := walker{ctx: ctx, fetch: fetch, htmlOut: &b}
	w.body(m.Payload, false)
	inline := map[string]int{}
	for i, a := range w.attachments {
		if a.ContentID != "" {
			inline[a.ContentID] = i
		}
	}
	return b.String(), inline
}

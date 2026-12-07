package email

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	netmail "net/mail"
	"net/textproto"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

// Outgoing is an email to send or to save as a draft.
type Outgoing struct {
	// From is the sender; empty leaves it to the provider (the account's
	// default address).
	From        Address
	To, Cc, Bcc []Address
	Subject     string
	Text        string
	// HTML is an optional HTML version of Text (e.g. to keep a signature's
	// formatting); the email then is multipart/alternative.
	HTML string
	// InReplyTo and References thread a reply (RFC 5322).
	InReplyTo, References string
	Attachments           []FilePart
}

// FilePart is an attached file with its content.
type FilePart struct {
	FileName string
	MIMEType string
	Data     []byte
}

// part is a MIME entity: its header and encoded content.
type part struct {
	h    textproto.MIMEHeader
	body []byte
}

func textPart(mimeType, s string) part {
	var b bytes.Buffer
	writeQP(&b, s)
	return part{textproto.MIMEHeader{"Content-Type": {mimeType + "; charset=utf-8"}, "Content-Transfer-Encoding": {"quoted-printable"}}, b.Bytes()}
}

func multi(subtype string, parts ...part) part {
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for _, p := range parts {
		w, _ := mw.CreatePart(p.h)
		_, _ = w.Write(p.body)
	}
	_ = mw.Close()
	return part{textproto.MIMEHeader{"Content-Type": {mime.FormatMediaType("multipart/"+subtype, map[string]string{"boundary": mw.Boundary()})}}, b.Bytes()}
}

func filePart(a FilePart) part {
	name := cmp.Or(a.FileName, "attachment")
	var b bytes.Buffer
	enc := base64.StdEncoding.EncodeToString(a.Data)
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return part{textproto.MIMEHeader{
		"Content-Type":              {mime.FormatMediaType(cmp.Or(a.MIMEType, "application/octet-stream"), map[string]string{"name": name})},
		"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": name})},
		"Content-Transfer-Encoding": {"base64"},
	}, b.Bytes()}
}

// RFC822 renders the email as an RFC 5322 message: plain text in UTF-8
// (quoted-printable), with its HTML version as multipart/alternative and
// attachments as multipart/mixed. Message-ID is left to the provider.
func (o Outgoing) RFC822(date time.Time) []byte {
	var b bytes.Buffer
	h := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	h("Date", date.Format(time.RFC1123Z))
	if o.From.Email != "" {
		h("From", formatAddresses([]Address{o.From}))
	}
	h("To", formatAddresses(o.To))
	h("Cc", formatAddresses(o.Cc))
	h("Bcc", formatAddresses(o.Bcc))
	h("Subject", mime.QEncoding.Encode("utf-8", o.Subject))
	h("In-Reply-To", o.InReplyTo)
	h("References", o.References)
	h("MIME-Version", "1.0")
	body := textPart("text/plain", o.Text)
	if o.HTML != "" {
		body = multi("alternative", body, textPart("text/html", o.HTML))
	}
	if len(o.Attachments) > 0 {
		parts := []part{body}
		for _, a := range o.Attachments {
			parts = append(parts, filePart(a))
		}
		body = multi("mixed", parts...)
	}
	writeHeader(&b, body.h)
	b.Write(body.body)
	return b.Bytes()
}

func writeHeader(b *bytes.Buffer, h textproto.MIMEHeader) {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(b, "%s: %s\r\n", k, h.Get(k))
	}
	b.WriteString("\r\n")
}

func writeQP(w io.Writer, text string) {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
	qp := quotedprintable.NewWriter(w)
	_, _ = io.WriteString(qp, text)
	_ = qp.Close()
}

func formatAddresses(as []Address) string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, (&netmail.Address{Name: a.Name, Address: a.Email}).String())
	}
	return strings.Join(out, ", ")
}

// ParseRecipients parses recipients given as "address" or "Name <address>";
// an entry may hold several, separated by commas.
func ParseRecipients(field string, in []string) ([]Address, error) {
	var out []Address
	for _, s := range in {
		if strings.TrimSpace(s) == "" {
			continue
		}
		list, err := addressParser.ParseList(s)
		if err != nil {
			return nil, api.Invalid("%s: %q is not an email address (use ann@example.com or Ann Demo <ann@example.com>)", field, s)
		}
		for _, a := range list {
			out = append(out, Address{Name: a.Name, Email: strings.ToLower(a.Address)})
		}
	}
	return dedupeAddresses(out, nil), nil
}

// dedupeAddresses drops repeated addresses and those in skip, keeping order.
func dedupeAddresses(as []Address, skip map[string]bool) []Address {
	seen := map[string]bool{}
	for k := range skip {
		seen[k] = true
	}
	var out []Address
	for _, a := range as {
		k := strings.ToLower(a.Email)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, a)
	}
	return out
}

// prefixSubject adds prefix (Re: or Fwd:) unless the subject has it.
func prefixSubject(prefix, subject string) string {
	if strings.HasPrefix(strings.ToLower(subject), strings.ToLower(prefix)) {
		return subject
	}
	return prefix + " " + subject
}

// ReplyHeaders returns who a reply to orig goes to by default, its subject
// and its threading headers. self are the account's own addresses:
// replying to one's own message goes to its recipients again. With all,
// everyone else on the message is copied.
func ReplyHeaders(orig Message, self []string, all bool) (to, cc []Address, subject, inReplyTo, references string) {
	me := map[string]bool{}
	for _, a := range self {
		me[strings.ToLower(a)] = true
	}
	if me[strings.ToLower(orig.From.Email)] {
		to = orig.To
		if all {
			cc = orig.Cc
		}
	} else {
		to = orig.ReplyTo
		if len(to) == 0 {
			to = []Address{orig.From}
		}
		if all {
			cc = append(slices.Clone(orig.To), orig.Cc...)
		}
	}
	to = dedupeAddresses(to, me)
	cc = dedupeAddresses(cc, withAddresses(me, to))
	references = strings.TrimSpace(orig.References + " " + orig.MessageIDHeader)
	return to, cc, prefixSubject("Re:", orig.Subject), orig.MessageIDHeader, references
}

func withAddresses(base map[string]bool, add []Address) map[string]bool {
	out := map[string]bool{}
	for k := range base {
		out[k] = true
	}
	for _, a := range add {
		out[strings.ToLower(a.Email)] = true
	}
	return out
}

// quoteDate formats a date for quote headers, in the Mac's time zone.
func quoteDate(t time.Time) string { return t.In(time.Local).Format("Mon, 2 Jan 2006 at 15:04") }

// Body is an email's text in its parts: what the user wrote, the sender's
// signature and the message replied to or forwarded.
type Body struct {
	Text string
	// SignatureHTML is the sender's signature as the provider keeps it.
	SignatureHTML string
	// Reply is quoted below the text; Forward is included in full.
	Reply, Forward *Message
}

// Render returns the body as plain text and, when there is a signature
// (whose links and layout plain text would lose), as HTML too. A text that
// already holds the signature (an edited draft) keeps it where it is.
func (b Body) Render() (text, htmlBody string) {
	sig := ""
	if b.SignatureHTML != "" {
		sig = HTMLToText(b.SignatureHTML)
	}
	sigDiv := `<div class="gmail_signature">` + b.SignatureHTML + `</div>`
	own := strings.TrimRight(b.Text, "\n")
	if sig != "" {
		if i := strings.Index(own, sig); i >= 0 {
			return b.Text, `<div dir="ltr">` + htmlLines(own[:i]) + sigDiv + htmlLines(own[i+len(sig):]) + `</div>`
		}
	}
	var t, h strings.Builder
	t.WriteString(own)
	h.WriteString(`<div dir="ltr">` + htmlLines(own) + `</div>`)
	if sig != "" {
		t.WriteString("\n\n" + sig)
		h.WriteString(`<br>` + sigDiv)
	}
	if head, quoted := b.quote(); head != "" {
		t.WriteString("\n\n" + head + "\n")
		h.WriteString(`<br><div class="gmail_quote"><div>` + htmlLines(head) + `</div>`)
		if b.Reply != nil {
			t.WriteString(quoteLines(quoted))
			h.WriteString(`<blockquote class="gmail_quote" style="margin:0 0 0 .8ex;border-left:1px solid #ccc;padding-left:1ex">` + htmlLines(quoted) + `</blockquote>`)
		} else {
			t.WriteString("\n" + quoted)
			h.WriteString(`<br>` + htmlLines(quoted))
		}
		t.WriteString("\n")
		h.WriteString(`</div>`)
	}
	if sig == "" {
		return t.String(), ""
	}
	return t.String(), h.String()
}

// quote returns the header line(s) above the replied or forwarded message
// and that message's text.
func (b Body) quote() (head, quoted string) {
	switch {
	case b.Reply != nil:
		return fmt.Sprintf("On %s, %s wrote:", quoteDate(b.Reply.Date), b.Reply.From), strings.TrimRight(b.Reply.Body, "\n")
	case b.Forward != nil:
		o := b.Forward
		head = fmt.Sprintf("---------- Forwarded message ---------\nFrom: %s\nDate: %s\nSubject: %s\nTo: %s", o.From, quoteDate(o.Date), o.Subject, strings.Join(addrs(o.To), ", "))
		if len(o.Cc) > 0 {
			head += "\nCc: " + strings.Join(addrs(o.Cc), ", ")
		}
		return head, strings.TrimRight(o.Body, "\n")
	}
	return "", ""
}

func quoteLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if l == "" || strings.HasPrefix(l, ">") {
			lines[i] = ">" + l
		} else {
			lines[i] = "> " + l
		}
	}
	return strings.Join(lines, "\n")
}

func htmlLines(s string) string {
	return strings.ReplaceAll(html.EscapeString(strings.TrimRight(s, "\n")), "\n", "<br>")
}

// Parsed is what Middlebird reads back from a message's raw source: its headers,
// the first text/plain and text/html bodies, the attached files and the
// inline parts (images the HTML refers to by Content-ID).
type Parsed struct {
	Header      netmail.Header
	Text, HTML  string
	Attachments []FilePart
	Inline      []FilePart
}

// ParseRaw reads an RFC 822 message. Inline parts (images referenced from
// HTML) are not attachments.
func ParseRaw(raw []byte) (Parsed, error) {
	m, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return Parsed{}, fmt.Errorf("reading the message source: %w", err)
	}
	p := Parsed{Header: m.Header}
	err = p.walk(textproto.MIMEHeader(m.Header), m.Body)
	return p, err
}

func (p *Parsed) walk(h textproto.MIMEHeader, body io.Reader) error {
	mt, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		mt, params = "text/plain", map[string]string{}
	}
	if strings.HasPrefix(mt, "multipart/") {
		mr := multipart.NewReader(body, params["boundary"])
		for {
			part, err := mr.NextRawPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return fmt.Errorf("reading the message source: %w", err)
			}
			if err := p.walk(part.Header, part); err != nil {
				return err
			}
		}
	}
	r := body
	switch strings.ToLower(h.Get("Content-Transfer-Encoding")) {
	case "base64":
		r = base64.NewDecoder(base64.StdEncoding, &newlineDropper{r: body})
	case "quoted-printable":
		r = quotedprintable.NewReader(body)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("decoding a message part: %w", err)
	}
	disp, dparams, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	name := DecodeHeader(cmp.Or(dparams["filename"], params["name"]))
	switch {
	case disp == "inline" && h.Get("Content-Id") != "":
		p.Inline = append(p.Inline, FilePart{FileName: name, MIMEType: mt, Data: data})
	case disp == "attachment" || name != "":
		p.Attachments = append(p.Attachments, FilePart{FileName: name, MIMEType: mt, Data: data})
	case mt == "text/plain" && p.Text == "":
		p.Text = DecodeCharset(data, params["charset"])
	case mt == "text/html" && p.HTML == "":
		p.HTML = DecodeCharset(data, params["charset"])
	}
	return nil
}

// newlineDropper strips CR and LF, which base64.NewDecoder does not skip
// when lines are folded unusually.
type newlineDropper struct{ r io.Reader }

func (n *newlineDropper) Read(b []byte) (int, error) {
	c, err := n.r.Read(b)
	out := b[:0]
	for _, x := range b[:c] {
		if x != '\r' && x != '\n' && x != ' ' && x != '\t' {
			out = append(out, x)
		}
	}
	return len(out), err
}

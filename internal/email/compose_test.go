package email

import (
	"strings"
	"testing"
	"time"
)

func TestRFC822RoundTrip(t *testing.T) {
	o := Outgoing{
		To: []Address{{Name: "Demo, Änn", Email: "ann@acme.example"}}, Cc: []Address{{Email: "bob@beta.example"}},
		Subject: "Pakkumine – õhtul", Text: "Tere!\nRida " + strings.Repeat("pikk ", 30) + "\n",
		InReplyTo: "<m1@mail>", References: "<m0@mail> <m1@mail>",
		Attachments: []FilePart{{FileName: "arve õ.pdf", MIMEType: "application/pdf", Data: []byte(strings.Repeat("%PDF", 100))}},
	}
	raw := o.RFC822(time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC))
	for _, line := range strings.Split(string(raw), "\r\n") {
		if len(line) > 998 {
			t.Fatalf("line too long: %d", len(line))
		}
	}
	p, err := ParseRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	to := ParseAddresses(p.Header.Get("To"))
	if len(to) != 1 || to[0].Name != "Demo, Änn" || DecodeHeader(p.Header.Get("Subject")) != o.Subject || p.Header.Get("In-Reply-To") != "<m1@mail>" {
		t.Errorf("headers = %v", p.Header)
	}
	if p.Text != strings.ReplaceAll(o.Text, "\n", "\r\n") {
		t.Errorf("text = %q", p.Text)
	}
	if len(p.Attachments) != 1 || p.Attachments[0].FileName != "arve õ.pdf" || string(p.Attachments[0].Data) != string(o.Attachments[0].Data) {
		t.Errorf("attachments = %+v", p.Attachments)
	}
}

func TestReplyHeaders(t *testing.T) {
	orig := Message{
		From: Address{Name: "Ann", Email: "ann@acme.example"}, To: []Address{{Email: "me@x.example"}, {Email: "bob@beta.example"}},
		Cc: []Address{{Email: "ann@acme.example"}, {Email: "cy@x.example"}}, Subject: "RE: Plan", MessageIDHeader: "<m2@mail>", References: "<m1@mail>",
	}
	to, cc, subj, irt, refs := ReplyHeaders(orig, []string{"alias@x.example", "ME@x.example"}, true)
	if len(to) != 1 || to[0].Email != "ann@acme.example" || len(cc) != 2 || cc[0].Email != "bob@beta.example" || cc[1].Email != "cy@x.example" ||
		subj != "RE: Plan" || irt != "<m2@mail>" || refs != "<m1@mail> <m2@mail>" {
		t.Errorf("reply all = %v %v %q %q %q", to, cc, subj, irt, refs)
	}
	// Replying to one's own message goes to its recipients again.
	orig.From = Address{Email: "me@x.example"}
	to, cc, _, _, _ = ReplyHeaders(orig, []string{"me@x.example"}, false)
	if len(to) != 1 || to[0].Email != "bob@beta.example" || len(cc) != 0 {
		t.Errorf("own reply = %v %v", to, cc)
	}
	if got, html := (Body{Text: "Ok", Reply: &Message{From: Address{Email: "a@b.example"}, Body: "one\n> older"}}).Render(); !strings.HasSuffix(got, "wrote:\n> one\n>> older\n") || html != "" {
		t.Errorf("quote = %q (html %q)", got, html)
	}
}

func TestBodySignature(t *testing.T) {
	sig := `<div>Casey <b>Example</b><br><a href="https://studio.example">Studio</a></div>`
	orig := &Message{From: Address{Name: "Ann", Email: "ann@acme.example"}, Body: "Question?"}
	text, html := Body{Text: "Answer <ok>", SignatureHTML: sig, Reply: orig}.Render()
	if !strings.HasPrefix(text, "Answer <ok>\n\nCasey Example\nStudio") || !strings.HasSuffix(text, "> Question?\n") {
		t.Errorf("text = %q", text)
	}
	if !strings.Contains(html, "Answer &lt;ok&gt;") || !strings.Contains(html, sig) || !strings.Contains(html, "<blockquote") || !strings.Contains(html, "Question?") {
		t.Errorf("html = %q", html)
	}
	// Editing a draft that already ends with the signature does not add it again.
	again, againHTML := Body{Text: text, SignatureHTML: sig}.Render()
	if strings.Count(again, "Casey Example") != 1 || strings.Count(againHTML, sig) != 1 || strings.Contains(againHTML, "Casey Example<br>") {
		t.Errorf("signature twice: %q %q", again, againHTML)
	}
	// The HTML version survives the round trip.
	p, err := ParseRaw(Outgoing{From: Address{Name: "Casey", Email: "casey@x.example"}, To: []Address{{Email: "a@b.example"}}, Text: text, HTML: html}.RFC822(time.Now()))
	if err != nil || p.HTML != html || p.Header.Get("From") != `"Casey" <casey@x.example>` {
		t.Errorf("parsed = %v %q %v", p.Header, p.HTML, err)
	}
}

func TestReadsReplies(t *testing.T) {
	for a, want := range map[string]bool{
		"no-reply@bank.example": false, "Notifications+x@github.com": false, "bob@example.org": true,
		"jobalerts-noreply@linkedin.com": false, "messages-noreply@linkedin.com": false, "jobalerts@example.com": false,
		"anna.team@example.org": true, "noreplyhero@example.org": true,
	} {
		if got := ReadsReplies(a); got != want {
			t.Errorf("ReadsReplies(%s) = %v", a, got)
		}
	}
}

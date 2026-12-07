package email

import (
	"strings"
	"testing"
)

func TestHTMLToText(t *testing.T) {
	in := `<html><head><title>T</title><style>p{color:red}</style></head><body>
<div style="display:none">preheader junk</div>
<h1>Invoice&nbsp;ready</h1>
<p>Hello <b>Ann</b>,<br>your   invoice
is ready.</p>
<ul><li>One</li><li>Two</li></ul>
<table><tr><td>Total</td><td>42 €</td></tr></table>
<p><a href="https://example.com/pay">Pay now</a> or <a href="https://example.com/x">https://example.com/x</a></p>
<p><a href="mailto:help@example.com">Contact us</a></p>
<img src="x.png" alt="Logo"><script>alert(1)</script>
</body></html>`
	got := HTMLToText(in)
	for _, want := range []string{
		"Invoice ready", "Hello Ann,\nyour invoice is ready.", "- One\n- Two", "Total | 42 €",
		"Pay now (https://example.com/pay) or https://example.com/x", "Contact us (help@example.com)", "[Logo]",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, bad := range []string{"preheader", "color:red", "alert", "\n\n\n"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %q in:\n%s", bad, got)
		}
	}
}

func TestTrimQuoted(t *testing.T) {
	cases := []struct {
		name, in, want string
		trimmed        bool
	}{
		{"gmail", "Sounds good.\n\nOn Mon, 20 Oct 2026 at 10:00, Ann <ann@example.com> wrote:\n> Lunch?\n", "Sounds good.", true},
		{"wrapped attribution", "Yes\n\nOn Mon, 20 Oct 2026 at 10:00, Ann Long Name <ann@example.com>\nwrote:\n> Lunch?", "Yes", true},
		{"estonian", "Sobib.\n\nKuupäeval E, 20. okt 2026 kell 10:00 kirjutas Ann <ann@example.com>:\n> Lõuna?", "Sobib.", true},
		{"outlook", "Done.\n\nFrom: Ann <ann@example.com>\nSent: Monday, 20 October 2026 10:00\nTo: Me\nSubject: X\n\nOld", "Done.", true},
		{"original message", "Ok\n-----Original Message-----\nold", "Ok", true},
		{"trailing quote", "Agreed\n\n> earlier\n> text", "Agreed", true},
		{"interleaved kept", "> q1\nanswer 1\n> q2\nanswer 2", "> q1\nanswer 1\n> q2\nanswer 2", false},
		{"no quote", "Here is what Ann wrote:\nhello", "Here is what Ann wrote:\nhello", false},
		{"only quote stays", "On Mon, 20 Oct 2026 Ann <a@b.c> wrote:\n> hi", "On Mon, 20 Oct 2026 Ann <a@b.c> wrote:\n> hi", false},
	}
	for _, c := range cases {
		got, trimmed := TrimQuoted(c.in)
		if got != c.want || trimmed != c.trimmed {
			t.Errorf("%s: got %q (%t), want %q (%t)", c.name, got, trimmed, c.want, c.trimmed)
		}
	}
}

func TestDecoding(t *testing.T) {
	if got := DecodeCharset([]byte{'K', 0xf5, 'r', 'v', 'e'}, "ISO-8859-15"); got != "Kõrve" {
		t.Errorf("latin-9 = %q", got)
	}
	if got := DecodeCharset([]byte("ettevõttelt"), "iso-8859-1"); got != "ettevõttelt" {
		t.Errorf("UTF-8 labelled latin-1 = %q", got)
	}
	if got := CleanSnippet("Hello \u200c \u034f\u200c  world"); got != "Hello world" {
		t.Errorf("snippet = %q", got)
	}
	if got := DecodeCharset([]byte("plain"), ""); got != "plain" {
		t.Errorf("default = %q", got)
	}
	if got := DecodeCharset([]byte{0xff, 'a'}, "utf-8"); got != "�a" {
		t.Errorf("invalid utf-8 = %q", got)
	}
	if got := DecodeHeader("=?utf-8?q?Tere_p=C3=A4ev?= =?iso-8859-1?q?=E4?="); got != "Tere päevä" {
		t.Errorf("header = %q", got)
	}
	if got, cut := Truncate(strings.Repeat("word ", 10), 22); got != "word word word word…" || !cut {
		t.Errorf("truncate = %q %t", got, cut)
	}
	if got, cut := Truncate("short", 12); got != "short" || cut {
		t.Errorf("no truncate = %q %t", got, cut)
	}
}

func TestParseID(t *testing.T) {
	p, err := ParseID("gmail:work/t1/m1")
	if err != nil || p.Network != "gmail" || p.Alias != "work" || p.Thread != "t1" || p.Message != "m1" || p.ThreadID() != "gmail:work/t1" {
		t.Errorf("message id = %+v %v", p, err)
	}
	for _, bad := range []string{"work/t1", "gmail:", "gmail:work//m", "gmail:a/b/c/d"} {
		if _, err := ParseID(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	if !ValidAlias("work-2") || ValidAlias("Work") || ValidAlias("a/b") || ValidAlias("") {
		t.Error("ValidAlias")
	}
}

func TestParseAddresses(t *testing.T) {
	// Malformed address lists still yield addresses.
	as := ParseAddresses(`Ann A. <ann@x.example>, bob@y.example, "Broken <c@z.example>`)
	if len(as) < 2 || as[0].Email != "ann@x.example" || as[1].Email != "bob@y.example" {
		t.Errorf("addresses = %+v", as)
	}
}

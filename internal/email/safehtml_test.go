package email

import (
	"strings"
	"testing"
)

func TestSafeHTML(t *testing.T) {
	in := `<!doctype html><html><head><title>T</title><meta http-equiv="refresh" content="0;url=https://evil.example">
<style>.card{color:red}</style><link rel="stylesheet" href="https://x.example/a.css"><script>alert(1)</script></head>
<body bgcolor="#f3f2ef" style="margin:0" onload="alert(2)">
<!-- tracking comment -->
<table width="600" cellpadding="0" onclick="x()"><tr><td class="card" style="background:url(https://t.example/p.gif)">
<a href="https://www.linkedin.com/comm/jobs/view/1" onmouseover="x()" target="_top">Vice President</a>
<a href="javascript:alert(3)">bad</a> <a href="data:text/html,hi">bad2</a>
<img src="https://media.licdn.com/logo.png" srcset="https://x.example/2x.png 2x" onerror="x()" width="48" alt="logo">
<img src="cid:logo@x"><img src="data:image/png;base64,AAAA"><img src="data:image/svg+xml,<svg/>">
<form action="https://evil.example"><input name="q"><button>Go</button><b>kept text</b></form>
<iframe src="https://evil.example"></iframe><svg><script>alert(4)</script></svg><o:p>office</o:p>
<style>.late{}</style>
</td></tr></table></body></html>`
	out := SafeHTML(in)
	for _, bad := range []string{"<script", "alert", "onload", "onclick", "onmouseover", "onerror", "javascript:", "data:text",
		"svg", "<iframe", "<form", "<input", "<button", "<meta", "<link", "<title", "refresh", "srcset", "_top", "<!--", "<o:p"} {
		if strings.Contains(out, bad) {
			t.Errorf("output keeps %q:\n%s", bad, out)
		}
	}
	for _, good := range []string{"<style>.card{color:red}</style>", "<style>.late{}</style>", `<div style="background-color:#f3f2ef;margin:0">`,
		`<table width="600" cellpadding="0">`, `style="background:url(https://t.example/p.gif)"`,
		`<a href="https://www.linkedin.com/comm/jobs/view/1" target="_blank" rel="noopener noreferrer">Vice President</a>`,
		`<img src="https://media.licdn.com/logo.png" width="48" alt="logo"/>`, `<img src="cid:logo@x"/>`, `<img src="data:image/png;base64,AAAA"/>`,
		"<b>kept text</b>", "office"} {
		if !strings.Contains(out, good) {
			t.Errorf("output lacks %q:\n%s", good, out)
		}
	}
}

func TestSafeHTMLStyleCannotClose(t *testing.T) {
	out := SafeHTML(`<style>a{}</style ><img src=x onerror=alert(1)></style>`)
	if strings.Contains(out, "onerror") || strings.Count(out, "</style>") != 1 {
		t.Errorf("style escaped its element: %s", out)
	}
}

func TestSafeHTMLFragment(t *testing.T) {
	if got := SafeHTML("Hello <b>there</b>"); got != "<div>Hello <b>there</b></div>" {
		t.Errorf("got %q", got)
	}
}

// A body that shows nothing cleans to nothing, styles and all, so the
// reader falls back to the text body instead of drawing an empty page.
func TestSafeHTMLEmpty(t *testing.T) {
	for _, in := range []string{"", "<html><head><style>p{}</style></head><body> \n&nbsp;<div><br></div><p></p><script>x()</script></body></html>", "<!-- only -->"} {
		if got := SafeHTML(in); got != "" {
			t.Errorf("SafeHTML(%q) = %q, want empty", in, got)
		}
	}
	for _, in := range []string{`<img src="cid:a">`, `<table><tr><td background="https://x.example/b.png"></td></tr></table>`, "<hr>", "<p>&nbsp;Hi</p>"} {
		if SafeHTML(in) == "" {
			t.Errorf("SafeHTML(%q) dropped visible content", in)
		}
	}
}

func TestInlineImages(t *testing.T) {
	got := inlineImages(`<img src="cid:b"><img src="cid:a">`, map[string]int{"a": 3, "b": 1, "unused": 0})
	if len(got) != 2 || got[0] != (InlineImage{"b", 1}) || got[1] != (InlineImage{"a", 3}) {
		t.Errorf("got %v", got)
	}
}

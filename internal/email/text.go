package email

import (
	"bytes"
	"io"
	"mime"
	netmail "net/mail"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

// DecodeCharset converts b from the named charset (a MIME charset label such
// as iso-8859-1 or windows-1252) to UTF-8. Text that already is valid UTF-8
// is kept as is whatever the label says: Gmail's API returns bodies
// converted to UTF-8, and mislabelled mail is common, while real 8-bit
// legacy text is almost never valid UTF-8. Unknown labels pass through,
// with invalid sequences replaced.
func DecodeCharset(b []byte, label string) string {
	if utf8.Valid(b) {
		return string(b)
	}
	label = strings.ToLower(strings.TrimSpace(label))
	if label != "" && label != "utf-8" && label != "utf8" && label != "us-ascii" {
		if r, err := charset.NewReaderLabel(label, bytes.NewReader(b)); err == nil {
			if out, err := io.ReadAll(r); err == nil {
				return string(out)
			}
		}
	}
	return strings.ToValidUTF8(string(b), "�")
}

var wordDecoder = &mime.WordDecoder{CharsetReader: charset.NewReaderLabel}

// DecodeHeader decodes RFC 2047 encoded-words (=?utf-8?q?…?=) in a header
// value. Values without encoded-words, or that fail to decode, are returned
// unchanged.
func DecodeHeader(v string) string {
	if !strings.Contains(v, "=?") {
		return v
	}
	if d, err := wordDecoder.DecodeHeader(v); err == nil {
		return d
	}
	return v
}

var addressParser = &netmail.AddressParser{WordDecoder: wordDecoder}

// ParseAddresses parses an address list header, falling back to a
// best-effort split for headers net/mail rejects (unquoted commas or dots in
// names, missing angle brackets, …).
func ParseAddresses(v string) []Address {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	if list, err := addressParser.ParseList(v); err == nil {
		out := make([]Address, 0, len(list))
		for _, a := range list {
			out = append(out, Address{Name: a.Name, Email: strings.ToLower(a.Address)})
		}
		return out
	}
	var out []Address
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if a, err := addressParser.Parse(part); err == nil {
			out = append(out, Address{Name: a.Name, Email: strings.ToLower(a.Address)})
			continue
		}
		name, addr := part, part
		if i, j := strings.LastIndex(part, "<"), strings.LastIndex(part, ">"); i >= 0 && j > i {
			name, addr = strings.Trim(strings.TrimSpace(part[:i]), `"`), part[i+1:j]
		}
		if !strings.Contains(addr, "@") {
			continue
		}
		if name == addr {
			name = ""
		}
		out = append(out, Address{Name: DecodeHeader(name), Email: strings.ToLower(strings.TrimSpace(addr))})
	}
	return out
}

// blockTags start a new line in HTMLToText.
var blockTags = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true, "div": true, "dl": true, "dt": true, "dd": true,
	"fieldset": true, "figure": true, "footer": true, "form": true, "h1": true, "h2": true, "h3": true, "h4": true,
	"h5": true, "h6": true, "header": true, "hr": true, "li": true, "main": true, "nav": true, "ol": true, "p": true,
	"pre": true, "section": true, "table": true, "tr": true, "ul": true, "center": true,
}

// paragraphTags are separated from what follows by a blank line.
var paragraphTags = map[string]bool{
	"p": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "table": true, "ul": true, "ol": true,
	"blockquote": true, "dl": true,
}

// skipTags have no readable content.
var skipTags = map[string]bool{"head": true, "script": true, "style": true, "title": true, "noscript": true, "template": true, "svg": true}

// HTMLToText renders an HTML email body as readable plain text: block
// elements become lines, <br> a line break, list items "- ", table cells
// are separated by " | ", links keep their text (plus the URL when the text
// does not show it), and scripts, styles and hidden preheaders are dropped.
func HTMLToText(s string) string {
	z := html.NewTokenizer(strings.NewReader(s))
	var b strings.Builder
	skip := 0   // depth inside skipTags
	pre := 0    // depth inside <pre>
	hidden := 0 // depth inside display:none elements
	var hiddenTag []string
	var href string
	var linkText strings.Builder
	inLink := false
	cellInRow := 0

	write := func(t string) {
		if inLink {
			linkText.WriteString(t)
		}
		b.WriteString(t)
	}
	newline := func() { b.WriteString("\n") }
	// ensure ends the output with at least n line breaks (ignoring trailing
	// spaces), so nested blocks do not pile up blank lines.
	ensure := func(n int) {
		cur := strings.TrimRight(b.String(), " ")
		have := len(cur) - len(strings.TrimRight(cur, "\n"))
		if len(cur) == 0 {
			return
		}
		for ; have < n; have++ {
			b.WriteString("\n")
		}
	}

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return tidyText(b.String())
		case html.TextToken:
			if skip > 0 || hidden > 0 {
				continue
			}
			t := string(z.Text())
			if pre == 0 {
				t = collapseSpace(t)
			}
			write(t)
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			tag := string(name)
			attrs := map[string]string{}
			for hasAttr {
				var k, v []byte
				k, v, hasAttr = z.TagAttr()
				attrs[string(k)] = string(v)
			}
			if skipTags[tag] {
				if tt == html.StartTagToken {
					skip++
				}
				continue
			}
			if tt == html.StartTagToken && isHidden(attrs["style"]) && tag != "br" {
				hidden++
				hiddenTag = append(hiddenTag, tag)
				continue
			}
			if skip > 0 || hidden > 0 {
				continue
			}
			switch tag {
			case "br":
				newline()
			case "img":
				if alt := strings.TrimSpace(attrs["alt"]); alt != "" && len(alt) < 80 {
					write("[" + alt + "]")
				}
			case "a":
				href, inLink = attrs["href"], true
				linkText.Reset()
			case "li":
				ensure(1)
				b.WriteString("- ")
			case "tr":
				ensure(1)
				cellInRow = 0
			case "td", "th":
				if cellInRow > 0 {
					b.WriteString(" | ")
				}
				cellInRow++
			case "pre":
				pre++
				ensure(2)
			case "hr":
				ensure(1)
				b.WriteString("---")
				newline()
			default:
				if paragraphTags[tag] {
					ensure(2)
				} else if blockTags[tag] {
					ensure(1)
				}
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			if skipTags[tag] {
				if skip > 0 {
					skip--
				}
				continue
			}
			if hidden > 0 {
				if hiddenTag[len(hiddenTag)-1] == tag {
					hidden--
					hiddenTag = hiddenTag[:len(hiddenTag)-1]
				}
				continue
			}
			if skip > 0 {
				continue
			}
			switch tag {
			case "a":
				if inLink {
					text := strings.TrimSpace(linkText.String())
					if u := linkURL(href); u != "" && !strings.Contains(text, u) && text != "" {
						b.WriteString(" (" + u + ")")
					} else if text == "" && u != "" {
						b.WriteString(u)
					}
				}
				inLink = false
			case "pre":
				if pre > 0 {
					pre--
				}
				ensure(2)
			default:
				if paragraphTags[tag] {
					ensure(2)
				} else if blockTags[tag] {
					ensure(1)
				}
			}
		}
	}
}

// linkURL returns href if it is worth showing: http(s) and mailto links that
// are not huge tracking URLs.
func linkURL(href string) string {
	href = strings.TrimSpace(href)
	switch {
	case strings.HasPrefix(href, "mailto:"):
		return strings.TrimPrefix(href, "mailto:")
	case strings.HasPrefix(href, "http://"), strings.HasPrefix(href, "https://"):
		if len(href) > 200 {
			return ""
		}
		return href
	}
	return ""
}

func isHidden(style string) bool {
	s := strings.ReplaceAll(strings.ToLower(style), " ", "")
	return strings.Contains(s, "display:none") || strings.Contains(s, "visibility:hidden") || strings.Contains(s, "mso-hide:all")
}

var spaceRE = regexp.MustCompile(`[ \t\r\n\f\v\x{00a0}\x{200b}\x{200c}\x{200d}\x{feff}\x{034f}]+`)

func collapseSpace(s string) string { return spaceRE.ReplaceAllString(s, " ") }

var blankLinesRE = regexp.MustCompile(`\n{3,}`)

// tidyText trims every line and limits runs of blank lines to one.
func tidyText(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		l = strings.TrimRight(l, " \t ")
		if strings.TrimSpace(l) == "" || strings.Trim(l, " |") == "" {
			l = ""
		}
		lines[i] = strings.TrimLeft(l, " ")
	}
	return strings.TrimSpace(blankLinesRE.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// invisible removes zero-width and soft-hyphen characters that newsletters
// pad their preheaders with.
var invisible = strings.NewReplacer("\u200b", "", "\u200c", "", "\u200d", "", "\u2060", "", "\ufeff", "", "\u034f", "", "\u00ad", "")

// CleanSnippet tidies a provider's preview text: invisible padding removed
// and whitespace collapsed.
func CleanSnippet(s string) string { return strings.TrimSpace(collapseSpace(invisible.Replace(s))) }

// NormalizeText tidies a text/plain body: CRLF to LF, trailing spaces
// removed, at most one blank line in a row.
func NormalizeText(s string) string {
	s = invisible.Replace(strings.ReplaceAll(s, "\r\n", "\n"))
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t\r ")
	}
	return strings.TrimSpace(blankLinesRE.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// Attribution lines that introduce quoted history, in the languages Middlebird's
// users write in most. Matched against one line (or two joined lines, since
// mail clients wrap long attributions).
var quoteHeaderREs = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^(On|Am|Le|El|Il|Op|Den|På) .{4,200}(wrote|schrieb|a écrit|escribió|ha scritto|schreef|skrev|kirjutas)\s*:\s*$`),
	// Other word orders (Estonian "Kuupäeval … kirjutas …:"), only with a
	// date or address in the line so that "Here is what Ann wrote:" survives.
	regexp.MustCompile(`(?i)^.{2,200}[\d@].{0,200}\b(kirjutas|wrote|schrieb|skrev|написал\(а\)|написал|написала)\b.{0,120}:\s*$`),
	regexp.MustCompile(`(?i)^-{2,}\s*(Original Message|Ursprüngliche Nachricht|Message d'origine|Algne kiri|Forwarded message|Edasisaadetud kiri)\s*-{2,}\s*$`),
	regexp.MustCompile(`(?i)^_{10,}\s*$`),
}

var outlookHeaderRE = regexp.MustCompile(`(?i)^\*?(From|Von|De|Saatja|Kellelt)\s*:\*?\s+\S`)
var outlookNextRE = regexp.MustCompile(`(?i)^\*?(Sent|Date|Gesendet|Envoyé|Saadetud|To|Kellele|Subject|Teema)\s*:`)

// TrimQuoted removes quoted history from a plain-text reply: everything from
// the first attribution line ("On … wrote:", "-----Original Message-----",
// an Outlook "From:/Sent:" header block) on, and trailing blocks of lines
// starting with ">". It reports whether anything was removed. A body that
// would become empty is returned unchanged.
func TrimQuoted(body string) (string, bool) {
	lines := strings.Split(body, "\n")
	cut := -1
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		if matchesQuoteHeader(t) || (i+1 < len(lines) && matchesQuoteHeader(t+" "+strings.TrimSpace(lines[i+1]))) {
			cut = i
			break
		}
		if outlookHeaderRE.MatchString(t) && i+1 < len(lines) && outlookNextRE.MatchString(strings.TrimSpace(lines[i+1])) {
			cut = i
			break
		}
		if strings.HasPrefix(t, ">") && quotedFromHere(lines[i:]) {
			cut = i
			break
		}
	}
	if cut < 0 {
		return body, false
	}
	out := strings.TrimSpace(strings.Join(lines[:cut], "\n"))
	if out == "" {
		return body, false
	}
	return out, true
}

func matchesQuoteHeader(s string) bool {
	for _, re := range quoteHeaderREs {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// quotedFromHere reports whether the remaining lines are only quoted lines
// and blanks, i.e. a trailing quote block (interleaved replies are kept).
func quotedFromHere(lines []string) bool {
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t != "" && !strings.HasPrefix(t, ">") {
			return false
		}
	}
	return true
}

// Truncate shortens s to at most n runes, cutting at a line or word boundary
// when one is close, and reports whether it did.
func Truncate(s string, n int) (string, bool) {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s, false
	}
	r := []rune(s)[:n]
	cut := string(r)
	if i := strings.LastIndexAny(cut, "\n "); i > len(cut)*4/5 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " \n") + "…", true
}

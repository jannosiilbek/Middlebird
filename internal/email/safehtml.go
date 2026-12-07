package email

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// SafeHTML cleans an email's HTML body for display. It keeps what makes an
// email look like itself (layout tables, inline and <style> CSS, images,
// links) and drops what can act: scripts, frames, forms, plugins, meta
// refreshes, event handlers and any URL that is not http(s), mailto, tel,
// cid or an inline image. Links open in a new tab without a referrer.
//
// The result is a fragment: the <style> elements, then the body's content in
// a <div> that carries the body's own style. It is meant for a sandboxed
// frame with its own content security policy (no scripts, no remote loads
// unless the user allows images); cleaning is the second line of defence,
// not the only one. Remote image URLs are kept, so that policy decides
// whether they load.
//
// An HTML body that shows nothing (no text, no image, as in a bill sent
// only as attachments) cleans to "", so callers fall back to the text body.
func SafeHTML(s string) string {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		return ""
	}
	var styles []*html.Node
	var body *html.Node
	var find func(*html.Node)
	find = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			switch {
			case c.Type == html.ElementNode && c.DataAtom == atom.Style:
				styles = append(styles, c)
			case c.Type == html.ElementNode && c.DataAtom == atom.Body && body == nil:
				body = c
				find(c)
			default:
				find(c)
			}
		}
	}
	find(doc)
	var b strings.Builder
	for _, st := range styles {
		if css := textOf(st); strings.TrimSpace(css) != "" {
			// Inside <style> nothing is escaped; </style> is the only way out.
			b.WriteString("<style>" + strings.ReplaceAll(css, "</", `<\/`) + "</style>")
		}
	}
	if body == nil {
		return ""
	}
	wrap := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	if style := bodyStyle(body); style != "" {
		wrap.Attr = []html.Attribute{{Key: "style", Val: style}}
	}
	for c := body.FirstChild; c != nil; {
		next := c.NextSibling
		body.RemoveChild(c)
		wrap.AppendChild(c)
		c = next
	}
	clean(wrap)
	if !visible(wrap) {
		return ""
	}
	_ = html.Render(&b, wrap)
	return b.String()
}

// dropped elements go with everything inside them.
var dropped = map[atom.Atom]bool{
	atom.Script: true, atom.Noscript: true, atom.Template: true, atom.Style: true, atom.Title: true,
	atom.Head: true, atom.Meta: true, atom.Link: true, atom.Base: true,
	atom.Iframe: true, atom.Frame: true, atom.Frameset: true, atom.Object: true, atom.Embed: true, atom.Applet: true,
	atom.Svg: true, atom.Math: true, atom.Canvas: true, atom.Audio: true, atom.Video: true, atom.Source: true, atom.Track: true,
	atom.Input: true, atom.Button: true, atom.Select: true, atom.Textarea: true, atom.Option: true, atom.Optgroup: true,
	atom.Datalist: true, atom.Output: true, atom.Dialog: true,
}

// kept elements stay with their allowed attributes. Any other element
// (form, o:p, custom tags) is replaced by its content.
var kept = map[atom.Atom]bool{
	atom.A: true, atom.Abbr: true, atom.Address: true, atom.Article: true, atom.Aside: true, atom.B: true, atom.Bdi: true,
	atom.Bdo: true, atom.Big: true, atom.Blockquote: true, atom.Br: true, atom.Caption: true, atom.Center: true, atom.Cite: true,
	atom.Code: true, atom.Col: true, atom.Colgroup: true, atom.Dd: true, atom.Del: true, atom.Details: true, atom.Dfn: true,
	atom.Div: true, atom.Dl: true, atom.Dt: true, atom.Em: true, atom.Figcaption: true, atom.Figure: true, atom.Font: true,
	atom.Footer: true, atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true,
	atom.Header: true, atom.Hr: true, atom.I: true, atom.Img: true, atom.Ins: true, atom.Kbd: true, atom.Li: true,
	atom.Main: true, atom.Mark: true, atom.Nav: true, atom.Ol: true, atom.P: true, atom.Pre: true, atom.Q: true,
	atom.Rp: true, atom.Rt: true, atom.Ruby: true, atom.S: true, atom.Samp: true, atom.Section: true, atom.Small: true,
	atom.Span: true, atom.Strike: true, atom.Strong: true, atom.Sub: true, atom.Summary: true, atom.Sup: true,
	atom.Table: true, atom.Tbody: true, atom.Td: true, atom.Tfoot: true, atom.Th: true, atom.Thead: true, atom.Time: true,
	atom.Tr: true, atom.Tt: true, atom.U: true, atom.Ul: true, atom.Var: true, atom.Wbr: true,
}

// attrs are the presentational attributes kept on any kept element.
// URLs are only in href (links), src (images) and background, which
// cleanAttrs checks.
var attrs = map[string]bool{
	"style": true, "class": true, "id": true, "dir": true, "lang": true, "title": true, "alt": true,
	"align": true, "valign": true, "width": true, "height": true, "bgcolor": true, "color": true, "border": true,
	"cellpadding": true, "cellspacing": true, "colspan": true, "rowspan": true, "span": true, "nowrap": true,
	"face": true, "size": true, "start": true, "type": true, "reversed": true, "datetime": true, "open": true,
}

// clean removes from n's subtree everything SafeHTML does not keep.
func clean(n *html.Node) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		switch c.Type {
		case html.TextNode:
		case html.ElementNode:
			switch {
			case dropped[c.DataAtom]:
				n.RemoveChild(c)
			case kept[c.DataAtom]:
				c.Attr = cleanAttrs(c.DataAtom, c.Attr)
				clean(c)
			default:
				// Unwrap: its children take its place and are cleaned in turn.
				first := c.FirstChild
				for gc := c.FirstChild; gc != nil; {
					gnext := gc.NextSibling
					c.RemoveChild(gc)
					n.InsertBefore(gc, c)
					gc = gnext
				}
				n.RemoveChild(c)
				if first != nil {
					next = first
				}
			}
		default: // comments, doctypes
			n.RemoveChild(c)
		}
		c = next
	}
}

func cleanAttrs(tag atom.Atom, in []html.Attribute) []html.Attribute {
	out := in[:0]
	for _, a := range in {
		if a.Namespace != "" {
			continue
		}
		k := strings.ToLower(a.Key)
		switch {
		case k == "href" && tag == atom.A:
			if !safeLink(a.Val) {
				continue
			}
		case k == "src" && tag == atom.Img, k == "background":
			if !safeImage(a.Val) {
				continue
			}
		case !attrs[k]:
			continue
		}
		out = append(out, html.Attribute{Key: k, Val: a.Val})
	}
	if tag == atom.A {
		out = append(out, html.Attribute{Key: "target", Val: "_blank"}, html.Attribute{Key: "rel", Val: "noopener noreferrer"})
	}
	return out
}

// bodyStyle carries <body>'s look over to the wrapper: its style and the
// old bgcolor and text attributes.
func bodyStyle(body *html.Node) string {
	var parts []string
	for _, a := range body.Attr {
		v := strings.TrimSpace(a.Val)
		switch {
		case v == "" || strings.ContainsAny(v, `;"<>`) && a.Key != "style":
		case a.Key == "bgcolor":
			parts = append(parts, "background-color:"+v)
		case a.Key == "text":
			parts = append(parts, "color:"+v)
		case a.Key == "style":
			parts = append(parts, strings.Trim(v, "; "))
		}
	}
	return strings.Join(parts, ";")
}

var (
	linkScheme  = regexp.MustCompile(`^(?i)(https?:|mailto:|tel:)`)
	imageScheme = regexp.MustCompile(`^(?i)(https?:|cid:|data:image/(png|gif|jpe?g|webp);)`)
)

func safeLink(u string) bool  { return linkScheme.MatchString(strings.TrimSpace(u)) }
func safeImage(u string) bool { return imageScheme.MatchString(strings.TrimSpace(u)) }

// visible reports whether n's cleaned subtree shows anything: text other
// than whitespace, an image, a rule, or a background image.
func visible(n *html.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		switch {
		case c.Type == html.TextNode && strings.TrimSpace(strings.ReplaceAll(c.Data, "\u00a0", " ")) != "":
			return true
		case c.Type != html.ElementNode:
		case c.DataAtom == atom.Img || c.DataAtom == atom.Hr || hasBackground(c) || visible(c):
			return true
		}
	}
	return false
}

func hasBackground(n *html.Node) bool {
	for _, a := range n.Attr {
		if a.Key == "background" || a.Key == "style" && strings.Contains(strings.ToLower(a.Val), "url(") {
			return true
		}
	}
	return false
}

func textOf(n *html.Node) string {
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.TextNode {
			b.WriteString(c.Data)
		}
	}
	return b.String()
}

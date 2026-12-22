// Package htmltext turns an HTML email into the plain text a person reading
// it would see.
//
// The HTML is parsed by golang.org/x/net/html, the way a browser does, and
// the text is taken from the resulting tree. Hidden elements are left out:
// text hidden from the reader is how an email talks to an AI agent reading it
// behind the reader's back. Only inline styles are looked at; stylesheets
// (<style> blocks) are dropped unread.
package htmltext

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Text returns the visible text of an HTML document or fragment.
func Text(src string) string {
	doc, err := html.Parse(strings.NewReader(src))
	if err != nil { // only for pathological input, such as nesting thousands deep
		return ""
	}
	var w writer
	w.walk(doc)
	return w.finish()
}

// writer lays text out the way a browser does. Block edges ask for line
// breaks (pending) that merge with each other and are only written once more
// text follows; <br> is a line break of its own.
type writer struct {
	b       strings.Builder
	pending int // line breaks owed to block edges
	nl      int // line breaks at the end of b
}

const (
	line = 1 // a block on its own line
	para = 2 // a block with a blank line around it
)

var (
	skipped = map[atom.Atom]bool{atom.Head: true, atom.Title: true, atom.Script: true, atom.Style: true,
		atom.Noscript: true, atom.Template: true, atom.Iframe: true, atom.Object: true}
	blocks = map[atom.Atom]int{atom.Div: line, atom.Tr: line, atom.Table: line, atom.Section: line, atom.Article: line,
		atom.Header: line, atom.Footer: line, atom.Center: line, atom.Pre: line, atom.Li: line,
		atom.P: para, atom.H1: para, atom.H2: para, atom.H3: para, atom.H4: para, atom.H5: para, atom.H6: para,
		atom.Blockquote: para, atom.Ul: para, atom.Ol: para, atom.Hr: para}
)

func (w *writer) need(n int) { w.pending = max(w.pending, n) }

func (w *writer) newlines(n int) {
	if w.b.Len() > 0 {
		w.b.WriteString(strings.Repeat("\n", n))
		w.nl += n
	}
}

// text writes words, after the line breaks they are owed. White space alone
// is one space, which owes nothing.
func (w *writer) text(s string) {
	if strings.TrimSpace(s) == "" {
		if s != "" {
			w.b.WriteString(" ")
		}
		return
	}
	if w.pending > w.nl {
		w.newlines(w.pending - w.nl)
	}
	w.pending = 0
	w.b.WriteString(s)
	w.nl = 0
}

func (w *writer) walk(n *html.Node) {
	switch n.Type {
	case html.TextNode:
		w.text(sourceBreaks.Replace(n.Data)) // so that every "\n" written is one of ours
		return
	case html.ElementNode:
		if skipped[n.DataAtom] {
			return
		}
		if Hidden(n) {
			w.text(" ") // keep the words around it apart
			return
		}
		switch n.DataAtom {
		case atom.Br:
			if w.pending > w.nl {
				w.newlines(w.pending - w.nl)
			}
			w.pending = 0
			w.newlines(1)
			return
		case atom.A:
			if w.link(n) {
				return
			}
		case atom.Td, atom.Th:
			defer w.text(" ")
		}
		if br := blocks[n.DataAtom]; br > 0 {
			w.need(br)
			defer w.need(br)
		}
		if n.DataAtom == atom.Li {
			w.text("• ")
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.walk(c)
	}
}

// link writes "text <url>" for a web link whose text is not the address
// itself, and reports whether it did.
func (w *writer) link(n *html.Node) bool {
	href := strings.TrimSpace(attr(n, "href"))
	if !strings.HasPrefix(href, "http://") && !strings.HasPrefix(href, "https://") {
		return false // mailto:, anchors...: the text alone
	}
	var t writer
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		t.walk(c)
	}
	text := strings.Join(strings.Fields(t.b.String()), " ")
	switch {
	case text == "": // an image, say
		w.text(" " + href + " ")
	case strings.TrimSuffix(text, "/") == strings.TrimSuffix(href, "/"):
		w.text(text)
	default:
		w.text(text + " <" + href + ">")
	}
	return true
}

var (
	sourceBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\f", " ")
	reSpaces     = regexp.MustCompile(`[ \t\x{00A0}]+`)
	reBlank      = regexp.MustCompile(`\n{3,}`)
)

// finish lays the text out as a browser would: a run of spaces is one space,
// lines do not start or end with spaces, and there is at most one blank line
// between blocks.
func (w *writer) finish() string {
	lines := strings.Split(w.b.String(), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(reSpaces.ReplaceAllString(l, " "))
	}
	return strings.TrimSpace(reBlank.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Namespace == "" && a.Key == key {
			return a.Val
		}
	}
	return ""
}

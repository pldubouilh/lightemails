package htmltext

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// Hidden reports whether an element is hidden from the reader by its hidden
// attribute or its inline style: display:none, visibility:hidden, a size or
// opacity too small to see, text the colour of its background, or pushed off
// screen. Styles from stylesheets are not looked at.
func Hidden(n *html.Node) bool {
	for _, a := range n.Attr {
		if a.Namespace != "" {
			continue
		}
		switch a.Key {
		case "hidden":
			return true
		case "style":
			if hiddenStyle(Declarations(a.Val)) {
				return true
			}
		}
	}
	return false
}

func hiddenStyle(d map[string]string) bool {
	opacity, _, hasOpacity := size(d["opacity"])
	clipped := strings.HasPrefix(d["overflow"], "hidden") || strings.HasPrefix(d["overflow"], "clip")
	positioned := d["position"] == "absolute" || d["position"] == "fixed"
	bg := d["background-color"]
	if bg == "" && !strings.ContainsAny(d["background"], " (") {
		bg = d["background"] // a plain colour
	}
	switch {
	case d["display"] == "none", d["visibility"] == "hidden", d["visibility"] == "collapse":
		return true
	case tiny(d["font-size"]), hasOpacity && opacity <= 0.1:
		return true
	case clipped && (tiny(d["height"]) || tiny(d["max-height"]) || tiny(d["width"]) || tiny(d["max-width"])):
		return true
	case offScreen(d["text-indent"]), positioned && (offScreen(d["left"]) || offScreen(d["top"])):
		return true
	case d["color"] != "" && sameColor(d["color"], bg):
		return true
	}
	return false
}

var reSize = regexp.MustCompile(`^([-+]?[0-9]*\.?[0-9]+)([a-z%]*)$`)

func size(v string) (n float64, unit string, ok bool) {
	m := reSize.FindStringSubmatch(v)
	if m == nil {
		return 0, "", false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	return n, m[2], err == nil
}

// tiny reports whether a length is too small to see.
func tiny(v string) bool {
	n, unit, ok := size(v)
	switch {
	case !ok:
		return false
	case unit == "px" || unit == "pt":
		return n <= 1
	case unit == "em" || unit == "rem" || unit == "ex" || unit == "ch":
		return n <= 0.1
	case unit == "%":
		return n <= 10
	}
	return n <= 0
}

func offScreen(v string) bool {
	n, _, ok := size(v)
	return ok && n <= -500
}

var namedColors = map[string]string{"white": "#ffffff", "black": "#000000"}

func sameColor(a, b string) bool {
	norm := func(c string) string {
		c = strings.ReplaceAll(c, " ", "")
		if v, ok := namedColors[c]; ok {
			return v
		}
		if len(c) == 4 && c[0] == '#' { // #abc
			return string([]byte{'#', c[1], c[1], c[2], c[2], c[3], c[3]})
		}
		return c
	}
	return b != "" && norm(a) == norm(b)
}

// Declarations reads an inline style ("a: b; c: d") into lowercase
// properties and values, with comments, escapes and !important resolved.
// A later declaration of a property wins, as in CSS.
func Declarations(style string) map[string]string {
	out := map[string]string{}
	for _, decl := range splitDecls(style) {
		k, v, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(unescape(k)))
		v = strings.ToLower(strings.Join(strings.Fields(unescape(v)), " "))
		v = strings.TrimSpace(strings.TrimSuffix(v, "!important"))
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// splitDecls splits on the semicolons that end declarations, not those in
// quotes or brackets, and drops comments.
func splitDecls(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s): // escaped: taken as is, resolved later
			cur.WriteByte(c)
			i++
			cur.WriteByte(s[i])
			continue
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				i = len(s)
			} else {
				i += end + 3
			}
			cur.WriteByte(' ')
			continue
		case c == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
		case c == ';' && depth == 0:
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	return append(out, cur.String())
}

// unescape resolves CSS escapes: "\6e one" and "n\one" are both "none".
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		j := i + 1
		for j < len(s) && j < i+7 && isHex(s[j]) {
			j++
		}
		if j == i+1 { // any other character stands for itself
			b.WriteByte(s[j])
			i = j
			continue
		}
		r, _ := strconv.ParseUint(s[i+1:j], 16, 32)
		if r == 0 || r > utf8.MaxRune || r >= 0xd800 && r <= 0xdfff {
			r = utf8.RuneError
		}
		b.WriteRune(rune(r))
		if j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n') { // ends the escape
			j++
		}
		i = j - 1
	}
	return b.String()
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

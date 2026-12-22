package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// cp1252 maps bytes 0x80-0x9F of windows-1252 (0 = unmapped, use latin-1).
var cp1252 = [32]rune{
	0x20AC, 0, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021, 0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0, 0x017D, 0,
	0, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014, 0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0, 0x017E, 0x0178,
}

// latin-9 differences from latin-1
var iso885915 = map[byte]rune{0xA4: 0x20AC, 0xA6: 0x0160, 0xA8: 0x0161, 0xB4: 0x017D, 0xB8: 0x017E, 0xBC: 0x0152, 0xBD: 0x0153, 0xBE: 0x0178}

// toUTF8 converts text in the given charset to valid UTF-8. Only the
// charsets that matter in practice are supported natively; anything else is
// treated as UTF-8 with invalid bytes replaced.
func toUTF8(b []byte, charset string) string {
	cs := strings.ToLower(strings.Trim(charset, `"' `))
	single := func(m func(byte) rune) string {
		var sb strings.Builder
		sb.Grow(len(b))
		for _, c := range b {
			if c < 0x80 {
				sb.WriteByte(c)
			} else {
				sb.WriteRune(m(c))
			}
		}
		return sb.String()
	}
	switch cs {
	case "iso-8859-1", "iso8859-1", "latin1", "latin-1", "l1", "iso_8859-1", "cp819":
		return single(func(c byte) rune { return rune(c) })
	case "windows-1252", "cp1252", "x-cp1252":
		return single(func(c byte) rune {
			if c < 0xA0 {
				if r := cp1252[c-0x80]; r != 0 {
					return r
				}
			}
			return rune(c)
		})
	case "iso-8859-15", "iso8859-15", "latin9", "latin-9":
		return single(func(c byte) rune {
			if r, ok := iso885915[c]; ok {
				return r
			}
			return rune(c)
		})
	}
	if utf8.Valid(b) {
		return string(b)
	}
	if cs == "" || cs == "us-ascii" || cs == "ascii" {
		// mislabelled 8-bit text is most often windows-1252
		return toUTF8(b, "windows-1252")
	}
	return strings.ToValidUTF8(string(b), "�")
}

var wordDecoder = &mime.WordDecoder{CharsetReader: func(charset string, r io.Reader) (io.Reader, error) {
	b, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return nil, err
	}
	return strings.NewReader(toUTF8(b, charset)), nil
}}

// decodeHeader decodes RFC 2047 encoded words; raw 8-bit headers are fixed up.
func decodeHeader(s string) string {
	if s == "" {
		return ""
	}
	d, err := wordDecoder.DecodeHeader(s)
	if err != nil {
		d = s
	}
	if !utf8.ValidString(d) {
		d = toUTF8([]byte(d), "windows-1252")
	}
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		if isBidiControl(r) {
			return -1 // stops "invoice\u202egpj.exe" style spoofing
		}
		return r
	}, d)
}

func isBidiControl(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C
}

// decodeRFC2231 decodes charset'lang'percent-encoded values (filename*=).
func decodeRFC2231(s string) string {
	parts := strings.SplitN(s, "'", 3)
	if len(parts) != 3 {
		return decodeHeader(s)
	}
	v, err := url.PathUnescape(parts[2])
	if err != nil {
		return parts[2]
	}
	return decodeHeader(toUTF8([]byte(v), parts[0]))
}

// decodeTransfer undoes the Content-Transfer-Encoding, leniently.
func decodeTransfer(data []byte, enc string) []byte {
	switch strings.ToLower(enc) {
	case "base64":
		clean := bytes.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, data)
		clean = bytes.TrimRight(clean, "=")
		if len(clean)%4 == 1 { // truncated input: drop the dangling char
			clean = clean[:len(clean)-1]
		}
		out := make([]byte, base64.RawStdEncoding.DecodedLen(len(clean)))
		n, _ := base64.RawStdEncoding.Decode(out, clean)
		return out[:n]
	case "quoted-printable":
		out, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(data)))
		if err != nil && len(out) == 0 {
			return data
		}
		return out
	}
	return data
}

func decodeText(data []byte, enc, charset string) string {
	s := toUTF8(decodeTransfer(data, enc), charset)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\x00", "")
}

var reAttribution = regexp.MustCompile(`(?i)(wrote|a écrit|schrieb|escribió|ha scritto|schreef)\s*:\s*$`)

var reMsgID = regexp.MustCompile(`<[^<>\s]+>`)

// parseMsgIDs extracts <id> tokens from a References / In-Reply-To value.
func parseMsgIDs(s string) []string {
	return reMsgID.FindAllString(s, -1)
}

// headerValue extracts one header's (unfolded) value from a raw header block.
func headerValue(block, name string) string {
	block = strings.ReplaceAll(block, "\r\n", "\n")
	lines := strings.Split(block, "\n")
	var val []string
	in := false
	for _, l := range lines {
		if in && (strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")) {
			val = append(val, strings.TrimSpace(l))
			continue
		}
		in = false
		if k, v, ok := strings.Cut(l, ":"); ok && strings.EqualFold(strings.TrimSpace(k), name) {
			in = true
			val = append(val, strings.TrimSpace(v))
		}
	}
	return strings.Join(val, " ")
}

func preview(text string) string {
	var sb strings.Builder
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, ">") {
			continue
		}
		if reAttribution.MatchString(t) || strings.HasPrefix(t, "-----Original Message") || strings.HasPrefix(t, "---------- Forwarded") {
			break // the rest is quoted history
		}
		sb.WriteString(t)
		sb.WriteByte(' ')
		if sb.Len() > 400 {
			break
		}
	}
	p := strings.Join(strings.Fields(sb.String()), " ")
	if utf8.RuneCountInString(p) > 200 {
		p = string([]rune(p)[:200]) + "…"
	}
	return p
}

func humanSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}

// ---- reflowing hard-wrapped plain text ----

var reListItem = regexp.MustCompile(`^\s*([-*•–]|\d{1,3}[.)])\s`)

// quotePrefix splits a line into its ">" quote depth and content.
func quotePrefix(l string) (depth int, rest string) {
	i := 0
	for i < len(l) {
		if l[i] == '>' {
			depth++
			i++
			if i < len(l) && l[i] == ' ' && (i+1 >= len(l) || l[i+1] != '>') {
				i++
			}
			continue
		}
		if l[i] == ' ' && i+1 < len(l) && l[i+1] == '>' {
			i++
			continue
		}
		break
	}
	return depth, l[i:]
}

func quoteMarks(depth int) string {
	if depth == 0 {
		return ""
	}
	return strings.Repeat(">", depth) + " "
}

// reflowFlowed decodes RFC 3676 format=flowed text: a line ending in a space
// is soft-broken and continues on the next line (same quote depth).
func reflowFlowed(text string, delsp bool) string {
	lines := strings.Split(text, "\n")
	var out []string
	var cur strings.Builder
	curDepth, open := 0, false
	flush := func() {
		if open {
			out = append(out, quoteMarks(curDepth)+cur.String())
			cur.Reset()
			open = false
		}
	}
	for _, l := range lines {
		depth, rest := quotePrefix(l)
		rest = strings.TrimPrefix(rest, " ") // space-stuffing
		if open && depth != curDepth {
			flush()
		}
		soft := strings.HasSuffix(rest, " ") && rest != "-- "
		if soft && delsp {
			rest = rest[:len(rest)-1]
		}
		cur.WriteString(rest)
		curDepth, open = depth, true
		if !soft {
			flush()
		}
	}
	flush()
	return strings.Join(out, "\n")
}

// unwrapHard rejoins lines that a mailer hard-wrapped at a fixed width (e.g.
// Gmail's text/plain at ~76 columns). A break is treated as soft only when the
// next line's first word would not have fitted on the line: short lines,
// blank lines, list items and quote-depth changes are kept.
func unwrapHard(text string) string {
	lines := strings.Split(text, "\n")
	width, long, wrappedLike := 0, 0, 0
	for _, l := range lines {
		n := utf8.RuneCountInString(strings.TrimRight(l, " "))
		if n > 80 {
			if strings.Contains(strings.TrimSpace(l), " ") {
				long++ // a real long line: the sender did not hard-wrap
			}
			continue
		}
		if n >= 60 {
			wrappedLike++
		}
		width = max(width, n)
	}
	if long > 1 || wrappedLike < 2 || width < 60 {
		return text
	}
	var out []string
	for i := 0; i < len(lines); i++ {
		cur := strings.TrimRight(lines[i], " ")
		for i+1 < len(lines) {
			d1, r1 := quotePrefix(cur)
			d2, r2 := quotePrefix(lines[i+1])
			r2 = strings.TrimRight(r2, " ")
			if d1 != d2 || strings.TrimSpace(r1) == "" || strings.TrimSpace(r2) == "" ||
				reListItem.MatchString(r2) || r1 == "--" || strings.HasPrefix(r2, " ") {
				break
			}
			first, _, _ := strings.Cut(r2, " ")
			if utf8.RuneCountInString(cur)+1+utf8.RuneCountInString(first) <= width {
				break // the word would have fitted: this was a real line break
			}
			cur = cur + " " + r2
			if d1 > 0 {
				cur = quoteMarks(d1) + r1 + " " + r2
			}
			i++
		}
		out = append(out, cur)
	}
	return strings.Join(out, "\n")
}

// reflow turns hard-wrapped plain text back into paragraphs.
func reflow(text string, params map[string]string) string {
	if strings.EqualFold(params["format"], "flowed") {
		return reflowFlowed(text, strings.EqualFold(params["delsp"], "yes"))
	}
	return unwrapHard(text)
}

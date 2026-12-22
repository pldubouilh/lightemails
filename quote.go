package main

import (
	"html"
	"regexp"
	"slices"
	"strings"
)

const (
	maxQuoteDepth = 20
	maxReplyHTML  = 2 << 20 // deeply nested history can blow up; then send plain text only
	quoteOpen     = `<blockquote class="gmail_quote" style="margin:0 0 0 .8ex;border-left:1px solid #ccc;padding-left:1ex">`
)

var reAttrStart = regexp.MustCompile(`(?i)^\s*(on|le|am|el|il|op)\s`)

// splitReply finds the quoted history a reply ends with: lines[attr:q] is the
// "On ... wrote:" line (possibly wrapped) and lines[q:] the "> " lines.
func splitReply(text string) (lines []string, attr, q int, ok bool) {
	lines = strings.Split(strings.TrimRight(text, " \t\n"), "\n")
	q = len(lines)
	for q > 0 && (lines[q-1] == "" || lines[q-1][0] == '>') {
		q--
	}
	if q == len(lines) || q == 0 || !reAttribution.MatchString(lines[q-1]) {
		return lines, 0, 0, false
	}
	attr = q - 1
	for k := q - 1; k >= 0 && k >= q-3; k-- {
		if reAttrStart.MatchString(lines[k]) {
			attr = k
			break
		}
	}
	return lines, attr, q, true
}

var (
	reOriginal  = regexp.MustCompile(`(?i)^\s*-{2,}\s*(original message|ursprüngliche nachricht|message d['’]origine)\s*-*\s*$`)
	reForwarded = regexp.MustCompile(`(?i)^\s*(-{2,}\s*(forwarded message|weitergeleitete nachricht|message transf[ée]r[ée])|begin forwarded message:)`)
	reFwdSubj   = regexp.MustCompile(`(?i)^\s*(fwd?|wg|tr)\s*:`)
	reHdrFrom   = regexp.MustCompile(`(?i)^\s*\*{0,2}(from|von|de)\s?:\*{0,2}\s*\S`)
	reHdrDate   = regexp.MustCompile(`(?i)^\s*\*{0,2}(sent|date|gesendet|datum|envoyé)\s?:`)
	reHdrSubj   = regexp.MustCompile(`(?i)^\s*\*{0,2}(subject|betreff|objet)\s?:`)
	reRule      = regexp.MustCompile(`^\s*_{10,}\s*$`)
)

// historyHeader reports whether lines start with the header block Outlook puts
// above the previous email: From, Sent, To, Subject. (Keep in step with
// splitQuote in web/lib.js.)
func historyHeader(lines []string) bool {
	if !reHdrFrom.MatchString(lines[0]) {
		return false
	}
	next := lines[1:min(len(lines), 12)] // long recipient lists may be wrapped
	return slices.ContainsFunc(next, reHdrDate.MatchString) && slices.ContainsFunc(next, reHdrSubj.MatchString)
}

// withoutHistory removes the previous emails a reply ends with, quoted with
// "> " or copied below it as Outlook does. Forwarded emails are kept, as they
// may exist nowhere else.
func withoutHistory(subject, text string) string {
	lines, end, _, ok := splitReply(text)
	if !ok {
		end = len(lines)
	}
	fwd := reFwdSubj.MatchString(subject)
	for i, l := range lines[:end] {
		if reForwarded.MatchString(l) {
			return text
		}
		if !fwd && (reOriginal.MatchString(l) || historyHeader(lines[i:])) {
			end = i
			break
		}
	}
	if end == len(lines) {
		return text
	}
	for end > 0 && (strings.TrimSpace(lines[end-1]) == "" || reRule.MatchString(lines[end-1])) {
		end--
	}
	if end == 0 {
		return text // nothing else in it
	}
	return strings.TrimSpace(strings.Join(lines[:end], "\n"))
}

// replyHTML renders a plaintext reply that ends with quoted history ("On ...
// wrote:" followed by "> " lines) as HTML, with the markup mail clients look
// for to fold that history. Everything is escaped; the only markup is ours.
// It returns "" for any other text, which then goes out as plain text only.
func replyHTML(text string) string {
	lines, attr, q, ok := splitReply(text)
	if !ok {
		return ""
	}

	var b strings.Builder
	b.WriteString(`<div dir="ltr">`)
	for i, l := range strings.Split(strings.TrimRight(strings.Join(lines[:attr], "\n"), " \t\n"), "\n") {
		if i > 0 {
			b.WriteString("<br>\n")
		}
		b.WriteString(htmlLine(l))
	}
	b.WriteString("</div>\n<br>\n" + `<div class="gmail_quote"><div dir="ltr" class="gmail_attr">`)
	b.WriteString(htmlLine(strings.Join(lines[attr:q], " ")))
	b.WriteString("<br></div>\n")
	depth := 0
	for _, l := range lines[q:] {
		if l == "" && depth > 0 {
			b.WriteString("<br>\n")
			continue
		}
		d := 0
		for d < maxQuoteDepth && strings.HasPrefix(l, ">") {
			l = strings.TrimPrefix(l[1:], " ")
			d++
		}
		if d == depth && depth > 0 {
			b.WriteString("<br>\n")
		}
		for ; depth < d; depth++ {
			b.WriteString(quoteOpen)
		}
		for ; depth > d; depth-- {
			b.WriteString("</blockquote>")
		}
		b.WriteString(htmlLine(l))
		if b.Len() > maxReplyHTML {
			return ""
		}
	}
	b.WriteString(strings.Repeat("</blockquote>", depth) + "</div>\n")
	return b.String()
}

// htmlLine escapes one line, keeping indentation and runs of spaces.
func htmlLine(l string) string {
	l = html.EscapeString(strings.ReplaceAll(l, "\t", "    "))
	l = strings.ReplaceAll(l, "  ", " &nbsp;")
	if strings.HasPrefix(l, " ") {
		l = "&nbsp;" + l[1:]
	}
	return l
}

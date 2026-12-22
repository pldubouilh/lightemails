// Package imap is a minimal IMAP4rev1 client: just what lightemails needs.
package imap

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Response is one server response. Values in Fields are: nil (NIL),
// string (atom, quoted string or literal) or []any (parenthesized list).
type Response struct {
	Tag    string // "*", "+" or the command tag
	Num    uint32 // for "* <n> KIND" responses (EXISTS, FETCH, EXPUNGE...)
	Kind   string // upper-cased: OK NO BAD BYE EXISTS FETCH LIST SEARCH STATUS...
	Text   string // rest of line for status responses (OK/NO/BAD/BYE/PREAUTH) and "+"
	Fields []any
}

const (
	maxLiteral = 64 << 20 // refuse absurd literal sizes from the server
	maxToken   = 1 << 20  // max line remainder / atom / quoted string
	maxDepth   = 64       // max list nesting
)

var errTooLong = errors.New("imap: response token too long")

type reader struct {
	r     *bufio.Reader
	depth int
}

// readUntil reads up to and including delim, refusing more than maxToken bytes.
func (p *reader) readUntil(delim byte) (string, error) {
	var buf []byte
	for {
		chunk, err := p.r.ReadSlice(delim)
		if len(buf)+len(chunk) > maxToken {
			return "", errTooLong
		}
		buf = append(buf, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return "", err
		}
		return string(buf), nil
	}
}

func (p *reader) peek() (byte, error) {
	b, err := p.r.Peek(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (p *reader) skipSpaces() error {
	for {
		b, err := p.peek()
		if err != nil {
			return err
		}
		if b != ' ' {
			return nil
		}
		p.r.ReadByte()
	}
}

// restOfLine reads until CRLF and returns the text without it.
func (p *reader) restOfLine() (string, error) {
	line, err := p.readUntil('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// atEOL consumes CRLF if it is next and reports whether it did.
func (p *reader) atEOL() (bool, error) {
	b, err := p.peek()
	if err != nil {
		return false, err
	}
	if b == '\r' {
		p.r.ReadByte()
		b, err = p.peek()
		if err != nil {
			return false, err
		}
	}
	if b == '\n' {
		p.r.ReadByte()
		return true, nil
	}
	return false, nil
}

func (p *reader) readAtom() (string, error) {
	var sb strings.Builder
	for {
		b, err := p.peek()
		if err != nil {
			return "", err
		}
		switch b {
		case ' ', '(', ')', '\r', '\n':
			return sb.String(), nil
		case '[':
			// BODY[HEADER.FIELDS (A B)] style: read through the matching ']'
			s, err := p.readUntil(']')
			if err != nil {
				return "", err
			}
			sb.WriteString(s)
			continue
		}
		if sb.Len() >= maxToken {
			return "", errTooLong
		}
		p.r.ReadByte()
		sb.WriteByte(b)
	}
}

func (p *reader) readQuoted() (string, error) {
	p.r.ReadByte() // opening quote
	var sb strings.Builder
	for {
		b, err := p.r.ReadByte()
		if err != nil {
			return "", err
		}
		switch b {
		case '"':
			return sb.String(), nil
		case '\\':
			b, err = p.r.ReadByte()
			if err != nil {
				return "", err
			}
		case '\r', '\n':
			return "", errors.New("imap: newline in quoted string")
		}
		if sb.Len() >= maxToken {
			return "", errTooLong
		}
		sb.WriteByte(b)
	}
}

func (p *reader) readLiteral() (string, error) {
	p.r.ReadByte() // '{'
	s, err := p.readUntil('}')
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSuffix(s, "}"), "+"))
	if err != nil || n < 0 || n > maxLiteral {
		return "", fmt.Errorf("imap: bad literal size %q", s)
	}
	if line, err := p.restOfLine(); err != nil {
		return "", err
	} else if line != "" {
		return "", errors.New("imap: garbage after literal size")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(p.r, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

// readValue reads one value. ok=false when the next token is ')' or EOL.
func (p *reader) readValue() (v any, ok bool, err error) {
	if err := p.skipSpaces(); err != nil {
		return nil, false, err
	}
	b, err := p.peek()
	if err != nil {
		return nil, false, err
	}
	switch b {
	case ')', '\r', '\n':
		return nil, false, nil
	case '(':
		if p.depth >= maxDepth {
			return nil, false, errors.New("imap: lists nested too deeply")
		}
		p.depth++
		defer func() { p.depth-- }()
		p.r.ReadByte()
		list := []any{}
		for {
			v, ok, err := p.readValue()
			if err != nil {
				return nil, false, err
			}
			if !ok {
				break
			}
			list = append(list, v)
		}
		if b, err := p.peek(); err != nil {
			return nil, false, err
		} else if b != ')' {
			return nil, false, errors.New("imap: unterminated list")
		}
		p.r.ReadByte()
		return list, true, nil
	case '"':
		s, err := p.readQuoted()
		return s, err == nil, err
	case '{':
		s, err := p.readLiteral()
		return s, err == nil, err
	}
	s, err := p.readAtom()
	if err != nil {
		return nil, false, err
	}
	if s == "" {
		return nil, false, fmt.Errorf("imap: unexpected byte %q", b)
	}
	if strings.EqualFold(s, "NIL") {
		return nil, true, nil
	}
	return s, true, nil
}

// readValuesToEOL reads values until the end of the response line.
func (p *reader) readValuesToEOL() ([]any, error) {
	var out []any
	for {
		v, ok, err := p.readValue()
		if err != nil {
			return nil, err
		}
		if !ok {
			b, _ := p.peek()
			if b == ')' { // stray paren: skip it rather than loop forever
				p.r.ReadByte()
				continue
			}
			break
		}
		out = append(out, v)
	}
	if eol, err := p.atEOL(); err != nil {
		return nil, err
	} else if !eol {
		return nil, errors.New("imap: expected end of line")
	}
	return out, nil
}

func isStatusKind(k string) bool {
	switch k {
	case "OK", "NO", "BAD", "BYE", "PREAUTH":
		return true
	}
	return false
}

// ReadResponse parses one complete response (including literals).
func (p *reader) ReadResponse() (*Response, error) {
	tag, err := p.readAtom()
	if err != nil {
		return nil, err
	}
	r := &Response{Tag: tag}
	if tag == "+" {
		r.Text, err = p.restOfLine()
		r.Text = strings.TrimPrefix(r.Text, " ")
		return r, err
	}
	if tag == "" {
		line, _ := p.restOfLine()
		return nil, fmt.Errorf("imap: malformed response %q", line)
	}
	p.skipSpaces()
	kind, err := p.readAtom()
	if err != nil {
		return nil, err
	}
	if n, err := strconv.ParseUint(kind, 10, 32); err == nil && tag == "*" {
		r.Num = uint32(n)
		p.skipSpaces()
		if kind, err = p.readAtom(); err != nil {
			return nil, err
		}
	}
	r.Kind = strings.ToUpper(kind)
	if isStatusKind(r.Kind) || r.Kind == "CAPABILITY" || tag != "*" {
		r.Text, err = p.restOfLine()
		r.Text = strings.TrimPrefix(r.Text, " ")
		return r, err
	}
	r.Fields, err = p.readValuesToEOL()
	return r, err
}

// ---- helpers to interpret values ----

// AsString returns the string value of v ("" for nil / lists).
func AsString(v any) string {
	s, _ := v.(string)
	return s
}

// AsList returns v as a list (nil if it is not one).
func AsList(v any) []any {
	l, _ := v.([]any)
	return l
}

// AsNum parses v as an unsigned number (0 on failure).
func AsNum(v any) uint64 {
	n, _ := strconv.ParseUint(AsString(v), 10, 64)
	return n
}

// FetchMap turns a FETCH response's attribute list into a map with
// upper-cased keys. "BODY[1.2]<0>" keys are normalized to "BODY[1.2]".
func FetchMap(r *Response) map[string]any {
	m := map[string]any{}
	if len(r.Fields) == 0 {
		return m
	}
	l := AsList(r.Fields[0])
	for i := 0; i+1 < len(l); i += 2 {
		k := strings.ToUpper(AsString(l[i]))
		if j := strings.IndexByte(k, ']'); j >= 0 {
			k = k[:j+1]
		}
		m[k] = l[i+1]
	}
	return m
}

// ParseResponse parses a single complete response from b.
func ParseResponse(b []byte) (*Response, error) {
	return (&reader{r: bufio.NewReader(bytes.NewReader(b))}).ReadResponse()
}

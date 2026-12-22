package imap

import (
	"strconv"
	"strings"
)

// Address is an ENVELOPE address (name is still MIME-encoded).
type Address struct {
	Name, Mailbox, Host string
}

// Addr returns mailbox@host.
func (a Address) Addr() string {
	if a.Host == "" {
		return a.Mailbox
	}
	return a.Mailbox + "@" + a.Host
}

// Envelope is the parsed ENVELOPE structure (strings still MIME-encoded).
type Envelope struct {
	Date, Subject                      string
	From, Sender, ReplyTo, To, Cc, Bcc []Address
	InReplyTo, MessageID               string
}

func parseAddrs(v any) []Address {
	var out []Address
	for _, a := range AsList(v) {
		l := AsList(a)
		if len(l) < 4 {
			continue
		}
		if l[3] == nil { // group syntax start/end marker
			continue
		}
		out = append(out, Address{Name: AsString(l[0]), Mailbox: AsString(l[2]), Host: AsString(l[3])})
	}
	return out
}

// ParseEnvelope parses an ENVELOPE fetch item.
func ParseEnvelope(v any) *Envelope {
	l := AsList(v)
	if len(l) < 10 {
		return &Envelope{}
	}
	return &Envelope{
		Date:      AsString(l[0]),
		Subject:   AsString(l[1]),
		From:      parseAddrs(l[2]),
		Sender:    parseAddrs(l[3]),
		ReplyTo:   parseAddrs(l[4]),
		To:        parseAddrs(l[5]),
		Cc:        parseAddrs(l[6]),
		Bcc:       parseAddrs(l[7]),
		InReplyTo: AsString(l[8]),
		MessageID: AsString(l[9]),
	}
}

// BodyPart is a node of a BODYSTRUCTURE tree.
type BodyPart struct {
	Part        string // IMAP section number, e.g. "1.2"
	Type        string // lower-case, e.g. "text"
	Subtype     string // lower-case, e.g. "plain"
	Params      map[string]string
	ID          string
	Encoding    string // lower-case
	Size        int
	Disposition string // lower-case
	DispParams  map[string]string
	Children    []*BodyPart
}

func parseParams(v any) map[string]string {
	m := map[string]string{}
	l := AsList(v)
	for i := 0; i+1 < len(l); i += 2 {
		m[strings.ToLower(AsString(l[i]))] = AsString(l[i+1])
	}
	return m
}

func parseDisposition(p *BodyPart, v any) {
	l := AsList(v)
	if len(l) >= 1 {
		p.Disposition = strings.ToLower(AsString(l[0]))
	}
	if len(l) >= 2 {
		p.DispParams = parseParams(l[1])
	}
}

// ParseBodyStructure parses a BODYSTRUCTURE fetch item.
func ParseBodyStructure(v any) *BodyPart {
	return parsePart(AsList(v), "")
}

func childNum(prefix string, i int) string {
	if prefix == "" {
		return strconv.Itoa(i)
	}
	return prefix + "." + strconv.Itoa(i)
}

func parsePart(l []any, num string) *BodyPart {
	if len(l) == 0 {
		return nil
	}
	if _, multi := l[0].([]any); multi {
		p := &BodyPart{Part: num, Type: "multipart"}
		i := 0
		for ; i < len(l); i++ {
			cl, ok := l[i].([]any)
			if !ok {
				break
			}
			if c := parsePart(cl, childNum(num, i+1)); c != nil {
				p.Children = append(p.Children, c)
			}
		}
		if i < len(l) {
			p.Subtype = strings.ToLower(AsString(l[i]))
		}
		if i+1 < len(l) {
			p.Params = parseParams(l[i+1])
		}
		if i+2 < len(l) {
			parseDisposition(p, l[i+2])
		}
		return p
	}
	if len(l) < 7 {
		return nil
	}
	if num == "" {
		num = "1" // a non-multipart message body is section 1
	}
	p := &BodyPart{
		Part:     num,
		Type:     strings.ToLower(AsString(l[0])),
		Subtype:  strings.ToLower(AsString(l[1])),
		Params:   parseParams(l[2]),
		ID:       AsString(l[3]),
		Encoding: strings.ToLower(AsString(l[5])),
		Size:     int(AsNum(l[6])),
	}
	ext := 7 // index of body-ext-1part (md5) for basic types
	switch {
	case p.Type == "text":
		ext = 8 // + lines
	case p.Type == "message" && (p.Subtype == "rfc822" || p.Subtype == "global"):
		ext = 10 // + envelope, body, lines
	}
	if ext+1 < len(l) {
		parseDisposition(p, l[ext+1])
	}
	return p
}

// Filename returns the part's file name, if any (still MIME-encoded).
func (p *BodyPart) Filename() string {
	if n := p.DispParams["filename"]; n != "" {
		return n
	}
	if n := p.DispParams["filename*"]; n != "" {
		return n
	}
	if n := p.Params["name"]; n != "" {
		return n
	}
	return p.Params["name*"]
}

// Walk calls fn for every leaf part.
func (p *BodyPart) Walk(fn func(*BodyPart)) {
	if p == nil {
		return
	}
	if p.Type == "multipart" {
		for _, c := range p.Children {
			c.Walk(fn)
		}
		return
	}
	fn(p)
}

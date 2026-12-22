package imap

import (
	"bufio"
	"strings"
	"testing"
)

func parseOne(t *testing.T, s string) *Response {
	t.Helper()
	p := &reader{r: bufio.NewReader(strings.NewReader(s))}
	r, err := p.ReadResponse()
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return r
}

func TestParseFetch(t *testing.T) {
	raw := "* 12 FETCH (UID 345 FLAGS (\\Seen \\Answered) X-GM-THRID 1000000000001 " +
		"ENVELOPE (\"Thu, 01 Jan 2026 09:00:00 +0100\" \"=?utf-8?q?Weekly_sync?=\" " +
		"((\"Alice Lindqvist\" NIL \"alice\" \"example.com\")) NIL NIL " +
		"((NIL NIL \"me\" \"example.org\")(\"Yara\" NIL \"yara\" \"example.org\")) NIL NIL NIL \"<abc@x>\") " +
		"BODY[HEADER.FIELDS (REFERENCES)] {22}\r\nReferences: <r1@x>\r\n\r\n " +
		"BODYSTRUCTURE ((\"text\" \"plain\" (\"charset\" \"utf-8\") NIL NIL \"quoted-printable\" 120 4 NIL NIL NIL)" +
		"(\"text\" \"html\" (\"charset\" \"utf-8\") NIL NIL \"base64\" 900 12 NIL NIL NIL) \"alternative\" (\"boundary\" \"b1\") NIL NIL))\r\n"
	r := parseOne(t, raw)
	if r.Kind != "FETCH" || r.Num != 12 {
		t.Fatalf("bad kind/num %q %d", r.Kind, r.Num)
	}
	m := FetchMap(r)
	if AsNum(m["UID"]) != 345 || AsString(m["X-GM-THRID"]) != "1000000000001" {
		t.Fatalf("bad uid/thrid: %v", m)
	}
	if h := AsString(m["BODY[HEADER.FIELDS (REFERENCES)]"]); !strings.Contains(h, "<r1@x>") {
		t.Fatalf("bad header literal %q", h)
	}
	env := ParseEnvelope(m["ENVELOPE"])
	if env.From[0].Addr() != "alice@example.com" || len(env.To) != 2 || env.MessageID != "<abc@x>" {
		t.Fatalf("bad envelope %+v", env)
	}
	bs := ParseBodyStructure(m["BODYSTRUCTURE"])
	if bs.Type != "multipart" || bs.Subtype != "alternative" || len(bs.Children) != 2 {
		t.Fatalf("bad structure %+v", bs)
	}
	if bs.Children[1].Part != "2" || bs.Children[1].Subtype != "html" || bs.Children[1].Encoding != "base64" {
		t.Fatalf("bad child %+v", bs.Children[1])
	}
}

func TestParseNestedStructure(t *testing.T) {
	raw := "* 1 FETCH (UID 7 BODYSTRUCTURE (((\"text\" \"plain\" (\"charset\" \"iso-8859-1\") NIL NIL \"8bit\" 10 1 NIL NIL NIL)" +
		"(\"text\" \"html\" NIL NIL NIL \"7bit\" 20 1 NIL NIL NIL) \"alternative\" NIL NIL NIL)" +
		"(\"application\" \"pdf\" (\"name\" \"doc.pdf\") NIL NIL \"base64\" 3000 NIL (\"attachment\" (\"filename\" \"doc.pdf\")) NIL NIL) \"mixed\" NIL NIL NIL))\r\n"
	m := FetchMap(parseOne(t, raw))
	bs := ParseBodyStructure(m["BODYSTRUCTURE"])
	var parts []string
	bs.Walk(func(p *BodyPart) { parts = append(parts, p.Part+":"+p.Type+"/"+p.Subtype+":"+p.Disposition) })
	want := "1.1:text/plain:,1.2:text/html:,2:application/pdf:attachment"
	if strings.Join(parts, ",") != want {
		t.Fatalf("got %v", parts)
	}
	var pdf *BodyPart
	bs.Walk(func(p *BodyPart) {
		if p.Subtype == "pdf" {
			pdf = p
		}
	})
	if pdf.Filename() != "doc.pdf" || pdf.Size != 3000 {
		t.Fatalf("bad pdf %+v", pdf)
	}
}

func TestParseSinglePart(t *testing.T) {
	r := parseOne(t, "* 3 FETCH (UID 9 BODYSTRUCTURE (\"TEXT\" \"PLAIN\" (\"CHARSET\" \"us-ascii\") NIL NIL \"7BIT\" 42 3 NIL NIL NIL NIL))\r\n")
	bs := ParseBodyStructure(FetchMap(r)["BODYSTRUCTURE"])
	if bs.Part != "1" || bs.Type != "text" || bs.Params["charset"] != "us-ascii" {
		t.Fatalf("bad %+v", bs)
	}
}

func TestParseMisc(t *testing.T) {
	r := parseOne(t, "* LIST (\\HasNoChildren \\Sent) \"/\" \"[Gmail]/Sent Mail\"\r\n")
	if r.Kind != "LIST" || AsString(r.Fields[2]) != "[Gmail]/Sent Mail" || AsString(AsList(r.Fields[0])[1]) != "\\Sent" {
		t.Fatalf("bad list %+v", r)
	}
	r = parseOne(t, "* SEARCH 2 84 882\r\n")
	if len(r.Fields) != 3 {
		t.Fatalf("bad search %+v", r)
	}
	r = parseOne(t, "* OK [UIDVALIDITY 3857529045] UIDs valid\r\n")
	if c, a := respCode(r.Text); c != "UIDVALIDITY" || a != "3857529045" {
		t.Fatalf("bad code %q %q", c, a)
	}
	r = parseOne(t, "A3 NO [AUTHENTICATIONFAILED] Invalid credentials (Failure)\r\n")
	if r.Tag != "A3" || r.Kind != "NO" {
		t.Fatalf("bad tagged %+v", r)
	}
	r = parseOne(t, "* STATUS \"INBOX\" (MESSAGES 231 UIDNEXT 44292 UNSEEN 3)\r\n")
	if AsString(r.Fields[0]) != "INBOX" || len(AsList(r.Fields[1])) != 6 {
		t.Fatalf("bad status %+v", r)
	}
	r = parseOne(t, "+ \r\n")
	if r.Tag != "+" {
		t.Fatalf("bad cont %+v", r)
	}
	r = parseOne(t, "* 5 FETCH (UID 1 BODY[1]<0> {3}\r\nabc FLAGS ())\r\n")
	if AsString(FetchMap(r)["BODY[1]"]) != "abc" {
		t.Fatalf("bad partial %+v", FetchMap(r))
	}
}

func TestParseLimits(t *testing.T) {
	deep := "* 1 FETCH " + strings.Repeat("(", 100000) + "\r\n"
	if _, err := ParseResponse([]byte(deep)); err == nil {
		t.Fatal("deep nesting accepted")
	}
	long := "* OK " + strings.Repeat("x", maxToken+10) + "\r\n"
	if _, err := ParseResponse([]byte(long)); err == nil {
		t.Fatal("huge line accepted")
	}
	atom := "* 1 FETCH (UID " + strings.Repeat("9", maxToken+10) + ")\r\n"
	if _, err := ParseResponse([]byte(atom)); err == nil {
		t.Fatal("huge atom accepted")
	}
}

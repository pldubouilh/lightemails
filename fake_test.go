package main

// An in-process fake IMAP + SMTP server (TLS), good enough to exercise
// lightemails end to end without a real mail account.

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"hash/crc32"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pldubouilh/lightemails/imap"
)

// ---- TLS ----

func testCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"},
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// ---- message model ----

type fmsg struct {
	uid   uint32
	flags map[string]bool
	raw   []byte
	date  time.Time
}

type fbox struct {
	name, attr string
	uidNext    uint32
	msgs       []*fmsg
}

type fakeIMAP struct {
	mu    sync.Mutex
	boxes []*fbox
	user  string
	pass  string
	gmail bool

	renumber uint32          // added to UIDVALIDITY
	broken   map[string]bool // Message-IDs whose FETCH fails
}

func (f *fakeIMAP) box(name string) *fbox {
	for _, b := range f.boxes {
		if b.name == name {
			return b
		}
	}
	return nil
}

func (f *fakeIMAP) allMail() *fbox {
	for _, b := range f.boxes {
		if b.attr == `\All` {
			return b
		}
	}
	return nil
}

func (f *fakeIMAP) add(box string, raw string, flags ...string) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addLocked(f.box(box), []byte(strings.ReplaceAll(raw, "\n", "\r\n")), flags...)
}

func (f *fakeIMAP) addLocked(b *fbox, raw []byte, flags ...string) uint32 {
	m := &fmsg{uid: b.uidNext, flags: map[string]bool{}, raw: raw, date: time.Now()}
	for _, fl := range flags {
		m.flags[fl] = true
	}
	b.uidNext++
	b.msgs = append(b.msgs, m)
	return m.uid
}

// ---- MIME tree for BODYSTRUCTURE / sections ----

type fpart struct {
	header   mail.Header
	body     []byte // raw (still transfer-encoded) body
	children []*fpart
	ctype    string
	params   map[string]string
}

func parseFPart(header mail.Header, body []byte) *fpart {
	p := &fpart{header: header, body: body}
	ct := header.Get("Content-Type")
	if ct == "" {
		ct = "text/plain; charset=us-ascii"
	}
	p.ctype, p.params, _ = mime.ParseMediaType(ct)
	if strings.HasPrefix(p.ctype, "multipart/") {
		mr := multipart.NewReader(bytes.NewReader(body), p.params["boundary"])
		for {
			part, err := mr.NextRawPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(part)
			h := mail.Header{}
			for k, v := range part.Header {
				h[k] = v
			}
			p.children = append(p.children, parseFPart(h, b))
		}
	}
	return p
}

func msgTree(raw []byte) *fpart {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return &fpart{ctype: "text/plain"}
	}
	body, _ := io.ReadAll(m.Body)
	return parseFPart(m.Header, body)
}

func iq(s string) string { // IMAP string
	if strings.ContainsAny(s, "\r\n\"\\") || strings.IndexFunc(s, func(r rune) bool { return r > 127 }) >= 0 {
		return fmt.Sprintf("{%d}\r\n%s", len(s), s)
	}
	return `"` + s + `"`
}

func nstr(s string) string {
	if s == "" {
		return "NIL"
	}
	return iq(s)
}

func paramList(m map[string]string) string {
	if len(m) == 0 {
		return "NIL"
	}
	var parts []string
	for k, v := range m {
		parts = append(parts, iq(k), iq(v))
	}
	return "(" + strings.Join(parts, " ") + ")"
}

func (p *fpart) structure() string {
	if len(p.children) > 0 {
		var sb strings.Builder
		sb.WriteString("(")
		for _, c := range p.children {
			sb.WriteString(c.structure())
		}
		sub := strings.SplitN(p.ctype, "/", 2)[1]
		params := map[string]string{}
		for k, v := range p.params {
			params[k] = v
		}
		fmt.Fprintf(&sb, " %s %s NIL NIL NIL)", iq(sub), paramList(params))
		return sb.String()
	}
	tp := strings.SplitN(p.ctype, "/", 2)
	enc := p.header.Get("Content-Transfer-Encoding")
	if enc == "" {
		enc = "7bit"
	}
	disp := "NIL"
	if d := p.header.Get("Content-Disposition"); d != "" {
		dt, dp, _ := mime.ParseMediaType(d)
		disp = "(" + iq(dt) + " " + paramList(dp) + ")"
	}
	s := fmt.Sprintf("(%s %s %s %s NIL %s %d", iq(tp[0]), iq(tp[1]), paramList(p.params), nstr(p.header.Get("Content-Id")), iq(enc), len(p.body))
	if tp[0] == "text" {
		s += fmt.Sprintf(" %d", bytes.Count(p.body, []byte("\n")))
	}
	return s + " NIL " + disp + " NIL NIL)"
}

func (p *fpart) section(num string) *fpart {
	cur := p
	for _, n := range strings.Split(num, ".") {
		i, _ := strconv.Atoi(n)
		if len(cur.children) == 0 {
			if i == 1 {
				continue
			}
			return nil
		}
		if i < 1 || i > len(cur.children) {
			return nil
		}
		cur = cur.children[i-1]
	}
	return cur
}

func envAddrs(v string) string {
	if v == "" {
		return "NIL"
	}
	l, err := mail.ParseAddressList(v)
	if err != nil || len(l) == 0 {
		return "NIL"
	}
	var sb strings.Builder
	sb.WriteString("(")
	for _, a := range l {
		mb, host, _ := strings.Cut(a.Address, "@")
		fmt.Fprintf(&sb, "(%s NIL %s %s)", nstr(a.Name), iq(mb), iq(host))
	}
	return sb.String() + ")"
}

func envelope(raw []byte) string {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return "(NIL NIL NIL NIL NIL NIL NIL NIL NIL NIL)"
	}
	h := m.Header
	from := h.Get("From")
	rt := h.Get("Reply-To")
	if rt == "" {
		rt = from
	}
	return fmt.Sprintf("(%s %s %s %s %s %s %s %s %s %s)", nstr(h.Get("Date")), nstr(h.Get("Subject")),
		envAddrs(from), envAddrs(from), envAddrs(rt), envAddrs(h.Get("To")), envAddrs(h.Get("Cc")),
		envAddrs(h.Get("Bcc")), nstr(h.Get("In-Reply-To")), nstr(h.Get("Message-Id")))
}

// ---- server ----

func (f *fakeIMAP) serve(t *testing.T, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go f.session(c)
	}
}

func parseSet(set string, max uint32) func(uint32) bool {
	var ranges [][2]uint32
	for _, p := range strings.Split(set, ",") {
		a, b, isRange := strings.Cut(p, ":")
		conv := func(s string) uint32 {
			if s == "*" {
				return max
			}
			n, _ := strconv.ParseUint(s, 10, 32)
			return uint32(n)
		}
		lo := conv(a)
		hi := lo
		if isRange {
			hi = conv(b)
		}
		if lo > hi {
			lo, hi = hi, lo
		}
		ranges = append(ranges, [2]uint32{lo, hi})
	}
	return func(n uint32) bool {
		for _, r := range ranges {
			if n >= r[0] && n <= r[1] {
				return true
			}
		}
		return false
	}
}

var reLit = regexp.MustCompile(`\{(\d+)\}\r?\n$`)

func (f *fakeIMAP) session(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	out := func(s string, a ...any) { fmt.Fprintf(w, s+"\r\n", a...) }
	out("* OK fake IMAP ready")
	w.Flush()
	var sel *fbox
	authed := false
	caps := "IMAP4rev1 MOVE UIDPLUS SPECIAL-USE LIST-EXTENDED SASL-IR AUTH=PLAIN"
	if f.gmail {
		caps += " X-GM-EXT-1"
	}
	for {
		// read a full command, answering literal continuations
		var cmd bytes.Buffer
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			cmd.WriteString(line)
			m := reLit.FindStringSubmatch(line)
			if m == nil {
				break
			}
			n, _ := strconv.Atoi(m[1])
			out("+ go ahead")
			w.Flush()
			buf := make([]byte, n)
			if _, err := io.ReadFull(br, buf); err != nil {
				return
			}
			cmd.Write(buf)
		}
		rd := &imapReader{r: bufio.NewReader(&cmd)}
		vals, err := rd.values()
		if err != nil || len(vals) < 2 {
			out("* BAD parse error %v", err)
			w.Flush()
			continue
		}
		tag := imap.AsString(vals[0])
		args := vals[1:]
		name := strings.ToUpper(imap.AsString(args[0]))
		uidMode := false
		if name == "UID" {
			uidMode = true
			args = args[1:]
			name = strings.ToUpper(imap.AsString(args[0]))
		}
		args = args[1:]
		ok := func() { out("%s OK %s completed", tag, name) }
		f.mu.Lock()
		switch {
		case name == "CAPABILITY":
			out("* CAPABILITY %s", caps)
			ok()
		case name == "LOGOUT":
			out("* BYE")
			ok()
			f.mu.Unlock()
			w.Flush()
			return
		case name == "LOGIN":
			if imap.AsString(args[0]) == f.user && imap.AsString(args[1]) == f.pass {
				authed = true
				ok()
			} else {
				out("%s NO [AUTHENTICATIONFAILED] bad credentials", tag)
			}
		case !authed:
			out("%s NO not authenticated", tag)
		case name == "NOOP":
			if sel != nil {
				out("* %d EXISTS", len(sel.msgs))
			}
			ok()
		case name == "LIST":
			for _, b := range f.boxes {
				attrs := `\HasNoChildren`
				if b.attr != "" {
					attrs += " " + b.attr
				}
				out(`* LIST (%s) "/" %s`, attrs, iq(b.name))
			}
			ok()
		case name == "SELECT":
			sel = f.box(imap.AsString(args[0]))
			if sel == nil {
				out("%s NO no such mailbox", tag)
				break
			}
			out("* %d EXISTS", len(sel.msgs))
			out("* OK [UIDVALIDITY %d] ok", 42+f.renumber)
			out("* OK [UIDNEXT %d] ok", sel.uidNext)
			out("%s OK [READ-WRITE] SELECT completed", tag)
		case name == "STATUS":
			b := f.box(imap.AsString(args[0]))
			unseen := 0
			for _, m := range b.msgs {
				if !m.flags[`\Seen`] {
					unseen++
				}
			}
			out("* STATUS %s (MESSAGES %d UNSEEN %d UIDNEXT %d UIDVALIDITY %d)", iq(b.name), len(b.msgs), unseen, b.uidNext, 42+f.renumber)
			ok()
		case name == "APPEND":
			b := f.box(imap.AsString(args[0]))
			var flags []string
			for _, fl := range imap.AsList(args[1]) {
				flags = append(flags, imap.AsString(fl))
			}
			raw := []byte(imap.AsString(args[len(args)-1]))
			f.addLocked(b, raw, flags...)
			if all := f.allMail(); f.gmail && all != nil && b != all { // Gmail: every message is also in All Mail
				var af []string // like Gmail, the All Mail copy of a draft has no \Draft flag
				for _, fl := range flags {
					if fl != `\Draft` {
						af = append(af, fl)
					}
				}
				f.addLocked(all, raw, af...)
			}
			ok()
		case sel == nil:
			out("%s NO no mailbox selected", tag)
		case name == "SEARCH":
			if strings.EqualFold(imap.AsString(args[0]), "CHARSET") {
				args = args[2:]
			}
			var res []string
			for _, m := range sel.msgs {
				if rest, match := evalSearch(args, m); match && len(rest) == 0 {
					res = append(res, strconv.Itoa(int(m.uid)))
				}
			}
			out("* SEARCH %s", strings.Join(res, " "))
			ok()
		case name == "FETCH":
			set := imap.AsString(args[0])
			items := imap.AsList(args[1])
			if items == nil {
				items = []any{args[1]}
			}
			max := uint32(len(sel.msgs))
			if uidMode && len(sel.msgs) > 0 {
				max = sel.msgs[len(sel.msgs)-1].uid
			}
			in := parseSet(set, max)
			failed := false
			for i, m := range sel.msgs {
				if (uidMode && in(m.uid)) || (!uidMode && in(uint32(i+1))) {
					for id := range f.broken {
						failed = failed || bytes.Contains(m.raw, []byte("Message-ID: "+id))
					}
					out("* %d FETCH (%s)", i+1, fetchItems(m, items, uidMode))
				}
			}
			if failed {
				out("%s NO Some messages could not be FETCHed (Failure)", tag)
				break
			}
			ok()
		case name == "STORE":
			in := parseSet(imap.AsString(args[0]), 1<<31)
			op := strings.ToUpper(imap.AsString(args[1]))
			for _, m := range sel.msgs {
				if !in(m.uid) {
					continue
				}
				for _, fl := range imap.AsList(args[2]) {
					m.flags[imap.AsString(fl)] = strings.HasPrefix(op, "+")
					if f.gmail && imap.AsString(fl) != `\Deleted` { // Gmail: flags are per message, not per label
						for _, b := range f.boxes {
							for _, o := range b.msgs {
								if bytes.Equal(o.raw, m.raw) {
									o.flags[imap.AsString(fl)] = strings.HasPrefix(op, "+")
								}
							}
						}
					}
				}
			}
			ok()
		case name == "MOVE" || name == "COPY":
			in := parseSet(imap.AsString(args[0]), 1<<31)
			dest := f.box(imap.AsString(args[1]))
			var keep []*fmsg
			trashed := map[string]bool{}
			for _, m := range sel.msgs {
				if in(m.uid) {
					f.addLocked(dest, m.raw, keysOf(m.flags)...)
					if dest.attr == `\Trash` {
						trashed[string(m.raw)] = true
					}
					if name == "MOVE" {
						continue
					}
				}
				keep = append(keep, m)
			}
			sel.msgs = keep
			// Gmail: a message in Trash is no longer in All Mail
			if all := f.allMail(); f.gmail && all != nil && len(trashed) > 0 {
				var rest []*fmsg
				for _, m := range all.msgs {
					if !trashed[string(m.raw)] {
						rest = append(rest, m)
					}
				}
				all.msgs = rest
			}
			ok()
		case name == "EXPUNGE":
			in := func(uint32) bool { return true }
			if uidMode {
				in = parseSet(imap.AsString(args[0]), 1<<31)
			}
			var keep []*fmsg
			gone := map[string]bool{}
			for _, m := range sel.msgs {
				if !(m.flags[`\Deleted`] && in(m.uid)) {
					keep = append(keep, m)
				} else {
					gone[string(m.raw)] = true
				}
			}
			sel.msgs = keep
			// Gmail (default settings): expunging from a label only archives the
			// message, it stays in All Mail; only Trash deletes it for good.
			if all := f.allMail(); f.gmail && all != nil && sel.attr == `\Trash` {
				var rest []*fmsg
				for _, m := range all.msgs {
					if !gone[string(m.raw)] {
						rest = append(rest, m)
					}
				}
				all.msgs = rest
			}
			ok()
		default:
			out("%s BAD unknown command %s", tag, name)
		}
		f.mu.Unlock()
		w.Flush()
	}
}

func keysOf(m map[string]bool) []string {
	var out []string
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	return out
}

func evalSearch(args []any, m *fmsg) ([]any, bool) {
	if len(args) == 0 {
		return args, true
	}
	key := strings.ToUpper(imap.AsString(args[0]))
	switch key {
	case "ALL":
		return args[1:], true
	case "OR":
		rest, a := evalSearch(args[1:], m)
		rest, b := evalSearch(rest, m)
		return rest, a || b
	case "UID":
		return args[2:], parseSet(imap.AsString(args[1]), 1<<31)(m.uid)
	case "X-GM-THRID":
		return args[2:], imap.AsString(args[1]) == gmThread(m.raw)
	case "X-GM-MSGID":
		return args[2:], imap.AsString(args[1]) == gmMsgID(m.raw)
	case "X-GM-RAW":
		return args[2:], bytes.Contains(bytes.ToLower(m.raw), bytes.ToLower([]byte(imap.AsString(args[1]))))
	case "TEXT":
		return args[2:], bytes.Contains(bytes.ToLower(m.raw), bytes.ToLower([]byte(imap.AsString(args[1]))))
	case "HEADER":
		msg, err := mail.ReadMessage(bytes.NewReader(m.raw))
		if err != nil {
			return args[3:], false
		}
		return args[3:], strings.Contains(strings.ToLower(msg.Header.Get(imap.AsString(args[1]))), strings.ToLower(imap.AsString(args[2])))
	}
	return nil, false
}

var reSection = regexp.MustCompile(`^BODY(?:\.PEEK)?\[([^\]]*)\](?:<(\d+)\.(\d+)>)?$`)

func fetchItems(m *fmsg, items []any, uidMode bool) string {
	var parts []string
	hasUID := false
	for _, it := range items {
		s := imap.AsString(it)
		u := strings.ToUpper(s)
		switch {
		case u == "UID":
			hasUID = true
			parts = append(parts, fmt.Sprintf("UID %d", m.uid))
		case u == "FLAGS":
			parts = append(parts, "FLAGS ("+strings.Join(keysOf(m.flags), " ")+")")
		case u == "INTERNALDATE":
			parts = append(parts, `INTERNALDATE "`+m.date.Format("02-Jan-2006 15:04:05 -0700")+`"`)
		case u == "ENVELOPE":
			parts = append(parts, "ENVELOPE "+envelope(m.raw))
		case u == "BODYSTRUCTURE":
			parts = append(parts, "BODYSTRUCTURE "+msgTree(m.raw).structure())
		case u == "X-GM-THRID":
			parts = append(parts, "X-GM-THRID "+gmThread(m.raw))
		case u == "X-GM-MSGID":
			parts = append(parts, "X-GM-MSGID "+gmMsgID(m.raw))
		case reSection.MatchString(u):
			sm := reSection.FindStringSubmatch(u)
			sec := sm[1]
			var data string
			switch {
			case strings.HasPrefix(sec, "HEADER.FIELDS"):
				msg, _ := mail.ReadMessage(bytes.NewReader(m.raw))
				for _, fl := range regexp.MustCompile(`[A-Z0-9-]+`).FindAllString(strings.TrimPrefix(sec, "HEADER.FIELDS"), -1) {
					if v := msg.Header.Get(fl); v != "" {
						data += fl + ": " + v + "\r\n"
					}
				}
				data += "\r\n"
			case sec == "":
				data = string(m.raw)
			default:
				p := msgTree(m.raw).section(sec)
				if p != nil {
					data = string(p.body)
				}
			}
			if sm[2] != "" {
				off, _ := strconv.Atoi(sm[2])
				n, _ := strconv.Atoi(sm[3])
				if off > len(data) {
					off = len(data)
				}
				data = data[off:min(len(data), off+n)]
				sec += "]<" + sm[2]
				parts = append(parts, fmt.Sprintf("BODY[%s> {%d}\r\n%s", sec, len(data), data))
			} else {
				parts = append(parts, fmt.Sprintf("BODY[%s] {%d}\r\n%s", sec, len(data), data))
			}
			if !strings.Contains(u, "PEEK") {
				m.flags[`\Seen`] = true
			}
		}
	}
	if uidMode && !hasUID {
		parts = append([]string{fmt.Sprintf("UID %d", m.uid)}, parts...)
	}
	return strings.Join(parts, " ")
}

// imapReader parses a client command line with the response tokenizer.
type imapReader struct{ r *bufio.Reader }

func (p *imapReader) values() ([]any, error) {
	// Reuse imap's parser by framing the command as an untagged response.
	var buf bytes.Buffer
	buf.WriteString("* X ")
	io.Copy(&buf, p.r)
	resp, err := imap.ParseResponse(buf.Bytes())
	if err != nil {
		return nil, err
	}
	return resp.Fields, nil
}

// ---- fake SMTP ----

type fakeSMTP struct {
	mu   sync.Mutex
	msgs []string
	rcpt [][]string
}

func (f *fakeSMTP) serve(ln net.Listener, user, pass string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			br := bufio.NewReader(c)
			out := func(s string) { fmt.Fprint(c, s+"\r\n") }
			out("220 fake ESMTP")
			var rcpts []string
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				line = strings.TrimRight(line, "\r\n")
				up := strings.ToUpper(line)
				switch {
				case strings.HasPrefix(up, "EHLO"):
					out("250-fake\r\n250 AUTH PLAIN")
				case strings.HasPrefix(up, "AUTH PLAIN "):
					b, _ := base64.StdEncoding.DecodeString(line[11:])
					if string(b) == "\x00"+user+"\x00"+pass {
						out("235 ok")
					} else {
						out("535 bad")
					}
				case strings.HasPrefix(up, "MAIL FROM"):
					out("250 ok")
				case strings.HasPrefix(up, "RCPT TO:"):
					rcpts = append(rcpts, strings.Trim(line[8:], "<>"))
					out("250 ok")
				case up == "DATA":
					out("354 go")
					var data strings.Builder
					for {
						l, err := br.ReadString('\n')
						if err != nil {
							return
						}
						if l == ".\r\n" {
							break
						}
						data.WriteString(l)
					}
					f.mu.Lock()
					f.msgs = append(f.msgs, data.String())
					f.rcpt = append(f.rcpt, rcpts)
					f.mu.Unlock()
					out("250 queued")
				case up == "QUIT":
					out("221 bye")
					return
				default:
					out("250 ok")
				}
			}
		}(c)
	}
}

// gmMsgID mimics Gmail's X-GM-MSGID: the same id for every copy of a message.
func gmMsgID(raw []byte) string {
	return strconv.FormatUint(uint64(crc32.ChecksumIEEE(raw)), 10)
}

// gmThread mimics Gmail's X-GM-THRID: one id per conversation (root Message-ID).
func gmThread(raw []byte) string {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return "1"
	}
	root := msg.Header.Get("Message-Id")
	if refs := strings.Fields(msg.Header.Get("References")); len(refs) > 0 {
		root = refs[0]
	} else if irt := msg.Header.Get("In-Reply-To"); irt != "" {
		root = irt
	}
	return strconv.FormatUint(uint64(crc32.ChecksumIEEE([]byte(strings.TrimSpace(root)))), 10)
}

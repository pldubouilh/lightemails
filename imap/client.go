package imap

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Client is a single IMAP connection. It is not safe for concurrent use.
type Client struct {
	conn    net.Conn
	r       *reader
	w       *bufio.Writer
	tagN    int
	Timeout time.Duration
	Caps    map[string]bool

	Selected    string
	Exists      uint32
	UIDValidity uint32
	UIDNext     uint32
	LastUsed    time.Time
}

const (
	maxCommandTime = 5 * time.Minute
	maxUntagged    = 200_000
)

// StatusError is a NO/BAD answer from the server (the connection is fine).
type StatusError struct {
	Kind, Text string
}

func (e *StatusError) Error() string { return "imap: " + e.Kind + " " + e.Text }

// IsStatusError reports whether err is a server NO/BAD (vs. a network error).
func IsStatusError(err error) bool {
	var se *StatusError
	return errors.As(err, &se)
}

// Literal marks a command argument that must be sent as a synchronizing literal.
type Literal []byte

// Dial connects with implicit TLS (starttls=false) or STARTTLS. Plaintext
// sessions are never allowed. roots nil means the system CA pool.
func Dial(addr string, starttls bool, timeout time.Duration, roots *x509.CertPool) (*Client, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	tcfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: roots}
	d := &net.Dialer{Timeout: timeout}
	var conn net.Conn
	if starttls {
		conn, err = d.Dial("tcp", addr)
	} else {
		conn, err = tls.DialWithDialer(d, "tcp", addr, tcfg)
	}
	if err != nil {
		return nil, err
	}
	c := &Client{Timeout: timeout, LastUsed: time.Now()}
	c.setConn(conn)
	conn.SetDeadline(time.Now().Add(timeout))
	greet, err := c.r.ReadResponse()
	if err != nil {
		conn.Close()
		return nil, err
	}
	if greet.Kind != "OK" && greet.Kind != "PREAUTH" {
		conn.Close()
		return nil, fmt.Errorf("imap: bad greeting: %s %s", greet.Kind, greet.Text)
	}
	if starttls {
		if _, err := c.Execute("STARTTLS"); err != nil {
			conn.Close()
			return nil, err
		}
		tc := tls.Client(conn, tcfg)
		if err := tc.Handshake(); err != nil {
			conn.Close()
			return nil, err
		}
		c.setConn(tc)
	}
	if err := c.Capability(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) setConn(conn net.Conn) {
	c.conn = conn
	c.r = &reader{r: bufio.NewReaderSize(conn, 64<<10)}
	c.w = bufio.NewWriter(conn)
}

// Close closes the connection without LOGOUT.
func (c *Client) Close() error { return c.conn.Close() }

// Logout says goodbye politely and closes.
func (c *Client) Logout() {
	c.conn.SetDeadline(time.Now().Add(5 * time.Second))
	c.Execute("LOGOUT")
	c.conn.Close()
}

// Quote renders s as an IMAP string argument: quoted when safe, otherwise a literal.
func Quote(s string) any {
	if len(s) > 1000 || strings.ContainsAny(s, "\r\n\x00") {
		return Literal(s)
	}
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return Literal(s)
		}
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func (c *Client) handleUntagged(r *Response) {
	switch r.Kind {
	case "EXISTS":
		c.Exists = r.Num
	case "EXPUNGE":
		if c.Exists > 0 {
			c.Exists--
		}
	case "OK":
		if code, arg := respCode(r.Text); code != "" {
			switch code {
			case "UIDVALIDITY":
				n, _ := strconv.ParseUint(arg, 10, 32)
				c.UIDValidity = uint32(n)
			case "UIDNEXT":
				n, _ := strconv.ParseUint(arg, 10, 32)
				c.UIDNext = uint32(n)
			}
		}
	case "CAPABILITY":
		c.parseCaps(r.Text)
	}
}

// respCode extracts "[CODE arg]" from a status text.
func respCode(text string) (code, arg string) {
	if !strings.HasPrefix(text, "[") {
		return "", ""
	}
	end := strings.IndexByte(text, ']')
	if end < 0 {
		return "", ""
	}
	inner := text[1:end]
	code, arg, _ = strings.Cut(inner, " ")
	return strings.ToUpper(code), arg
}

func (c *Client) parseCaps(text string) {
	c.Caps = map[string]bool{}
	for _, f := range strings.Fields(text) {
		c.Caps[strings.ToUpper(f)] = true
	}
}

// Execute sends a command built from args (strings are written verbatim,
// Literal values are sent as synchronizing literals) and returns the
// untagged responses received before the tagged completion.
func (c *Client) Execute(args ...any) ([]*Response, error) {
	c.tagN++
	tag := "A" + strconv.Itoa(c.tagN)
	c.LastUsed = time.Now()
	// idle timeout per response, plus an overall cap per command
	hardStop := time.Now().Add(maxCommandTime)
	extend := func() {
		d := time.Now().Add(c.Timeout)
		if d.After(hardStop) {
			d = hardStop
		}
		c.conn.SetDeadline(d)
	}
	extend()
	var untagged []*Response

	c.w.WriteString(tag)
	for _, a := range args {
		c.w.WriteByte(' ')
		switch v := a.(type) {
		case string:
			c.w.WriteString(v)
		case Literal:
			fmt.Fprintf(c.w, "{%d}\r\n", len(v))
			if err := c.w.Flush(); err != nil {
				return nil, err
			}
			// wait for the continuation request
			for {
				r, err := c.r.ReadResponse()
				if err != nil {
					return nil, err
				}
				if r.Tag == "+" {
					break
				}
				if r.Tag == tag {
					return nil, &StatusError{r.Kind, r.Text}
				}
				c.handleUntagged(r)
				untagged = append(untagged, r)
			}
			extend()
			c.w.Write(v)
		default:
			return nil, fmt.Errorf("imap: bad argument type %T", a)
		}
	}
	c.w.WriteString("\r\n")
	if err := c.w.Flush(); err != nil {
		return nil, err
	}
	for {
		r, err := c.r.ReadResponse()
		if err != nil {
			return nil, err
		}
		extend()
		if len(untagged) > maxUntagged {
			return nil, errors.New("imap: too many responses")
		}
		switch {
		case r.Tag == tag:
			if r.Kind != "OK" {
				return untagged, &StatusError{r.Kind, r.Text}
			}
			if code, arg := respCode(r.Text); code == "CAPABILITY" {
				c.parseCaps(arg)
			}
			return untagged, nil
		case r.Tag == "*":
			if r.Kind == "BYE" && args[0] != "LOGOUT" {
				return untagged, fmt.Errorf("imap: server closed connection: %s", r.Text)
			}
			c.handleUntagged(r)
			untagged = append(untagged, r)
		case r.Tag == "+":
			// a continuation we never ask for: cancel it with an empty line
			c.w.WriteString("\r\n")
			if err := c.w.Flush(); err != nil {
				return nil, err
			}
		default:
			return untagged, fmt.Errorf("imap: unexpected tag %q", r.Tag)
		}
	}
}

// Capability refreshes c.Caps.
func (c *Client) Capability() error {
	_, err := c.Execute("CAPABILITY")
	return err
}

// Login authenticates with a password.
func (c *Client) Login(user, pass string) error {
	if c.Caps["LOGINDISABLED"] {
		return errors.New("imap: server disabled LOGIN")
	}
	if _, err := c.Execute("LOGIN", Quote(user), Quote(pass)); err != nil {
		return err
	}
	return c.Capability()
}

// Mailbox is a LIST entry.
type Mailbox struct {
	Name  string
	Attrs []string
}

// List returns all mailboxes.
func (c *Client) List() ([]Mailbox, error) {
	cmd := []any{"LIST", `""`, `"*"`}
	if c.Caps["SPECIAL-USE"] && c.Caps["LIST-EXTENDED"] {
		cmd = append(cmd, "RETURN", "(SPECIAL-USE)")
	}
	rs, err := c.Execute(cmd...)
	if err != nil {
		return nil, err
	}
	var out []Mailbox
	for _, r := range rs {
		if r.Kind != "LIST" || len(r.Fields) < 3 {
			continue
		}
		mb := Mailbox{Name: AsString(r.Fields[2])}
		for _, a := range AsList(r.Fields[0]) {
			mb.Attrs = append(mb.Attrs, AsString(a))
		}
		out = append(out, mb)
	}
	return out, nil
}

// Select opens a mailbox read-write. If it is already selected, a NOOP is
// issued instead so that EXISTS is up to date.
func (c *Client) Select(name string) error {
	if c.Selected == name {
		_, err := c.Execute("NOOP")
		return err
	}
	c.Selected = ""
	c.Exists, c.UIDNext, c.UIDValidity = 0, 0, 0
	if _, err := c.Execute("SELECT", Quote(name)); err != nil {
		return err
	}
	c.Selected = name
	return nil
}

// Status is the result of a STATUS command.
type Status struct {
	Messages, Unseen, UIDNext, UIDValidity uint32
}

// Status queries a mailbox without selecting it.
func (c *Client) Status(name string) (*Status, error) {
	rs, err := c.Execute("STATUS", Quote(name), "(MESSAGES UNSEEN UIDNEXT UIDVALIDITY)")
	if err != nil {
		return nil, err
	}
	st := &Status{}
	for _, r := range rs {
		if r.Kind != "STATUS" || len(r.Fields) < 2 {
			continue
		}
		l := AsList(r.Fields[1])
		for i := 0; i+1 < len(l); i += 2 {
			n := uint32(AsNum(l[i+1]))
			switch strings.ToUpper(AsString(l[i])) {
			case "MESSAGES":
				st.Messages = n
			case "UNSEEN":
				st.Unseen = n
			case "UIDNEXT":
				st.UIDNext = n
			case "UIDVALIDITY":
				st.UIDValidity = n
			}
		}
	}
	return st, nil
}

// UIDSearch runs UID SEARCH with the given criteria and returns UIDs.
func (c *Client) UIDSearch(criteria ...any) ([]uint32, error) {
	rs, err := c.Execute(append([]any{"UID", "SEARCH"}, criteria...)...)
	if err != nil {
		return nil, err
	}
	var out []uint32
	for _, r := range rs {
		if r.Kind != "SEARCH" {
			continue
		}
		for _, f := range r.Fields {
			if n, err := strconv.ParseUint(AsString(f), 10, 32); err == nil {
				out = append(out, uint32(n))
			}
		}
	}
	return out, nil
}

// Fetch runs FETCH (seq set) or UID FETCH (uid=true) and returns one map per message.
func (c *Client) Fetch(uid bool, set, items string) ([]map[string]any, error) {
	cmd := []any{"FETCH", set, items}
	if uid {
		cmd = append([]any{"UID"}, cmd...)
	}
	rs, err := c.Execute(cmd...)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, r := range rs {
		if r.Kind == "FETCH" {
			m := FetchMap(r)
			if uid && m["UID"] == nil {
				continue // unsolicited flag update without UID
			}
			out = append(out, m)
		}
	}
	return out, nil
}

// Store changes flags, e.g. Store("1,2", "+FLAGS.SILENT", `(\Seen)`).
func (c *Client) Store(uidSet, op, flags string) error {
	_, err := c.Execute("UID", "STORE", uidSet, op, flags)
	return err
}

// Move moves messages to another mailbox (MOVE, or COPY+delete fallback).
func (c *Client) Move(uidSet, dest string) error {
	if c.Caps["MOVE"] {
		_, err := c.Execute("UID", "MOVE", uidSet, Quote(dest))
		return err
	}
	if _, err := c.Execute("UID", "COPY", uidSet, Quote(dest)); err != nil {
		return err
	}
	return c.Expunge(uidSet)
}

// Expunge permanently removes the given messages.
func (c *Client) Expunge(uidSet string) error {
	if err := c.Store(uidSet, "+FLAGS.SILENT", `(\Deleted)`); err != nil {
		return err
	}
	if c.Caps["UIDPLUS"] {
		_, err := c.Execute("UID", "EXPUNGE", uidSet)
		return err
	}
	// Plain EXPUNGE removes every \Deleted message: only do it when that is
	// exactly what we flagged, never other clients' pending deletions.
	ours := map[uint32]bool{}
	for _, f := range strings.Split(uidSet, ",") {
		n, _ := strconv.ParseUint(f, 10, 32)
		ours[uint32(n)] = true
	}
	deleted, err := c.UIDSearch("DELETED")
	if err != nil {
		return err
	}
	for _, u := range deleted {
		if !ours[u] {
			c.Store(uidSet, "-FLAGS.SILENT", `(\Deleted)`)
			return errors.New("server lacks UIDPLUS and other messages in this folder are marked deleted; refusing to expunge them")
		}
	}
	_, err = c.Execute("EXPUNGE")
	return err
}

// Append stores a message in a mailbox with the given flags (e.g. `(\Seen)`).
func (c *Client) Append(mailbox, flags string, msg []byte) error {
	_, err := c.Execute("APPEND", Quote(mailbox), flags, Literal(msg))
	return err
}

// Noop pings the server.
func (c *Client) Noop() error {
	_, err := c.Execute("NOOP")
	return err
}

// UIDSet formats a list of UIDs as "1,2,3".
func UIDSet(uids []uint32) string {
	parts := make([]string, len(uids))
	for i, u := range uids {
		parts[i] = strconv.FormatUint(uint64(u), 10)
	}
	return strings.Join(parts, ",")
}

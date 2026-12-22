package main

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"

	"github.com/pldubouilh/lightemails/imap"
)

// Draft is what the composer posts.
type Draft struct {
	To         string   `json:"to"`
	Cc         string   `json:"cc"`
	Bcc        string   `json:"bcc"`
	Subject    string   `json:"subject"`
	Text       string   `json:"text"`
	InReplyTo  string   `json:"inReplyTo"`
	References []string `json:"references"`
	DraftUID   uint32   `json:"draftUid"`
	// FoldQuote adds an HTML version to replies so that mail clients fold the
	// quoted history. Drafts are always plain text.
	FoldQuote bool `json:"foldQuote"`
	// Attachments carry their bytes (base64 in JSON) or point at a part of a
	// message already on the server (forwarded mail, a reopened draft).
	Attachments []DraftAttachment `json:"attachments"`
}

type DraftAttachment struct {
	Name string     `json:"name"`
	Type string     `json:"type"`
	Data []byte     `json:"data,omitempty"`
	Src  *AttachSrc `json:"src,omitempty"`
}

type AttachSrc struct {
	Box  string `json:"box"`
	UID  uint32 `json:"uid"`
	Part string `json:"part"`
}

const (
	maxAttachments    = 50
	maxAttachBytes    = 25 << 20 // total, like Gmail
	maxComposeRequest = maxAttachBytes/3*4 + 4<<20
)

// resolveAttachments fetches server-side sources and enforces the limits.
func (s *Store) resolveAttachments(d *Draft) error {
	if len(d.Attachments) > maxAttachments {
		return &httpError{413, fmt.Sprintf("at most %d attachments", maxAttachments)}
	}
	total := 0
	for i := range d.Attachments {
		a := &d.Attachments[i]
		if a.Src != nil {
			if !validBox(a.Src.Box) || a.Src.UID == 0 {
				return &httpError{400, "bad attachment source"}
			}
			data, info, err := s.Attachment(a.Src.Box, a.Src.UID, a.Src.Part)
			if err != nil {
				return fmt.Errorf("attachment %q: %w", a.Name, err)
			}
			a.Data = data
			if a.Name == "" {
				a.Name = info.Name
			}
			if a.Type == "" {
				a.Type = info.Type
			}
			a.Src = nil
		}
		total += len(a.Data)
		if total > maxAttachBytes {
			return &httpError{413, "attachments exceed 25 MB in total"}
		}
	}
	return nil
}

func attachName(n string) string {
	n = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '"' {
			return -1
		}
		return r
	}, n)
	n = cleanHeader(n)
	if r := []rune(n); len(r) > 200 {
		n = string(r[:200])
	}
	if n == "" || n == "." || n == ".." {
		n = "attachment"
	}
	return n
}

func attachType(t string) string {
	mt, _, err := mime.ParseMediaType(t)
	if err != nil || strings.Count(mt, "/") != 1 || strings.HasPrefix(mt, "multipart/") || strings.HasPrefix(mt, "message/") {
		return "application/octet-stream"
	}
	return mt
}

func parseAddrList(field, s string) ([]*mail.Address, error) {
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), ",;"))
	if s == "" {
		return nil, nil
	}
	s = strings.ReplaceAll(s, ";", ",")
	l, err := mail.ParseAddressList(s)
	if err != nil {
		return nil, &httpError{400, fmt.Sprintf("invalid %s address: %v", field, err)}
	}
	return l, nil
}

func joinAddrs(l []*mail.Address) string {
	parts := make([]string, len(l))
	for i, a := range l {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func cleanHeader(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func validMsgID(s string) bool {
	return len(s) > 2 && len(s) < 500 && s[0] == '<' && s[len(s)-1] == '>' && !strings.ContainsAny(s[1:len(s)-1], "<> \t\r\n")
}

// buildMessage renders an RFC 5322 message: plain text, plus a generated HTML
// alternative for replies if FoldQuote is set. Bcc is never written into the
// message; recipients returns the SMTP envelope list.
func buildMessage(cfg *Config, d *Draft, isDraft bool) (msg []byte, recipients []string, err error) {
	to, err := parseAddrList("To", d.To)
	if err != nil {
		return nil, nil, err
	}
	cc, err := parseAddrList("Cc", d.Cc)
	if err != nil {
		return nil, nil, err
	}
	bcc, err := parseAddrList("Bcc", d.Bcc)
	if err != nil {
		return nil, nil, err
	}
	if !isDraft && len(to)+len(cc)+len(bcc) == 0 {
		return nil, nil, &httpError{400, "no recipients"}
	}
	for _, l := range [][]*mail.Address{to, cc, bcc} {
		for _, a := range l {
			recipients = append(recipients, a.Address)
		}
	}
	from := &mail.Address{Name: cfg.Name, Address: cfg.Email}
	domain := "localhost"
	if i := strings.LastIndexByte(cfg.Email, '@'); i >= 0 {
		domain = cfg.Email[i+1:]
	}

	var b bytes.Buffer
	h := func(k, v string) {
		if v != "" {
			b.WriteString(k + ": " + v + "\r\n")
		}
	}
	h("From", from.String())
	h("To", joinAddrs(to))
	h("Cc", joinAddrs(cc))
	if isDraft {
		h("Bcc", joinAddrs(bcc)) // kept only in the private draft copy
	}
	h("Subject", mime.QEncoding.Encode("utf-8", cleanHeader(d.Subject)))
	h("Date", time.Now().Format(time.RFC1123Z))
	h("Message-ID", "<"+randomString(18)+"@"+domain+">")
	if irt := strings.TrimSpace(d.InReplyTo); validMsgID(irt) {
		h("In-Reply-To", irt)
	}
	var refs []string
	for _, r := range d.References {
		if r = strings.TrimSpace(r); validMsgID(r) {
			refs = append(refs, r)
		}
	}
	if len(refs) > 0 {
		if len(refs) > 30 { // keep the root and the most recent ones
			refs = append(refs[:1], refs[len(refs)-29:]...)
		}
		h("References", strings.Join(refs, "\r\n "))
	}
	h("MIME-Version", "1.0")
	boundary := ""
	if len(d.Attachments) > 0 {
		boundary = "le-" + randomString(24)
		h("Content-Type", `multipart/mixed; boundary="`+boundary+`"`)
		b.WriteString("\r\n--" + boundary + "\r\n")
	}
	writeText := func(subtype, body string) { // writes to a bytes.Buffer cannot fail
		b.WriteString("Content-Type: text/" + subtype + "; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
		qp := quotedprintable.NewWriter(&b)
		qp.Write([]byte(strings.ReplaceAll(body, "\n", "\r\n")))
		qp.Close()
		b.WriteString("\r\n")
	}
	text := strings.ReplaceAll(d.Text, "\r\n", "\n")
	htmlBody := ""
	if d.FoldQuote && !isDraft {
		htmlBody = replyHTML(text)
	}
	if htmlBody == "" {
		writeText("plain", text)
	} else {
		alt := "le-" + randomString(24)
		b.WriteString(`Content-Type: multipart/alternative; boundary="` + alt + "\"\r\n\r\n--" + alt + "\r\n")
		writeText("plain", text)
		b.WriteString("--" + alt + "\r\n")
		writeText("html", htmlBody)
		b.WriteString("--" + alt + "--\r\n")
	}
	for _, a := range d.Attachments {
		name := attachName(a.Name)
		ct := mime.FormatMediaType(attachType(a.Type), map[string]string{"name": name})
		cd := mime.FormatMediaType("attachment", map[string]string{"filename": name})
		if ct == "" || cd == "" {
			ct, cd = "application/octet-stream", "attachment"
		}
		b.WriteString("--" + boundary + "\r\nContent-Type: " + ct + "\r\nContent-Disposition: " + cd + "\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		enc := base64.StdEncoding.EncodeToString(a.Data)
		for len(enc) > 76 {
			b.WriteString(enc[:76] + "\r\n")
			enc = enc[76:]
		}
		if enc != "" {
			b.WriteString(enc + "\r\n")
		}
	}
	if boundary != "" {
		b.WriteString("--" + boundary + "--\r\n")
	}
	return b.Bytes(), recipients, nil
}

// smtpSend delivers msg via the configured SMTP server (TLS only).
func (s *Store) smtpSend(msg []byte, recipients []string) error {
	cfg := s.cfg
	host, _, err := net.SplitHostPort(cfg.SMTP)
	if err != nil {
		return err
	}
	tcfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: s.roots}
	d := &net.Dialer{Timeout: 30 * time.Second}
	var conn net.Conn
	if cfg.SMTPStartTLS {
		conn, err = d.Dial("tcp", cfg.SMTP)
	} else {
		conn, err = tls.DialWithDialer(d, "tcp", cfg.SMTP, tcfg)
	}
	if err != nil {
		return fmt.Errorf("SMTP connect: %w", err)
	}
	conn.SetDeadline(time.Now().Add(2 * time.Minute))
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("SMTP: %w", err)
	}
	defer c.Close()
	if err := c.Hello("localhost"); err != nil {
		return err
	}
	if cfg.SMTPStartTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("SMTP server does not offer STARTTLS; refusing to send in plaintext")
		}
		if err := c.StartTLS(tcfg); err != nil {
			return fmt.Errorf("SMTP STARTTLS: %w", err)
		}
	}
	sec, err := s.vault.get()
	if err != nil {
		return err
	}
	if err := c.Auth(smtp.PlainAuth("", cfg.User, sec.Password, host)); err != nil {
		return fmt.Errorf("SMTP auth: %w", err)
	}
	if err := c.Mail(cfg.Email); err != nil {
		return fmt.Errorf("SMTP MAIL FROM: %w", err)
	}
	for _, r := range recipients {
		if err := c.Rcpt(r); err != nil {
			return fmt.Errorf("SMTP recipient %s: %w", r, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("SMTP: %w", err)
	}
	return c.Quit()
}

func (s *Store) saveSent() bool {
	switch s.cfg.SaveSent {
	case "yes", "true", "1":
		return true
	case "no", "false", "0":
		return false
	}
	return !s.isGmail() // Gmail stores sent mail itself
}

// Send delivers a draft, files it in Sent and removes the replaced draft.
func (s *Store) Send(d *Draft) error {
	if err := s.resolveAttachments(d); err != nil {
		return err
	}
	msg, rcpts, err := buildMessage(s.cfg, d, false)
	if err != nil {
		return err
	}
	if err := s.smtpSend(msg, rcpts); err != nil {
		return err
	}
	if s.saveSent() {
		if err := s.Append("sent", `(\Seen)`, msg); err != nil && !errors.Is(err, errBadBox) {
			return fmt.Errorf("sent, but could not save to the Sent folder: %v", err)
		}
	}
	if irt := strings.TrimSpace(d.InReplyTo); validMsgID(irt) {
		s.markAnswered(irt) // best effort
	}
	if d.DraftUID > 0 {
		if err := s.Delete("drafts", []uint32{d.DraftUID}); err != nil {
			return fmt.Errorf("sent, but could not remove the draft: %v", err)
		}
	}
	return nil
}

// markAnswered flags the inbox message we replied to as \Answered.
func (s *Store) markAnswered(msgID string) {
	err := s.with(func(c *imap.Client) error {
		if err := c.Select("INBOX"); err != nil {
			return err
		}
		uids, err := c.UIDSearch("HEADER", "Message-ID", imap.Quote(msgID))
		if err != nil || len(uids) == 0 {
			return err
		}
		return c.Store(imap.UIDSet(uids), "+FLAGS.SILENT", `(\Answered)`)
	})
	if err != nil {
		log.Printf("mark answered: %v", err)
	}
}

// SaveDraft appends the draft to the Drafts folder (replacing DraftUID).
func (s *Store) SaveDraft(d *Draft) error {
	if err := s.resolveAttachments(d); err != nil {
		return err
	}
	msg, _, err := buildMessage(s.cfg, d, true)
	if err != nil {
		return err
	}
	if err := s.Append("drafts", `(\Draft \Seen)`, msg); err != nil {
		return err
	}
	if d.DraftUID > 0 {
		return s.Delete("drafts", []uint32{d.DraftUID})
	}
	return nil
}

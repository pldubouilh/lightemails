package main

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strconv"
	"strings"
	"testing"
)

type env struct {
	t     *testing.T
	imap  *fakeIMAP
	smtp  *fakeSMTP
	srv   *server
	host  string
	token string
}

func setup(t *testing.T) *env {
	cert, pool := testCert(t)
	tcfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	iln, err := tls.Listen("tcp", "127.0.0.1:0", tcfg)
	if err != nil {
		t.Fatal(err)
	}
	sln, _ := tls.Listen("tcp", "127.0.0.1:0", tcfg)
	t.Cleanup(func() { iln.Close(); sln.Close() })

	fi := &fakeIMAP{user: "me@example.com", pass: "secret", boxes: []*fbox{
		{name: "INBOX", uidNext: 1}, {name: "Sent", attr: `\Sent`, uidNext: 1},
		{name: "Drafts", attr: `\Drafts`, uidNext: 1}, {name: "Junk", attr: `\Junk`, uidNext: 1},
		{name: "Trash", attr: `\Trash`, uidNext: 1},
	}}
	fs := &fakeSMTP{}
	go fi.serve(t, iln)
	go fs.serve(sln, "me@example.com", "secret")

	sealed, err := sealSecrets(testInstancePass, &Secrets{Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Email: "me@example.com", Name: "Me Myself", User: "me@example.com", Sealed: sealed,
		IMAP: iln.Addr().String(), SMTP: sln.Addr().String(), Listen: "127.0.0.1:8025", SaveSent: "yes"}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	st := newStore(cfg)
	st.roots = pool
	t.Cleanup(st.Close)
	e := &env{t: t, imap: fi, smtp: fs, srv: newServer(cfg, st, "8025"), host: "127.0.0.1:8025"}
	var u struct{ Token string }
	e.json("POST", "/api/unlock", `{"password":"`+testInstancePass+`"}`, &u)
	if len(u.Token) < 40 {
		t.Fatalf("bad token %q", u.Token)
	}
	e.token = u.Token
	return e
}

const testInstancePass = "correct horse battery"

func (e *env) do(method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = e.host
	req.Header.Set("X-LE", "1")
	if e.token != "" {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	rr := httptest.NewRecorder()
	e.srv.ServeHTTP(rr, req)
	return rr
}

func (e *env) json(method, path, body string, out any) {
	e.t.Helper()
	rr := e.do(method, path, body, nil)
	if rr.Code != 200 {
		e.t.Fatalf("%s %s: %d %s", method, path, rr.Code, rr.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(rr.Body.Bytes(), out); err != nil {
			e.t.Fatalf("%s %s: %v", method, path, err)
		}
	}
}

const (
	mailA1 = `From: Alice Lindqvist <alice@example.org>
To: Me Myself <me@example.com>
Subject: =?utf-8?q?Caf=C3=A9_tomorrow=3F?=
Date: Mon, 07 Dec 2026 10:00:00 +0100
Message-ID: <a1@example.org>
Content-Type: text/plain; charset=utf-8

Hi, coffee tomorrow?
`
	mailM1 = `From: Me Myself <me@example.com>
To: Alice Lindqvist <alice@example.org>
Subject: Re: =?utf-8?q?Caf=C3=A9_tomorrow=3F?=
Date: Mon, 07 Dec 2026 11:00:00 +0100
Message-ID: <m1@example.com>
In-Reply-To: <a1@example.org>
References: <a1@example.org>
Content-Type: text/plain; charset=utf-8

Sure! 10am?

On Mon, Alice wrote:
> Hi, coffee tomorrow?
`
	mailA2 = `From: Alice Lindqvist <alice@example.org>
To: Me Myself <me@example.com>
Cc: Bob <bob@example.org>
Subject: Re: =?utf-8?q?Caf=C3=A9_tomorrow=3F?=
Date: Mon, 07 Dec 2026 12:00:00 +0100
Message-ID: <a2@example.org>
In-Reply-To: <m1@example.com>
References: <a1@example.org> <m1@example.com>
Content-Type: text/plain; charset=utf-8

Perfect, see you there.
`
	mailNews = `From: =?iso-8859-1?q?Le_Caf=E9?= <news@cafe.example>
To: me@example.com
Subject: Weekly newsletter
Date: Tue, 08 Dec 2026 09:00:00 +0100
Message-ID: <n1@cafe.example>
MIME-Version: 1.0
Content-Type: text/html; charset=iso-8859-1
Content-Transfer-Encoding: base64

` // body appended in test
	mailAtt = `From: Carol <carol@example.net>
To: me@example.com
Subject: The report
Date: Tue, 08 Dec 2026 13:00:00 +0100
Message-ID: <c1@example.net>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="XYZ"

--XYZ
Content-Type: text/plain; charset=utf-8
Content-Transfer-Encoding: quoted-printable

Here is the r=C3=A9port, see attached.
--XYZ
Content-Type: application/pdf; name="report.pdf"
Content-Disposition: attachment; filename="report.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQKJcOkw7zDtsOfCg==
--XYZ--
`
)

func TestEndToEnd(t *testing.T) {
	e := setup(t)
	newsHTML := "<html><head><style>p{}</style></head><body><p>Bonjour, caf\xe9 <b>gratuit</b>!</p><a href=\"https://cafe.example/x\">Read more</a></body></html>"
	uA1 := e.imap.add("INBOX", mailA1, `\Seen`)
	e.imap.add("Sent", mailM1, `\Seen`)
	uA2 := e.imap.add("INBOX", mailA2)
	uNews := e.imap.add("INBOX", mailNews+base64.StdEncoding.EncodeToString([]byte(newsHTML))+"\n")
	uAtt := e.imap.add("INBOX", mailAtt)

	var cfg struct {
		Email   string          `json:"email"`
		Folders map[string]bool `json:"folders"`
	}
	e.json("GET", "/api/config", "", &cfg)
	if !cfg.Folders["spam"] || !cfg.Folders["sent"] || cfg.Email != "me@example.com" {
		t.Fatalf("config: %+v", cfg)
	}

	var st struct {
		Unseen, UIDNext int
		Folders         map[string]FolderCounts
	}
	e.json("GET", "/api/status", "", &st)
	if st.Unseen != 3 || st.UIDNext != 5 || st.Folders["inbox"].Unseen != 3 || st.Folders["drafts"].Messages != 0 {
		t.Fatalf("status: %+v", st)
	}
	if _, ok := st.Folders["spam"]; !ok {
		t.Fatalf("spam counts missing: %+v", st)
	}

	var list ListResp
	e.json("GET", "/api/list?box=inbox", "", &list)
	if len(list.Threads) != 3 || list.Total != 4 || list.Cursor != nil {
		t.Fatalf("list: %+v", list)
	}
	if list.Threads[0].UID != uAtt || !list.Threads[0].Attachment || list.Threads[0].Subject != "The report" {
		t.Fatalf("row0: %+v", list.Threads[0])
	}
	conv := list.Threads[2]
	if conv.Count != 2 || conv.UID != uA2 || !conv.Unseen || conv.Subject != "Re: Café tomorrow?" || conv.From[0].Name != "Alice Lindqvist" {
		t.Fatalf("conversation row: %+v", conv)
	}
	if list.Threads[1].From[0].Name != "Le Café" {
		t.Fatalf("encoded name: %+v", list.Threads[1].From)
	}

	var th struct {
		Subject  string     `json:"subject"`
		Messages []*Message `json:"messages"`
	}
	e.json("GET", "/api/thread?box=inbox&uid="+strconv.Itoa(int(uA2)), "", &th)
	if len(th.Messages) != 3 {
		t.Fatalf("thread has %d messages", len(th.Messages))
	}
	if th.Messages[0].MessageID != "<a2@example.org>" || th.Messages[1].Box != "sent" || th.Messages[2].UID != uA1 {
		t.Fatalf("thread order: %s %s %d", th.Messages[0].MessageID, th.Messages[1].Box, th.Messages[2].UID)
	}
	if th.Messages[0].Text != "Perfect, see you there.\n" || th.Messages[0].Cc[0].Addr != "bob@example.org" {
		t.Fatalf("message: %+v", th.Messages[0])
	}

	var ms struct{ Messages []*Message }
	e.json("GET", "/api/messages?box=inbox&uids="+strconv.Itoa(int(uNews))+","+strconv.Itoa(int(uAtt)), "", &ms)
	if len(ms.Messages) != 2 {
		t.Fatalf("messages: %d", len(ms.Messages))
	}
	att, news := ms.Messages[0], ms.Messages[1]
	if !strings.Contains(news.HTML, "café") || !strings.Contains(news.Text, "Bonjour, café gratuit!") ||
		!strings.Contains(news.Text, "Read more <https://cafe.example/x>") || strings.Contains(news.Text, "p{}") {
		t.Fatalf("html message: text=%q html=%q", news.Text, news.HTML)
	}
	if att.Text != "Here is the réport, see attached.\n" && att.Text != "Here is the réport, see attached." {
		t.Fatalf("qp text: %q", att.Text)
	}
	if len(att.Attachments) != 1 || att.Attachments[0].Name != "report.pdf" || att.Attachments[0].Part != "2" {
		t.Fatalf("attachments: %+v", att.Attachments)
	}
	rr := e.do("GET", "/api/attachment?box=inbox&uid="+strconv.Itoa(int(uAtt))+"&part=2", "", nil)
	if rr.Code != 200 || !strings.HasPrefix(rr.Body.String(), "%PDF-1.4") ||
		rr.Header().Get("Content-Type") != "application/octet-stream" || !strings.Contains(rr.Header().Get("Content-Disposition"), "report.pdf") {
		t.Fatalf("attachment: %d %q %v", rr.Code, rr.Body.String(), rr.Header())
	}
	if e.imap.box("INBOX").msgs[3].flags[`\Seen`] {
		t.Fatal("fetching must not mark as seen")
	}

	// search
	e.json("GET", "/api/list?box=inbox&q=newsletter", "", &list)
	if len(list.Threads) != 1 || list.Threads[0].UID != uNews {
		t.Fatalf("search: %+v", list.Threads)
	}

	// recent
	var rec struct{ Keys, Unseen []string }
	e.json("GET", "/api/recent?n=2", "", &rec)
	if len(rec.Keys) != 2 || rec.Keys[0] != "inbox:"+strconv.Itoa(int(uAtt)) {
		t.Fatalf("recent: %v", rec.Keys)
	}
	for range 2 { // the second answer comes from the cached lists
		e.json("GET", "/api/recent?n=5000", "", &rec)
		if len(rec.Keys) != 5 || len(rec.Unseen) != 3 || !strings.Contains(strings.Join(rec.Keys, " "), "sent:1") {
			t.Fatalf("recent: %+v", rec)
		}
	}

	// flags
	e.json("POST", "/api/flags", `{"box":"inbox","uids":[`+strconv.Itoa(int(uA2))+`],"seen":true}`, nil)
	if !e.imap.box("INBOX").msgs[1].flags[`\Seen`] {
		t.Fatal("seen flag not set")
	}
	if e.json("GET", "/api/recent?n=5000", "", &rec); len(rec.Unseen) != 2 {
		t.Fatalf("recent after reading one: %+v", rec)
	}

	// draft then send it
	e.json("POST", "/api/draft", `{"to":"Alice <alice@example.org>","subject":"Draft é","text":"wip"}`, nil)
	drafts := e.imap.box("Drafts").msgs
	if len(drafts) != 1 || !drafts[0].flags[`\Draft`] || !strings.Contains(string(drafts[0].raw), "Subject: =?utf-8?q?Draft_=C3=A9?=") {
		t.Fatalf("draft: %d %v", len(drafts), drafts)
	}
	e.json("POST", "/api/send", `{"to":"Alice <alice@example.org>","cc":"bob@example.org","bcc":"secret@example.net","subject":"Re: Café tomorrow?","text":"Line one é\nLine two","inReplyTo":"<a2@example.org>","references":["<a1@example.org>","<a2@example.org>"],"draftUid":`+strconv.Itoa(int(drafts[0].uid))+`}`, nil)
	if len(e.smtp.msgs) != 1 {
		t.Fatalf("smtp got %d messages", len(e.smtp.msgs))
	}
	sent := e.smtp.msgs[0]
	for _, want := range []string{"In-Reply-To: <a2@example.org>", "References: <a1@example.org>", "Content-Type: text/plain; charset=utf-8", "Line one =C3=A9", `From: "Me Myself" <me@example.com>`} {
		if !strings.Contains(sent, want) {
			t.Fatalf("sent message lacks %q:\n%s", want, sent)
		}
	}
	if strings.Contains(sent, "secret@example.net") || strings.Join(e.smtp.rcpt[0], ",") != "alice@example.org,bob@example.org,secret@example.net" {
		t.Fatalf("bcc handling: rcpts=%v", e.smtp.rcpt[0])
	}
	if !e.imap.box("INBOX").msgs[1].flags[`\Answered`] {
		t.Fatal("replied message not flagged answered")
	}
	if n := len(e.imap.box("Drafts").msgs); n != 0 {
		t.Fatalf("draft not removed after send (%d left)", n)
	}
	if n := len(e.imap.box("Sent").msgs); n != 2 {
		t.Fatalf("sent copy not saved (%d)", n)
	}

	// attachments: one uploaded (base64), one forwarded from a message on the server
	e.json("POST", "/api/send", `{"to":"alice@example.org","subject":"Fwd: report","text":"see attached","attachments":[{"name":"notes \u00e9.txt","type":"text/plain","data":"aGVsbG8gd29ybGQ="},{"name":"","type":"","src":{"box":"inbox","uid":`+strconv.Itoa(int(uAtt))+`,"part":"2"}}]}`, nil)
	fwd := e.smtp.msgs[len(e.smtp.msgs)-1]
	fm, err := mail.ReadMessage(strings.NewReader(fwd))
	if err != nil {
		t.Fatal(err)
	}
	mt, params, _ := mime.ParseMediaType(fm.Header.Get("Content-Type"))
	if mt != "multipart/mixed" {
		t.Fatalf("attachment message type %q:\n%s", mt, fwd)
	}
	mr := multipart.NewReader(fm.Body, params["boundary"])
	var parts []string
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		body, _ := io.ReadAll(p)
		if p.Header.Get("Content-Transfer-Encoding") == "base64" {
			body, _ = base64.StdEncoding.DecodeString(strings.ReplaceAll(string(body), "\r\n", ""))
		}
		parts = append(parts, p.FileName()+"|"+p.Header.Get("Content-Type")+"|"+string(body[:min(len(body), 11)]))
	}
	if len(parts) != 3 || !strings.HasPrefix(parts[0], "|text/plain") || parts[1] != `notes é.txt|text/plain; name*=utf-8''notes%20%C3%A9.txt|hello world` || !strings.HasPrefix(parts[2], "report.pdf|application/pdf") || !strings.Contains(parts[2], "|%PDF-1.4") {
		t.Fatalf("attachment parts: %q", parts)
	}
	if rr := e.do("POST", "/api/send", `{"to":"alice@example.org","attachments":[{"name":"x","src":{"box":"../x","uid":1,"part":"2"}}]}`, nil); rr.Code != 400 {
		t.Fatalf("bad attachment source: %d", rr.Code)
	}
	if rr := e.do("POST", "/api/draft", `{"text":"`+strings.Repeat("a", maxComposeRequest)+`"}`, nil); rr.Code != 413 {
		t.Fatalf("oversized compose request: %d", rr.Code)
	}

	// delete -> trash, then delete from trash -> gone
	e.json("POST", "/api/delete", `{"box":"inbox","uids":[`+strconv.Itoa(int(uNews))+`]}`, nil)
	if len(e.imap.box("INBOX").msgs) != 3 || len(e.imap.box("Trash").msgs) != 1 {
		t.Fatal("delete did not move to trash")
	}
	e.json("POST", "/api/delete", `{"box":"trash","uids":[1]}`, nil)
	if len(e.imap.box("Trash").msgs) != 0 {
		t.Fatal("delete from trash did not expunge")
	}

	// bad input
	if rr := e.do("POST", "/api/send", `{"to":"not an address"}`, nil); rr.Code != 400 {
		t.Fatalf("bad address: %d", rr.Code)
	}
	if rr := e.do("GET", "/api/thread?box=../x&uid=1", "", nil); rr.Code != 400 {
		t.Fatalf("bad box: %d", rr.Code)
	}
	if rr := e.do("GET", "/api/attachment?box=inbox&uid=1&part=HEADER", "", nil); rr.Code != 400 {
		t.Fatalf("bad part: %d", rr.Code)
	}
}

func TestSecurityGuards(t *testing.T) {
	e := setup(t)
	cases := []struct {
		name   string
		method string
		path   string
		body   string
		hdr    map[string]string
		code   int
	}{
		{"no csrf header", "GET", "/api/status", "", map[string]string{"X-LE": ""}, 403},
		{"no csrf header post", "POST", "/api/delete", `{}`, map[string]string{"X-LE": ""}, 403},
		{"rebinding host", "GET", "/api/status", "", map[string]string{"Host": "evil.example:8025"}, 403},
		{"cross-site", "GET", "/api/status", "", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"cross-site attachment", "GET", "/api/attachment?box=inbox&uid=1&part=1", "", map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
		{"no session", "GET", "/api/status", "", map[string]string{"Authorization": ""}, 401},
		{"bad session", "GET", "/api/config", "", map[string]string{"Authorization": "Bearer nope"}, 401},
		{"attachment without session", "GET", "/api/attachment?box=inbox&uid=1&part=1", "", map[string]string{"Authorization": ""}, 401},
		{"wrong instance password", "POST", "/api/unlock", `{"password":"guess"}`, map[string]string{"Authorization": ""}, 403},
		{"foreign origin", "POST", "/api/delete", `{}`, map[string]string{"Origin": "http://evil.example"}, 403},
		{"null origin", "POST", "/api/delete", `{}`, map[string]string{"Origin": "null"}, 403},
		{"form post", "POST", "/api/send", `to=x`, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, 415},
		{"static ok", "GET", "/", "", nil, 200},
		{"icon ok", "GET", "/icon-192.png", "", nil, 200},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		req.Host = e.host
		req.Header.Set("X-LE", "1")
		req.Header.Set("Authorization", "Bearer "+e.token)
		if c.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range c.hdr {
			if k == "Host" {
				req.Host = v
			} else if v == "" {
				req.Header.Del(k)
			} else {
				req.Header.Set(k, v)
			}
		}
		rr := httptest.NewRecorder()
		e.srv.ServeHTTP(rr, req)
		if rr.Code != c.code {
			t.Errorf("%s: got %d want %d (%s)", c.name, rr.Code, c.code, rr.Body.String())
		}
		if rr.Header().Get("Content-Security-Policy") == "" || rr.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: security headers missing", c.name)
		}
	}
	if err := checkLoopback("0.0.0.0:8025"); err == nil {
		t.Error("non-loopback listen accepted")
	}
	if err := checkLoopback("localhost:8025"); err == nil {
		t.Error("hostname listen accepted")
	}
	if _, err := net.ResolveTCPAddr("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	_ = http.StatusOK
}

func TestLoginFailure(t *testing.T) {
	e := setup(t)
	e.srv.store.vault.set(&Secrets{Password: "wrong"})
	rr := e.do("GET", "/api/status", "", nil)
	if rr.Code != 502 || !strings.Contains(rr.Body.String(), "IMAP login failed") {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
}

func TestGmailThread(t *testing.T) {
	e := setup(t)
	e.imap.gmail = true
	e.imap.boxes = append(e.imap.boxes, &fbox{name: "[Gmail]/All Mail", attr: `\All`, uidNext: 1})
	e.imap.add("INBOX", mailA2)
	e.imap.add("[Gmail]/All Mail", mailA1, `\Seen`)
	e.imap.add("[Gmail]/All Mail", mailM1, `\Seen`)
	e.imap.add("[Gmail]/All Mail", mailA2)

	var list ListResp
	e.json("GET", "/api/list?box=inbox", "", &list)
	if len(list.Threads) != 1 || list.Threads[0].Key != "gm:"+gmThread([]byte(strings.ReplaceAll(mailA2, "\n", "\r\n"))) {
		t.Fatalf("list: %+v", list.Threads)
	}
	var th struct{ Messages []*Message }
	e.json("GET", "/api/thread?box=inbox&uid=1", "", &th)
	if len(th.Messages) != 3 || th.Messages[0].Box != "all" || th.Messages[2].MessageID != "<a1@example.org>" {
		t.Fatalf("gmail thread: %d %+v", len(th.Messages), th.Messages)
	}
	for _, m := range th.Messages {
		if m.Draft {
			t.Fatalf("not a draft: %+v", m)
		}
	}
	// a draft reply shows up in the conversation (via All Mail) flagged, with its Drafts UID
	draft := "From: Me Myself <me@example.com>\nTo: alice@example.org\nSubject: Re: Cafe\nDate: Tue, 08 Dec 2026 09:00:00 +0100\nMessage-ID: <d1@example.com>\nIn-Reply-To: <a2@example.org>\nReferences: <a1@example.org> <m1@example.com> <a2@example.org>\n\nwip\n"
	e.imap.add("Drafts", "From: x <x@example.org>\nMessage-ID: <other@example.org>\n\nother\n", `\Draft`)
	dUID := e.imap.add("Drafts", draft, `\Draft`)
	e.imap.add("[Gmail]/All Mail", draft) // Gmail sets no \Draft flag on the All Mail copy
	e.json("GET", "/api/thread?box=inbox&uid=1", "", &th)
	if len(th.Messages) != 4 || !th.Messages[0].Draft || th.Messages[0].DraftUID != dUID || th.Messages[0].Box != "all" || th.Messages[1].Draft {
		t.Fatalf("draft in gmail thread: %+v", th.Messages[0])
	}
	e.json("GET", "/api/list?box=inbox", "", &list)
	if len(list.Threads) != 1 || !list.Threads[0].Draft {
		t.Fatalf("inbox row should carry the draft tag: %+v", list.Threads)
	}

	// save a draft reply, edit it (save again), then send it: Gmail only archives
	// what is expunged from Drafts, so old versions must not linger in the thread
	countDrafts := func() (n int, uid uint32) {
		th.Messages = nil // omitempty fields would otherwise survive from the last decode
		e.json("GET", "/api/thread?box=inbox&uid=1", "", &th)
		for _, m := range th.Messages {
			if m.Draft && m.MessageID != "<d1@example.com>" {
				n++
				uid = m.DraftUID
			}
		}
		return n, uid
	}
	reply := `"to":"alice@example.org","subject":"Re: Cafe","inReplyTo":"<a2@example.org>","references":["<a1@example.org>","<m1@example.com>","<a2@example.org>"]`
	e.json("POST", "/api/draft", `{`+reply+`,"text":"v1"}`, nil)
	n, uid := countDrafts()
	if n != 1 || uid == 0 {
		t.Fatalf("after first save: %d drafts (uid %d)", n, uid)
	}
	e.json("POST", "/api/draft", `{`+reply+`,"text":"v2","draftUid":`+strconv.Itoa(int(uid))+`}`, nil)
	if n, uid = countDrafts(); n != 1 || uid == 0 || len(th.Messages) != 5 {
		t.Fatalf("after edit: %d drafts, %d messages", n, len(th.Messages))
	}
	e.json("POST", "/api/send", `{`+reply+`,"text":"v2","draftUid":`+strconv.Itoa(int(uid))+`}`, nil)
	if n, _ = countDrafts(); n != 0 || len(th.Messages) != 5 { // the sent reply replaces the draft
		t.Fatalf("after send: %d drafts, %d messages", n, len(th.Messages))
	}
	if tr := e.imap.box("Trash").msgs; len(tr) != 0 {
		t.Fatalf("discarded drafts should be gone from Trash too, %d left", len(tr))
	}
	// a leftover from before the fix (archived, still flagged \Draft) is hidden
	e.imap.add("[Gmail]/All Mail", strings.Replace(draft, "<d1@example.com>", "<old@example.com>", 1), `\Draft`)
	th.Messages = nil
	e.json("GET", "/api/thread?box=inbox&uid=1", "", &th)
	if len(th.Messages) != 5 {
		t.Fatalf("leftover draft shown: %d messages", len(th.Messages))
	}
	e.json("GET", "/api/list?box=inbox&q=perfect", "", &list)
	if len(list.Threads) != 1 {
		t.Fatalf("gmail search: %+v", list.Threads)
	}
	var cfg struct{ Gmail bool }
	e.json("GET", "/api/config", "", &cfg)
	if !cfg.Gmail {
		t.Fatal("gmail not detected")
	}
}

func TestSealOpen(t *testing.T) {
	s, err := sealSecrets("pw-123456", &Secrets{Password: "rt-cs"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s, "rt-cs") || strings.Count(s, ".") != 3 {
		t.Fatalf("sealed: %q", s)
	}
	got, err := openSecrets("pw-123456", s)
	if err != nil || got.Password != "rt-cs" {
		t.Fatalf("open: %+v %v", got, err)
	}
	if _, err := openSecrets("pw-1234567", s); err != errWrongPassword {
		t.Fatalf("wrong password: %v", err)
	}
	tampered := s[:len(s)-2] + "AA"
	if _, err := openSecrets("pw-123456", tampered); err == nil {
		t.Fatal("tampered blob accepted")
	}
}

func TestLock(t *testing.T) {
	e := setup(t)
	e.imap.add("INBOX", mailA1)
	e.json("GET", "/api/status", "", nil)
	e.json("POST", "/api/lock", `{}`, nil)
	if rr := e.do("GET", "/api/status", "", nil); rr.Code != 401 {
		t.Fatalf("after lock: %d", rr.Code)
	}
	if _, err := e.srv.store.vault.get(); err != errLocked {
		t.Fatal("secrets still in memory after lock")
	}
	var u struct{ Token string }
	e.json("POST", "/api/unlock", `{"password":"`+testInstancePass+`"}`, &u)
	e.token = u.Token
	e.json("GET", "/api/status", "", nil)
}

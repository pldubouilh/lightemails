package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (e *env) archive(dir string) *Archive {
	e.t.Helper()
	a, err := openArchive(dir, "me@example.com")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { a.Close() })
	return a
}

func (e *env) sync(a *Archive) {
	e.t.Helper()
	if more, err := a.sync(context.Background(), e.srv.store); err != nil || more {
		e.t.Fatalf("sync: more=%v %v", more, err)
	}
}

func (a *Archive) count(t *testing.T, q string, args ...any) (n int) {
	t.Helper()
	if err := a.db.QueryRow("SELECT count(*) FROM "+q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) gmailMode() {
	e.imap.gmail = true
	e.imap.boxes = append(e.imap.boxes, &fbox{name: "[Gmail]/All Mail", attr: `\All`, uidNext: 1})
}

const allMail = "[Gmail]/All Mail"

// mcpCall runs one tool against the archive through the real protocol.
func mcpCall(t *testing.T, dir, tool, args string) (text string, isErr bool, content []map[string]any) {
	t.Helper()
	var out bytes.Buffer
	in := fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":%q,"arguments":%s}}`+"\n", tool, args)
	if err := runMCP(dir, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	var r struct {
		ID     int
		Error  any
		Result struct {
			IsError bool
			Content []map[string]any
		}
	}
	if err := json.Unmarshal(out.Bytes(), &r); err != nil || r.ID != 7 || r.Error != nil || len(r.Result.Content) == 0 {
		t.Fatalf("%s %s: %v %s", tool, args, err, out.String())
	}
	return r.Result.Content[0]["text"].(string), r.Result.IsError, r.Result.Content
}

func TestArchiveGmail(t *testing.T) {
	e := setup(t)
	e.gmailMode()
	for i := range 120 { // several batches
		e.imap.add(allMail, fmt.Sprintf("From: S%d <s%d@example.org>\nTo: me@example.com\nSubject: Old %d\nDate: Mon, 01 Jun 2026 10:00:00 +0000\nMessage-ID: <old%d@example.org>\n\nnumber%d\n", i, i, i, i, i))
	}
	for _, m := range []string{mailA1, mailM1, mailA2, mailAtt} {
		e.imap.add(allMail, m)
	}
	e.imap.add(allMail, strings.NewReplacer("<c1@", "<c2@", "The report", "Same file again", "report.pdf", "../../évil name.PDF").Replace(mailAtt))
	draft := "From: me@example.com\nTo: alice@example.org\nSubject: wip\nMessage-ID: <d1@example.com>\n\nunfinished\n"
	e.imap.add("Drafts", draft, `\Draft`)
	e.imap.add(allMail, draft) // no \Draft flag on the All Mail copy
	e.imap.add("Junk", "From: x@spam.example\nSubject: spam\nMessage-ID: <sp@spam.example>\n\nspam\n")

	dir := filepath.Join(t.TempDir(), "a b?%41#") // the path must survive the SQLite URI
	a := e.archive(dir)
	e.sync(a)
	if n := a.count(t, "emails"); n != 125 {
		t.Fatalf("%d emails", n)
	}
	if n := a.count(t, "emails WHERE subject IN ('wip', 'spam')"); n != 0 {
		t.Fatalf("drafts or spam archived: %d", n)
	}
	for _, m := range e.imap.box(allMail).msgs {
		if m.flags[`\Seen`] {
			t.Fatal("archiving must not mark as read")
		}
	}
	// attachments: one file for the same content (the extension is normalised)
	var files []string
	filepath.Walk(filepath.Join(dir, "attachments"), func(p string, st os.FileInfo, err error) error {
		if err == nil && !st.IsDir() {
			files = append(files, p)
			if st.Mode().Perm() != 0o600 {
				t.Errorf("%s has mode %v", p, st.Mode())
			}
		}
		return err
	})
	if n := a.count(t, "attachments WHERE path <> ''"); n != 2 || len(files) != 1 || !strings.HasSuffix(files[0], ".pdf") {
		t.Fatalf("attachments: %d rows, files %v", n, files)
	}
	if b, _ := os.ReadFile(files[0]); !bytes.HasPrefix(b, []byte("%PDF-1.4")) {
		t.Fatalf("attachment content %q", b)
	}
	for _, f := range []string{archiveFile, archiveFile + "-wal"} {
		if st, err := os.Stat(filepath.Join(dir, f)); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", f, st, err)
		}
	}

	// new mail, and nothing twice
	e.imap.add(allMail, "From: new@example.org\nTo: me@example.com\nSubject: Fresh\nMessage-ID: <new@example.org>\n\nhello\n")
	e.sync(a)
	e.sync(a)
	if n := a.count(t, "emails"); n != 126 {
		t.Fatalf("after new mail: %d emails", n)
	}
	// deleted on the server: kept here
	e.imap.mu.Lock()
	all := e.imap.box(allMail)
	all.msgs = all.msgs[50:]
	e.imap.renumber = 1 // and the server renumbers the folder
	for i, m := range all.msgs {
		m.uid = uint32(i + 1)
	}
	all.uidNext = uint32(len(all.msgs) + 1)
	e.imap.mu.Unlock()
	e.sync(a)
	if n := a.count(t, "emails"); n != 126 {
		t.Fatalf("after renumbering: %d emails", n)
	}
	if n := a.count(t, "emails WHERE uidvalidity = 43"); n != 76 {
		t.Fatalf("relocated: %d", n)
	}
	if n, m := a.count(t, "emails_fts WHERE emails_fts MATCH 'number7'"), a.count(t, "skipped"); n != 1 || m != 0 {
		t.Fatalf("index: %d, skipped: %d", n, m)
	}

	// the daily limit stops the import, not new mail
	if err := a.addUsage(gmailDailyBytes); err != nil {
		t.Fatal(err)
	}
	e.imap.add(allMail, strings.NewReplacer("<c1@", "<c3@", "JVBERi0xLjQK", "JVBERi0xLjUK").Replace(mailAtt))
	if _, err := a.sync(context.Background(), e.srv.store); err != errDailyLimit {
		t.Fatalf("limit: %v", err)
	}
	if n, m := a.count(t, "emails"), a.count(t, "attachments WHERE path = ''"); n != 127 || m != 1 {
		t.Fatalf("over the limit: %d emails, %d attachments waiting", n, m)
	}
	a.Close()
	if _, err := openArchive(dir, "other@example.com"); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Fatalf("other account: %v", err)
	}
}

func TestArchiveIMAP(t *testing.T) {
	e := setup(t)
	e.imap.add("INBOX", mailA1)
	e.imap.add("INBOX", strings.Replace(mailA2, "<a2@", "<broken@", 1))
	e.imap.add("INBOX", mailA2)
	e.imap.add("INBOX", mailM1) // sent to myself too: also in Sent
	e.imap.add("Sent", mailM1)
	noID := "From: a@example.org\nSubject: no id\nDate: Mon, 01 Jun 2026 10:00:00 +0000\n\nx\n"
	e.imap.add("INBOX", noID)
	e.imap.broken = map[string]bool{"<broken@example.org>": true}
	dir := t.TempDir()
	a := e.archive(dir)
	e.sync(a)
	if n, m := a.count(t, "emails"), a.count(t, "skipped"); n != 4 || m != 1 {
		t.Fatalf("%d emails, %d skipped", n, m)
	}
	// skipped messages are retried at the next start
	e.imap.mu.Lock()
	e.imap.broken = nil
	e.imap.mu.Unlock()
	if err := a.retrySkipped(e.srv.store); err != nil {
		t.Fatal(err)
	}
	if n, m := a.count(t, "emails"), a.count(t, "skipped"); n != 5 || m != 0 {
		t.Fatalf("after retry: %d emails, %d skipped", n, m)
	}
	// a server that refuses everything is not a series of bad messages
	e.imap.mu.Lock()
	e.imap.broken = map[string]bool{"<bulk": true}
	e.imap.mu.Unlock()
	for i := range 10 {
		e.imap.add("INBOX", fmt.Sprintf("From: a@example.org\nSubject: b\nMessage-ID: <bulk%d@example.org>\n\nx\n", i))
	}
	if _, err := a.sync(context.Background(), e.srv.store); err == nil {
		t.Fatal("expected an error")
	}
	e.imap.mu.Lock()
	e.imap.broken = nil
	e.imap.mu.Unlock()
	e.sync(a)
	if n := a.count(t, "emails"); n != 15 {
		t.Fatalf("after the outage: %d emails", n)
	}
	// locked: nothing happens
	e.srv.store.vault.lock()
	e.srv.store.Close()
	if _, err := a.sync(context.Background(), e.srv.store); err != errLocked {
		t.Fatalf("locked: %v", err)
	}
}

func TestMCP(t *testing.T) {
	e := setup(t)
	e.imap.add("INBOX", mailA1)
	e.imap.add("Sent", mailM1)
	e.imap.add("INBOX", mailA2)
	e.imap.add("INBOX", mailAtt)
	e.imap.add("INBOX", strings.NewReplacer("<c1@", "<t1@", "application/pdf", "text/csv", "report.pdf", "data.csv", "JVBERi0xLjQKJcOkw7zDtsOfCg==", "YSxiCjEsMgo=").Replace(mailAtt))
	dir := t.TempDir()
	if err := runMCP(dir, strings.NewReader(""), &bytes.Buffer{}); err == nil {
		t.Fatal("no archive: expected an error")
	}
	a := e.archive(dir)
	if s, _, _ := mcpCall(t, dir, "search", `{}`); !strings.Contains(s, "not started") {
		t.Fatalf("empty archive: %s", s)
	}
	e.sync(a) // a stays open: reading works next to the writer

	// protocol
	var out bytes.Buffer
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":"two","method":"tools/list"}
nonsense
{"jsonrpc":"2.0","id":3,"method":"resources/list"}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"delete_everything"}}
`
	if err := runMCP(dir, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 || !strings.Contains(lines[0], `"protocolVersion":"2025-03-26"`) || !strings.Contains(lines[1], `"id":"two"`) ||
		!strings.Contains(lines[2], "-32700") || !strings.Contains(lines[3], "-32601") || !strings.Contains(lines[4], "-32602") {
		t.Fatalf("protocol:\n%s", out.String())
	}
	var tl struct {
		Result struct {
			Tools []struct {
				Name        string
				InputSchema map[string]any
			}
		}
	}
	if err := json.Unmarshal([]byte(lines[1]), &tl); err != nil || len(tl.Result.Tools) != 4 || tl.Result.Tools[0].InputSchema["type"] != "object" {
		t.Fatalf("tools: %v %+v", err, tl)
	}

	type found struct {
		Emails []struct {
			ID       int64
			ThreadID int64 `json:"thread_id"`
			Subject  string
			Cc       string
			Snippet  string
		}
		NextOffset int    `json:"next_offset"`
		LastSync   string `json:"last_sync"`
		Note       string
	}
	search := func(args string) (f found) {
		t.Helper()
		s, isErr, _ := mcpCall(t, dir, "search", args)
		if isErr {
			t.Fatalf("search %s: %s", args, s)
		}
		if err := json.Unmarshal([]byte(s), &f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	for args, want := range map[string]int{
		`{}`:                                    5,
		`{"query":"cafe"}`:                      3, // accents are ignored
		`{"query":"CAFÉ tomorrow"}`:             3,
		`{"query":"\"see you there\""}`:         1,
		`{"query":"\"you see there\""}`:         0,
		`{"query":"perf*"}`:                     1,
		`{"query":"perfect OR attached"}`:       3,
		`{"query":"cafe -perfect"}`:             2,
		`{"query":"report.pdf"}`:                1, // attachment name
		`{"query":"alice@example.org"}`:         3,
		`{"query":"cafe AND ( NEAR \" ^ : *"}`:  0, // any input is valid
		`{"from":"alice"}`:                      2,
		`{"to":"alice"}`:                        1,
		`{"to":"bob@"}`:                         1, // cc
		`{"person":"Alice Lindqvist"}`:          3,
		`{"person":"%"}`:                        0,
		`{"after":"2026-12-08"}`:                2,
		`{"before":"2026-12-08"}`:               3,
		`{"has_attachment":true}`:               2,
		`{"after":"2026-12-07T11:00:00+01:00"}`: 4, // at or after
		`{"after":"2026-12-07T10:00:01Z"}`:      3,
		`{"after":"2026-12-07T10:01Z"}`:         3,
		`{"after":"2026-12-07T10:00:00Z","before":"2026-12-07T11:00:00Z"}`: 1,
		`{"query":"cafe","has_attachment":true}`:                           0,
	} {
		if f := search(args); len(f.Emails) != want || f.Note != "" {
			t.Errorf("search %s: %d results, want %d (%+v)", args, len(f.Emails), want, f)
		}
	}
	// local time without a zone
	local := time.Date(2026, 12, 7, 11, 0, 0, 0, time.FixedZone("", 3600)).In(time.Local)
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02 15:04:05"} {
		if f := search(fmt.Sprintf(`{"after":%q}`, local.Format(layout))); len(f.Emails) != 4 {
			t.Errorf("after local time: %+v", f)
		}
	}
	// cc and thread
	f := search(`{"query":"cafe","sort":"oldest"}`)
	if f.Emails[0].Cc != "" || f.Emails[2].Cc != "Bob <bob@example.org>" {
		t.Errorf("cc: %+v", f)
	}
	tid := f.Emails[0].ThreadID
	if tid == 0 || f.Emails[1].ThreadID != tid || f.Emails[2].ThreadID != tid || search(`{"query":"report.pdf"}`).Emails[0].ThreadID == tid {
		t.Errorf("thread ids: %+v", f)
	}
	if s, isErr, _ := mcpCall(t, dir, "read_thread", fmt.Sprintf(`{"id":%d}`, tid)); isErr || !strings.Contains(s, "see you there") {
		t.Errorf("read_thread by thread_id: %s", s)
	}
	// last sync
	if at, err := time.Parse(time.RFC3339, f.LastSync); err != nil || time.Since(at) > time.Minute {
		t.Errorf("last_sync: %q %v", f.LastSync, err)
	}
	setSynced := func(at time.Time) {
		t.Helper()
		if _, err := a.db.Exec("UPDATE meta SET value = ? WHERE key = 'synced'", at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	setSynced(old)
	if f := search(`{}`); f.LastSync != fmtDate(old.Unix()) || !strings.Contains(f.Note, "Not syncing") {
		t.Errorf("stale: %+v", f)
	}
	e.sync(a) // nothing new, but checked
	if f := search(`{}`); f.LastSync == fmtDate(old.Unix()) || f.Note != "" {
		t.Errorf("synced again: %+v", f)
	}

	if f := search(`{"limit":2,"offset":2}`); len(f.Emails) != 2 || f.NextOffset != 4 {
		t.Fatalf("paging: %+v", f)
	}
	for _, args := range []string{`{"query":"-cafe"}`, `{"after":"yesterday"}`, `{"sort":"random"}`, `{"query":5}`} {
		if s, isErr, _ := mcpCall(t, dir, "search", args); !isErr {
			t.Errorf("search %s should fail: %s", args, s)
		}
	}

	reply := search(`{"query":"10am"}`).Emails[0]
	s, _, _ := mcpCall(t, dir, "read_email", fmt.Sprintf(`{"id":%d}`, reply.ID))
	if !strings.Contains(s, "> Hi, coffee tomorrow?") || !strings.Contains(s, "Me Myself <me@example.com>") {
		t.Fatalf("read_email: %s", s)
	}
	var th struct{ Emails []mcpEmail }
	s, _, _ = mcpCall(t, dir, "read_thread", fmt.Sprintf(`{"id":%d}`, reply.ID))
	if err := json.Unmarshal([]byte(s), &th); err != nil || len(th.Emails) != 3 || th.Emails[1].Body != "Sure! 10am?" || th.Emails[0].Body != "Hi, coffee tomorrow?\n" {
		t.Fatalf("read_thread: %v %s", err, s)
	}
	if _, isErr, _ := mcpCall(t, dir, "read_email", `{"id":999}`); !isErr {
		t.Fatal("unknown id should fail")
	}

	att := func(q string) mcpAttachment {
		t.Helper()
		var m mcpEmail
		s, _, _ := mcpCall(t, dir, "read_email", fmt.Sprintf(`{"id":%d}`, search(q).Emails[0].ID))
		if err := json.Unmarshal([]byte(s), &m); err != nil || len(m.Attachments) != 1 {
			t.Fatalf("attachment of %s: %s", q, s)
		}
		return m.Attachments[0]
	}
	pdf := att(`{"query":"report.pdf"}`)
	if b, err := os.ReadFile(pdf.Path); err != nil || !bytes.HasPrefix(b, []byte("%PDF")) {
		t.Fatalf("pdf: %+v %v", pdf, err)
	}
	if _, _, c := mcpCall(t, dir, "read_attachment", fmt.Sprintf(`{"id":%d}`, att(`{"query":"data.csv"}`).ID)); len(c) != 2 || c[1]["text"] != "a,b\n1,2\n" {
		t.Fatalf("csv: %+v", c)
	}

	// read-only, also once lightemails is stopped
	a.Close()
	if f := search(`{"query":"cafe"}`); len(f.Emails) != 3 {
		t.Fatalf("stopped: %+v", f)
	}
	db, err := openArchiveRO(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("DELETE FROM emails"); err == nil {
		t.Fatal("the MCP connection can write")
	}
}

func TestAwaitingReply(t *testing.T) {
	e := setup(t)
	n := 0
	add := func(box, from, thread string) {
		n++
		refs := ""
		if thread != "" {
			refs = "References: <" + thread + "@x>\n"
		}
		e.imap.add(box, fmt.Sprintf("From: %s\nTo: me@example.com\nSubject: %d\nDate: Mon, 07 Dec 2026 10:%02d:00 +0000\nMessage-ID: <n%d@x>\n%s\nhello\n", from, n, n, n, refs))
	}
	add("INBOX", "Ann <ann@client.org>", "open") // 1
	add("INBOX", "Ann <ann@client.org>", "open") // 2: awaiting, once
	add("INBOX", "Ann <ann@client.org>", "done")
	add("Sent", "Me <me@example.com>", "done")
	add("INBOX", "ann@client.org", "colleague")
	add("INBOX", "Yara <YARA@Example.com>", "colleague") // answered by someone else of ours
	add("INBOX", "bare@client.org", "bare")
	add("INBOX", "colleague@example.com", "bare")
	add("Sent", "Me <me@example.com>", "again")
	add("INBOX", "Ann <ann@client.org>", "again")      // 10: awaiting
	add("INBOX", `"me@example.com" <x@evil.org>`, "")  // 11: the name is not the address
	add("INBOX", "Other <x@notexample.com>", "")       // 12: similar domain
	add("INBOX", "Other <x@example.com.evil.org>", "") // 13
	dir := t.TempDir()
	a := e.archive(dir)
	e.sync(a)
	subjects := func(args string) string {
		t.Helper()
		s, isErr, _ := mcpCall(t, dir, "search", args)
		var f struct{ Emails []struct{ Subject string } }
		if err := json.Unmarshal([]byte(s), &f); err != nil || isErr {
			t.Fatalf("%s: %s", args, s)
		}
		var l []string
		for _, e := range f.Emails {
			l = append(l, e.Subject)
		}
		return strings.Join(l, " ")
	}
	for args, want := range map[string]string{
		`{"awaiting_reply":true}`:                                 "13 12 11 10 2",
		`{"awaiting_reply":true,"query":"hello","sort":"oldest"}`: "2 10 11 12 13",
		`{"awaiting_reply":true,"from":"ann"}`:                    "10 2",
		`{"awaiting_reply":true,"before":"2026-12-07T10:02Z"}`:    "", // 1 is not the latest of its conversation
		`{"awaiting_reply":false,"from":"ann","limit":2}`:         "10 5",
	} {
		if got := subjects(args); got != want {
			t.Errorf("%s: %q, want %q", args, got, want)
		}
	}
	// on a public provider, other people of the same domain are not us
	if _, err := a.db.Exec("UPDATE meta SET value = 'x_y@gmail.com' WHERE key = 'account'"); err != nil {
		t.Fatal(err)
	}
	add("INBOX", "Ann <ann@gmail.com>", "")
	add("INBOX", "Me <X_Y@gmail.com>", "")
	add("INBOX", "x_y@gmail.com", "")
	add("INBOX", "Not me <xzy@gmail.com>", "")
	e.sync(a)
	if got := subjects(`{"awaiting_reply":true,"from":"gmail.com"}`); got != "17 14" {
		t.Errorf("public provider: %q", got)
	}
}

func TestArchiveDir(t *testing.T) {
	for in, want := range map[string]string{"": "", "no": "", "Off": "", "yes": "/etc/le/mail", "copy": "/etc/le/copy", "/data/m": "/data/m"} {
		if got := (&Config{path: "/etc/le/lightemails.conf", Archive: in}).archiveDir(); got != want {
			t.Errorf("LE_ARCHIVE=%q: %q, want %q", in, got, want)
		}
	}
}

func TestMCPConfig(t *testing.T) {
	for _, c := range []struct{ archive, mcp, dir, err string }{
		{"", "", "", ""},
		{"yes", "", "", ""}, // archive alone: offline copy or backup
		{"yes", "no", "", ""},
		{"yes", "yes", "/etc/le/mail", ""},
		{"/data/m", "Yes", "/data/m", ""},
		{"", "yes", "", "needs the local archive"},
		{"no", "yes", "", "needs the local archive"},
		{"yes", "maybe", "", "must be yes or no"},
	} {
		cfg := &Config{path: "/etc/le/lightemails.conf", Email: "me@example.com", IMAP: "i:993", SMTP: "s:465", Sealed: "x", Listen: "127.0.0.1:8025", Archive: c.archive, MCP: c.mcp}
		dir, err := cfg.mcpDir()
		verr := cfg.validate()
		if dir != c.dir || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) || (verr == nil) != (err == nil) {
			t.Errorf("LE_ARCHIVE=%q LE_MCP=%q: %q, %v (validate: %v)", c.archive, c.mcp, dir, err, verr)
		}
	}
}

func TestArchivePermissions(t *testing.T) {
	e := setup(t)
	dir := t.TempDir()
	// as if restored from a backup with loose modes
	os.MkdirAll(filepath.Join(dir, "attachments"), 0o755)
	os.WriteFile(filepath.Join(dir, archiveFile), nil, 0o644)
	os.Chmod(dir, 0o755)
	e.archive(dir)
	for p, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "attachments"): 0o700, filepath.Join(dir, archiveFile): 0o600} {
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", p, st.Mode().Perm(), err, want)
		}
	}
}

func TestMCPPathOutsideArchive(t *testing.T) {
	e := setup(t)
	e.imap.add("INBOX", mailAtt)
	dir := t.TempDir()
	a := e.archive(dir)
	e.sync(a)
	if _, err := a.db.Exec("UPDATE attachments SET path = '../../../etc/passwd'"); err != nil {
		t.Fatal(err)
	}
	s, _, _ := mcpCall(t, dir, "read_email", `{"id":1}`)
	if strings.Contains(s, "passwd") || !strings.Contains(s, "invalid file path") {
		t.Fatalf("read_email: %s", s)
	}
	if s, _, c := mcpCall(t, dir, "read_attachment", `{"id":1}`); strings.Contains(s, "passwd") || len(c) != 1 {
		t.Fatalf("read_attachment: %s", s)
	}
}

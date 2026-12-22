package main

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"
)

// TestDemo serves the real UI backed by the fake IMAP/SMTP servers, for
// manual testing and screenshots:  LE_DEMO=127.0.0.1:8026 go test -run TestDemo
func TestDemo(t *testing.T) {
	addr := os.Getenv("LE_DEMO")
	if addr == "" {
		t.Skip("set LE_DEMO=127.0.0.1:8026 to run the demo server")
	}
	e := setup(t)
	now := time.Now()
	day := func(d int, h int) string {
		return now.AddDate(0, 0, -d).Truncate(time.Hour).Add(time.Duration(h-now.Hour()) * time.Hour).Format(time.RFC1123Z)
	}
	older := 60
	if n, err := strconv.Atoi(os.Getenv("LE_DEMO_OLDER")); err == nil { // e.g. 6000, to try the browser cache
		older = n
	}
	for i := 0; i < older; i++ {
		e.imap.add("INBOX", fmt.Sprintf("From: Sender %d <s%d@example.org>\nTo: me@example.com\nSubject: Older message number %d\nDate: %s\nMessage-ID: <old%d@example.org>\n\nJust an older message.\n", i, i, i, day(20+i, 9), i), `\Seen`)
	}
	e.imap.add("INBOX", "From: Alice Lindqvist <alice@example.org>\nTo: Me Myself <me@example.com>\nSubject: Project kickoff\nDate: "+day(2, 10)+"\nMessage-ID: <k1@example.org>\n\nHi,\n\nShall we schedule the kickoff for next week? I have put a few slots on https://calendar.example.org/alice\n\nBest,\nAlice\n", `\Seen`)
	e.imap.add("Sent", "From: Me Myself <me@example.com>\nTo: Alice Lindqvist <alice@example.org>\nCc: Bob Brandt <bob@example.org>\nSubject: Re: Project kickoff\nDate: "+day(1, 15)+"\nMessage-ID: <k2@example.com>\nIn-Reply-To: <k1@example.org>\nReferences: <k1@example.org>\n\nThanks Alice, Tuesday works. Adding Bob.\n\nOn "+day(2, 10)+", Alice Lindqvist <alice@example.org> wrote:\n> Hi,\n>\n> Shall we schedule the kickoff for next week?\n", `\Seen`)
	e.imap.add("INBOX", "From: Bob Brandt <bob@example.org>\nTo: Me Myself <me@example.com>, Alice Lindqvist <alice@example.org>\nSubject: Re: Project kickoff\nDate: "+day(0, 9)+"\nMessage-ID: <k3@example.org>\nIn-Reply-To: <k2@example.com>\nReferences: <k1@example.org> <k2@example.com>\n\nGreat, see you both on Tuesday at 10:00.\n\nBob\n\nOn "+day(1, 15)+", Me Myself <me@example.com> wrote:\n> Thanks Alice, Tuesday works. Adding Bob.\n>\n> On Mon, Alice Lindqvist wrote:\n>> Shall we schedule the kickoff?\n")
	html := `<html><body style="font-family:Arial"><h1 style="color:#0078d4">The Weekly Brew</h1><p>Our new <b>single-origin</b> beans have arrived.</p><p><a href="https://cafe.example/shop">Shop now</a></p><img src="https://cafe.example/pixel.gif" width="1" height="1"></body></html>`
	e.imap.add("INBOX", "From: =?utf-8?q?Le_Caf=C3=A9?= <news@cafe.example>\nTo: me@example.com\nSubject: The Weekly Brew: new beans\nDate: "+day(0, 8)+"\nMessage-ID: <n1@cafe.example>\nMIME-Version: 1.0\nContent-Type: text/html; charset=utf-8\nContent-Transfer-Encoding: base64\n\n"+base64.StdEncoding.EncodeToString([]byte(html))+"\n")
	e.imap.add("INBOX", mailAtt)
	e.imap.add("Junk", "From: Prince <prince@spam.example>\nTo: me@example.com\nSubject: You won!!!\nDate: "+day(0, 7)+"\nMessage-ID: <sp1@spam.example>\n\nClaim your prize.\n")
	e.imap.add("Drafts", "From: Me Myself <me@example.com>\nTo: Carol <carol@example.net>\nSubject: Re: The report\nDate: "+day(0, 11)+"\nMessage-ID: <d1@example.com>\nIn-Reply-To: <c1@example.net>\nReferences: <c1@example.net>\n\nThanks Carol, I will read it tonight.\n", `\Seen`, `\Draft`)

	// LE_DEMO_GMAIL=1: behave like Gmail (X-GM-THRID threads, All Mail mirror)
	if os.Getenv("LE_DEMO_GMAIL") != "" {
		e.imap.mu.Lock()
		e.imap.gmail = true
		all := &fbox{name: "[Gmail]/All Mail", attr: `\All`, uidNext: 1}
		for _, b := range []string{"INBOX", "Sent"} {
			for _, m := range e.imap.box(b).msgs {
				e.imap.addLocked(all, m.raw, keysOf(m.flags)...)
			}
		}
		e.imap.boxes = append(e.imap.boxes, all)
		e.imap.mu.Unlock()
	}
	// add a new message every 2 minutes to exercise polling / notifications
	go func() {
		for i := 1; ; i++ {
			time.Sleep(2 * time.Minute)
			e.imap.add("INBOX", fmt.Sprintf("From: Ticker <tick@example.org>\nTo: me@example.com\nSubject: New mail #%d\nDate: %s\nMessage-ID: <tick%d@example.org>\n\nTick %d.\n", i, time.Now().Format(time.RFC1123Z), i, i))
		}
	}()
	ln, err := listenLoopback(addr)
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := splitPort(ln.Addr().String())
	srv := newServer(e.srv.cfg, e.srv.store, port)
	t.Logf("demo on http://%s/ (instance password: %q)", ln.Addr(), testInstancePass)
	if dir := os.Getenv("LE_DEMO_ARCHIVE"); dir != "" {
		a := e.archive(dir)
		go a.run(t.Context(), e.srv.store)
	}
	http.Serve(ln, srv)
}

func splitPort(a string) (string, string, error) {
	for i := len(a) - 1; i >= 0; i-- {
		if a[i] == ':' {
			return a[:i], a[i+1:], nil
		}
	}
	return a, "", nil
}

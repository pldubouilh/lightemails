package main

import (
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"testing"
)

const replyText = "Hi <b>Oskar</b>,\n\n>50 people & more\n  indented\n\nOn Thu, Jan 1, 2026 at 9:00 AM Oskar <a@x.org> wrote:\n> Hello\n>\n> <script>alert(1)</script>\n> > older\n> >> oldest\n> bye\n"

func TestReplyHTML(t *testing.T) {
	want := `<div dir="ltr">Hi &lt;b&gt;Oskar&lt;/b&gt;,<br>
<br>
&gt;50 people &amp; more<br>
&nbsp;&nbsp;indented</div>
<br>
<div class="gmail_quote"><div dir="ltr" class="gmail_attr">On Thu, Jan 1, 2026 at 9:00 AM Oskar &lt;a@x.org&gt; wrote:<br></div>
` + quoteOpen + `Hello<br>
<br>
&lt;script&gt;alert(1)&lt;/script&gt;` + quoteOpen + `older` + quoteOpen + `oldest</blockquote></blockquote>bye</blockquote></div>
`
	if got := replyHTML(replyText); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := replyHTML("Hi\n\nOn Thu, Oskar <a@x.org>\nwrote:\n> x"); !strings.Contains(got, `gmail_attr">On Thu, Oskar &lt;a@x.org&gt; wrote:`) {
		t.Fatalf("wrapped attribution: %s", got)
	}
	for _, s := range []string{
		"", "hello", "> only a quote", "I said\n> this",
		"top\n\nOn Wed, A wrote:\n> a\nanswer below the quote",
		"see\n\n---------- Forwarded message ---------\nFrom: a\n\nbody",
		"x\n\nOn Wed, A wrote:\n" + strings.Repeat("> a\n"+strings.Repeat(">", 30)+" b\n", 20000), // too big
	} {
		if got := replyHTML(s); got != "" {
			t.Fatalf("%.40q should stay plain text, got %.200s", s, got)
		}
	}
}

// parts flattens a message into "type" -> decoded body, in order.
func parts(t *testing.T, ct string, body io.Reader) (types, bodies []string) {
	t.Helper()
	mt, p, err := mime.ParseMediaType(ct)
	if err != nil {
		t.Fatal(err)
	}
	types = append(types, mt)
	if !strings.HasPrefix(mt, "multipart/") {
		data, err := io.ReadAll(body)
		if err != nil {
			t.Fatal(err)
		}
		return types, append(bodies, string(data))
	}
	bodies = append(bodies, "")
	mr := multipart.NewReader(body, p["boundary"])
	for {
		part, err := mr.NextPart() // decodes quoted-printable
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		ts, bs := parts(t, part.Header.Get("Content-Type"), part)
		types, bodies = append(types, ts...), append(bodies, bs...)
	}
}

func TestFoldQuote(t *testing.T) {
	cfg := &Config{Email: "me@example.com"}
	att := []DraftAttachment{{Name: "a.pdf", Type: "application/pdf", Data: []byte("x")}}
	for _, c := range []struct {
		name  string
		d     Draft
		draft bool
		want  string
	}{
		{"reply", Draft{Text: replyText, FoldQuote: true}, false, "multipart/alternative text/plain text/html"},
		{"reply with attachment", Draft{Text: replyText, FoldQuote: true, Attachments: att}, false, "multipart/mixed multipart/alternative text/plain text/html application/pdf"},
		{"option off", Draft{Text: replyText}, false, "text/plain"},
		{"draft", Draft{Text: replyText, FoldQuote: true}, true, "text/plain"},
		{"new email", Draft{Text: "hello", FoldQuote: true}, false, "text/plain"},
	} {
		c.d.To = "a@x.org"
		raw, _, err := buildMessage(cfg, &c.d, c.draft)
		if err != nil {
			t.Fatal(err)
		}
		m, err := mail.ReadMessage(strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		types, bodies := parts(t, m.Header.Get("Content-Type"), m.Body)
		if got := strings.Join(types, " "); got != c.want {
			t.Fatalf("%s: %s, want %s", c.name, got, c.want)
		}
		for i, mt := range types {
			got := strings.TrimSpace(strings.ReplaceAll(bodies[i], "\r\n", "\n"))
			if len(types) > 1 && mt == "text/plain" && got != strings.TrimSpace(replyText) {
				t.Fatalf("%s: plain part changed: %q", c.name, got)
			}
			if mt == "text/html" && got != strings.TrimSpace(replyHTML(replyText)) {
				t.Fatalf("%s: html part: %q", c.name, got)
			}
		}
	}
}

func TestWithoutHistory(t *testing.T) {
	const hdr = "From: Ingrid <p@x.org>\nSent: Thursday, 1 January 2026 09:00\nTo: Me <me@example.com>\nSubject: Intro\n\nOld text"
	for _, c := range []struct{ name, subject, in, want string }{
		{"gmail", "Re: a", "Yes.\n\nOn Thu, Jan 1, 2026 at 9:00 AM I <p@x.org> wrote:\n> Old", "Yes."},
		{"outlook rule", "RE: a", "Yes.\n\n________________________________\n" + hdr, "Yes."},
		{"outlook without a rule", "RE: a", "Yes.\n\n" + hdr, "Yes."},
		{"bold", "RE: a", "Yes.\n\n*From:* P <p@x.org>\n*Sent:* Monday\n*To:* Me\n*Subject:* Intro\n\nOld", "Yes."},
		{"german", "AW: a", "Ja.\n\nVon: P <p@x.org>\nGesendet: Montag\nAn: Me\nCc: B\nBetreff: Intro\n\nAlt", "Ja."},
		{"french", "RE: a", "Oui.\n\nDe : P <p@x.org>\nEnvoyé : lundi\nÀ : Me\nObjet : Intro\n\nVieux", "Oui."},
		{"german separator", "AW: a", "Ja.\n\n-----Ursprüngliche Nachricht-----\nVon: P\nAlt", "Ja."},
		{"english separator", "RE: a", "Yes.\n-----Original Message-----\nOld", "Yes."},
		{"outlook, then gmail", "RE: a", "Yes.\n\n" + hdr + "\n\nOn Mon, P wrote:\n> Older", "Yes."},
		{"outlook forward", "FW: a", "Fyi\n\n" + hdr, ""},
		{"german forward", "WG: a", "Zur Info\n\n" + hdr, ""},
		{"reply to a forward", "RE: FW: a", "Yes.\n\n" + hdr, "Yes."},
		{"gmail forward", "a", "Fyi\n\n---------- Forwarded message ---------\nFrom: P\nDate: Mon\nSubject: Intro\n\nOld\n\nOn Mon, P wrote:\n> Older", ""},
		{"only history", "RE: a", "\n" + hdr, ""},
		{"rule that is not history", "a", "Join us\n________________________________\nMicrosoft Teams meeting\nMeeting ID: 1", ""},
		{"from in the text", "a", "From: Paris\nTo: Berlin\nBook it.", ""},
		{"nothing", "a", "Hello\n\nMe", ""},
	} {
		want := c.want
		if want == "" {
			want = c.in // unchanged
		}
		if got := withoutHistory(c.subject, c.in); got != want {
			t.Errorf("%s: %q, want %q", c.name, got, want)
		}
	}
}

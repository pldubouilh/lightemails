package main

import (
	"strings"
	"testing"
)

func TestPreview(t *testing.T) {
	got := preview("Thanks, works.\n\nOn Mon, 07 Dec 2026, Alice <a@x> wrote:\n> hi\n")
	if got != "Thanks, works." {
		t.Fatalf("preview: %q", got)
	}
}

func TestCharsets(t *testing.T) {
	if s := toUTF8([]byte("caf\xe9 \x80"), "windows-1252"); s != "café €" {
		t.Fatalf("cp1252: %q", s)
	}
	if s := decodeHeader("=?iso-8859-15?q?=A4uro?="); s != "€uro" {
		t.Fatalf("latin9: %q", s)
	}
	if s := decodeRFC2231("utf-8''r%C3%A9sum%C3%A9.pdf"); s != "résumé.pdf" {
		t.Fatalf("rfc2231: %q", s)
	}
	if b := string(decodeTransfer([]byte("aGVsbG8=\r\n"), "base64")); b != "hello" {
		t.Fatalf("b64: %q", b)
	}
}

func TestUnwrapHard(t *testing.T) {
	in := "Bonjour Camille,\n\n" +
		"Merci beaucoup pour le dîner de samedi soir ! Votre recette de la tarte\n" +
		"aux pommes a eu un succès fou chez mes parents dimanche midi. Je vous\n" +
		"envoie les photos demain.\n\n" +
		"Points:\n" +
		"- premier point assez long pour remplir une bonne partie de la ligne\n" +
		"- second\n\n" +
		"A très vite,\nNadia\n\n" +
		"Le jeu. 1 janv. 2026 à 09:00, Camille <f@x.com> a écrit :\n" +
		"> Salut Nadia, merci pour votre visite et pour les fleurs, je reviens vers\n" +
		"> vous rapidement avec une date pour le prochain dîner chez nous.\n"
	want := "Bonjour Camille,\n\n" +
		"Merci beaucoup pour le dîner de samedi soir ! Votre recette de la tarte aux pommes a eu un succès fou chez mes parents dimanche midi. Je vous envoie les photos demain.\n\n" +
		"Points:\n" +
		"- premier point assez long pour remplir une bonne partie de la ligne\n" +
		"- second\n\n" +
		"A très vite,\nNadia\n\n" +
		"Le jeu. 1 janv. 2026 à 09:00, Camille <f@x.com> a écrit :\n" +
		"> Salut Nadia, merci pour votre visite et pour les fleurs, je reviens vers vous rapidement avec une date pour le prochain dîner chez nous.\n"
	if got := unwrapHard(in); got != want {
		t.Fatalf("unwrap:\n%s\n---want---\n%s", got, want)
	}
	// unwrapped text (long lines) is left alone
	long := strings.Repeat("word ", 40) + "\n" + strings.Repeat("more ", 30) + "\nshort line\nanother short line\n"
	if got := unwrapHard(long); got != long {
		t.Fatalf("long lines changed:\n%q", got)
	}
	// a short note is left alone
	note := "Hi,\nsee you at 10.\nBob\n"
	if got := unwrapHard(note); got != note {
		t.Fatalf("note changed: %q", got)
	}
}

func TestReflowFlowed(t *testing.T) {
	in := "This is a soft \nwrapped paragraph.\n\n> quoted soft \n> continues\n-- \nsig"
	want := "This is a soft wrapped paragraph.\n\n> quoted soft continues\n-- \nsig"
	if got := reflow(in, map[string]string{"format": "flowed"}); got != want {
		t.Fatalf("flowed:\n%q\nwant\n%q", got, want)
	}
	if got := reflow("abc\ndef \nghi", map[string]string{"format": "Flowed", "delsp": "yes"}); got != "abc\ndefghi" {
		t.Fatalf("delsp: %q", got)
	}
}

package main

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupIMAP(t *testing.T) {
	e := setup(t)
	defaultRoots = e.srv.store.roots
	defer func() { defaultRoots = nil }()
	path := filepath.Join(t.TempDir(), "lightemails.conf")
	t.Setenv("LE_CONFIG", path)
	input := strings.Join([]string{
		"2",                   // IMAP
		"me@example.com",      // email
		"Me Myself",           // name
		e.srv.cfg.IMAP,        // imap
		e.srv.cfg.SMTP,        // smtp
		"",                    // login = email
		"secret",              // password
		"short",               // instance password too short
		"instance-pw", "nope", // mismatch
		"instance-pw", "instance-pw",
	}, "\n") + "\n"
	stdin = bufio.NewReader(strings.NewReader(input))
	defer func() { stdin = bufio.NewReader(os.Stdin) }()
	if err := runSetup(path); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("config perms: %v %v", st.Mode(), err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "secret") {
		t.Fatalf("plaintext password in config:\n%s", raw)
	}
	cfg, err := loadConfig()
	if err != nil || !cfg.configured() || cfg.validate() != nil {
		t.Fatalf("config: %+v %v", cfg, err)
	}
	sec, err := openSecrets("instance-pw", cfg.Sealed)
	if err != nil || sec.Password != "secret" {
		t.Fatalf("secrets: %+v %v", sec, err)
	}
	// env overrides the file
	t.Setenv("LE_NAME", "Other Name")
	if cfg, _ = loadConfig(); cfg.Name != "Other Name" {
		t.Fatalf("env override: %q", cfg.Name)
	}
}

func TestSetupBadPassword(t *testing.T) {
	e := setup(t)
	defaultRoots = e.srv.store.roots
	defer func() { defaultRoots = nil }()
	path := filepath.Join(t.TempDir(), "lightemails.conf")
	stdin = bufio.NewReader(strings.NewReader("2\nme@example.com\n\n" + e.srv.cfg.IMAP + "\n" + e.srv.cfg.SMTP + "\n\nwrong\n"))
	defer func() { stdin = bufio.NewReader(os.Stdin) }()
	if err := runSetup(path); err == nil || !strings.Contains(err.Error(), "login failed") {
		t.Fatalf("expected login failure, got %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("config written despite failed login")
	}
}

func TestOAuthConfigRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lightemails.conf")
	if err := os.WriteFile(path, []byte("LE_EMAIL=me@gmail.com\nLE_OAUTH_CLIENT_ID=x.apps.googleusercontent.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LE_CONFIG", path)
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "lightemails setup") {
		t.Fatalf("expected a hint to rerun setup: %v", err)
	}
}

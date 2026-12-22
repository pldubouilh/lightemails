package main

import (
	"bufio"
	"errors"
	"fmt"
	"net/mail"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"
	"unicode/utf8"
)

var stdin = bufio.NewReader(os.Stdin)

func ask(label, def string) string {
	if def != "" {
		fmt.Printf("%s [%s]: ", label, def)
	} else {
		fmt.Printf("%s: ", label)
	}
	line, err := stdin.ReadString('\n')
	if err != nil && line == "" {
		fmt.Println()
		os.Exit(1) // EOF / Ctrl-D
	}
	if line = strings.TrimSpace(line); line == "" {
		return def
	}
	return line
}

func stty(args ...string) error {
	cmd := exec.Command("stty", args...)
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

// askSecret reads a line without echo (via stty; falls back to visible input).
func askSecret(label string) string {
	fmt.Printf("%s: ", label)
	if stty("-echo") == nil {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt)
		stop := make(chan struct{})
		go func() {
			select {
			case <-sig:
				stty("echo")
				fmt.Println()
				os.Exit(130)
			case <-stop:
			}
		}()
		defer func() {
			close(stop)
			signal.Stop(sig)
			stty("echo")
			fmt.Println()
		}()
	}
	line, err := stdin.ReadString('\n')
	if err != nil && line == "" {
		os.Exit(1)
	}
	return strings.TrimRight(line, "\r\n")
}

// askInstancePassword asks for a new instance password twice.
func askInstancePassword() string {
	fmt.Println("\nChoose an instance password. It encrypts your credentials on disk and")
	fmt.Println("unlocks the web UI (the browser can remember it).")
	for {
		p := askSecret("Instance password (min. 8 characters)")
		if utf8.RuneCountInString(p) < 8 {
			fmt.Println("Too short.")
			continue
		}
		if askSecret("Repeat instance password") != p {
			fmt.Println("Passwords do not match.")
			continue
		}
		return p
	}
}

func domainOf(email string) string {
	if i := strings.LastIndexByte(email, '@'); i >= 0 {
		return email[i+1:]
	}
	return ""
}

func withPort(hostport, port string) string {
	if hostport != "" && !strings.Contains(hostport, ":") {
		return hostport + ":" + port
	}
	return hostport
}

// runSetup is the interactive onboarding: account, credentials, connection
// test, instance password, then writes the config file (mode 0600).
func runSetup(path string) error {
	fmt.Println("lightemails setup")
	fmt.Println("=================")
	fmt.Printf("Config file: %s\n\n", path)
	if _, err := os.Stat(path); err == nil {
		if a := strings.ToLower(ask("A config already exists. Overwrite it? (y/N)", "")); a != "y" && a != "yes" {
			return errors.New("aborted")
		}
	}
	fmt.Println("Account type:")
	fmt.Println("  1) Gmail (app password)")
	fmt.Println("  2) Other IMAP provider")
	kind := ""
	for kind != "1" && kind != "2" {
		kind = ask("Choose 1 or 2", "1")
	}

	cfg := &Config{path: path, Listen: "127.0.0.1:8025", SaveSent: "auto"}
	for {
		cfg.Email = ask("Email address", "")
		if _, err := mail.ParseAddress(cfg.Email); err == nil && strings.Contains(cfg.Email, "@") {
			break
		}
		fmt.Println("That does not look like an email address.")
	}
	cfg.Name = ask("Display name", "")
	sec := &Secrets{}

	switch kind {
	case "1":
		cfg.IMAP, cfg.SMTP = "imap.gmail.com:993", "smtp.gmail.com:465"
		cfg.User = cfg.Email
		fmt.Println()
		fmt.Println("Gmail needs an app password (2-step verification must be on):")
		fmt.Println("create one at https://myaccount.google.com/apppasswords and paste it below.")
		for sec.Password == "" {
			// Google displays it in groups of 4 ("abcd efgh ijkl mnop")
			sec.Password = strings.ReplaceAll(askSecret("App password"), " ", "")
		}
	default:
		d := domainOf(cfg.Email)
		defIMAP, defSMTP := "imap."+d+":993", "smtp."+d+":465"
		if isGmailAddr(cfg.Email) {
			defIMAP, defSMTP = "imap.gmail.com:993", "smtp.gmail.com:465"
		}
		cfg.IMAP = withPort(ask("IMAP server (host:port, TLS)", defIMAP), "993")
		if strings.HasSuffix(cfg.IMAP, ":143") {
			cfg.IMAPStartTLS = true
		}
		cfg.SMTP = withPort(ask("SMTP server (host:port; 465 = TLS, 587 = STARTTLS)", defSMTP), "465")
		cfg.SMTPStartTLS = strings.HasSuffix(cfg.SMTP, ":587")
		cfg.User = ask("Login", cfg.Email)
		for sec.Password == "" {
			sec.Password = askSecret("Password")
		}
	}

	fmt.Print("\nTesting the IMAP connection... ")
	st := newStore(cfg)
	st.vault.set(sec)
	folders, gmail, err := st.Folders()
	st.Close()
	if err != nil {
		fmt.Println("failed.")
		return err
	}
	fmt.Printf("OK (gmail=%v, folders: %v)\n", gmail, folders)

	pass := askInstancePassword()
	fmt.Print("Encrypting... ")
	sealed, err := sealSecrets(pass, sec)
	if err != nil {
		return err
	}
	vals := map[string]string{
		"LE_EMAIL": cfg.Email, "LE_NAME": cfg.Name, "LE_USER": cfg.User,
		"LE_IMAP": cfg.IMAP, "LE_SMTP": cfg.SMTP, "LE_SECRETS": sealed,
		"LE_LISTEN": cfg.Listen, "LE_SAVE_SENT": cfg.SaveSent,
	}
	if old, err := readConfigFile(path); err == nil {
		vals["LE_ARCHIVE"], vals["LE_MCP"] = old["LE_ARCHIVE"], old["LE_MCP"] // not asked here: keep them
	}
	if cfg.IMAPStartTLS {
		vals["LE_IMAP_TLS"] = "starttls"
	}
	if cfg.SMTPStartTLS {
		vals["LE_SMTP_TLS"] = "starttls"
	}
	if err := writeConfig(path, vals); err != nil {
		return err
	}
	fmt.Printf("done.\nSaved to %s (mode 0600). Credentials are encrypted with your instance password.\n\n", path)
	return nil
}

// writeConfig writes a fresh config file atomically with mode 0600.
func writeConfig(path string, kv map[string]string) error {
	var b strings.Builder
	b.WriteString("# lightemails config, written by \"lightemails setup\" on " + time.Now().Format("2006-01-02") + ".\n")
	b.WriteString("# LE_SECRETS is encrypted with your instance password. Env vars with the same names override these values.\n")
	for _, k := range configKeys {
		if v, ok := kv[k]; ok && v != "" {
			if strings.ContainsAny(v, "\r\n") {
				return fmt.Errorf("invalid value for %s", k)
			}
			b.WriteString(k + "=" + v + "\n")
		}
	}
	tmp := path + ".tmp"
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

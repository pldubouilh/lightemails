package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
)

// Config holds everything lightemails needs. It is read from a KEY=VALUE file
// next to the binary (or $LE_CONFIG), written by "lightemails setup";
// environment variables override it. Credentials are only stored encrypted
// (LE_SECRETS, sealed with the instance password).
type Config struct {
	path string

	Email string // LE_EMAIL: your address
	Name  string // LE_NAME: display name for From
	User  string // LE_USER: login (default: LE_EMAIL)

	IMAP         string // LE_IMAP: host:port
	IMAPStartTLS bool   // LE_IMAP_TLS=starttls
	SMTP         string // LE_SMTP: host:port
	SMTPStartTLS bool   // LE_SMTP_TLS=starttls (default for port 587)

	Sealed string // LE_SECRETS: encrypted password

	Listen   string // LE_LISTEN: loopback host:port (default 127.0.0.1:8025)
	SaveSent string // LE_SAVE_SENT: auto|yes|no (auto = no on Gmail, yes elsewhere)
	Archive  string // LE_ARCHIVE: no|yes|folder, local copy of all mail (default no)
	MCP      string // LE_MCP: no|yes, lets "lightemails mcp" read the archive (default no)
}

var configKeys = []string{
	"LE_EMAIL", "LE_NAME", "LE_USER", "LE_IMAP", "LE_IMAP_TLS", "LE_SMTP",
	"LE_SMTP_TLS", "LE_SECRETS", "LE_LISTEN", "LE_SAVE_SENT",
	"LE_ARCHIVE", "LE_MCP",
}

// configPath: $LE_CONFIG, else lightemails.conf next to the executable, else ./lightemails.conf.
func configPath() string {
	if p := os.Getenv("LE_CONFIG"); p != "" {
		return p
	}
	if exe, err := os.Executable(); err == nil {
		if exe, err = filepath.EvalSymlinks(exe); err == nil {
			p := filepath.Join(filepath.Dir(exe), "lightemails.conf")
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return "lightemails.conf"
}

func readConfigFile(path string) (map[string]string, error) {
	vals := map[string]string{}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return vals, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Mode().Perm()&0o077 != 0 {
		fmt.Fprintf(os.Stderr, "warning: %s is readable by other users; run: chmod 600 %s\n", path, path)
	}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d: expected KEY=VALUE", path, n)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		vals[k] = v
	}
	return vals, sc.Err()
}

func loadConfig() (*Config, error) {
	path := configPath()
	vals, err := readConfigFile(path)
	if err != nil {
		return nil, err
	}
	if vals["LE_OAUTH_CLIENT_ID"] != "" {
		return nil, fmt.Errorf("%s uses Gmail OAuth, which lightemails no longer supports: run \"lightemails setup\" with an app password", path)
	}
	for _, k := range configKeys {
		if v, ok := os.LookupEnv(k); ok {
			vals[k] = v
		}
	}
	c := &Config{
		path:     path,
		Email:    vals["LE_EMAIL"],
		Name:     vals["LE_NAME"],
		User:     vals["LE_USER"],
		IMAP:     vals["LE_IMAP"],
		SMTP:     vals["LE_SMTP"],
		Sealed:   vals["LE_SECRETS"],
		Listen:   vals["LE_LISTEN"],
		SaveSent: strings.ToLower(vals["LE_SAVE_SENT"]),
		Archive:  vals["LE_ARCHIVE"],
		MCP:      vals["LE_MCP"],
	}
	if c.User == "" {
		c.User = c.Email
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8025"
	}
	if c.SaveSent == "" {
		c.SaveSent = "auto"
	}
	if c.IMAP == "" && c.SMTP == "" && isGmailAddr(c.Email) {
		c.IMAP, c.SMTP = "imap.gmail.com:993", "smtp.gmail.com:465"
	}
	if c.IMAP != "" && !strings.Contains(c.IMAP, ":") {
		c.IMAP += ":993"
	}
	if c.SMTP != "" && !strings.Contains(c.SMTP, ":") {
		c.SMTP += ":465"
	}
	c.IMAPStartTLS = strings.EqualFold(vals["LE_IMAP_TLS"], "starttls")
	switch strings.ToLower(vals["LE_SMTP_TLS"]) {
	case "starttls":
		c.SMTPStartTLS = true
	case "tls":
	default:
		c.SMTPStartTLS = strings.HasSuffix(c.SMTP, ":587")
	}
	return c, nil
}

func isGmailAddr(a string) bool {
	a = strings.ToLower(a)
	return strings.HasSuffix(a, "@gmail.com") || strings.HasSuffix(a, "@googlemail.com")
}

// archiveDir is the folder of the local mail archive, "" if it is off.
// Relative folders are relative to the config file.
func (c *Config) archiveDir() string {
	dir := c.Archive
	switch strings.ToLower(dir) {
	case "", "no", "off", "false", "0":
		return ""
	case "yes", "on", "true", "1":
		dir = "mail"
	}
	if rest, ok := strings.CutPrefix(dir, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, rest)
		}
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(filepath.Dir(c.path), dir)
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return dir
}

// mcpDir is the archive folder "lightemails mcp" reads, "" if the MCP server
// is off. It is an error to turn it on without the archive.
func (c *Config) mcpDir() (string, error) {
	switch strings.ToLower(c.MCP) {
	case "", "no", "off", "false", "0":
		return "", nil
	case "yes", "on", "true", "1":
	default:
		return "", fmt.Errorf("LE_MCP must be yes or no, got %q", c.MCP)
	}
	dir := c.archiveDir()
	if dir == "" {
		return "", fmt.Errorf("LE_MCP=yes needs the local archive: set LE_ARCHIVE=yes in %s", c.path)
	}
	return dir, nil
}

// configured reports whether setup has been run.
func (c *Config) configured() bool { return c.Email != "" && c.Sealed != "" }

// validate checks the config is complete and the listen address is loopback.
func (c *Config) validate() error {
	var missing []string
	if c.Email == "" {
		missing = append(missing, "LE_EMAIL")
	} else if _, err := mail.ParseAddress(c.Email); err != nil {
		return fmt.Errorf("LE_EMAIL: %v", err)
	}
	if c.IMAP == "" {
		missing = append(missing, "LE_IMAP")
	}
	if c.SMTP == "" {
		missing = append(missing, "LE_SMTP")
	}
	if c.Sealed == "" {
		missing = append(missing, "LE_SECRETS")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing config (in %s or environment): %s — run: lightemails setup", c.path, strings.Join(missing, ", "))
	}
	if _, err := c.mcpDir(); err != nil {
		return err
	}
	return checkLoopback(c.Listen)
}

func checkLoopback(listen string) error {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("LE_LISTEN: %v", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("LE_LISTEN must be a loopback IP address (e.g. 127.0.0.1:8025), got %q", listen)
	}
	return nil
}

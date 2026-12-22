// lightemails: a lean, local, Outlook-looking webmail client for IMAP/Gmail.
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const usage = `lightemails — lightweight local email client (IMAP / Gmail)

Usage:
  lightemails          start the web UI on 127.0.0.1 (runs setup first if unconfigured)
  lightemails setup    interactive onboarding (Gmail app password, or any IMAP server)
  lightemails check    test the IMAP connection (asks for the instance password)
  lightemails mcp      let an AI agent search the local archive (read-only MCP server on stdio)

Configuration lives in lightemails.conf next to the binary (or $LE_CONFIG),
written by "lightemails setup". Credentials are stored only encrypted with your
instance password (LE_SECRETS); the web UI asks for it to unlock them.
Environment variables with the same names override the file:

  LE_EMAIL, LE_NAME, LE_USER       account
  LE_IMAP=host:993                 IMAP server (implicit TLS; LE_IMAP_TLS=starttls)
  LE_SMTP=host:465                 SMTP server (465 = TLS, 587 = STARTTLS; LE_SMTP_TLS=tls|starttls)
  LE_SECRETS                       encrypted credentials
  LE_LISTEN=127.0.0.1:8025         loopback address for the web UI
  LE_SAVE_SENT=auto                copy sent mail to Sent: auto (not on Gmail) | yes | no
  LE_ARCHIVE=no                    keep an unencrypted local copy of all mail: no | yes (mail/ next to the config) | folder
  LE_MCP=no                        let "lightemails mcp" give AI agents read access to the archive: no | yes (needs LE_ARCHIVE)
`

func main() {
	log.SetFlags(log.Ltime)
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "":
		if !cfg.configured() {
			fmt.Println("No configuration found, starting setup.")
			fmt.Println()
			if err := runSetup(cfg.path); err != nil {
				log.Fatal(err)
			}
			if cfg, err = loadConfig(); err != nil {
				log.Fatal(err)
			}
		}
	case "setup":
		if err := runSetup(cfg.path); err != nil {
			log.Fatal(err)
		}
		return
	case "check":
		if err := cfg.validate(); err != nil {
			log.Fatal(err)
		}
		st := newStore(cfg)
		sec, err := openSecrets(askSecret("Instance password"), cfg.Sealed)
		if err != nil {
			log.Fatal(err)
		}
		st.vault.set(sec)
		folders, gmail, err := st.Folders()
		if err != nil {
			log.Fatal(err)
		}
		status, err := st.Status()
		if err != nil {
			log.Fatal(err)
		}
		st.Close()
		fmt.Printf("OK: gmail=%v folders=%v inbox: %d unseen\n", gmail, folders, status.Unseen)
		return
	case "mcp":
		dir, err := cfg.mcpDir()
		if err != nil {
			log.Fatal(err)
		}
		if dir == "" {
			log.Fatalf("the MCP server is off: set LE_MCP=yes and LE_ARCHIVE=yes in %s, and restart lightemails", cfg.path)
		}
		if err := runMCP(dir, os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	default:
		fmt.Print(usage)
		if cmd != "help" && cmd != "-h" && cmd != "--help" {
			os.Exit(2)
		}
		return
	}

	if err := cfg.validate(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		fmt.Fprint(os.Stderr, "\n"+usage)
		os.Exit(1)
	}
	ln, err := listenLoopback(cfg.Listen)
	if err != nil {
		log.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	store := newStore(cfg)
	ctx, stop := context.WithCancel(context.Background())
	archived := make(chan struct{})
	if dir := cfg.archiveDir(); dir != "" {
		a, err := openArchive(dir, cfg.Email)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("archive: copying mail to %s once unlocked", dir)
		go func() {
			a.run(ctx, store)
			a.Close()
			close(archived)
		}()
	} else {
		close(archived)
	}
	srv := &http.Server{
		Handler:           newServer(cfg, store, port),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
		stop()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()
	log.Printf("lightemails for %s: open http://127.0.0.1:%s/ and unlock with your instance password", cfg.Email, port)
	if err := srv.Serve(ln); err != http.ErrServerClosed {
		log.Fatal(err)
	}
	select {
	case <-archived:
	case <-time.After(5 * time.Second): // mid-download; the archive survives being cut off
	}
	store.Close()
}

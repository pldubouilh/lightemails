# lightemails

A lean local IMAP email client, with a fast lightweight web interface with optional MCP

<img width="1432" height="708" alt="2026-12-20-16:58:09" src="https://github.com/user-attachments/assets/3f1be40f-7c3d-457d-85ca-d3de0146da6d" />

- Plain HTML/CSS/JS UI, no framework or build step, embedded in the binary.
- Written in Go with a 1 dependency (SQLite driver [mattn/go-sqlite3](https://github.com/mattn/go-sqlite3))
- Everything is read live from IMAP. Optional [local archive](#local-archive-and-mcp), that an AI agent can search through MCP.
- Fast lightweight keyboard-driven interface. Automatic dark mode, and light theming possible.

## Build

```sh
make
```

This runs `go build -tags sqlite_fts5 -o lightemails .` and needs Go and a C compiler (for SQLite). Without the `sqlite_fts5` tag everything but the archive works.

## Setup

Just run it:

```sh
./lightemails
```

With no config it starts an interactive setup in the terminal:

1. Choose **Gmail** or **another IMAP provider**.
2. Enter your address and display name, then:
   - Gmail: an [app password](https://myaccount.google.com/apppasswords) (needs 2-step verification). The Gmail servers are preset.
   - Other IMAP: your IMAP/SMTP servers and password.
3. The IMAP login is tested before anything is saved.
4. Choose an **instance password**. Your IMAP password is encrypted with it (PBKDF2-SHA256, 600k iterations, AES-256-GCM) and written to `lightemails.conf` next to the binary (mode 0600). No credential is ever stored in plaintext.

Run `./lightemails setup` to redo it, and `./lightemails check` to test the connection.

Then open http://127.0.0.1:8025/ and unlock with the instance password. The backend only decrypts the credentials in memory once unlocked, and every API call needs the session token returned by the unlock.

### Config keys

`lightemails.conf` (or the path in `$LE_CONFIG`) holds `KEY=VALUE` lines. Environment variables with the same names override the file.

| Key | Meaning |
| --- | --- |
| `LE_EMAIL`, `LE_NAME`, `LE_USER` | Address, display name, login (default: the address). |
| `LE_IMAP` | `host:port`, implicit TLS (`993`). `LE_IMAP_TLS=starttls` for STARTTLS. |
| `LE_SMTP` | `host:port`. `465` = implicit TLS, `587` = STARTTLS (`LE_SMTP_TLS` overrides). |
| `LE_SECRETS` | Encrypted credentials, written by setup. |
| `LE_LISTEN` | Loopback address of the UI, default `127.0.0.1:8025`. Non-loopback addresses are refused. |
| `LE_SAVE_SENT` | `auto` (default: copy sent mail to Sent, except on Gmail which does it itself), `yes`, `no`. |
| `LE_ARCHIVE` | `no` (default), `yes` (archive in `mail/` next to the config file), or a folder. |
| `LE_MCP` | `no` (default), `yes` enables MCP access - requires LE_ARCHIVE. |

Plaintext connections are never used: IMAP and SMTP always use TLS (implicit or STARTTLS, which is required if configured), with certificate verification.

## Local archive and MCP

Set `LE_ARCHIVE=yes` in `lightemails.conf` and restart to enable local email copy. While lightemails is running and unlocked, it will copy all the emails locally.

- `mail.db`: SQLite database with the text of every email and a full-text index.
- `attachments/ab/<sha256>.<ext>`: attachments, named by their content so that the same file is stored once.

The first import goes from the newest email to the oldest, text first, then attachments. It resumes after a restart. On Gmail it stops at 1.5 GB a day, because Google suspends IMAP access for accounts that download too much (about 2.5 GB).

The read-only MCP can be accessed with `lightemails mcp`. Use `LE_MCP` to enable it and restart - and use the following command to add it to your agent.

```sh
${FAV_AI_AGENT} mcp add lightemails -- /path/to/lightemails mcp
```

## Development

```sh
# unit + end-to-end tests 
make test
# real UI on fake data at http://127.0.0.1:8026/ (password: correct horse battery)
LE_DEMO=127.0.0.1:8026 go test -tags sqlite_fts5 -run TestDemo -timeout 0 .  
```

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/pldubouilh/lightemails/imap"
)

// Archive is an optional, add-only local copy of sent and received mail: the
// text in SQLite with a full-text index, attachments as files named by their
// SHA-256. lightemails writes it; "lightemails mcp" reads it.
type Archive struct {
	db  *sql.DB
	dir string

	systemic int       // messages that failed on their own during this pass
	slice    time.Time // when to pause the import to look for new mail
}

const (
	archiveFile  = "mail.db"
	archiveEvery = 30 * time.Second
	archiveBatch = 50
	archiveSlice = 30 * time.Second // look for new mail this often during the import
	maxSystemic  = 3                // more failures than this in a pass: the server is the problem
	maxAttachRaw = 60 << 20         // the IMAP client refuses literals over 64 MB
	attTries     = 5
	attGone      = 1000 // tries value for attachments that can never be downloaded

	// Gmail suspends IMAP access over about 2.5 GB of downloads a day; stay well
	// below so that the import never locks the user out of their mail.
	gmailDailyBytes = 1500 << 20
)

var (
	errDailyLimit = errors.New("daily download limit reached, continuing tomorrow")
	errNoFTS      = errors.New("this binary was built without full-text search; rebuild with: go build -tags sqlite_fts5 .")
)

const archiveSchema = `
CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
-- UIDs low..high of each folder are copied; high grows with new mail, low
-- goes down to 1 during the import
CREATE TABLE folders (box TEXT PRIMARY KEY, uidvalidity INTEGER NOT NULL, low INTEGER NOT NULL, high INTEGER NOT NULL);
CREATE TABLE skipped (box TEXT, uidvalidity INTEGER, uid INTEGER, error TEXT, PRIMARY KEY (box, uidvalidity, uid));
CREATE TABLE emails (
	id INTEGER PRIMARY KEY,
	box TEXT NOT NULL, uidvalidity INTEGER NOT NULL, uid INTEGER NOT NULL,
	message_id TEXT NOT NULL,
	thread TEXT NOT NULL,
	date INTEGER NOT NULL, -- unix seconds
	sender TEXT NOT NULL, to_list TEXT NOT NULL, cc_list TEXT NOT NULL, bcc_list TEXT NOT NULL,
	subject TEXT NOT NULL,
	body TEXT NOT NULL,
	files TEXT NOT NULL, -- attachment names
	UNIQUE (box, uidvalidity, uid)
);
CREATE INDEX emails_message_id ON emails (message_id);
CREATE INDEX emails_thread ON emails (thread);
CREATE INDEX emails_date ON emails (date);
CREATE TABLE attachments (
	id INTEGER PRIMARY KEY,
	email_id INTEGER NOT NULL REFERENCES emails (id),
	part TEXT NOT NULL, encoding TEXT NOT NULL,
	name TEXT NOT NULL, type TEXT NOT NULL, size INTEGER NOT NULL,
	path TEXT NOT NULL DEFAULT '', -- relative to this database, '' until downloaded
	tries INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX attachments_email ON attachments (email_id);
CREATE INDEX attachments_todo ON attachments (tries) WHERE path = '';
CREATE VIRTUAL TABLE emails_fts USING fts5 (subject, sender, to_list, cc_list, files, body,
	content='emails', content_rowid='id', tokenize='unicode61 remove_diacritics 2');
PRAGMA user_version = 1;
`

func archiveDSN(path, params string) string {
	return (&url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath(), RawQuery: params}).String()
}

// openArchive opens the archive in dir for writing, creating it if needed.
func openArchive(dir, account string) (*Archive, error) {
	if err := os.MkdirAll(filepath.Join(dir, "attachments"), 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, archiveFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // SQLite would use the umask
	if err != nil {
		return nil, err
	}
	f.Close()
	// Modes only apply to new files: tighten what may have been created or
	// restored with looser ones. SQLite gives its -wal and -shm files the
	// mode of the database.
	for _, p := range []string{dir, filepath.Join(dir, "attachments"), path, path + "-wal", path + "-shm"} {
		mode := os.FileMode(0o600)
		if p == dir || p == filepath.Join(dir, "attachments") {
			mode = 0o700
		}
		if err := os.Chmod(p, mode); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite3", archiveDSN(path, "_journal_mode=WAL&_busy_timeout=10000&_foreign_keys=1"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	a := &Archive{db: db, dir: dir}
	if err := a.init(account); err != nil {
		db.Close()
		return nil, fmt.Errorf("archive %s: %w", path, err)
	}
	return a, nil
}

func (a *Archive) init(account string) error {
	if err := checkFTS(a.db); err != nil {
		return err
	}
	var version int
	if err := a.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		err := a.tx(func(tx *sql.Tx) error {
			if _, err := tx.Exec(archiveSchema); err != nil {
				return err
			}
			_, err := tx.Exec("INSERT INTO meta VALUES ('account', ?)", account)
			return err
		})
		if err != nil {
			return err
		}
	case 1:
	default:
		return fmt.Errorf("made by a newer lightemails (version %d)", version)
	}
	var have string
	if err := a.db.QueryRow("SELECT value FROM meta WHERE key = 'account'").Scan(&have); err != nil {
		return err
	}
	if !strings.EqualFold(have, account) {
		return fmt.Errorf("belongs to %s, not %s; set LE_ARCHIVE to another folder", have, account)
	}
	// give failed attachments another chance at every start
	_, err := a.db.Exec("UPDATE attachments SET tries = 0 WHERE path = '' AND tries < ?", attGone)
	return err
}

func checkFTS(db *sql.DB) error {
	var on bool
	if err := db.QueryRow("SELECT sqlite_compileoption_used('ENABLE_FTS5')").Scan(&on); err != nil {
		return err
	}
	if !on {
		return errNoFTS
	}
	return nil
}

func (a *Archive) Close() error { return a.db.Close() }

func (a *Archive) tx(fn func(tx *sql.Tx) error) error {
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// run keeps the archive up to date until ctx ends. It only works while the
// credentials are unlocked.
func (a *Archive) run(ctx context.Context, s *Store) {
	wait, last, retried := archiveEvery, "", false
	for {
		if _, err := s.vault.get(); err == nil {
			more := false
			if !retried {
				err = a.retrySkipped(s)
				retried = err == nil
			}
			if err == nil {
				more, err = a.sync(ctx, s)
			}
			switch {
			case ctx.Err() != nil:
				return
			case err == nil:
				wait, last = archiveEvery, ""
				if more {
					continue
				}
			case errors.Is(err, errLocked):
			case errors.Is(err, errDailyLimit):
				if last != err.Error() {
					last = err.Error()
					log.Printf("archive: %v", err)
				}
			default:
				wait = min(wait*2, 15*time.Minute)
				if last != err.Error() {
					last = err.Error()
					log.Printf("archive: %v (will retry)", err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

type folderState struct {
	validity, low, high uint32
}

// sync copies new mail, then continues the import (newest first), then
// downloads attachments. It returns more=true if it stopped only to let new
// mail through.
func (a *Archive) sync(ctx context.Context, s *Store) (more bool, err error) {
	a.systemic, a.slice = 0, time.Now().Add(archiveSlice)
	if err := s.with(func(*imap.Client) error { return nil }); err != nil { // learn the folders
		return false, err
	}
	boxes := []string{"inbox", "sent"}
	if _, err := s.mailbox("all"); err == nil && s.isGmail() {
		boxes = []string{"all"} // everything except spam and trash
	}
	limit := a.budget(s, 0)
	start := time.Now()
	states := map[string]*folderState{}
	for _, box := range boxes {
		st, err := a.syncNew(ctx, s, box)
		if errors.Is(err, errBadBox) {
			continue
		}
		if err != nil {
			return false, err
		}
		states[box] = st
	}
	// mail that was there at start is now copied (or left to the import)
	if _, err := a.db.Exec("INSERT OR REPLACE INTO meta VALUES ('synced', ?)", start.Unix()); err != nil {
		return false, err
	}
	if limit != nil {
		return false, limit // new text is tiny and was still copied, the rest waits
	}
	for _, box := range boxes {
		if st := states[box]; st != nil && st.low > 1 {
			if more, err := a.backfill(ctx, s, box, st); more || err != nil {
				return more, err
			}
		}
	}
	return a.fetchAttachments(ctx, s)
}

// syncNew copies mail that arrived since the last pass.
func (a *Archive) syncNew(ctx context.Context, s *Store, box string) (*folderState, error) {
	name, err := s.mailbox(box)
	if err != nil {
		return nil, err
	}
	fs := &folderState{}
	err = a.db.QueryRow("SELECT uidvalidity, low, high FROM folders WHERE box = ?", box).Scan(&fs.validity, &fs.low, &fs.high)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	known := err == nil
	var uids []uint32
	err = s.with(func(c *imap.Client) error {
		st, err := c.Status(name)
		if err != nil {
			return err
		}
		if known && st.UIDValidity == fs.validity && st.UIDNext <= fs.high+1 {
			return nil
		}
		if known && st.UIDValidity != fs.validity {
			log.Printf("archive: %s was renumbered by the server, checking it again", name)
			known = false
		}
		if err := s.selectAt(c, box, st.UIDValidity); err != nil {
			return err
		}
		from := uint32(1)
		if known {
			from = fs.high + 1
		}
		all, err := c.UIDSearch("UID", fmt.Sprintf("%d:*", from))
		if err != nil {
			return err
		}
		for _, u := range all { // "n:*" always includes the last message
			if u >= from {
				uids = append(uids, u)
			}
		}
		slices.Sort(uids)
		if !known {
			fs.validity, fs.high = st.UIDValidity, 0
			if len(uids) > 0 {
				fs.high = uids[len(uids)-1]
			}
			fs.low = fs.high + 1 // everything is left to the import
			uids = nil
			return a.saveState(box, fs)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for batch := range slices.Chunk(uids, archiveBatch) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := a.copy(s, box, fs.validity, batch); err != nil {
			return nil, err
		}
		fs.high = batch[len(batch)-1]
		if err := a.saveState(box, fs); err != nil {
			return nil, err
		}
	}
	return fs, nil
}

func (a *Archive) saveState(box string, fs *folderState) error {
	_, err := a.db.Exec("INSERT OR REPLACE INTO folders (box, uidvalidity, low, high) VALUES (?, ?, ?, ?)", box, fs.validity, fs.low, fs.high)
	return err
}

// backfill imports existing mail from the newest to the oldest.
func (a *Archive) backfill(ctx context.Context, s *Store, box string, fs *folderState) (more bool, err error) {
	var uids []uint32
	err = s.with(func(c *imap.Client) error {
		if err := s.selectAt(c, box, fs.validity); err != nil {
			return err
		}
		if uids, err = c.UIDSearch("UID", fmt.Sprintf("1:%d", fs.low-1)); err != nil {
			return err
		}
		if s.isGmail() && box == "all" && len(uids) > 0 {
			// old drafts: the Drafts index only covers the latest ones
			drafts, err := c.UIDSearch("X-GM-RAW", imap.Quote("in:drafts"))
			if err != nil {
				return err
			}
			uids = slices.DeleteFunc(uids, func(u uint32) bool { return slices.Contains(drafts, u) })
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	slices.Sort(uids)
	slices.Reverse(uids)
	left := len(uids)
	for batch := range slices.Chunk(uids, archiveBatch) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if time.Now().After(a.slice) {
			log.Printf("archive: importing, %d emails to go", left)
			return true, nil
		}
		if err := a.budget(s, 0); err != nil {
			return false, err
		}
		if err := a.copy(s, box, fs.validity, batch); err != nil {
			return false, err
		}
		left -= len(batch)
		fs.low = batch[len(batch)-1]
		if err := a.saveState(box, fs); err != nil {
			return false, err
		}
	}
	fs.low = 1
	if err := a.saveState(box, fs); err != nil {
		return false, err
	}
	var n int
	a.db.QueryRow("SELECT count(*) FROM emails").Scan(&n)
	log.Printf("archive: %s is imported, %d emails in the archive", box, n)
	return false, nil
}

// copy stores one batch. If it fails while the connection works, a message
// the server (or our parser) chokes on is isolated and skipped, so that it
// cannot block the rest.
func (a *Archive) copy(s *Store, box string, validity uint32, uids []uint32) error {
	err := a.copyBatch(s, box, validity, uids)
	if err == nil || errors.Is(err, errLocked) || errors.Is(err, errRenumbered) {
		return err
	}
	if s.with(func(c *imap.Client) error { return c.Noop() }) != nil {
		return err // the connection is down
	}
	if len(uids) == 1 {
		if a.systemic++; a.systemic > maxSystemic {
			return err
		}
		log.Printf("archive: skipping message %d in %s: %v", uids[0], box, err)
		_, err = a.db.Exec("INSERT OR REPLACE INTO skipped VALUES (?, ?, ?, ?)", box, validity, uids[0], err.Error())
		return err
	}
	mid := len(uids) / 2
	if err := a.copy(s, box, validity, uids[:mid]); err != nil {
		return err
	}
	return a.copy(s, box, validity, uids[mid:])
}

// retrySkipped tries skipped messages again, once per start.
func (a *Archive) retrySkipped(s *Store) error {
	type ref struct {
		box           string
		validity, uid uint32
	}
	var refs []ref
	rows, err := a.db.Query("SELECT k.box, k.uidvalidity, k.uid FROM skipped k JOIN folders f USING (box, uidvalidity)")
	if err != nil {
		return err
	}
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.box, &r.validity, &r.uid); err != nil {
			rows.Close()
			return err
		}
		refs = append(refs, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, r := range refs {
		if err := a.copyBatch(s, r.box, r.validity, []uint32{r.uid}); err != nil {
			if s.with(func(c *imap.Client) error { return c.Noop() }) != nil {
				return err
			}
			continue
		}
		if _, err := a.db.Exec("DELETE FROM skipped WHERE box = ? AND uidvalidity = ? AND uid = ?", r.box, r.validity, r.uid); err != nil {
			return err
		}
	}
	return nil
}

var errRenumbered = errors.New("the folder was renumbered by the server")

// selectAt selects a folder and checks that its UIDs still mean the same.
func (s *Store) selectAt(c *imap.Client, box string, validity uint32) error {
	if err := s.selectBox(c, box); err != nil {
		return err
	}
	if c.UIDValidity != validity { // a pooled connection may know an old value
		c.Selected = ""
		if err := s.selectBox(c, box); err != nil {
			return err
		}
	}
	if c.UIDValidity != validity {
		return errRenumbered
	}
	return nil
}

func (a *Archive) copyBatch(s *Store, box string, validity uint32, uids []uint32) error {
	var msgs []*Message
	var metas []*meta
	size := 0
	err := s.with(func(c *imap.Client) error {
		if err := s.selectAt(c, box, validity); err != nil {
			return err
		}
		all, err := s.fetchMetas(c, true, imap.UIDSet(uids))
		if err != nil {
			return err
		}
		ix, err := s.readDrafts(c)
		if err != nil {
			return err
		}
		for _, md := range all {
			if _, draft := ix.byID[strings.ToLower(strings.TrimSpace(md.env.MessageID))]; draft || md.flags[`\draft`] {
				continue
			}
			if md.textP != nil && md.textP.Size > 200 {
				md.htmlP = nil // only needed when the text version is empty
			}
			for _, p := range []*imap.BodyPart{md.textP, md.htmlP} {
				if p != nil {
					size += min(p.Size, maxBodyBytes)
				}
			}
			metas = append(metas, md)
		}
		if err := s.selectAt(c, box, validity); err != nil { // readDrafts may have moved away
			return err
		}
		msgs, err = s.fetchBodies(c, box, metas)
		return err
	})
	if err != nil {
		return err
	}
	if err := a.addUsage(size); err != nil {
		return err
	}
	return a.tx(func(tx *sql.Tx) error {
		for i, m := range msgs {
			if err := insertEmail(tx, validity, m, metas[i].atts); err != nil {
				return err
			}
		}
		return nil
	})
}

func addrText(l []Addr) string {
	parts := make([]string, len(l))
	for i, a := range l {
		parts[i] = a.Addr
		if a.Name != "" {
			parts[i] = a.Name + " <" + a.Addr + ">"
		}
	}
	return strings.Join(parts, ", ")
}

func insertEmail(tx *sql.Tx, validity uint32, m *Message, parts []*imap.BodyPart) error {
	mid := m.MessageID
	sender := addrText([]Addr{m.From})
	if mid == "" {
		h := sha256.Sum256([]byte(strings.Join([]string{m.Date.UTC().String(), sender, addrText(m.To), m.Subject, m.Text}, "\x00")))
		mid = "sha256:" + hex.EncodeToString(h[:])
	}
	// The same email seen in another folder, or again after the server
	// renumbered this one: keep one copy, with its current location.
	var id int64
	var oldBox string
	err := tx.QueryRow("SELECT id, box FROM emails WHERE message_id = ? AND (box <> ? OR uidvalidity <> ?) ORDER BY box <> ? LIMIT 1",
		mid, m.Box, validity, m.Box).Scan(&id, &oldBox)
	if err == nil {
		if oldBox == m.Box {
			_, err = tx.Exec("UPDATE OR IGNORE emails SET uidvalidity = ?, uid = ? WHERE id = ?", validity, m.UID, id)
		}
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	names := make([]string, len(m.Attachments))
	for i, at := range m.Attachments {
		names[i] = at.Name
	}
	files := strings.Join(names, "\n")
	to, cc := addrText(m.To), addrText(m.Cc)
	date := int64(0)
	if !m.Date.IsZero() {
		date = m.Date.Unix()
	}
	res, err := tx.Exec(`INSERT OR IGNORE INTO emails (box, uidvalidity, uid, message_id, thread, date, sender, to_list, cc_list, bcc_list, subject, body, files)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.Box, validity, m.UID, mid, m.ThreadKey, date, sender, to, cc, addrText(m.Bcc), m.Subject, m.Text, files)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err // already there
	}
	if id, err = res.LastInsertId(); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO emails_fts (rowid, subject, sender, to_list, cc_list, files, body) VALUES (?, ?, ?, ?, ?, ?, ?)",
		id, m.Subject, sender, to, cc, files, m.Text); err != nil {
		return err
	}
	for i, at := range m.Attachments {
		tries := 0
		if parts[i].Size > maxAttachRaw {
			tries = attGone
		}
		if _, err := tx.Exec("INSERT INTO attachments (email_id, part, encoding, name, type, size, tries) VALUES (?, ?, ?, ?, ?, ?, ?)",
			id, at.Part, parts[i].Encoding, at.Name, at.Type, at.Size, tries); err != nil {
			return err
		}
	}
	return nil
}

// ---- attachments ----

type attTodo struct {
	id             int64
	box            string
	uid, validity  uint32
	part, enc, nam string
	size           int
}

const attTodoFrom = ` FROM attachments a JOIN emails e ON e.id = a.email_id
	JOIN folders f ON f.box = e.box AND f.uidvalidity = e.uidvalidity WHERE a.path = '' AND a.tries < ?`

func (a *Archive) todoAttachments() ([]attTodo, error) {
	rows, err := a.db.Query("SELECT a.id, e.box, e.uid, e.uidvalidity, a.part, a.encoding, a.name, a.size"+attTodoFrom+
		" ORDER BY a.tries, e.date DESC LIMIT 50", attTries)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []attTodo
	for rows.Next() {
		var t attTodo
		if err := rows.Scan(&t.id, &t.box, &t.uid, &t.validity, &t.part, &t.enc, &t.nam, &t.size); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// fetchAttachments downloads missing attachments, newest emails first.
func (a *Archive) fetchAttachments(ctx context.Context, s *Store) (more bool, err error) {
	done := 0
	for {
		todo, err := a.todoAttachments()
		if err != nil {
			return false, err
		}
		if len(todo) == 0 {
			if done > 0 {
				log.Printf("archive: attachments are up to date")
			}
			return false, nil
		}
		for _, t := range todo {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if time.Now().After(a.slice) {
				var left int
				a.db.QueryRow("SELECT count(*)"+attTodoFrom, attTries).Scan(&left)
				log.Printf("archive: %d attachments to go", left)
				return true, nil
			}
			if err := a.budget(s, t.size/3*4); err != nil {
				return false, err
			}
			if err := a.fetchAttachment(s, t); err != nil {
				if errors.Is(err, errLocked) || s.with(func(c *imap.Client) error { return c.Noop() }) != nil {
					return false, err
				}
				if _, err := a.db.Exec("UPDATE attachments SET tries = tries + 1 WHERE id = ?", t.id); err != nil {
					return false, err
				}
				if a.systemic++; a.systemic > maxSystemic {
					return false, err
				}
				log.Printf("archive: attachment %q: %v", t.nam, err)
				continue
			}
			done++
		}
	}
}

func (a *Archive) fetchAttachment(s *Store, t attTodo) error {
	var raw []byte
	gone := false
	err := s.with(func(c *imap.Client) error {
		if err := s.selectAt(c, t.box, t.validity); err != nil {
			return err
		}
		ms, err := c.Fetch(true, strconv.FormatUint(uint64(t.uid), 10), "(BODY.PEEK["+t.part+"])")
		if err != nil {
			return err
		}
		gone = true // deleted on the server since
		for _, m := range ms {
			if v, ok := m["BODY["+t.part+"]"].(string); ok {
				raw, gone = []byte(v), false
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if gone {
		_, err := a.db.Exec("UPDATE attachments SET tries = ? WHERE id = ?", attGone, t.id)
		return err
	}
	if err := a.addUsage(len(raw)); err != nil {
		return err
	}
	data := decodeTransfer(raw, t.enc)
	rel, err := a.writeFile(t.nam, data)
	if err != nil {
		return err
	}
	_, err = a.db.Exec("UPDATE attachments SET path = ?, size = ? WHERE id = ?", rel, len(data), t.id)
	return err
}

var reExt = regexp.MustCompile(`^\.[a-z0-9]{1,8}$`)

// writeFile stores data as attachments/ab/<sha256>.<ext>: the same file sent
// many times is kept once, and names from emails never reach the file system
// (only a plain extension, so that other programs recognise the file).
func (a *Archive) writeFile(name string, data []byte) (rel string, err error) {
	h := sha256.Sum256(data)
	sum := hex.EncodeToString(h[:])
	ext := strings.ToLower(filepath.Ext(name))
	if !reExt.MatchString(ext) {
		ext = ""
	}
	rel = "attachments/" + sum[:2] + "/" + sum + ext
	path := filepath.Join(a.dir, filepath.FromSlash(rel))
	if st, err := os.Stat(path); err == nil && st.Size() == int64(len(data)) {
		return rel, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "tmp-*") // mode 0600
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return rel, nil
}

// ---- daily download budget ----

func usageKey() string { return "bytes:" + time.Now().UTC().Format("2006-01-02") }

func (a *Archive) addUsage(n int) error {
	return a.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM meta WHERE key LIKE 'bytes:%' AND key <> ?", usageKey()); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO meta VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = value + excluded.value", usageKey(), n)
		return err
	})
}

// budget returns errDailyLimit if downloading n more bytes today could get the
// Gmail account suspended.
func (a *Archive) budget(s *Store, n int) error {
	if !s.isGmail() {
		return nil
	}
	var used int
	err := a.db.QueryRow("SELECT CAST(value AS INTEGER) FROM meta WHERE key = ?", usageKey()).Scan(&used)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if used+n > gmailDailyBytes {
		return errDailyLimit
	}
	return nil
}

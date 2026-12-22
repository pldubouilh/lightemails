package main

import (
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net/mail"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pldubouilh/lightemails/htmltext"
	"github.com/pldubouilh/lightemails/imap"
)

const (
	pageSize     = 50
	maxBodyBytes = 1 << 20 // per text/html part
	maxThread    = 50
	maxConns     = 5
)

// Store talks to the IMAP server. It persists nothing (see Archive for that).
type Store struct {
	cfg   *Config
	vault *vault
	roots *x509.CertPool // nil = system roots (tests inject their own)

	sem  chan struct{}
	mu   sync.Mutex
	idle []*imap.Client

	fmu     sync.Mutex
	folders map[string]string // role -> mailbox name

	dmu  sync.Mutex
	dkey string      // Drafts folder state the cached index was read at
	dix  *draftIndex // cached Drafts index

	rmu    sync.Mutex
	recent map[string]recentList // cached Recent lists per folder

	gmail bool
}

// defaultRoots is nil (system CAs) except in tests.
var defaultRoots *x509.CertPool

func newStore(cfg *Config) *Store {
	v := &vault{sealed: cfg.Sealed}
	return &Store{cfg: cfg, vault: v, roots: defaultRoots, sem: make(chan struct{}, maxConns)}
}

func (s *Store) dial() (*imap.Client, error) {
	sec, err := s.vault.get()
	if err != nil {
		return nil, err
	}
	c, err := imap.Dial(s.cfg.IMAP, s.cfg.IMAPStartTLS, 60*time.Second, s.roots)
	if err != nil {
		return nil, err
	}
	if err = c.Login(s.cfg.User, sec.Password); err != nil {
		c.Close()
		return nil, fmt.Errorf("IMAP login failed: %w", err)
	}
	return c, nil
}

// with runs fn on a pooled, authenticated connection.
func (s *Store) with(fn func(c *imap.Client) error) error {
	s.sem <- struct{}{}
	defer func() { <-s.sem }()

	var c *imap.Client
	s.mu.Lock()
	if n := len(s.idle); n > 0 {
		c, s.idle = s.idle[n-1], s.idle[:n-1]
	}
	s.mu.Unlock()
	if c != nil && time.Since(c.LastUsed) > 20*time.Second {
		// health check: servers drop idle connections
		if time.Since(c.LastUsed) > 20*time.Minute || c.Noop() != nil {
			c.Close()
			c = nil
		}
	}
	if c == nil {
		var err error
		if c, err = s.dial(); err != nil {
			return err
		}
	}
	if err := s.ensureFolders(c); err != nil {
		c.Close()
		return err
	}
	err := fn(c)
	if err != nil && !imap.IsStatusError(err) {
		c.Close() // network/protocol error: drop the connection
		return err
	}
	s.mu.Lock()
	s.idle = append(s.idle, c)
	s.mu.Unlock()
	return err
}

// Close logs out all idle connections.
func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.idle {
		c.Logout()
	}
	s.idle = nil
}

var folderFallbacks = map[string][]string{
	"sent":   {"sent", "sent items", "sent messages", "sent mail"},
	"drafts": {"drafts", "draft"},
	"spam":   {"junk", "spam", "junk e-mail", "junk email", "bulk mail"},
	"trash":  {"trash", "deleted items", "deleted messages", "bin"},
}

var specialUse = map[string]string{`\sent`: "sent", `\drafts`: "drafts", `\junk`: "spam", `\trash`: "trash", `\all`: "all"}

func (s *Store) ensureFolders(c *imap.Client) error {
	s.fmu.Lock()
	defer s.fmu.Unlock()
	if s.folders != nil {
		return nil
	}
	mbs, err := c.List()
	if err != nil {
		return err
	}
	f := map[string]string{"inbox": "INBOX"}
	for _, mb := range mbs {
		for _, a := range mb.Attrs {
			if role, ok := specialUse[strings.ToLower(a)]; ok && f[role] == "" {
				f[role] = mb.Name
			}
		}
	}
	for role, names := range folderFallbacks {
		if f[role] != "" {
			continue
		}
	outer:
		for _, want := range names {
			for _, mb := range mbs {
				n := strings.ToLower(mb.Name)
				n = strings.TrimPrefix(strings.TrimPrefix(n, "inbox."), "inbox/")
				if n == want && !hasAttr(mb.Attrs, `\noselect`) {
					f[role] = mb.Name
					break outer
				}
			}
		}
	}
	s.folders = f
	s.gmail = c.Caps["X-GM-EXT-1"]
	log.Printf("folders: %v (gmail=%v)", f, s.gmail)
	return nil
}

func hasAttr(attrs []string, a string) bool {
	for _, x := range attrs {
		if strings.EqualFold(x, a) {
			return true
		}
	}
	return false
}

var errBadBox = errors.New("unknown or unavailable folder")

func (s *Store) mailbox(role string) (string, error) {
	s.fmu.Lock()
	defer s.fmu.Unlock()
	if n := s.folders[role]; n != "" {
		return n, nil
	}
	return "", errBadBox
}

func (s *Store) isGmail() bool {
	s.fmu.Lock()
	defer s.fmu.Unlock()
	return s.gmail
}

// selectBox selects the mailbox for a role.
func (s *Store) selectBox(c *imap.Client, role string) error {
	name, err := s.mailbox(role)
	if err != nil {
		return err
	}
	return c.Select(name)
}

// ---- JSON types ----

type Addr struct {
	Name string `json:"name"`
	Addr string `json:"addr"`
}

type Row struct {
	Key        string    `json:"key"`
	UIDs       []uint32  `json:"uids"`
	UID        uint32    `json:"uid"`
	From       []Addr    `json:"from"`
	Subject    string    `json:"subject"`
	Date       time.Time `json:"date"`
	Unseen     bool      `json:"unseen"`
	Answered   bool      `json:"answered"`
	Flagged    bool      `json:"flagged"`
	Attachment bool      `json:"attachment"`
	Count      int       `json:"count"`
	Draft      bool      `json:"draft,omitempty"` // the conversation has a draft reply
}

type ListResp struct {
	Box     string  `json:"box"`
	Total   int     `json:"total"`
	Cursor  *string `json:"cursor"`
	Threads []*Row  `json:"threads"`
}

type Attachment struct {
	Part string `json:"part"`
	Name string `json:"name"`
	Size int    `json:"size"`
	Type string `json:"type"`
}

type Message struct {
	Box         string       `json:"box"`
	UID         uint32       `json:"uid"`
	MessageID   string       `json:"messageId"`
	InReplyTo   string       `json:"inReplyTo"`
	References  []string     `json:"references"`
	ThreadKey   string       `json:"threadKey"`
	From        Addr         `json:"from"`
	To          []Addr       `json:"to"`
	Cc          []Addr       `json:"cc"`
	ReplyTo     []Addr       `json:"replyTo"`
	Bcc         []Addr       `json:"bcc"`
	Date        time.Time    `json:"date"`
	Subject     string       `json:"subject"`
	Seen        bool         `json:"seen"`
	Draft       bool         `json:"draft,omitempty"`
	DraftUID    uint32       `json:"draftUid,omitempty"` // UID in the Drafts folder, for editing
	Text        string       `json:"text"`
	HTML        string       `json:"html"`
	Preview     string       `json:"preview"`
	Attachments []Attachment `json:"attachments"`
}

// ---- metadata fetch ----

type meta struct {
	uid   uint32
	flags map[string]bool
	env   *imap.Envelope
	bs    *imap.BodyPart
	refs  []string
	thrid string
	date  time.Time
	textP *imap.BodyPart
	htmlP *imap.BodyPart
	atts  []*imap.BodyPart
}

func (s *Store) metaItems() string {
	items := "UID FLAGS INTERNALDATE ENVELOPE BODYSTRUCTURE BODY.PEEK[HEADER.FIELDS (REFERENCES)]<0.16384>"
	if s.isGmail() {
		items += " X-GM-THRID"
	}
	return "(" + items + ")"
}

func parseMeta(m map[string]any) *meta {
	md := &meta{uid: uint32(imap.AsNum(m["UID"])), flags: map[string]bool{}}
	for _, f := range imap.AsList(m["FLAGS"]) {
		md.flags[strings.ToLower(imap.AsString(f))] = true
	}
	md.env = imap.ParseEnvelope(m["ENVELOPE"])
	md.bs = imap.ParseBodyStructure(m["BODYSTRUCTURE"])
	for k, v := range m {
		if strings.HasPrefix(k, "BODY[HEADER.FIELDS") {
			md.refs = parseMsgIDs(headerValue(imap.AsString(v), "References"))
			if len(md.refs) > 50 { // keep the root and the most recent ones
				md.refs = append(md.refs[:1:1], md.refs[len(md.refs)-49:]...)
			}
		}
	}
	md.thrid = imap.AsString(m["X-GM-THRID"])
	if d, err := mail.ParseDate(md.env.Date); err == nil {
		md.date = d
	} else {
		md.date = internalDate(m)
	}
	md.textP, md.htmlP, md.atts = selectParts(md.bs)
	return md
}

// selectParts picks the body parts to display and the attachments.
func selectParts(bs *imap.BodyPart) (text, html *imap.BodyPart, atts []*imap.BodyPart) {
	bs.Walk(func(p *imap.BodyPart) {
		isAtt := p.Disposition == "attachment"
		if !isAtt && p.Type == "text" && p.Subtype == "plain" && text == nil && p.Filename() == "" {
			text = p
			return
		}
		if !isAtt && p.Type == "text" && p.Subtype == "html" && html == nil && p.Filename() == "" {
			html = p
			return
		}
		if isAtt || p.Filename() != "" || p.Type == "application" || p.Type == "message" {
			atts = append(atts, p)
		}
	})
	return
}

func (md *meta) threadKey() string {
	if md.thrid != "" {
		return "gm:" + md.thrid
	}
	if len(md.refs) > 0 {
		return md.refs[0]
	}
	if irt := parseMsgIDs(md.env.InReplyTo); len(irt) > 0 {
		return irt[0]
	}
	if md.env.MessageID != "" {
		return strings.TrimSpace(md.env.MessageID)
	}
	return "uid:" + strconv.FormatUint(uint64(md.uid), 10)
}

func convAddrs(as []imap.Address) []Addr {
	out := []Addr{}
	for _, a := range as {
		out = append(out, Addr{Name: decodeHeader(a.Name), Addr: decodeHeader(a.Addr())})
	}
	return out
}

func (s *Store) fetchMetas(c *imap.Client, uid bool, set string) ([]*meta, error) {
	if set == "" {
		return nil, nil
	}
	ms, err := c.Fetch(uid, set, s.metaItems())
	if err != nil {
		return nil, err
	}
	out := make([]*meta, 0, len(ms))
	for _, m := range ms {
		if imap.AsNum(m["UID"]) == 0 {
			continue
		}
		out = append(out, parseMeta(m))
	}
	return out, nil
}

// fetchBodies downloads only the text/html parts of each message (never
// attachments) and builds Messages.
func (s *Store) fetchBodies(c *imap.Client, box string, metas []*meta) ([]*Message, error) {
	// group messages needing the same sections into one UID FETCH
	groups := map[string][]uint32{}
	for _, md := range metas {
		var items []string
		for _, p := range []*imap.BodyPart{md.textP, md.htmlP} {
			if p != nil {
				items = append(items, fmt.Sprintf("BODY.PEEK[%s]<0.%d>", p.Part, maxBodyBytes))
			}
		}
		if len(items) > 0 {
			k := "(" + strings.Join(items, " ") + ")"
			groups[k] = append(groups[k], md.uid)
		}
	}
	bodies := map[uint32]map[string]any{}
	for items, uids := range groups {
		ms, err := c.Fetch(true, imap.UIDSet(uids), items)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			u := uint32(imap.AsNum(m["UID"]))
			if bodies[u] == nil {
				bodies[u] = map[string]any{}
			}
			for k, v := range m {
				bodies[u][k] = v
			}
		}
	}
	out := make([]*Message, 0, len(metas))
	for _, md := range metas {
		msg := s.buildMessage(box, md)
		b := bodies[md.uid]
		part := func(p *imap.BodyPart) string {
			if p == nil || b == nil {
				return ""
			}
			return decodeText([]byte(imap.AsString(b["BODY["+p.Part+"]"])), p.Encoding, p.Params["charset"])
		}
		msg.Text = part(md.textP)
		if md.textP != nil {
			msg.Text = reflow(msg.Text, md.textP.Params)
		}
		msg.HTML = part(md.htmlP)
		if strings.TrimSpace(msg.Text) == "" && msg.HTML != "" {
			msg.Text = htmltext.Text(msg.HTML)
		}
		msg.Preview = preview(msg.Text)
		out = append(out, msg)
	}
	return out, nil
}

func (s *Store) buildMessage(box string, md *meta) *Message {
	from := Addr{}
	if f := convAddrs(md.env.From); len(f) > 0 {
		from = f[0]
	}
	msg := &Message{
		Box:         box,
		UID:         md.uid,
		MessageID:   strings.TrimSpace(md.env.MessageID),
		InReplyTo:   strings.TrimSpace(md.env.InReplyTo),
		References:  md.refs,
		ThreadKey:   md.threadKey(),
		From:        from,
		To:          convAddrs(md.env.To),
		Cc:          convAddrs(md.env.Cc),
		ReplyTo:     convAddrs(md.env.ReplyTo),
		Bcc:         convAddrs(md.env.Bcc),
		Date:        md.date,
		Subject:     decodeHeader(md.env.Subject),
		Seen:        md.flags[`\seen`],
		Attachments: []Attachment{},
	}
	if box == "drafts" || md.flags[`\draft`] {
		msg.Draft = true
		if box == "drafts" {
			msg.DraftUID = md.uid
		}
	}
	if msg.References == nil {
		msg.References = []string{}
	}
	// Reply-To equal to From is noise
	if len(msg.ReplyTo) == 1 && strings.EqualFold(msg.ReplyTo[0].Addr, from.Addr) {
		msg.ReplyTo = []Addr{}
	}
	for _, p := range md.atts {
		msg.Attachments = append(msg.Attachments, attachmentInfo(p))
	}
	return msg
}

func attachmentInfo(p *imap.BodyPart) Attachment {
	name := p.Filename()
	if p.DispParams["filename*"] != "" && p.DispParams["filename"] == "" || p.Params["name*"] != "" && name == p.Params["name*"] {
		name = decodeRFC2231(name)
	} else {
		name = decodeHeader(name)
	}
	if name == "" {
		name = "attachment-" + p.Part
		if p.Type == "message" {
			name += ".eml"
		}
	}
	size := p.Size
	if p.Encoding == "base64" {
		size = size * 3 / 4
	}
	return Attachment{Part: p.Part, Name: name, Size: size, Type: p.Type + "/" + p.Subtype}
}

// ---- operations ----

func (s *Store) Status() (*imap.Status, error) {
	var st *imap.Status
	err := s.with(func(c *imap.Client) (err error) {
		st, err = c.Status("INBOX")
		return
	})
	return st, err
}

// FolderCounts is per-folder state for the folder-button dots.
type FolderCounts struct {
	Messages uint32 `json:"messages"`
	Unseen   uint32 `json:"unseen"`
}

// StatusAll returns the inbox status plus counts for inbox, spam and drafts.
func (s *Store) StatusAll() (*imap.Status, map[string]FolderCounts, error) {
	var inbox *imap.Status
	counts := map[string]FolderCounts{}
	err := s.with(func(c *imap.Client) error {
		for _, role := range []string{"inbox", "spam", "drafts"} {
			name, err := s.mailbox(role)
			if err != nil {
				continue // folder not available
			}
			st, err := c.Status(name)
			if err != nil {
				if role == "inbox" {
					return err
				}
				continue
			}
			if role == "inbox" {
				inbox = st
			}
			counts[role] = FolderCounts{Messages: st.Messages, Unseen: st.Unseen}
		}
		return nil
	})
	return inbox, counts, err
}

func searchCriteria(gmail bool, q string) []any {
	var crit []any
	quoted := imap.Quote(q)
	if _, lit := quoted.(imap.Literal); lit {
		crit = append(crit, "CHARSET", "UTF-8")
	}
	if gmail {
		return append(crit, "X-GM-RAW", quoted)
	}
	return append(crit, "TEXT", quoted)
}

func (s *Store) List(box, q, cursor string) (*ListResp, error) {
	resp := &ListResp{Box: box, Threads: []*Row{}}
	err := s.with(func(c *imap.Client) error {
		if err := s.selectBox(c, box); err != nil {
			return err
		}
		var metas []*meta
		var err error
		if q == "" {
			total := int(c.Exists)
			resp.Total = total
			end := total
			if strings.HasPrefix(cursor, "s") {
				if n, err := strconv.Atoi(cursor[1:]); err == nil && n < end {
					end = n
				}
			}
			if end <= 0 {
				return nil
			}
			start := max(1, end-pageSize+1)
			if metas, err = s.fetchMetas(c, false, fmt.Sprintf("%d:%d", start, end)); err != nil {
				return err
			}
			if start > 1 {
				cur := "s" + strconv.Itoa(start-1)
				resp.Cursor = &cur
			}
		} else {
			uids, err := c.UIDSearch(searchCriteria(s.isGmail(), q)...)
			if err != nil {
				return err
			}
			sort.Slice(uids, func(i, j int) bool { return uids[i] > uids[j] })
			resp.Total = len(uids)
			off := 0
			if strings.HasPrefix(cursor, "o") {
				off, _ = strconv.Atoi(cursor[1:])
			}
			if off < 0 || off >= len(uids) {
				return nil
			}
			end := min(len(uids), off+pageSize)
			if metas, err = s.fetchMetas(c, true, imap.UIDSet(uids[off:end])); err != nil {
				return err
			}
			if end < len(uids) {
				cur := "o" + strconv.Itoa(end)
				resp.Cursor = &cur
			}
		}
		sort.Slice(metas, func(i, j int) bool { return metas[i].uid > metas[j].uid })
		resp.Threads = groupRows(box, metas)
		if box == "inbox" || box == "sent" || box == "all" {
			ix, err := s.readDrafts(c)
			if err != nil {
				log.Printf("list drafts: %v", err)
				return nil
			}
			for _, r := range resp.Threads {
				r.Draft = ix.threads[r.Key]
			}
		}
		return nil
	})
	return resp, err
}

func groupRows(box string, metas []*meta) []*Row {
	rows := []*Row{}
	byKey := map[string]*Row{}
	seen := map[*Row]map[string]bool{}
	for _, md := range metas {
		k := md.threadKey()
		r := byKey[k]
		if r == nil {
			r = &Row{Key: k, UID: md.uid, Subject: decodeHeader(md.env.Subject), Date: md.date, From: []Addr{}}
			byKey[k] = r
			seen[r] = map[string]bool{}
			rows = append(rows, r)
		}
		r.UIDs = append(r.UIDs, md.uid)
		r.Count++
		if !md.flags[`\seen`] {
			r.Unseen = true
		}
		if md.flags[`\answered`] {
			r.Answered = true
		}
		if md.flags[`\flagged`] {
			r.Flagged = true
		}
		if len(md.atts) > 0 {
			r.Attachment = true
		}
		people := md.env.From
		if box == "sent" || box == "drafts" {
			people = md.env.To
		}
		for _, a := range convAddrs(people) {
			if k := strings.ToLower(a.Addr); !seen[r][k] {
				seen[r][k] = true
				r.From = append(r.From, a)
			}
		}
	}
	return rows
}

// Messages returns full messages (bodies, no attachment content) for UIDs.
func (s *Store) Messages(box string, uids []uint32) ([]*Message, error) {
	var out []*Message
	err := s.with(func(c *imap.Client) error {
		if err := s.selectBox(c, box); err != nil {
			return err
		}
		metas, err := s.fetchMetas(c, true, imap.UIDSet(uids))
		if err != nil {
			return err
		}
		out, err = s.fetchBodies(c, box, metas)
		return err
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Date.After(out[j].Date) })
	return out, err
}

// recentMsg is one entry of the list the browser keeps its cache in sync with.
type recentMsg struct {
	key    string // "box:uid"
	date   time.Time
	unseen bool
}

// Recent returns the "box:uid" keys of the newest n messages of the inbox and
// the sent folder together, newest first, and which of them are unread.
func (s *Store) Recent(n int) (keys, unseen []string, err error) {
	var all []recentMsg
	err = s.with(func(c *imap.Client) error {
		for _, box := range []string{"inbox", "sent"} {
			l, err := s.recentBox(c, box, n)
			if errors.Is(err, errBadBox) {
				continue
			}
			if err != nil {
				return err
			}
			all = append(all, l...)
		}
		return nil
	})
	sort.SliceStable(all, func(i, j int) bool { return all[i].date.After(all[j].date) })
	keys, unseen = []string{}, []string{}
	for _, m := range all[:min(n, len(all))] {
		keys = append(keys, m.key)
		if m.unseen {
			unseen = append(unseen, m.key)
		}
	}
	return keys, unseen, err
}

// recentBox lists one folder; the list is kept until the folder changes.
func (s *Store) recentBox(c *imap.Client, box string, n int) ([]recentMsg, error) {
	name, err := s.mailbox(box)
	if err != nil {
		return nil, err
	}
	st, err := c.Status(name)
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("%d/%d/%d/%d/%d", n, st.UIDValidity, st.UIDNext, st.Messages, st.Unseen)
	s.rmu.Lock()
	old, ok := s.recent[box]
	s.rmu.Unlock()
	if ok && old.key == key {
		return old.msgs, nil
	}
	if err := c.Select(name); err != nil {
		return nil, err
	}
	var out []recentMsg
	if c.Exists > 0 {
		start := max(1, int(c.Exists)-n+1)
		ms, err := c.Fetch(false, fmt.Sprintf("%d:%d", start, c.Exists), "(UID FLAGS INTERNALDATE)")
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			uid := imap.AsNum(m["UID"])
			if uid == 0 {
				continue
			}
			r := recentMsg{key: box + ":" + strconv.FormatUint(uid, 10), date: internalDate(m), unseen: true}
			for _, f := range imap.AsList(m["FLAGS"]) {
				if strings.EqualFold(imap.AsString(f), `\Seen`) {
					r.unseen = false
				}
			}
			out = append(out, r)
		}
		slices.Reverse(out) // newest first, also within the same second
	}
	s.rmu.Lock()
	if s.recent == nil {
		s.recent = map[string]recentList{}
	}
	s.recent[box] = recentList{key, out}
	s.rmu.Unlock()
	return out, nil
}

type recentList struct {
	key  string // folder state it was read at
	msgs []recentMsg
}

func internalDate(m map[string]any) time.Time {
	d, _ := time.Parse("02-Jan-2006 15:04:05 -0700", strings.TrimSpace(imap.AsString(m["INTERNALDATE"])))
	return d
}

// orTerms combines search terms (each a token slice) with IMAP prefix OR.
func orTerms(terms [][]any) []any {
	if len(terms) == 1 {
		return terms[0]
	}
	return append(append([]any{"OR"}, terms[0]...), orTerms(terms[1:])...)
}

// Thread returns the conversation containing box/uid, latest first.
func (s *Store) Thread(box string, uid uint32) ([]*Message, error) {
	var out []*Message
	err := s.with(func(c *imap.Client) error {
		if err := s.selectBox(c, box); err != nil {
			return err
		}
		metas, err := s.fetchMetas(c, true, strconv.FormatUint(uint64(uid), 10))
		if err != nil {
			return err
		}
		if len(metas) == 0 {
			return &httpError{404, "message not found"}
		}
		md := metas[0]
		seenIDs := map[string]bool{}
		add := func(b string, ms []*meta) error {
			var keep []*meta
			for _, m := range ms {
				id := strings.ToLower(strings.TrimSpace(m.env.MessageID))
				if id != "" && seenIDs[id] {
					continue
				}
				seenIDs[id] = true
				keep = append(keep, m)
			}
			msgs, err := s.fetchBodies(c, b, keep)
			out = append(out, msgs...)
			return err
		}
		junk := box == "spam" || box == "trash"

		if md.thrid != "" {
			// Gmail: one search over All Mail finds the whole conversation
			tbox := box
			if _, err := s.mailbox("all"); err == nil && !junk {
				tbox = "all"
			}
			if err := s.selectBox(c, tbox); err != nil {
				return err
			}
			uids, err := c.UIDSearch("X-GM-THRID", md.thrid)
			if err != nil {
				return err
			}
			if len(uids) > maxThread {
				uids = uids[len(uids)-maxThread:]
			}
			ms, err := s.fetchMetas(c, true, imap.UIDSet(uids))
			if err != nil {
				return err
			}
			if len(ms) == 0 { // should not happen; fall back to the message itself
				if err := s.selectBox(c, box); err != nil {
					return err
				}
				return add(box, metas)
			}
			return add(tbox, ms)
		}

		// Generic IMAP: the clicked message first, then related ones in this
		// folder, the inbox and the sent folder, matched by Message-ID/References.
		if err := add(box, metas); err != nil {
			return err
		}
		ids := append([]string{}, md.refs...)
		ids = append(ids, parseMsgIDs(md.env.InReplyTo)...)
		mid := strings.TrimSpace(md.env.MessageID)
		if mid != "" {
			ids = append(ids, mid)
		}
		if len(ids) == 0 {
			return nil
		}
		if len(ids) > 20 {
			ids = append(ids[:1], ids[len(ids)-19:]...)
		}
		var terms [][]any
		uniq := map[string]bool{}
		for _, id := range ids {
			if !uniq[id] {
				uniq[id] = true
				terms = append(terms, []any{"HEADER", "Message-ID", imap.Quote(id)})
			}
		}
		terms = append(terms, []any{"HEADER", "References", imap.Quote(ids[0])})
		if mid != "" && mid != ids[0] {
			terms = append(terms, []any{"HEADER", "In-Reply-To", imap.Quote(mid)})
		}
		crit := orTerms(terms)
		boxes := []string{box}
		if !junk {
			for _, b := range []string{"inbox", "sent", "drafts"} {
				if _, err := s.mailbox(b); err == nil && b != box {
					boxes = append(boxes, b)
				}
			}
		}
		for _, b := range boxes {
			if err := s.selectBox(c, b); err != nil {
				return err
			}
			uids, err := c.UIDSearch(crit...)
			if err != nil {
				log.Printf("thread search in %s: %v", b, err)
				continue
			}
			if len(uids) > maxThread {
				uids = uids[len(uids)-maxThread:]
			}
			ms, err := s.fetchMetas(c, true, imap.UIDSet(uids))
			if err != nil {
				return err
			}
			if err := add(b, ms); err != nil {
				return err
			}
		}
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date.After(out[j].Date) })
	if len(out) > maxThread {
		out = out[:maxThread]
	}
	if err == nil && box != "drafts" {
		err2 := s.with(func(c *imap.Client) error {
			ix, err := s.readDrafts(c)
			if err == nil {
				out = ix.markDrafts(out)
			}
			return err
		})
		if err2 != nil {
			log.Printf("thread drafts: %v", err2)
		}
	}
	return out, err
}

// draftIndex reads the Drafts folder: Message-ID -> UID, and the thread keys
// that have a draft. Drafts are matched this way rather than by the \Draft
// flag, which Gmail does not set on the All Mail copy.
type draftIndex struct {
	byID     map[string]uint32
	threads  map[string]bool
	complete bool // every draft was read
}

const maxDraftsIndexed = 200

func (s *Store) readDrafts(c *imap.Client) (*draftIndex, error) {
	ix := &draftIndex{byID: map[string]uint32{}, threads: map[string]bool{}, complete: true}
	name, err := s.mailbox("drafts")
	if err != nil {
		return ix, nil // no Drafts folder
	}
	// one STATUS round trip; the folder is only re-read when it changed
	st, err := c.Status(name)
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("%s/%d/%d/%d", name, st.UIDValidity, st.UIDNext, st.Messages)
	s.dmu.Lock()
	if s.dix != nil && s.dkey == key {
		ix := s.dix
		s.dmu.Unlock()
		return ix, nil
	}
	s.dmu.Unlock()
	ix, err = s.indexDrafts(c, ix)
	if err != nil {
		return nil, err
	}
	s.dmu.Lock()
	s.dkey, s.dix = key, ix
	s.dmu.Unlock()
	return ix, nil
}

func (s *Store) indexDrafts(c *imap.Client, ix *draftIndex) (*draftIndex, error) {
	if err := s.selectBox(c, "drafts"); err != nil {
		return nil, err
	}
	n := int(c.Exists)
	if n == 0 {
		return ix, nil
	}
	start := max(1, n-maxDraftsIndexed+1)
	ix.complete = start == 1
	metas, err := s.fetchMetas(c, false, fmt.Sprintf("%d:%d", start, n))
	if err != nil {
		return nil, err
	}
	for _, md := range metas {
		if id := strings.ToLower(strings.TrimSpace(md.env.MessageID)); id != "" {
			ix.byID[id] = md.uid
		}
		ix.threads[md.threadKey()] = true
	}
	return ix, nil
}

// markDrafts flags thread messages that are drafts and records their Drafts
// UID. A message flagged \Draft that is no longer in Drafts is a leftover (an
// old version Gmail archived instead of deleting) and is left out.
func (ix *draftIndex) markDrafts(msgs []*Message) []*Message {
	out := msgs[:0]
	for _, m := range msgs {
		if uid, ok := ix.byID[strings.ToLower(m.MessageID)]; ok && m.MessageID != "" {
			m.Draft = true
			if m.DraftUID == 0 {
				m.DraftUID = uid
			}
		} else if m.Draft && m.Box != "drafts" && ix.complete {
			continue
		}
		out = append(out, m)
	}
	return out
}

func (s *Store) SetSeen(box string, uids []uint32, seen bool) error {
	op := "+FLAGS.SILENT"
	if !seen {
		op = "-FLAGS.SILENT"
	}
	return s.with(func(c *imap.Client) error {
		if err := s.selectBox(c, box); err != nil {
			return err
		}
		return c.Store(imap.UIDSet(uids), op, `(\Seen)`)
	})
}

// Delete moves messages to the trash (or expunges them if already there).
func (s *Store) Delete(box string, uids []uint32) error {
	return s.with(func(c *imap.Client) error {
		if err := s.selectBox(c, box); err != nil {
			return err
		}
		set := imap.UIDSet(uids)
		trash, err := s.mailbox("trash")
		if err == nil && box == "drafts" && s.isGmail() {
			return gmailDeleteForever(c, set, trash)
		}
		if err != nil || box == "trash" || box == "drafts" {
			return c.Expunge(set)
		}
		return c.Move(set, trash)
	})
}

// gmailDeleteForever really deletes messages from the selected Gmail folder.
// Expunging from a label only archives (the message stays in All Mail, where
// an old draft would keep showing up in its conversation), so the messages go
// to Trash and are expunged there, found again by their X-GM-MSGID.
func gmailDeleteForever(c *imap.Client, set, trash string) error {
	ms, err := c.Fetch(true, set, "(UID X-GM-MSGID)")
	if err != nil {
		return err
	}
	var ids []string
	for _, m := range ms {
		if id := imap.AsString(m["X-GM-MSGID"]); id != "" {
			ids = append(ids, id)
		}
	}
	if err := c.Move(set, trash); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	if err := c.Select(trash); err != nil {
		return err
	}
	var tu []uint32
	for _, id := range ids {
		u, err := c.UIDSearch("X-GM-MSGID", id)
		if err != nil {
			return err
		}
		tu = append(tu, u...)
	}
	if len(tu) == 0 {
		return nil
	}
	return c.Expunge(imap.UIDSet(tu))
}

var rePart = regexp.MustCompile(`^[1-9][0-9]{0,3}(\.[1-9][0-9]{0,3}){0,9}$`)

// Attachment downloads one attachment part.
func (s *Store) Attachment(box string, uid uint32, part string) (data []byte, info Attachment, err error) {
	if !rePart.MatchString(part) {
		return nil, info, &httpError{400, "bad part"}
	}
	err = s.with(func(c *imap.Client) error {
		if err := s.selectBox(c, box); err != nil {
			return err
		}
		metas, err := s.fetchMetas(c, true, strconv.FormatUint(uint64(uid), 10))
		if err != nil {
			return err
		}
		if len(metas) == 0 {
			return &httpError{404, "message not found"}
		}
		var p *imap.BodyPart
		metas[0].bs.Walk(func(x *imap.BodyPart) {
			if x.Part == part {
				p = x
			}
		})
		if p == nil {
			return &httpError{404, "attachment not found"}
		}
		info = attachmentInfo(p)
		ms, err := c.Fetch(true, strconv.FormatUint(uint64(uid), 10), "(BODY.PEEK["+part+"])")
		if err != nil {
			return err
		}
		if len(ms) == 0 {
			return &httpError{404, "attachment not found"}
		}
		data = decodeTransfer([]byte(imap.AsString(ms[0]["BODY["+part+"]"])), p.Encoding)
		return nil
	})
	return data, info, err
}

// Append stores a raw message in the folder for role.
func (s *Store) Append(role, flags string, msg []byte) error {
	return s.with(func(c *imap.Client) error {
		name, err := s.mailbox(role)
		if err != nil {
			return err
		}
		return c.Append(name, flags, msg)
	})
}

// Folders reports which roles are available.
func (s *Store) Folders() (map[string]bool, bool, error) {
	err := s.with(func(c *imap.Client) error { return nil })
	s.fmu.Lock()
	defer s.fmu.Unlock()
	out := map[string]bool{}
	for _, r := range []string{"inbox", "sent", "drafts", "spam", "trash"} {
		out[r] = s.folders[r] != ""
	}
	return out, s.gmail, err
}

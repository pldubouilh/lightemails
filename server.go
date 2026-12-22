package main

import (
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
)

//go:embed web
var webFS embed.FS

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

type server struct {
	store   *Store
	cfg     *Config
	allowed map[string]bool // acceptable Host header values
	static  fs.FS
	icons   map[string][]byte
}

func newServer(cfg *Config, store *Store, port string) *server {
	sub, _ := fs.Sub(webFS, "web")
	s := &server{store: store, cfg: cfg, static: sub, allowed: map[string]bool{}}
	for _, h := range []string{"127.0.0.1", "localhost", "[::1]"} {
		s.allowed[h+":"+port] = true
	}
	s.icons = map[string][]byte{"/icon-192.png": makeIcon(192), "/icon-512.png": makeIcon(512)}
	return s
}

const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob: https:; frame-src 'self'; connect-src 'self'; font-src 'self' data:; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'; object-src 'none'; worker-src 'self'; manifest-src 'self'"

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("Content-Security-Policy", csp)
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("X-Frame-Options", "DENY")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("Cross-Origin-Opener-Policy", "same-origin")
	hd.Set("Cross-Origin-Resource-Policy", "same-origin")
	hd.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")

	// DNS-rebinding guard: only answer to our own loopback host names.
	if !s.allowed[r.Host] {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	// Cross-site request guard (browsers send Sec-Fetch-Site).
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if o := r.Header.Get("Origin"); o != "" {
		if !strings.HasPrefix(o, "http://") || !s.allowed[strings.TrimPrefix(o, "http://")] {
			http.Error(w, "bad origin", http.StatusForbidden)
			return
		}
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		s.serveAPI(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.serveStatic(w, r)
}

func (s *server) serveStatic(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if b, ok := s.icons[p]; ok {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "max-age=86400")
		w.Write(b)
		return
	}
	if p == "/" {
		p = "/index.html"
	}
	name := strings.TrimPrefix(path.Clean(p), "/")
	b, err := fs.ReadFile(s.static, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := mime.TypeByExtension(path.Ext(name))
	switch path.Ext(name) {
	case ".webmanifest":
		ct = "application/manifest+json"
	case ".js":
		ct = "text/javascript; charset=utf-8"
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	if name == "sw.js" {
		w.Header().Set("Service-Worker-Allowed", "/")
	}
	w.Write(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // JSON is never embedded in HTML; avoids 6x growth of '<'
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	var he *httpError
	code := http.StatusBadGateway
	msg := err.Error()
	if errors.As(err, &he) {
		code = he.code
	} else if errors.Is(err, errLocked) {
		code, msg = http.StatusUnauthorized, "locked"
	} else if errors.Is(err, errBadBox) {
		code = http.StatusNotFound
	} else {
		log.Printf("error: %v", err)
	}
	writeJSON(w, code, map[string]string{"error": msg})
}

var okResp = map[string]bool{"ok": true}

func validBox(b string) bool {
	switch b {
	case "inbox", "sent", "drafts", "spam", "trash", "all":
		return true
	}
	return false
}

func parseUIDs(s string) ([]uint32, error) {
	var out []uint32
	for _, f := range strings.Split(s, ",") {
		n, err := strconv.ParseUint(strings.TrimSpace(f), 10, 32)
		if err != nil || n == 0 {
			return nil, &httpError{400, "bad uid"}
		}
		out = append(out, uint32(n))
	}
	if len(out) == 0 || len(out) > 500 {
		return nil, &httpError{400, "bad uid list"}
	}
	return out, nil
}

func (s *server) serveAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// CSRF guard: custom headers cannot be sent cross-origin without a CORS
	// preflight, which we never approve.
	if r.Header.Get("X-LE") != "1" {
		writeErr(w, &httpError{403, "missing X-LE header"})
		return
	}
	if r.Method == http.MethodPost {
		if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
			writeErr(w, &httpError{415, "expected application/json"})
			return
		}
	}
	if r.URL.Path == "/api/unlock" && r.Method == http.MethodPost {
		s.serveUnlock(w, r)
		return
	}
	// Session check: a token from /api/unlock (proof of the instance password).
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !s.store.vault.valid(tok) {
		writeErr(w, &httpError{401, "locked"})
		return
	}
	q := r.URL.Query()
	box := q.Get("box")

	if r.Method == http.MethodPost {
		s.servePost(w, r)
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, &httpError{405, "method not allowed"})
		return
	}
	needBox := func() bool {
		if !validBox(box) {
			writeErr(w, &httpError{400, "bad box"})
			return false
		}
		return true
	}

	switch r.URL.Path {
	case "/api/config":
		folders, gmail, err := s.store.Folders()
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"email": s.cfg.Email, "name": s.cfg.Name, "gmail": gmail, "folders": folders})
	case "/api/status":
		st, counts, err := s.store.StatusAll()
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"unseen": st.Unseen, "uidNext": st.UIDNext, "uidValidity": st.UIDValidity, "folders": counts})
	case "/api/list":
		if !needBox() {
			return
		}
		qs := strings.TrimSpace(q.Get("q"))
		if len(qs) > 500 {
			writeErr(w, &httpError{400, "query too long"})
			return
		}
		resp, err := s.store.List(box, qs, q.Get("cursor"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, resp)
	case "/api/thread":
		if !needBox() {
			return
		}
		uid, err := strconv.ParseUint(q.Get("uid"), 10, 32)
		if err != nil || uid == 0 {
			writeErr(w, &httpError{400, "bad uid"})
			return
		}
		msgs, err := s.store.Thread(box, uint32(uid))
		if err != nil {
			writeErr(w, err)
			return
		}
		subject := ""
		for _, m := range msgs {
			if m.Box == box && m.UID == uint32(uid) {
				subject = m.Subject
			}
		}
		writeJSON(w, 200, map[string]any{"subject": subject, "messages": msgs})
	case "/api/messages":
		if !needBox() {
			return
		}
		uids, err := parseUIDs(q.Get("uids"))
		if err != nil {
			writeErr(w, err)
			return
		}
		if len(uids) > 100 {
			writeErr(w, &httpError{400, "too many uids"})
			return
		}
		msgs, err := s.store.Messages(box, uids)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"messages": msgs})
	case "/api/recent":
		n, _ := strconv.Atoi(q.Get("n"))
		if n <= 0 || n > 5000 {
			n = 100
		}
		keys, unseen, err := s.store.Recent(n)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"keys": keys, "unseen": unseen})
	case "/api/attachment":
		if !needBox() {
			return
		}
		uid, err := strconv.ParseUint(q.Get("uid"), 10, 32)
		if err != nil || uid == 0 {
			writeErr(w, &httpError{400, "bad uid"})
			return
		}
		data, info, err := s.store.Attachment(box, uint32(uid), q.Get("part"))
		if err != nil {
			writeErr(w, err)
			return
		}
		// Always a download, never rendered in our origin (an HTML attachment
		// would otherwise run with access to the mailbox API).
		w.Header().Set("Content-Type", "application/octet-stream")
		cd := mime.FormatMediaType("attachment", map[string]string{"filename": info.Name})
		if cd == "" {
			cd = "attachment"
		}
		w.Header().Set("Content-Disposition", cd)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
		w.Write(data)
	default:
		writeErr(w, &httpError{404, "not found"})
	}
}

func (s *server) serveUnlock(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || req.Password == "" {
		writeErr(w, &httpError{400, "password required"})
		return
	}
	tok, err := s.store.vault.unlock(req.Password)
	if errors.Is(err, errWrongPassword) {
		log.Printf("unlock: wrong instance password")
		writeErr(w, &httpError{403, err.Error()})
		return
	}
	if err != nil {
		writeErr(w, &httpError{500, err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"token": tok})
}

func (s *server) servePost(w http.ResponseWriter, r *http.Request) {
	limit := int64(4 << 20)
	if r.URL.Path == "/api/send" || r.URL.Path == "/api/draft" {
		limit = maxComposeRequest // attachments travel base64-encoded in the JSON
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		writeErr(w, &httpError{400, "bad body"})
		return
	}
	if int64(len(body)) > limit {
		writeErr(w, &httpError{413, "request too large (attachments are limited to 25 MB in total)"})
		return
	}
	decode := func(v any) bool {
		if err := json.Unmarshal(body, v); err != nil {
			writeErr(w, &httpError{400, "bad JSON: " + err.Error()})
			return false
		}
		return true
	}
	var req struct {
		Box  string   `json:"box"`
		UIDs []uint32 `json:"uids"`
		Seen bool     `json:"seen"`
	}
	needUIDs := func() bool {
		if !decode(&req) {
			return false
		}
		if !validBox(req.Box) || len(req.UIDs) == 0 || len(req.UIDs) > 500 {
			writeErr(w, &httpError{400, "bad box or uids"})
			return false
		}
		for _, u := range req.UIDs {
			if u == 0 {
				writeErr(w, &httpError{400, "bad uid"})
				return false
			}
		}
		return true
	}
	switch r.URL.Path {
	case "/api/flags":
		if !needUIDs() {
			return
		}
		err = s.store.SetSeen(req.Box, req.UIDs, req.Seen)
	case "/api/delete":
		if !needUIDs() {
			return
		}
		err = s.store.Delete(req.Box, req.UIDs)
	case "/api/lock":
		s.store.vault.lock()
		s.store.Close()
		log.Printf("locked")
	case "/api/send", "/api/draft":
		var d Draft
		if !decode(&d) {
			return
		}
		if r.URL.Path == "/api/send" {
			err = s.store.Send(&d)
		} else {
			err = s.store.SaveDraft(&d)
		}
	default:
		err = &httpError{404, "not found"}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, okResp)
}

func listenLoopback(addr string) (net.Listener, error) {
	if err := checkLoopback(addr); err != nil {
		return nil, err
	}
	return net.Listen("tcp", addr)
}

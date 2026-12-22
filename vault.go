package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
)

// Secrets are the credentials encrypted at rest with the instance password.
type Secrets struct {
	Password string `json:"password,omitempty"` // IMAP/SMTP password (a Gmail app password)
}

func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

const (
	kdfIter   = 600_000 // PBKDF2-HMAC-SHA256 (OWASP 2023 recommendation)
	sealedV1  = "v1"
	sealedAAD = "lightemails secrets v1"
)

var errWrongPassword = errors.New("wrong instance password")

func deriveKey(pass string, salt []byte) ([]byte, error) {
	return pbkdf2.Key(sha256.New, pass, salt, kdfIter, 32)
}

// sealSecrets encrypts s with the instance password: v1.<salt>.<nonce>.<ciphertext>
func sealSecrets(pass string, s *Secrets) (string, error) {
	plain, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	salt := make([]byte, 16)
	nonce := make([]byte, 12)
	rand.Read(salt)
	rand.Read(nonce)
	key, err := deriveKey(pass, salt)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ct := gcm.Seal(nil, nonce, plain, []byte(sealedAAD))
	b64 := base64.RawURLEncoding.EncodeToString
	return strings.Join([]string{sealedV1, b64(salt), b64(nonce), b64(ct)}, "."), nil
}

// openSecrets decrypts a sealed blob; a wrong password fails GCM authentication.
func openSecrets(pass, sealed string) (*Secrets, error) {
	parts := strings.Split(sealed, ".")
	if len(parts) != 4 || parts[0] != sealedV1 {
		return nil, errors.New("LE_SECRETS is malformed; run: lightemails setup")
	}
	var raw [3][]byte
	for i := range raw {
		b, err := base64.RawURLEncoding.DecodeString(parts[i+1])
		if err != nil {
			return nil, errors.New("LE_SECRETS is malformed; run: lightemails setup")
		}
		raw[i] = b
	}
	salt, nonce, ct := raw[0], raw[1], raw[2]
	if len(salt) < 16 || len(nonce) != 12 {
		return nil, errors.New("LE_SECRETS is malformed; run: lightemails setup")
	}
	key, err := deriveKey(pass, salt)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ct, []byte(sealedAAD))
	if err != nil {
		return nil, errWrongPassword
	}
	var s Secrets
	if err := json.Unmarshal(plain, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// vault holds the decrypted secrets (memory only) and the UI session tokens.
type vault struct {
	sealed string

	unlockMu sync.Mutex // serializes unlock attempts (slows brute force)

	mu      sync.RWMutex
	secrets *Secrets
	tokens  map[string]time.Time // session token -> last used
}

var errLocked = errors.New("locked")

func (v *vault) get() (*Secrets, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.secrets == nil {
		return nil, errLocked
	}
	return v.secrets, nil
}

// set installs already-decrypted secrets (CLI commands, tests).
func (v *vault) set(s *Secrets) {
	v.mu.Lock()
	v.secrets = s
	v.mu.Unlock()
}

// unlock checks the instance password, decrypts the secrets if needed and
// returns a new session token.
func (v *vault) unlock(pass string) (string, error) {
	v.unlockMu.Lock()
	defer v.unlockMu.Unlock()
	s, err := openSecrets(pass, v.sealed)
	if err != nil {
		if errors.Is(err, errWrongPassword) {
			time.Sleep(time.Second)
		}
		return "", err
	}
	tok := randomString(32)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.secrets = s
	if v.tokens == nil {
		v.tokens = map[string]time.Time{}
	}
	if len(v.tokens) >= 64 { // drop the oldest session
		var oldK string
		var oldT time.Time
		for k, t := range v.tokens {
			if oldK == "" || t.Before(oldT) {
				oldK, oldT = k, t
			}
		}
		delete(v.tokens, oldK)
	}
	v.tokens[tok] = time.Now()
	return tok, nil
}

// sessionIdle is how long an unused session token stays valid. An open tab
// checks for mail every 30 seconds, so only abandoned (or stolen) tokens end.
const sessionIdle = 12 * time.Hour

// valid reports whether tok is a live session token (constant-time compare),
// and keeps it alive.
func (v *vault) valid(tok string) bool {
	if tok == "" {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	found := ""
	for k, used := range v.tokens {
		if now.Sub(used) > sessionIdle {
			delete(v.tokens, k)
			continue
		}
		if subtle.ConstantTimeCompare([]byte(k), []byte(tok)) == 1 {
			found = k
		}
	}
	if found == "" {
		return false
	}
	v.tokens[found] = now
	return true
}

// lock forgets the decrypted secrets and revokes every session.
func (v *vault) lock() {
	v.mu.Lock()
	v.secrets = nil
	v.tokens = nil
	v.mu.Unlock()
}

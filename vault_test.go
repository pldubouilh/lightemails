package main

import (
	"testing"
	"time"
)

func TestSessionIdle(t *testing.T) {
	sealed, err := sealSecrets("pw-123456", &Secrets{Password: "x"})
	if err != nil {
		t.Fatal(err)
	}
	v := &vault{sealed: sealed}
	a, err := v.unlock("pw-123456")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := v.unlock("pw-123456")
	if !v.valid(a) || !v.valid(b) || v.valid("") || v.valid(a+"x") {
		t.Fatal("fresh tokens")
	}
	// a was last used long ago, b just now
	v.mu.Lock()
	v.tokens[a] = time.Now().Add(-sessionIdle - time.Minute)
	v.tokens[b] = time.Now().Add(-sessionIdle + time.Minute)
	v.mu.Unlock()
	if v.valid(a) {
		t.Fatal("idle token accepted")
	}
	if !v.valid(b) {
		t.Fatal("active token refused")
	}
	// using b kept it alive
	v.mu.RLock()
	used := v.tokens[b]
	_, stillA := v.tokens[a]
	v.mu.RUnlock()
	if time.Since(used) > time.Minute || stillA {
		t.Fatalf("last use not refreshed (%v) or idle token kept (%v)", used, stillA)
	}
}

package pairing

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCreatePairingURLFragmentFormat(t *testing.T) {
	s := NewStore()
	ch, err := s.Create("user-1", "https://wb.git.example.test", DefaultTTL)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !strings.HasPrefix(ch.PairingURL, "https://wb.git.example.test/pair#token=") {
		t.Fatalf("PairingURL = %q", ch.PairingURL)
	}
	// Token must live in the fragment only.
	idx := strings.Index(ch.PairingURL, "#")
	if idx < 0 {
		t.Fatalf("PairingURL has no fragment: %q", ch.PairingURL)
	}
	frag := ch.PairingURL[idx+1:]
	if !strings.HasPrefix(frag, "token=") || !strings.HasSuffix(frag, ch.Code) {
		t.Errorf("fragment = %q", frag)
	}
	// 32-byte token -> 64 hex chars.
	if len(ch.Code) != 64 {
		t.Errorf("code length = %d, want 64", len(ch.Code))
	}
	if ch.UserID != "user-1" {
		t.Errorf("UserID = %q", ch.UserID)
	}
	if d := time.Until(ch.ExpiresAt); d < 4*time.Minute || d > 6*time.Minute {
		t.Errorf("ExpiresAt in %v, want ~5m", d)
	}
}

func TestRedeemSingleUseAndReplay(t *testing.T) {
	s := NewStore()
	ch, err := s.Create("u2", "https://x", 0) // ttl 0 -> default
	if err != nil {
		t.Fatal(err)
	}
	got, ok := s.Redeem(ch.Code)
	if !ok || got != "u2" {
		t.Fatalf("first redeem = (%q, %v)", got, ok)
	}
	// Replay must ALWAYS fail.
	if _, ok := s.Redeem(ch.Code); ok {
		t.Fatal("replayed token redeemed")
	}
	if _, ok := s.Redeem("deadbeef"); ok {
		t.Fatal("unknown token redeemed")
	}
	if _, ok := s.Redeem(""); ok {
		t.Fatal("empty token redeemed")
	}
}

func TestRedeemExpiry(t *testing.T) {
	s := NewStore()
	base := time.Now()
	s.now = func() time.Time { return base }
	ch, err := s.Create("u3", "https://x", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(2 * time.Minute) }
	if _, ok := s.Redeem(ch.Code); ok {
		t.Fatal("expired token redeemed")
	}
	// Consumed even though expired: re-checking must also fail (map gone).
	if _, ok := s.Redeem(ch.Code); ok {
		t.Fatal("expired token redeemed twice")
	}
}

func TestPrune(t *testing.T) {
	s := NewStore()
	base := time.Now()
	s.now = func() time.Time { return base }
	for i := 0; i < 5; i++ {
		if _, err := s.Create("u", "https://x", time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	s.now = func() time.Time { return base.Add(90 * time.Second) }
	s.Prune()
	if n := s.Pending(); n != 0 {
		t.Fatalf("Pending after prune = %d, want 0", n)
	}
}

func TestMaxPendingCap(t *testing.T) {
	s := NewStore()
	s.maxPend = 3
	for i := 0; i < 3; i++ {
		if _, err := s.Create("u", "https://x", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Create("u", "https://x", time.Hour); err != ErrStoreFull {
		t.Fatalf("err = %v, want ErrStoreFull", err)
	}
}

func TestCreateValidatesInput(t *testing.T) {
	s := NewStore()
	if _, err := s.Create("", "https://x", 0); err == nil {
		t.Error("empty userID accepted")
	}
	if _, err := s.Create("u", "://bad url\x7f", 0); err == nil {
		t.Error("invalid baseURL accepted")
	}
}

func TestConcurrentRedeemRace(t *testing.T) {
	s := NewStore()
	const n = 64
	codes := make([]string, n)
	for i := 0; i < n; i++ {
		ch, err := s.Create("race-user", "https://x", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		codes[i] = ch.Code
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	results := make([]string, n)
	seen := make([]bool, n) // exactly one winner per code, guarded by mu
	var wins int64
	record := func(i int, uid string) bool {
		mu.Lock()
		defer mu.Unlock()
		if seen[i] {
			t.Errorf("code %d redeemed more than once", i)
			return false
		}
		seen[i] = true
		results[i] = uid
		atomic.AddInt64(&wins, 1)
		return true
	}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if uid, ok := s.Redeem(codes[i]); ok {
				record(i, uid)
			}
		}(i)
	}
	// Also hammer each code from extra goroutines to force races on
	// consume-vs-replay. Either goroutine may consume a given code, but
	// exactly one redemption per code must ever succeed.
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if uid, ok := s.Redeem(codes[i]); ok {
				record(i, uid)
			}
		}(i)
	}
	wg.Wait()

	if got := atomic.LoadInt64(&wins); got != n {
		t.Errorf("successful redemptions = %d, want %d", got, n)
	}
	for i := 0; i < n; i++ {
		if results[i] != "race-user" {
			t.Errorf("results[%d] = %q", i, results[i])
		}
	}
	if p := s.Pending(); p != 0 {
		t.Errorf("Pending = %d after full redemption, want 0", p)
	}
}

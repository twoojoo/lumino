package secrets

import (
	"testing"
	"time"
)

func TestSecrets(t *testing.T) {
	UseMock()
	if !Available() {
		t.Fatal("mock keyring unavailable")
	}
	if _, ok := Get("c1", Password); ok {
		t.Fatal("unexpected secret")
	}
	if err := Set("c1", Password, "pw", true); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	memory = map[string]string{} // a new session: only the keyring remains
	mu.Unlock()
	if v, ok := Get("c1", Password); !ok || v != "pw" {
		t.Fatalf("persisted secret %q %v", v, ok)
	}
	if err := Set("c1", Password, "temp", false); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	memory = map[string]string{}
	mu.Unlock()
	if _, ok := Get("c1", Password); ok {
		t.Fatal("unsaved secret persisted (or old copy kept)")
	}
	_ = Set("c1", SSH, "x", true)
	DeleteAll("c1")
	if _, ok := Get("c1", SSH); ok {
		t.Fatal("DeleteAll left a secret")
	}
}

// Calls made while the keyring is locked keep their order, and what doesn't
// need the keyring doesn't wait for it.
func TestLockedKeyring(t *testing.T) {
	UseMock()
	_ = Set("c1", Password, "old", true)
	unlock := LockMock()
	defer unlock()
	mu.Lock()
	probed = false
	mu.Unlock()

	free := make(chan struct{})
	got := make(chan string, 1)
	go func() {
		Available()
		go func() { v, _ := Get("c1", Password); got <- v }()
		time.Sleep(20 * time.Millisecond)
		go func() { _ = Set("c1", Password, "new", true) }()
		time.Sleep(20 * time.Millisecond)
		if v, ok := Get("c1", Password); !ok || v != "new" {
			t.Errorf("known secret while locked: %q %v", v, ok)
		}
		close(free)
	}()
	select {
	case <-free:
	case <-time.After(3 * time.Second):
		t.Fatal("blocked by the locked keyring")
	}
	unlock()
	if v := <-got; v != "old" {
		t.Fatalf("first read %q", v)
	}
	Flush(time.Second)
	mu.Lock()
	memory = map[string]string{}
	mu.Unlock()
	if v, _ := Get("c1", Password); v != "new" {
		t.Fatalf("stored %q", v)
	}
}

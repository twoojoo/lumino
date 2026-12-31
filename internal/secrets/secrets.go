// Package secrets keeps connection passwords in the OS keyring (Secret
// Service on Linux, Keychain on macOS, Credential Manager on Windows).
// When no keyring is available, secrets live in memory for the session
// only: they are never written to disk in plain text.
package secrets

import (
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/zalando/go-keyring"
)

const service = "lumino"

var (
	mu       sync.Mutex // guards the variables below, never held during a keyring call
	memory   = map[string]string{}
	changes  = map[string]int{} // Set and Delete calls by key
	disabled bool               // keyring unavailable: memory only
	probed   bool
	probing  bool
	last     = closed()    // closed when the last queued keyring call is done
	gate     chan struct{} // tests: keyring calls wait for it (locked keyring)
)

func closed() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// queue runs a keyring call after the ones asked before it and returns a
// channel closed when it is done. The caller holds mu.
func queue(call func()) <-chan struct{} {
	prev, done, wait := last, make(chan struct{}), gate
	last = done
	go func() {
		defer close(done)
		<-prev
		if wait != nil {
			<-wait
		}
		call()
	}()
	return done
}

// Kinds of secrets of a connection.
const (
	Password = "password"
	SSH      = "ssh"
	APIKey   = "apikey"
)

func key(connID, kind string) string { return connID + ":" + kind }

// Available reports whether secrets persist across sessions. It never waits:
// the keyring is probed in background and counts as available until then.
func Available() bool {
	mu.Lock()
	defer mu.Unlock()
	if !probed && !probing {
		probing = true
		queue(func() { probe() })
	}
	return !disabled
}

// probe tries the keyring once and reports whether it works. Only queued
// calls use it.
func probe() bool {
	mu.Lock()
	ok, known := !disabled, probed
	mu.Unlock()
	if known {
		return ok
	}
	_, err := keyring.Get(service, "probe")
	ok = err == nil || errors.Is(err, keyring.ErrNotFound)
	if !ok {
		slog.Warn("OS keyring unavailable: secrets kept for this session only", "err", err)
	}
	mu.Lock()
	probed, disabled = true, !ok
	mu.Unlock()
	return ok
}

// Get returns a secret ("" and false when not stored). Like Set and Delete it
// may wait for the user to unlock the keyring: never call it on the UI
// goroutine.
func Get(connID, kind string) (string, bool) {
	k := key(connID, kind)
	mu.Lock()
	if v, ok := memory[k]; ok {
		mu.Unlock()
		return v, true
	}
	var v string
	var ok bool
	seen := changes[k]
	done := queue(func() {
		if !probe() {
			return
		}
		s, err := keyring.Get(service, k)
		if err != nil {
			return
		}
		v, ok = s, true
		mu.Lock()
		if changes[k] == seen { // neither set nor deleted meanwhile
			memory[k] = v
		}
		mu.Unlock()
	})
	mu.Unlock()
	<-done
	return v, ok
}

// Set stores a secret: in the keyring when persist is true and available,
// in memory (this session) otherwise.
func Set(connID, kind, value string, persist bool) error {
	k := key(connID, kind)
	mu.Lock()
	memory[k] = value
	changes[k]++
	var err error
	done := queue(func() {
		switch ok := probe(); {
		case !ok:
		case persist:
			err = keyring.Set(service, k, value)
		default:
			_ = keyring.Delete(service, k) // "don't save" removes an old copy
		}
	})
	mu.Unlock()
	<-done
	return err
}

// Delete forgets a secret everywhere.
func Delete(connID, kind string) {
	k := key(connID, kind)
	mu.Lock()
	delete(memory, k)
	changes[k]++
	done := queue(func() {
		if probe() {
			_ = keyring.Delete(service, k)
		}
	})
	mu.Unlock()
	<-done
}

// DeleteAll forgets every secret of a connection.
func DeleteAll(connID string) {
	for _, k := range []string{Password, SSH, APIKey} {
		Delete(connID, k)
	}
}

// Flush waits up to d for the keyring calls in progress (exit of the app).
func Flush(d time.Duration) {
	mu.Lock()
	done := last
	mu.Unlock()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// UseMock switches to an in-process keyring (tests, dev builds).
func UseMock() {
	mu.Lock()
	defer mu.Unlock()
	keyring.MockInit()
	probed, disabled, gate = true, false, nil
	memory = map[string]string{}
}

// LockMock makes the calls to the mock keyring wait, like a locked keyring
// whose password was not typed yet, until unlock is called (tests).
func LockMock() (unlock func()) {
	mu.Lock()
	defer mu.Unlock()
	c := make(chan struct{})
	gate = c
	memory = map[string]string{} // a new session
	return sync.OnceFunc(func() {
		mu.Lock()
		gate = nil
		mu.Unlock()
		close(c)
	})
}

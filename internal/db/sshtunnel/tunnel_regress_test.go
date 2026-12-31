package sshtunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// bastion is an SSH server that accepts anyone. answer tells whether it
// answers the n-th request to connect to the target, and the keepalives.
func bastion(t *testing.T, answer func(n int) bool, keepalive bool) Config {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	sc := &ssh.ServerConfig{NoClientAuth: true}
	sc.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { raw.Close() })
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(raw, sc)
				if err != nil {
					return
				}
				go func() {
					for r := range reqs {
						if keepalive && r.WantReply {
							_ = r.Reply(false, nil)
						}
					}
				}()
				n := 0
				for c := range chans {
					n++
					if !answer(n) {
						continue
					}
					ch, rs, err := c.Accept()
					if err != nil {
						return
					}
					go ssh.DiscardRequests(rs)
					_ = ch
				}
			}()
		}
	}()
	a := ln.Addr().(*net.TCPAddr)
	return Config{Host: "127.0.0.1", Port: a.Port, User: "u", Auth: "password", HostKey: ssh.InsecureIgnoreHostKey()}
}

func setFor[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// A bastion that can't reach the target may take minutes to say it.
func TestOpenUnreachableTarget(t *testing.T) {
	setFor(t, &probeTimeout, 200*time.Millisecond)
	done := make(chan error, 1)
	go func() {
		tn, err := Open(context.Background(), bastion(t, func(int) bool { return false }, true), "10.255.255.1:5432")
		if err == nil {
			tn.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("opened")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Open waits for the bastion without a limit")
	}
}

// When the network goes away nothing is answered: the forwarded
// connections must fail instead of hanging.
func TestKeepaliveWithoutAnswer(t *testing.T) {
	setFor(t, &keepAliveEvery, 100*time.Millisecond)
	setFor(t, &keepAliveWait, 200*time.Millisecond)
	tn, err := Open(context.Background(), bastion(t, func(int) bool { return true }, false), "db:5432")
	if err != nil {
		t.Fatal(err)
	}
	defer tn.Close()
	host, port := tn.LocalAddr()
	c, err := net.Dial("tcp", (&net.TCPAddr{IP: net.ParseIP(host), Port: port}).String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = c.Read(make([]byte, 1))
	if ne, ok := err.(net.Error); err == nil || ok && ne.Timeout() {
		t.Fatalf("the connection hangs: %v", err)
	}
}

// Answered keepalives keep the tunnel.
func TestKeepaliveAnswered(t *testing.T) {
	setFor(t, &keepAliveEvery, 20*time.Millisecond)
	setFor(t, &keepAliveWait, 2*time.Second)
	tn, err := Open(context.Background(), bastion(t, func(int) bool { return true }, true), "db:5432")
	if err != nil {
		t.Fatal(err)
	}
	defer tn.Close()
	time.Sleep(200 * time.Millisecond)
	c, err := tn.Dial(context.Background(), "tcp", "db:5432")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

//go:build integration

package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
	"github.com/twoojoo/lumino/internal/db/sqlbase"
)

// A connection lost inside a transaction locked the session for good: the
// next statement never came back and the tab couldn't be closed.
func lostInTransaction(t *testing.T, conn db.Conn, pid, kill string) {
	t.Helper()
	ctx := context.Background()
	s, err := conn.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	k, err := conn.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	_, rows, err := dbtest.Query(ctx, s, pid)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := dbtest.Query(ctx, k, fmt.Sprintf(kill, fmt.Sprint(rows[0][0]))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 3 && !errors.Is(err, sqlbase.ErrSessionReset); i++ {
			_, _, err = dbtest.Query(ctx, s, "SELECT 1")
		}
		if s.TxActive() {
			t.Error("the transaction still counts as open")
		}
		s.Close()
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, sqlbase.ErrSessionReset) {
			t.Errorf("reported as %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the session is stuck")
	}
}

func TestPostgresRegressLostInTransaction(t *testing.T) {
	needs(t, "127.0.0.1:55432")
	conn := ping(t, dbtest.Targets()["postgres"].Config, db.OpenOptions{})
	lostInTransaction(t, conn, "SELECT pg_backend_pid()", "SELECT pg_terminate_backend(%s)")
}

func TestMySQLRegressLostInTransaction(t *testing.T) {
	needs(t, "127.0.0.1:55306")
	conn := ping(t, dbtest.Targets()["mysql"].Config, db.OpenOptions{})
	lostInTransaction(t, conn, "SELECT CONNECTION_ID()", "KILL %s")
}

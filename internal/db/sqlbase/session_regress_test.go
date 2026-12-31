package sqlbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
)

// fakeServer is a driver whose statements do nothing: "lost" breaks the
// connection, "bad" fails.
type fakeServer struct {
	mu     sync.Mutex
	open   int
	closed int
	ran    []string
}

func (f *fakeServer) Connect(context.Context) (driver.Conn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.open++
	return &fakeConn{f: f}, nil
}
func (f *fakeServer) Driver() driver.Driver { return nil }

type fakeConn struct{ f *fakeServer }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakeConn) Begin() (driver.Tx, error)           { return fakeTx{}, nil }
func (c *fakeConn) Close() error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.closed++
	return nil
}

func (c *fakeConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	switch q {
	case "lost":
		return nil, driver.ErrBadConn
	case "bad":
		return nil, errors.New("bad")
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.ran = append(c.f.ran, q)
	return driver.RowsAffected(1), nil
}

func (c *fakeConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return fakeRows{}, nil
}

type fakeTx struct{}

func (fakeTx) Commit() error   { return nil }
func (fakeTx) Rollback() error { return nil }

type fakeRows struct{}

func (fakeRows) Columns() []string         { return []string{"a"} }
func (fakeRows) Close() error              { return nil }
func (fakeRows) Next([]driver.Value) error { return io.EOF }

func fakeDB(t *testing.T, h Hooks) (*fakeServer, *Conn) {
	f := &fakeServer{}
	c := &Conn{DB: sql.OpenDB(f), D: &db.BaseDialect{ID: "fake", QuoteL: `"`, QuoteR: `"`}, H: h}
	t.Cleanup(func() { c.Close() })
	return f, c
}

// A read-only session that reconnects without its read-only mode must not
// run anything.
func TestReconnectKeepsReadOnly(t *testing.T) {
	ctx := context.Background()
	sets := 0
	f, c := fakeDB(t, Hooks{SetReadOnly: func(context.Context, Querier, bool) error {
		if sets++; sets > 1 {
			return errors.New("refused")
		}
		return nil
	}})
	s, err := c.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetReadOnly(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Execute(ctx, "lost"); err == nil {
		t.Fatal("no error")
	}
	if _, err := s.Execute(ctx, "UPDATE t SET a = 1"); err == nil || len(f.ran) > 0 {
		t.Fatalf("ran %q on a session that isn't read-only (%v)", f.ran, err)
	}
}

// A connection half initialized doesn't go back to the pool.
func TestFailedInitDiscardsConnection(t *testing.T) {
	f, c := fakeDB(t, Hooks{})
	c.InitSQL = "SET ROLE x; bad"
	if _, err := c.Session(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if f.closed != f.open {
		t.Fatalf("%d connections open, %d closed", f.open, f.closed)
	}
}

// TxActive is called while statements run (needs -race).
func TestTxActiveConcurrent(t *testing.T) {
	ctx := context.Background()
	_, c := fakeDB(t, Hooks{})
	s, err := c.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			s.TxActive()
		}
	}()
	for range 200 {
		if err := s.Begin(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	<-done
}

package nats

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/twoojoo/lumino/internal/db"
)

func col(name, typ string, k db.Kind) db.Column {
	return db.Column{Name: name, DBType: typ, Kind: k, Nullable: true}
}
func textCol(name string) db.Column { return col(name, "STRING", db.KindText) }
func intCol(name string) db.Column  { return col(name, "INTEGER", db.KindInt) }

// nameCol holds names of what the other columns contain (keys, subjects):
// the assistant redacts the rows of sensitive ones.
func nameCol(name string) db.Column { return col(name, "FIELD", db.KindText) }

// result is the outcome of a command: its rows, and the way to get more.
type result struct {
	cols     []db.Column
	rows     []db.Row
	msgs     []string
	affected int64
	next     func(ctx context.Context) (rows []db.Row, more bool, err error) // nil = finished
	close    func()
}

// first gets the first page, to know at once whether the command works.
func (r *result) first(ctx context.Context) error {
	rows, more, err := r.next(ctx)
	if err != nil {
		r.Close()
		return err
	}
	if r.rows = rows; !more {
		r.next = nil
	}
	return nil
}

// partial keeps what a command did before an error, which becomes a
// message: the rows are the only trace of what was delivered.
func (r *result) partial(err error) (*result, error) {
	if len(r.rows) == 0 {
		return nil, err
	}
	r.msgs = append(r.msgs, "Stopped: "+err.Error())
	return r, nil
}

func (r *result) Columns() []db.Column { return r.cols }

func (r *result) Fetch(ctx context.Context, n int) ([]db.Row, bool, error) {
	n = max(n, 0)
	for len(r.rows) < n && r.next != nil {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		rows, more, err := r.next(ctx)
		if err != nil {
			return nil, false, err
		}
		if r.rows = append(r.rows, rows...); !more {
			r.next = nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	n = min(n, len(r.rows))
	out := r.rows[:n:n]
	r.rows = r.rows[n:]
	return out, len(r.rows) > 0 || r.next != nil, nil
}
func (r *result) RowsAffected() int64                         { return r.affected }
func (r *result) NextResultSet(context.Context) (bool, error) { return false, nil }
func (r *result) Messages() []string                          { return r.msgs }
func (r *result) Close() error {
	r.rows, r.next = nil, nil
	if r.close != nil {
		r.close()
		r.close = nil
	}
	return nil
}

// session is a console: commands have no state between them, they go
// through the connection of the others.
type session struct {
	c        *conn
	mx       sync.Mutex
	stop     context.CancelFunc
	res      *result
	readOnly bool
	closed   bool
}

var _ db.Session = (*session)(nil)

func (s *session) Execute(ctx context.Context, stmt string, _ ...any) (db.Result, error) {
	args, err := argValues(stmt)
	if err != nil {
		return nil, &db.Error{Msg: err.Error()}
	}
	s.mx.Lock()
	if s.closed {
		s.mx.Unlock()
		return nil, errors.New("the session is closed")
	}
	if s.res != nil {
		s.res.Close()
		s.res = nil
	}
	ro := s.readOnly || s.c.cfg.ReadOnly
	s.mx.Unlock()
	if len(args) == 0 {
		return &result{affected: -1}, nil
	}
	a, err := parse(args)
	if err != nil {
		return nil, err
	}
	if k := classify(args); ro && k.Modifies() {
		return nil, &db.Error{Msg: fmt.Sprintf("read-only session: %s is a %s command", a.cmd.path, k)}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.mx.Lock()
	s.stop = cancel
	s.mx.Unlock()
	r, err := a.cmd.run(ctx, s.c, a)
	s.mx.Lock()
	defer s.mx.Unlock()
	s.stop = nil
	if err != nil {
		return nil, err
	}
	s.res = r
	return r, nil
}

func (s *session) Cancel() {
	s.mx.Lock()
	defer s.mx.Unlock()
	if s.stop != nil {
		s.stop()
	}
}

func (s *session) Begin(context.Context) error    { return db.ErrNotSupported }
func (s *session) Commit(context.Context) error   { return db.ErrNotSupported }
func (s *session) Rollback(context.Context) error { return nil }
func (s *session) TxActive() bool                 { return false }

func (s *session) SetReadOnly(_ context.Context, on bool) error {
	s.mx.Lock()
	defer s.mx.Unlock()
	s.readOnly = on
	return nil
}
func (s *session) CurrentSchema(context.Context) (string, error)  { return "", nil }
func (s *session) SetCurrentSchema(context.Context, string) error { return nil }

func (s *session) Close() error {
	s.mx.Lock()
	defer s.mx.Unlock()
	s.closed = true
	if s.stop != nil {
		s.stop()
	}
	if s.res != nil {
		s.res.Close()
		s.res = nil
	}
	return nil
}

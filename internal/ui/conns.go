package ui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/sshtunnel"
	"github.com/twoojoo/lumino/internal/knownhosts"
	"github.com/twoojoo/lumino/internal/prefs"
	"github.com/twoojoo/lumino/internal/safety"
	"github.com/twoojoo/lumino/internal/secrets"
)

type connStatus int

const (
	stIdle connStatus = iota
	stConnecting
	stReady
	stFailed
)

// metaKey identifies a schema (catalog may be empty).
type metaKey struct{ catalog, schema string }

func keyOf(r db.ObjectRef) metaKey { return metaKey{r.Catalog, r.Schema} }

// connState is the runtime state of a saved connection. All fields are
// owned by the UI goroutine.
type connState struct {
	a      *App
	id     string
	conn   db.Conn
	status connStatus
	err    error
	// askPassphrase: the SSH key is encrypted and no passphrase is stored
	askPassphrase bool
	// askPassword: the server wants a password and none was given
	askPassword bool
	gen         int // bumped on every connect/disconnect: drops stale results

	catalogs   []string
	schemas    map[string][]db.Schema // by catalog
	objects    map[metaKey][]db.Object
	tables     map[db.ObjectRef]*db.TableInfo
	completion map[metaKey]map[string][]string
	loading    map[string]bool
	loadSeq    map[string]int // load number per key: invalidation drops loads in flight
	seq        int
	errs       map[string]error
	waiters    []connWaiter
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// cfg returns the saved configuration (nil if the connection was deleted).
func (cs *connState) cfg() *db.Config {
	c, ok := cs.a.prefs.Conn(cs.id)
	if !ok {
		return nil
	}
	return c
}

func (cs *connState) name() string {
	if c := cs.cfg(); c != nil {
		return c.Name
	}
	return cs.id
}

func (cs *connState) info() db.Info {
	if c := cs.cfg(); c != nil {
		if d, ok := db.Lookup(c.Driver); ok {
			return d.Info()
		}
	}
	return db.Info{}
}

// caps returns the capabilities (of the server when connected).
func (cs *connState) caps() db.Capabilities {
	if cs.conn != nil {
		return cs.conn.Caps()
	}
	return cs.info().Caps
}

func (cs *connState) resetMeta() {
	cs.catalogs = nil
	cs.schemas = map[string][]db.Schema{}
	cs.objects = map[metaKey][]db.Object{}
	cs.tables = map[db.ObjectRef]*db.TableInfo{}
	cs.completion = map[metaKey]map[string][]string{}
	cs.loading = map[string]bool{}
	cs.loadSeq = map[string]int{}
	cs.errs = map[string]error{}
}

// forget drops the load state of a key (exact) or of the keys with a
// prefix: a load in flight then can't store stale metadata after a
// refresh, and a failed one is retried.
func (cs *connState) forget(key string, exact bool) {
	match := func(k string) bool { return k == key || !exact && strings.HasPrefix(k, key) }
	for k := range cs.loadSeq {
		if match(k) {
			delete(cs.loadSeq, k)
			delete(cs.loading, k)
		}
	}
	for k := range cs.errs {
		if match(k) {
			delete(cs.errs, k)
		}
	}
}

// conn returns the runtime state of a connection id.
func (a *App) connState(id string) *connState {
	cs, ok := a.conns[id]
	if !ok {
		cs = &connState{a: a, id: id}
		cs.resetMeta()
		a.conns[id] = cs
	}
	return cs
}

// protected reports whether a connection is production-like.
func (a *App) connProtected(id string) bool {
	c, ok := a.prefs.Conn(id)
	return ok && prefs.Protected(c)
}

func (a *App) connReadOnly(id string) bool {
	c, ok := a.prefs.Conn(id)
	return ok && c.ReadOnly
}

// connWaiter is a caller waiting for a connection attempt.
type connWaiter struct {
	ok   func(*connState)
	fail func(error)
}

// connect opens a connection (asking for missing secrets) and runs then
// once it is ready. Concurrent calls share the attempt.
func (a *App) connect(id string, then func(*connState)) { a.connectOr(id, then, nil) }

// connectOr is connect with a callback for a failed or cancelled attempt
// (callers holding a "busy" state reset it there).
func (a *App) connectOr(id string, then func(*connState), failed func(error)) {
	cs := a.connState(id)
	if cs.status == stReady {
		if then != nil {
			then(cs)
		}
		return
	}
	if then != nil || failed != nil {
		cs.waiters = append(cs.waiters, connWaiter{then, failed})
	}
	if cs.status == stConnecting {
		return
	}
	cfg := cs.cfg()
	if cfg == nil {
		cs.fail(errors.New("connection not found"))
		return
	}
	c := *cfg
	if err := safety.CheckConnection(&c); err != nil {
		cs.fail(err)
		return
	}
	// connecting while the keyring answers and the prompt is open: the tree
	// doesn't ask again
	cs.status, cs.err = stConnecting, nil
	cs.gen++
	gen := cs.gen
	hasPw := cs.info().Has(db.FieldPassword)
	// password, or the passphrase of an encrypted key (asked only once the
	// key turned out to be encrypted)
	hasSSH := c.SSH != nil && c.SSH.Host != "" && (c.SSH.Auth == "password" || c.SSH.Auth == "" || c.SSH.Auth == "key")
	var pw, sshSecret string
	var pwOK, sshOK bool
	a.await(func() {
		if hasPw {
			pw, pwOK = secrets.Get(id, secrets.Password)
		}
		if hasSSH {
			sshSecret, sshOK = secrets.Get(id, secrets.SSH)
		}
	}, func() {
		if cs.gen != gen { // disconnected meanwhile
			return
		}
		if pwOK {
			c.Password = pw
		}
		if hasSSH {
			s := *c.SSH
			s.Secret = sshSecret
			c.SSH = &s
		}
		a.connectWith(cs, c, hasPw && !pwOK && (!passwordOptional(&c) || cs.askPassword),
			hasSSH && !sshOK && (c.SSH.Auth != "key" || cs.askPassphrase))
	})
}

// connectWith opens the connection after asking for the secrets it misses.
func (a *App) connectWith(cs *connState, c db.Config, needPw, needSSH bool) {
	if !needPw && !needSSH {
		a.openConn(cs, c, nil)
		return
	}
	id, gen := cs.id, cs.gen
	a.pushOverlay(newSecretPrompt(a, &c, needPw, needSSH, func(pw, sshSecret string, save bool) {
		if cs.gen != gen {
			return
		}
		if needPw {
			c.Password = pw
		}
		if needSSH {
			c.SSH.Secret = sshSecret
		}
		// secrets are remembered only once they worked
		a.openConn(cs, c, func() {
			a.await(func() {
				if needPw {
					_ = secrets.Set(id, secrets.Password, pw, save && c.SavePassword)
				}
				if needSSH {
					_ = secrets.Set(id, secrets.SSH, sshSecret, save && c.SavePassword)
				}
			}, func() {})
		})
	}, func() {
		if cs.gen == gen {
			cs.fail(errConnectCancelled)
		}
	}))
}

var errConnectCancelled = errors.New("connection cancelled")

// passwordOptional: connections without a user (trust/peer auth, Trino,
// local ClickHouse) don't need a prompt.
func passwordOptional(c *db.Config) bool { return strings.TrimSpace(c.User) == "" }

func (a *App) openConn(cs *connState, c db.Config, onOK func()) {
	cs.status, cs.err = stConnecting, nil
	cs.gen++
	gen := cs.gen
	a.invalidate()
	hostKey := knownhosts.Callback(func(host, fp string) bool {
		answer := make(chan bool, 1)
		a.post(func() {
			cf := newConfirm(a, "Trust SSH host?", fmt.Sprintf("The SSH host %s is not known yet.\n\nKey fingerprint:\n%s\n\nTrust it and remember it?", host, fp), false, func(bool) { answer <- true })
			cf.onCancel = func() { answer <- false }
			a.pushOverlay(cf)
		})
		select {
		case ok := <-answer:
			return ok
		case <-time.After(2 * time.Minute):
			return false
		}
	})
	go func() {
		start := time.Now()
		conn, err := db.Open(context.Background(), &c, db.OpenOptions{HostKey: hostKey})
		a.post(func() {
			if cs.gen != gen { // disconnected or reconnected meanwhile
				if conn != nil {
					conn.Close()
				}
				return
			}
			if err != nil {
				if errors.Is(err, sshtunnel.ErrPassphrase) && !cs.askPassphrase {
					// ask for the key passphrase and retry (waiters kept)
					cs.askPassphrase, cs.status = true, stIdle
					a.connectOr(cs.id, nil, nil)
					return
				}
				if errors.Is(err, db.ErrPasswordRequired) && !cs.askPassword {
					cs.askPassword, cs.status = true, stIdle
					a.connectOr(cs.id, nil, nil)
					return
				}
				cs.askPassword = false
				cs.fail(err)
				return
			}
			cs.askPassphrase, cs.askPassword = false, false
			cs.conn, cs.status = conn, stReady
			cs.resetMeta()
			if onOK != nil {
				onOK()
			}
			slog.Info("connected", "conn", c.Name, "version", conn.ServerVersion(), "took", time.Since(start))
			a.flash(fmt.Sprintf("Connected to %s (%s)", c.Name, conn.ServerVersion()), false)
			w := cs.waiters
			cs.waiters = nil
			for _, f := range w {
				if f.ok != nil {
					f.ok(cs)
				}
			}
			a.sidebar.expand(connKey(cs.id), true)
		})
	}()
}

func (cs *connState) fail(err error) {
	cs.status, cs.err = stFailed, err
	cs.dropWaiters(err)
	var ce *knownhosts.ErrChanged
	if errors.As(err, &ce) {
		cs.a.pushOverlay(newMessage(cs.a, "SSH host key changed", ce.Error(), true))
	}
	if err != errConnectCancelled {
		cs.a.flash(fmt.Sprintf("%s: %v", cs.name(), err), true)
	}
}

// dropWaiters tells the waiting callers that the attempt is over.
func (cs *connState) dropWaiters(err error) {
	w := cs.waiters
	cs.waiters = nil
	for _, f := range w {
		if f.fail != nil {
			f.fail(err)
		}
	}
}

// disconnect closes the connection and the sessions of its tabs.
func (a *App) disconnect(id string) {
	cs := a.connState(id)
	for _, t := range a.tabs {
		if t.ConnID() == id {
			t.Disconnected()
		}
	}
	cs.gen++
	if cs.conn != nil {
		c := cs.conn
		go c.Close()
	}
	cs.conn, cs.status, cs.err = nil, stIdle, nil
	cs.dropWaiters(errors.New("disconnected"))
	// collapsed: an expanded idle connection reconnects on the next frame
	a.sidebar.expand(connKey(id), false)
	cs.resetMeta()
}

// ---- metadata (lazy, cached, refreshable) ----

// load runs fetch in background once per key and stores its result with
// store, on the UI goroutine.
func (cs *connState) load(key string, fetch func(ctx context.Context, c db.Conn) (any, error), store func(any)) {
	if cs.status != stReady || cs.loading[key] {
		return
	}
	cs.loading[key] = true
	delete(cs.errs, key)
	cs.seq++
	cs.loadSeq[key] = cs.seq
	gen, c, seq := cs.gen, cs.conn, cs.seq
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), db.MetaTimeout)
		v, err := fetch(ctx, c)
		cancel()
		cs.a.post(func() {
			if cs.gen != gen || cs.loadSeq[key] != seq {
				return // reconnected or refreshed meanwhile
			}
			delete(cs.loadSeq, key)
			delete(cs.loading, key)
			if err != nil {
				cs.errs[key] = err
				return
			}
			store(v)
		})
	}()
}

func (cs *connState) loadCatalogs() {
	cs.load("catalogs", func(ctx context.Context, c db.Conn) (any, error) { return c.Catalog().Catalogs(ctx) },
		func(v any) {
			cs.catalogs = v.([]string)
			if cs.catalogs == nil {
				cs.catalogs = []string{} // loaded, empty (nil means not loaded)
			}
		})
}

func (cs *connState) loadSchemas(cat string) {
	cs.load("schemas:"+cat, func(ctx context.Context, c db.Conn) (any, error) { return c.Catalog().Schemas(ctx, cat) },
		func(v any) { cs.schemas[cat] = v.([]db.Schema) })
}

func (cs *connState) loadObjects(k metaKey) {
	cs.load("objects:"+k.catalog+"\x00"+k.schema, func(ctx context.Context, c db.Conn) (any, error) {
		return c.Catalog().Objects(ctx, db.ObjectRef{Catalog: k.catalog, Schema: k.schema})
	}, func(v any) { cs.objects[k] = v.([]db.Object) })
}

func tableKey(r db.ObjectRef) string {
	return "table:" + r.Catalog + "\x00" + r.Schema + "\x00" + r.Name
}

// loadTable describes a table; then runs with the result (also cached).
func (cs *connState) loadTable(ref db.ObjectRef, then func(*db.TableInfo, error)) {
	ref.Signature = ""
	if t, ok := cs.tables[ref]; ok && then != nil {
		then(t, nil)
		return
	}
	k := tableKey(ref)
	if then != nil {
		// callers waiting for the result: run fetch even if one is in flight
		gen, c := cs.gen, cs.conn
		if cs.status != stReady || c == nil {
			then(nil, errors.New("not connected"))
			return
		}
		cs.seq++
		cs.loadSeq[k] = cs.seq
		seq := cs.seq
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), db.MetaTimeout)
			t, err := c.Catalog().Table(ctx, ref)
			cancel()
			cs.a.post(func() {
				if cs.gen != gen {
					then(nil, errors.New("connection was reset"))
					return
				}
				if cs.loadSeq[k] == seq { // cached unless refreshed meanwhile
					delete(cs.loadSeq, k)
					if err == nil {
						cs.tables[ref] = t
						delete(cs.errs, k)
					} else if cs.loading[k] { // the tree waits: this load replaced its own
						cs.errs[k] = err
					}
					delete(cs.loading, k)
				}
				then(t, err)
			})
		}()
		return
	}
	cs.load(k, func(ctx context.Context, c db.Conn) (any, error) { return c.Catalog().Table(ctx, ref) },
		func(v any) { cs.tables[ref] = v.(*db.TableInfo) })
}

func (cs *connState) loadCompletion(k metaKey) {
	if _, ok := cs.completion[k]; ok {
		return
	}
	cs.load("completion:"+k.catalog+"\x00"+k.schema, func(ctx context.Context, c db.Conn) (any, error) {
		return c.Catalog().Completion(ctx, db.ObjectRef{Catalog: k.catalog, Schema: k.schema})
	}, func(v any) { cs.completion[k] = v.(map[string][]string) })
}

// loadFields loads the completion fields of one object of a catalog that
// lists them on demand (db.FieldCompleter).
func (cs *connState) loadFields(k metaKey, name string) {
	key := "fields:" + k.catalog + "\x00" + k.schema + "\x00" + name
	if cs.errs[key] != nil {
		return // not retried on every keystroke
	}
	cs.load(key, func(ctx context.Context, c db.Conn) (any, error) {
		fc, ok := c.Catalog().(db.FieldCompleter)
		if !ok {
			return []string{}, nil
		}
		return fc.CompletionFields(ctx, db.ObjectRef{Catalog: k.catalog, Schema: k.schema, Name: name})
	}, func(v any) {
		if m, ok := cs.completion[k]; ok {
			f := v.([]string)
			if f == nil {
				f = []string{}
			}
			m[name] = f
		}
	})
}

// refreshSchema forgets the cached objects of a schema (after DDL).
func (cs *connState) refreshSchema(k metaKey) {
	delete(cs.objects, k)
	delete(cs.completion, k)
	// failed loads are retried, loads in flight dropped
	sk := k.catalog + "\x00" + k.schema
	cs.forget("objects:"+sk, true)
	cs.forget("completion:"+sk, true)
	cs.forget("fields:"+sk+"\x00", false)
	cs.forget("table:"+sk+"\x00", false)
	for r := range cs.tables {
		if keyOf(r) == k {
			delete(cs.tables, r)
		}
	}
}

// refreshCatalog forgets the schemas of a catalog and their objects.
func (cs *connState) refreshCatalog(cat string) {
	delete(cs.schemas, cat)
	cs.forget("schemas:"+cat, true)
	for _, kind := range []string{"objects:", "completion:", "fields:", "table:"} {
		cs.forget(kind+cat+"\x00", false)
	}
	in := func(k metaKey) bool { return k.catalog == cat }
	maps.DeleteFunc(cs.objects, func(k metaKey, _ []db.Object) bool { return in(k) })
	maps.DeleteFunc(cs.completion, func(k metaKey, _ map[string][]string) bool { return in(k) })
	maps.DeleteFunc(cs.tables, func(r db.ObjectRef, _ *db.TableInfo) bool { return in(keyOf(r)) })
}

// refreshAll forgets every cached object.
func (cs *connState) refreshAll() {
	if cs.status == stReady {
		cs.resetMeta()
	}
}

// defaultSchema picks the schema a new console starts in.
func (cs *connState) defaultSchema(cat string) string {
	for _, s := range cs.schemas[cat] {
		if s.Current {
			return s.Name
		}
	}
	return ""
}

func secretsAvailable() bool { return secrets.Available() }

// releaseCursors closes the open cursors of a connection's tabs before a
// write when the database allows a single writer at a time (SQLite).
func (a *App) releaseCursors(connID string) {
	cs := a.connState(connID)
	if !cs.caps().SingleWriter {
		return
	}
	for _, t := range a.tabs {
		if t.ConnID() != connID {
			continue
		}
		switch x := t.(type) {
		case *ConsoleTab:
			for _, rs := range x.results {
				if rs.res != nil {
					rs.closeCursor()
					rs.partial = "cursor closed to let a write through (re-run to fetch more)"
					rs.more = false
				}
			}
		case *TableTab:
			if x.data != nil && x.data.rs.res != nil {
				x.data.rs.closeCursor()
				x.data.rs.partial = "cursor closed to let a write through (reload to fetch more)"
				x.data.rs.more = false
			}
		}
	}
}

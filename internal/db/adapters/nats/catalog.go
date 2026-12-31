package nats

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/twoojoo/lumino/internal/db"
)

// catalog lists the streams, the buckets and the object stores: the
// streams behind the last two only show up as such.
type catalog struct{ c *conn }

func (*catalog) Catalogs(context.Context) ([]string, error)           { return nil, db.ErrNotSupported }
func (*catalog) Schemas(context.Context, string) ([]db.Schema, error) { return nil, nil }

func plural(n int64, what string) string {
	if n == 1 {
		return "1 " + what
	}
	switch {
	case n >= 10_000_000:
		return fmt.Sprintf("%dM %ss", n/1_000_000, what)
	case n >= 100_000:
		return fmt.Sprintf("%dk %ss", n/1000, what)
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func (t *catalog) Objects(ctx context.Context, _ db.ObjectRef, types ...db.ObjectType) ([]db.Object, error) {
	want := func(o db.ObjectType) bool { return len(types) == 0 || slices.Contains(types, o) }
	if !want(db.ObjStream) && !want(db.ObjBucket) && !want(db.ObjBlobStore) {
		return nil, nil
	}
	l, err := t.c.streams(ctx)
	if err != nil {
		return nil, t.explain(err)
	}
	var out []db.Object
	for _, s := range l {
		o := db.Object{Ref: db.ObjectRef{Name: s.Config.Name, Type: db.ObjStream}, Comment: s.Config.Description, Extra: plural(int64(s.State.Messages), "msg")}
		switch {
		case isBucket(s.Config.Name):
			o.Ref = db.ObjectRef{Name: strings.TrimPrefix(s.Config.Name, kvStream), Type: db.ObjBucket}
			o.Extra = plural(s.State.Subjects, "key")
		case isStore(s.Config.Name):
			o.Ref = db.ObjectRef{Name: strings.TrimPrefix(s.Config.Name, objStream), Type: db.ObjBlobStore}
			o.Extra = db.HumanBytes(int64(s.State.Bytes))
		}
		if s.silent {
			o.Extra = "unavailable"
		}
		if want(o.Ref.Type) {
			out = append(out, o)
		}
	}
	return out, nil
}

// explain says why there is nothing to list, and what still works.
func (t *catalog) explain(err error) error {
	switch {
	case t.c.system && (noJetStream(err) || hasCode(err, errNoAccountJS)):
		return &db.Error{Msg: "the system account has no streams: use the server activity, or connect with a user of another account", Err: err}
	case noJetStream(err):
		return &db.Error{Msg: err.Error() + ": there are no streams, buckets nor object stores. Live messages and requests work.", Err: err}
	case isDenied(err):
		return &db.Error{Msg: "this user may not list the streams (" + t.c.api + ".STREAM.LIST is denied): open them by name in a console", Code: "PERMISSION", Err: err}
	}
	return err
}

func configKind(o db.ObjectType) string {
	switch o {
	case db.ObjBucket:
		return db.ConfigKeys
	case db.ObjBlobStore:
		return db.ConfigBlobs
	}
	return db.ConfigLog
}

// Table describes a stream, a bucket or a store, for the assistant.
func (t *catalog) Table(ctx context.Context, ref db.ObjectRef) (*db.TableInfo, error) {
	info, err := t.c.ReadConfig(ctx, configKind(ref.Type), "", ref.Name)
	if err != nil {
		return nil, err
	}
	ti := &db.TableInfo{Ref: ref, RowEstimate: -1, Extra: info.Facts}
	cols := messageCols()
	switch ref.Type {
	case db.ObjBucket:
		cols = []db.Column{nameCol("key"), textCol("value"), intCol("revision")}
	case db.ObjBlobStore:
		cols = []db.Column{nameCol("name"), intCol("size"), timeCol()}
	}
	for _, c := range cols {
		ti.Columns = append(ti.Columns, db.TableColumn{Name: c.Name, Type: strings.ToLower(c.DBType), Kind: c.Kind, Nullable: true})
	}
	var facts []string
	for _, f := range info.Facts {
		facts = append(facts, f[0]+": "+f[1])
	}
	if ref.Type == db.ObjStream || ref.Type == "" {
		if cs, err := t.c.consumers(ctx, ref.Name); err == nil && len(cs) > 0 {
			var names []string
			for _, c := range cs[:min(len(cs), 50)] {
				names = append(names, c.Name)
			}
			facts = append(facts, "consumers "+strings.Join(names, " "))
		}
	}
	ti.Comment = strings.Join(facts, "; ")
	return ti, nil
}

// DDL is the command creating the object again.
func (t *catalog) DDL(ctx context.Context, ref db.ObjectRef) (string, error) {
	kind := configKind(ref.Type)
	info, err := t.c.ReadConfig(ctx, kind, "", ref.Name)
	if err != nil {
		return "", err
	}
	if kind != db.ConfigLog { // a copy of another one stays a copy
		si, err := t.c.stream(ctx, t.c.LogOf(kind, ref.Name))
		if err != nil {
			return "", err
		}
		raw, err := parseConfig(string(si.Raw))
		if err != nil {
			return "", err
		}
		if raw["mirror"] != nil || raw["sources"] != nil {
			if kind == db.ConfigBlobs { // only the stream tells it
				return t.DDL(ctx, db.ObjectRef{Name: t.c.LogOf(kind, ref.Name), Type: db.ObjStream})
			}
			cfg, err := settingsOf(kind, si)
			if err != nil {
				return "", err
			}
			for _, k := range []string{"mirror", "sources"} {
				if raw[k] != nil {
					cfg[k] = raw[k]
				}
			}
			if info.Config, err = showConfig(cfg); err != nil {
				return "", err
			}
		}
	}
	what := map[string]string{db.ConfigLog: "stream", db.ConfigKeys: "kv", db.ConfigBlobs: "object"}[kind]
	if strings.Contains(info.Config, "'") { // quoted on a line
		line, err := compact(info.Config)
		if err != nil {
			return "", err
		}
		return command(what, "add", ref.Name, "--config", line), nil
	}
	if ref.Name == "" {
		return "", errors.New("no name")
	}
	return command(what, "add", ref.Name, "--config") + " '" + info.Config + "'", nil
}

func (*catalog) Completion(context.Context, db.ObjectRef) (map[string][]string, error) {
	return map[string][]string{}, nil
}

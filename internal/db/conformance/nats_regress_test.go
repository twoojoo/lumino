//go:build integration

package conformance

import (
	"context"
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// The definition of a bucket copying another one makes a copy again, not an
// empty bucket.
func TestNATSCopiesDDL(t *testing.T) {
	ctx := context.Background()
	needs(t, "127.0.0.1:55410")
	conn := dbtest.OpenBroker(t, dbtest.BrokerTargets()["nats"].Config)
	s := dbtest.KeySession(t, conn, "")
	names := []string{"t-ddl-mirror", "t-ddl-sum", "t-ddl-origin"}
	clean := func() {
		for _, n := range names {
			_, _, _ = dbtest.Query(ctx, s, "kv del "+n)
		}
		_, _, _ = dbtest.Query(ctx, s, "stream rm OBJ_t-ddl-files")
		_, _, _ = dbtest.Query(ctx, s, "object del t-ddl-store")
	}
	clean()
	defer clean()
	dbtest.Cmd(t, s, `kv add t-ddl-origin
kv put t-ddl-origin k one
kv add t-ddl-mirror --config '{"mirror": {"name": "t-ddl-origin"}}'
kv add t-ddl-sum --config '{"sources": [{"name": "t-ddl-origin"}]}'
object add t-ddl-store
stream add OBJ_t-ddl-files --config '{"mirror": {"name": "OBJ_t-ddl-store"}}'`)
	value := func(b string) string {
		_, rows, err := dbtest.Query(ctx, s, "kv get "+b+" k")
		if err != nil || len(rows) != 1 {
			return ""
		}
		return db.FormatValue(rows[0][1], db.KindText)
	}
	for _, b := range names[:2] {
		ddl, err := conn.Catalog().DDL(ctx, db.ObjectRef{Name: b, Type: db.ObjBucket})
		if err != nil {
			t.Fatal(err)
		}
		dbtest.Cmd(t, s, "kv del "+b)
		if _, _, err := dbtest.Query(ctx, s, ddl); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
		dbtest.Eventually(t, b+" copies the origin", func() bool { return value(b) == "one" })
	}
	ddl, err := conn.Catalog().DDL(ctx, db.ObjectRef{Name: "t-ddl-files", Type: db.ObjBlobStore})
	if err != nil || !strings.Contains(ddl, "OBJ_t-ddl-store") {
		t.Fatal(ddl, err)
	}
	dbtest.Cmd(t, s, "stream rm OBJ_t-ddl-files")
	if _, _, err := dbtest.Query(ctx, s, ddl); err != nil {
		t.Fatalf("%s: %v", ddl, err)
	}
}

// --seq 0 is not the start of the stream for the server.
func TestNATSResetZero(t *testing.T) {
	ctx := context.Background()
	needs(t, "127.0.0.1:55410")
	conn := dbtest.OpenBroker(t, dbtest.BrokerTargets()["nats"].Config)
	s := dbtest.KeySession(t, conn, "")
	_, _, _ = dbtest.Query(ctx, s, "stream rm t-zero")
	defer func() { _, _, _ = dbtest.Query(ctx, s, "stream rm t-zero") }()
	dbtest.Cmd(t, s, "stream add t-zero --subjects t.zero\npub t.zero 1 -J\npub t.zero 2 -J\nconsumer add t-zero c\nconsumer next t-zero c")
	if _, _, err := dbtest.Query(ctx, s, "consumer reset t-zero c --seq 0"); err == nil {
		r := dbtest.Cmd(t, s, "consumer next t-zero c")
		t.Fatalf("accepted; the next message is %v", r)
	}
}

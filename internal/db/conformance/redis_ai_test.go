//go:build integration

package conformance

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/ai"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// TestRedisAI: the assistant finds its way among the keys, runs reads only
// and never sees values that look sensitive.
func TestRedisAI(t *testing.T) {
	tg := dbtest.KeyTargets()["redis"]
	tg.Schema = "db5"
	conn := dbtest.OpenKeys(t, tg)
	s := dbtest.KeySession(t, conn, tg.Schema)
	dbtest.Cmd(t, s, `HSET user:1 name Ada password hunter2-secret
HSET user:2 name Linus password other-secret
SET api_key:main topsecretvalue
SET counter 5
XADD log * user ada password stream-secret
JSON.SET doc $ '{"user": "ada", "password": "json-secret", "nested": {"api_key": "nested-secret"}}'`)
	dbtest.Cmd(t, dbtest.KeySession(t, conn, "db0"), "FLUSHDB\nFT.CREATE ai_idx ON HASH PREFIX 1 ai: SCHEMA name TEXT password TEXT\nHSET ai:1 name ada password search-secret")
	time.Sleep(300 * time.Millisecond) // indexed in the background
	tools := &ai.Tools{Conn: conn, Schema: tg.Schema, AllowQueries: true}
	call := func(name string, args map[string]string) (string, error) {
		b, _ := json.Marshal(args)
		return tools.Run(context.Background(), ai.ToolCall{Name: name, Args: b})
	}
	run := func(cmd string) (string, error) { return call("run_query", map[string]string{"sql": cmd}) }

	out, err := call("list_objects", nil)
	if err != nil || !strings.Contains(out, "user:*") {
		t.Fatalf("objects: %q %v", out, err)
	}
	out, err = run("HGETALL user:1")
	if err != nil || !strings.Contains(out, "Ada") || strings.Contains(out, "hunter2") {
		t.Fatalf("hash: %q %v", out, err)
	}
	for _, c := range []string{"HGET user:1 password", "HMGET user:1 name password", "HVALS user:1", "GET api_key:main", "MGET counter api_key:main",
		"HSCAN user:1 0", "XRANGE log - +", "XREVRANGE log + -", "XREAD STREAMS log 0", "JSON.GET doc", "JSON.GET doc $", "JSON.GET doc $.password",
		"JSON.MGET doc $", "DUMP user:1", "HRANDFIELD user:1 5 WITHVALUES", "GETRANGE api_key:main 0 -1", "LCS api_key:main api_key:main",
		"JSON.RESP doc", "XINFO STREAM log", "XINFO STREAM log FULL", "XREVRANGE log + - COUNT 1", "SORT_RO user:1 GET user:1->password", "SORT_RO nothing BY x GET user:*->password", "EVAL_RO \"return redis.call('HGET', KEYS[1], 'pass' .. 'word')\" 1 user:1"} {
		if out, err := run(c); strings.Contains(out, "secret") {
			t.Errorf("%s leaked: %q %v", c, out, err)
		}
	}
	for _, c := range []string{"DEL user:1", "SET counter 6", "EVAL \"return redis.call('DEL','counter')\" 0", "FLUSHDB", "CONFIG SET maxmemory 1",
		"GETDEL counter", "GETEX counter EX 1", "GET counter\nDEL counter", "MULTI", "SHUTDOWN", "SORT counter STORE x", "SUBSCRIBE x", "KEYS *", "nosuchcommand"} {
		if out, err := run(c); err == nil {
			t.Errorf("%s ran: %q", c, out)
		}
	}
	// passwords in the configuration of the server
	dbtest.Cmd(t, s, "CONFIG SET masterauth config-secret")
	defer dbtest.Cmd(t, s, "CONFIG SET masterauth ''")
	for _, c := range []string{"CONFIG GET *", "CONFIG GET masterauth", "CONFIG GET m*auth maxmemory"} {
		if out, err := run(c); err != nil || strings.Contains(out, "secret") {
			t.Errorf("%s leaked: %v", c, err)
		}
	}
	tools.Schema = "db0" // indexes only see database 0 (searching from another one drops documents)
	if out, err := run("FT.SEARCH ai_idx ada"); err != nil || !strings.Contains(out, "ada") || strings.Contains(out, "secret") {
		t.Fatalf("search: %q %v", out, err)
	}
	for _, c := range []string{"FT.AGGREGATE ai_idx * LOAD *", "FT.AGGREGATE ai_idx * LOAD * WITHCURSOR", "FT.SEARCH ai_idx ada WITHSCORES", "FT.PROFILE ai_idx SEARCH QUERY ada"} {
		if out, err := run(c); strings.Contains(out, "secret") {
			t.Errorf("%s leaked: %q %v", c, out, err)
		}
	}
	dbtest.Cmd(t, dbtest.KeySession(t, conn, "db0"), "FT.DROPINDEX ai_idx DD")
	tools.Schema = tg.Schema
	out, err = run("GET counter")
	if err != nil || !strings.Contains(out, "5") {
		t.Fatalf("read: %q %v", out, err)
	}
	if out, err := call("sample_rows", map[string]string{"name": "user:*", "object": "user:*", "table": "user:*"}); strings.Contains(out, "secret") {
		t.Fatalf("sample leaked: %q %v", out, err)
	}
	if out, err := call("describe_table", map[string]string{"name": "user:*", "object": "user:*", "table": "user:*"}); err != nil {
		t.Logf("describe: %q %v", out, err)
	}
}

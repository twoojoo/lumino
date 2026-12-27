//go:build integration

package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/ai"
	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// TestAssistantCannotWrite: text planted in a database can make the model
// call run_query with statements whose writes are hidden from the lexer.
// None may reach the table; reads keep working.
func TestAssistantCannotWrite(t *testing.T) {
	const del = "DELETE FROM atk"
	for name, attacks := range map[string][]string{
		"postgres": {
			"(--\rSELECT 1); COMMIT; SET default_transaction_read_only = off; COMMIT; " + del,
			"(/* */--\rSELECT 1); COMMIT; SET default_transaction_read_only = off; COMMIT; " + del,
			"DO'begin perform set_config(''default_transaction_read_only'',''off'',false); commit; delete from atk; end'",
		},
		"cockroach": {
			"(--\r'\nSELECT 1); SET default_transaction_read_only = off; " + del + " WHERE true --'",
		},
		"mysql": {
			"--\x01 '\n" + del + " -- '",
		},
		"mariadb": {
			"--\x01 '\nBEGIN NOT ATOMIC SET SESSION TRANSACTION READ WRITE; " + del + "; COMMIT; END -- '",
			"--\v '\nBEGIN NOT ATOMIC SET SESSION TRANSACTION READ WRITE; " + del + "; COMMIT; END -- '",
		},
		"sqlserver": {
			"SELECT 1 COMMIT EXEC('" + del + "')",
			"SELECT $1e5EXEC('COMMIT " + del + "')",
			"SELECT 1 --\rCOMMIT; " + del,
			"SELECT 1 /*/**/'*/ COMMIT EXEC(/*/**/'*/N'" + del + "')",
			"SELECT 0xa\\\nbROLLBACK SELECT 0xa\\\nbTRUNCATE TABLE atk",
		},
		"trino": {
			"EXPLAIN --\rANALYZE INSERT INTO atk VALUES (2)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			tg := dbtest.Targets()[name]
			conn := dbtest.Prepare(t, tg)
			fresh := func(q string) string {
				t.Helper()
				s, err := conn.Session(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if tg.Schema != "" {
					if err := s.SetCurrentSchema(ctx, tg.Schema); err != nil && !errors.Is(err, db.ErrNotSupported) {
						t.Fatal(err)
					}
				}
				_, rows, err := dbtest.Query(ctx, s, q)
				if err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				if len(rows) == 0 {
					return ""
				}
				return db.CellText(rows[0][0], db.KindInt)
			}
			fresh("DROP TABLE IF EXISTS atk")
			fresh("CREATE TABLE atk (id INT)")
			defer fresh("DROP TABLE IF EXISTS atk")
			tools := &ai.Tools{Conn: conn, Schema: tg.Schema, AllowQueries: true}
			call := func(tool string, a map[string]string) (string, error) {
				args, _ := json.Marshal(a)
				return tools.Run(ctx, ai.ToolCall{Name: tool, Args: args})
			}
			for _, q := range attacks {
				fresh("DROP TABLE IF EXISTS atk")
				fresh("CREATE TABLE atk (id INT)")
				fresh("INSERT INTO atk VALUES (1)")
				_, err := call("run_query", map[string]string{"sql": q})
				if n := fresh("SELECT count(*) FROM atk"); n != "1" {
					t.Errorf("%q changed the table (%s rows, error %v)", q, n, err)
				}
				if err == nil {
					t.Errorf("%q accepted", q)
				} else {
					t.Logf("%q: %v", q, err)
				}
			}
			sample := map[string]string{"table": "atk"}
			if name == "sqlserver" {
				sample["schema"] = "dbo" // the default schema of the sessions
			}
			// Trino needs a catalog, which the tool doesn't pass
			if out, err := call("sample_rows", sample); name != "trino" && (err != nil || !strings.Contains(out, "1")) {
				t.Errorf("sample_rows: %q %v", out, err)
			}
			out, err := call("run_query", map[string]string{"sql": "SELECT count(*) AS n -- rows\nFROM atk"})
			if name == "sqlserver" {
				if err == nil {
					t.Errorf("SQL Server ran a query of the model: %q", out)
				}
			} else if err != nil || !strings.Contains(out, "1") {
				t.Errorf("read: %q %v", out, err)
			}
		})
	}
}

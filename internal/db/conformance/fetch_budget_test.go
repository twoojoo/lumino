//go:build dev && integration

package conformance

import (
	"context"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// TestFetchBudget: a page of large rows ends early, no row is lost.
func TestFetchBudget(t *testing.T) {
	ctx := context.Background()
	cfg := dbtest.Targets()["sqlite"].Config
	cfg.File = t.TempDir() + "/budget.sqlite"
	cfg.Params = map[string]string{"create": "true"}
	conn, err := db.Open(ctx, &cfg, db.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	s, err := conn.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	res, err := s.Execute(ctx, "WITH RECURSIVE g(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM g WHERE n < 40) SELECT n, zeroblob(1000000) FROM g")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	rows, more, err := res.Fetch(ctx, 500)
	if err != nil || !more || len(rows) == 0 || len(rows) > 20 {
		t.Fatalf("first page: %d rows, more %v, %v", len(rows), more, err)
	}
	total := len(rows)
	for more {
		if rows, more, err = res.Fetch(ctx, 500); err != nil {
			t.Fatal(err)
		}
		total += len(rows)
	}
	if total != 40 {
		t.Errorf("%d rows, want 40", total)
	}
}

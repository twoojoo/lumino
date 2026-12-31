package history

import (
	"os"
	"testing"
	"time"
)

func TestHistory(t *testing.T) {
	t.Setenv("LUMINO_CONFIG_DIR", t.TempDir())
	for i := 0; i < MaxEntries+10; i++ {
		if err := Add("conn/1", Entry{At: time.Now(), SQL: "select " + string(rune('a'+i%26)), Rows: int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	_ = Add("conn/1", Entry{SQL: "   "})
	es, err := Load("conn/1")
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != MaxEntries || es[0].Rows != MaxEntries+9 {
		t.Fatalf("%d entries, newest %d", len(es), es[0].Rows)
	}
	if err := Clear("conn/1"); err != nil {
		t.Fatal(err)
	}
	if es, _ := Load("conn/1"); len(es) != 0 {
		t.Fatal("not cleared")
	}
}

// A line cut by a crash or a full disk loses only itself, not the statement
// written after it.
func TestAddAfterCutLine(t *testing.T) {
	t.Setenv("LUMINO_CONFIG_DIR", t.TempDir())
	_ = Add("c", Entry{SQL: "SELECT 1"})
	f, err := os.OpenFile(file("c"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"at":"2026-01-01T00:00:00Z","sql":"SELECT cu`)
	f.Close()
	_ = Add("c", Entry{SQL: "SELECT 2"})
	l, err := Load("c")
	if err != nil || len(l) != 2 || l[0].SQL != "SELECT 2" {
		t.Fatalf("history %+v %v", l, err)
	}
}

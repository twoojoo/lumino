package prefs_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/ai"
	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/prefs"
	"github.com/twoojoo/lumino/internal/secrets"
)

// unreadable writes content to name in dir and removes read permission.
func unreadable(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("running with permissions that ignore file modes (root?)")
	}
	return path
}

// An unreadable settings file (EACCES, EIO…) must not be replaced with
// the defaults on the next save: the saved connections would be lost.
func TestLoadRegressUnreadableSettingsNotOverwritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LUMINO_CONFIG_DIR", dir)
	const content = `{"connections":[{"id":"a","name":"keep me","driver":"sqlite","file":"/x.db"}]}`
	path := unreadable(t, dir, "settings.json", content)

	p := prefs.Load()
	if p.LoadError == nil {
		t.Fatal("no LoadError for an unreadable settings file")
	}
	if err := p.Save(); !errors.Is(err, prefs.ErrUnreadable) {
		t.Fatalf("Save = %v, want ErrUnreadable", err)
	}
	_ = os.Chmod(path, 0o600)
	b, err := os.ReadFile(path)
	if err != nil || string(b) != content {
		t.Fatalf("settings file changed: %q %v", b, err)
	}
}

func TestLoadRegressMissingSettingsStillSaves(t *testing.T) {
	t.Setenv("LUMINO_CONFIG_DIR", t.TempDir())
	p := prefs.Load()
	if p.LoadError != nil {
		t.Fatal(p.LoadError)
	}
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}
}

func TestLoadRegressUnreadableAIConfigNotOverwritten(t *testing.T) {
	secrets.UseMock()
	dir := t.TempDir()
	t.Setenv("LUMINO_CONFIG_DIR", dir)
	const content = `{"provider":"openai","disabledConnections":["x"]}`
	path := unreadable(t, dir, "ai.json", content)

	c := ai.LoadConfig()
	if c.LoadError == nil {
		t.Fatal("no LoadError for an unreadable ai.json")
	}
	if err := c.Save(); err == nil {
		t.Fatal("Save overwrote an unreadable ai.json")
	}
	_ = os.Chmod(path, 0o600)
	if b, _ := os.ReadFile(path); string(b) != content {
		t.Fatalf("ai.json changed: %q", b)
	}

	// missing file: defaults, saving works
	t.Setenv("LUMINO_CONFIG_DIR", t.TempDir())
	c = ai.LoadConfig()
	if c.LoadError != nil {
		t.Fatal(c.LoadError)
	}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
}

// Two windows of the app share the settings: what one adds or changes is not
// lost when the other saves its workspace.
func TestTwoInstancesKeepConnections(t *testing.T) {
	t.Setenv("LUMINO_CONFIG_DIR", t.TempDir())
	first := prefs.Load()
	first.PutConn(db.Config{ID: "a", Name: "a", Driver: "sqlite"})
	first.PutConn(db.Config{ID: "gone", Name: "gone", Driver: "sqlite"})
	first.SaveQuery(prefs.SavedQuery{Name: "q0", SQL: "SELECT 0"})
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	second := prefs.Load()
	second.PutConn(db.Config{ID: "b", Name: "b", Driver: "sqlite"})
	second.PutConn(db.Config{ID: "a", Name: "a renamed", Driver: "sqlite"})
	second.SaveQuery(prefs.SavedQuery{Name: "q1", SQL: "SELECT 1"})
	if err := second.Save(); err != nil {
		t.Fatal(err)
	}

	first.RemoveConn("gone")
	first.RemoveQuery(prefs.SavedQuery{Name: "q0"})
	first.PutConn(db.Config{ID: "c", Name: "c", Driver: "sqlite"})
	first.Theme = "ayu-light"
	for range 2 {
		if err := first.Save(); err != nil {
			t.Fatal(err)
		}
	}
	p := prefs.Load()
	names := []string{}
	for _, c := range p.Connections {
		names = append(names, c.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"a renamed", "b", "c"}) {
		t.Errorf("connections %q", names)
	}
	if len(p.SavedQueries) != 1 || p.SavedQueries[0].Name != "q1" || p.Theme != "ayu-light" {
		t.Errorf("queries %+v theme %s", p.SavedQueries, p.Theme)
	}
	if _, ok := first.Conn("b"); !ok {
		t.Error("the connection of the other window is not shown")
	}
	// a change of both: the last one saved stays
	second.PutConn(db.Config{ID: "c", Name: "never seen", Driver: "sqlite"})
	first.PutConn(db.Config{ID: "a", Name: "mine", Driver: "sqlite"})
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	if err := second.Save(); err != nil {
		t.Fatal(err)
	}
	if c, _ := prefs.Load().Conn("a"); c.Name != "mine" {
		t.Errorf("a = %q: the second window didn't change it again", c.Name)
	}
}

// A connection deleted in a window goes away from the others, unless they use
// or changed it.
func TestTwoInstancesDeleteConnection(t *testing.T) {
	t.Setenv("LUMINO_CONFIG_DIR", t.TempDir())
	save := func(p *prefs.Prefs) {
		t.Helper()
		if err := p.Save(); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(p *prefs.Prefs) string {
		s := []string{}
		for _, c := range p.Connections {
			s = append(s, c.ID)
		}
		slices.Sort(s)
		return strings.Join(s, " ")
	}
	first := prefs.Load()
	for _, id := range []string{"changed", "idle", "used", "z"} {
		first.PutConn(db.Config{ID: id, Name: id, Driver: "sqlite"})
	}
	first.SaveQuery(prefs.SavedQuery{Name: "q", ConnID: "idle", SQL: "SELECT 1"})
	save(first)
	second := prefs.Load()
	second.InUse = func(id string) bool { return id == "used" }

	for _, id := range []string{"changed", "idle", "used"} {
		first.RemoveConn(id)
	}
	save(first)
	second.PutConn(db.Config{ID: "changed", Name: "renamed", Driver: "sqlite"})
	save(second)
	for i, p := range []*prefs.Prefs{second, prefs.Load()} {
		if got := ids(p); got != "changed used z" || len(p.SavedQueries) != 0 {
			t.Errorf("%d: connections %q, queries %+v", i, got, p.SavedQueries)
		}
	}
	// the first window shows again what the second one kept, and it stays
	save(first)
	save(second)
	if got := ids(first) + "|" + ids(second) + "|" + ids(prefs.Load()); got != "changed used z|changed used z|changed used z" {
		t.Errorf("connections %q", got)
	}
}

// A settings file reset by another window (it was corrupted) deletes nothing.
func TestResetFileKeepsConnections(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LUMINO_CONFIG_DIR", dir)
	first := prefs.Load()
	first.PutConn(db.Config{ID: "a", Name: "a", Driver: "sqlite"})
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := prefs.Load()
	other.PutConn(db.Config{ID: "b", Name: "b", Driver: "sqlite"})
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	if n := len(prefs.Load().Connections); n != 2 {
		t.Errorf("%d connections, want 2", n)
	}
}

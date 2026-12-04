package oracle

import (
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/db/sqlx"
)

// A JavaScript MLE module runs up to the "/" line, whatever ";" its body has.
func TestSplitMLEModule(t *testing.T) {
	s := `CREATE OR REPLACE MLE MODULE util LANGUAGE JAVASCRIPT AS
export function add(a, b) { const s = a + b; return s; }
export function hi() { return 'it;s'; }
/
SELECT 1 FROM dual;`
	var got []string
	for _, st := range sqlx.Split(s, &lexOptions) {
		got = append(got, strings.TrimSpace(st.Text))
	}
	if len(got) != 2 || !strings.HasSuffix(got[0], "return 'it;s'; }") || got[1] != "SELECT 1 FROM dual" {
		t.Fatalf("got %q", got)
	}
}

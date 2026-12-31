package sqlx

import (
	"reflect"
	"strings"
	"testing"
)

// MySQL runs the content of /*! … */ comments: dump files have whole
// statements in them.
func TestSplitExecutableComments(t *testing.T) {
	my := myOpts
	my.DashSpace = true
	for _, c := range []struct {
		script string
		want   []string
	}{
		{"/*!40014 SET FOREIGN_KEY_CHECKS=0 */;\nSELECT 1;", []string{"/*!40014 SET FOREIGN_KEY_CHECKS=0 */", "SELECT 1"}},
		{"-- dump\n/* c */\n/*!50001 CREATE VIEW v AS SELECT 1 */;", []string{"/*!50001 CREATE VIEW v AS SELECT 1 */"}},
		{"/*!50000 DELETE */ FROM t WHERE id = 1;", []string{"/*!50000 DELETE */ FROM t WHERE id = 1"}},
		{"/*M!100100 SET x=1 */;", []string{"/*M!100100 SET x=1 */"}},
		{"DELIMITER ;;\n/*!50003 CREATE*/ /*!50003 TRIGGER t BEFORE INSERT ON a FOR EACH ROW BEGIN SET NEW.b = 1; END */;;\nDELIMITER ;\nSELECT 2;",
			[]string{"/*!50003 CREATE*/ /*!50003 TRIGGER t BEFORE INSERT ON a FOR EACH ROW BEGIN SET NEW.b = 1; END */", "SELECT 2"}},
	} {
		if got := texts(Split(c.script, &my)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: %q", c.script, got)
		}
	}
	if got := texts(Split("/*M!999999\\- enable the sandbox mode */ \nSELECT 1;", &my)); !reflect.DeepEqual(got, []string{"SELECT 1"}) {
		t.Errorf("MariaDB dump header: %q", got)
	}
	// a comment like the others elsewhere
	if got := texts(Split("/*! x */;\nSELECT 1", &pgOpts)); !reflect.DeepEqual(got, []string{"SELECT 1"}) {
		t.Errorf("PostgreSQL: %q", got)
	}
	if !ReturnsRows("/*!50000 SELECT 1 */", &my) {
		t.Error("the rows of an executable comment are not read")
	}
}

// A long parameter list doesn't hide the body of a function.
func TestSplitLongHeader(t *testing.T) {
	s := "CREATE FUNCTION f(" + strings.Repeat("a int, ", 40) + "b int) RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1; SELECT 2; END;\nSELECT 3;"
	if got := texts(Split(s, &pgOpts)); len(got) != 2 {
		t.Errorf("%d statements: %q", len(got), got)
	}
}

// Tables named like a clause: the statement still has no rows.
func TestReturnsRowsTableNames(t *testing.T) {
	for _, q := range []string{"UPDATE output SET a = 1 WHERE id = 1", "INSERT INTO output VALUES (1)", "DELETE FROM output WHERE id = 1",
		"DELETE FROM t WHERE output IS NULL"} {
		if ReturnsRows(q, &sqliteOpts) {
			t.Errorf("%q", q)
		}
	}
}

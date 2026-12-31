package mysql

import (
	"testing"

	"github.com/twoojoo/lumino/internal/db"
)

func TestZeroDates(t *testing.T) {
	d := NewDialect("mysql")
	for s, want := range map[string]bool{
		"0000-00-00": true, "0000-00-00 00:00:00": true, "0000-00-00 00:00:00.000": true, "2020-05-00": true, "2020-00-10": true,
		"2020-05-10": false, "2020-13-00": false, "2020-00-32": false, "0000-00-00x": false, "": false,
	} {
		if v, ok := d.ParseSpecialTime(s, db.KindDate); ok != want || ok && v != s {
			t.Errorf("%q: %q %v", s, v, ok)
		}
	}
}

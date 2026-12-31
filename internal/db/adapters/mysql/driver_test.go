package mysql

import "testing"

// A value must not smuggle in other driver options: allowAllFiles lets the
// server read any local file.
func TestDSNConfigRejectsInjectedOptions(t *testing.T) {
	for _, v := range []string{
		"x(127.0.0.1)/?allowAllFiles=true",
		"x@tcp/?allowAllFiles=true",
		"x@/?allowAllFiles=true",
		"x&allowAllFiles=true",
	} {
		for _, name := range dsnParams {
			if name == "loc" || name == "connectionAttributes" {
				continue // escaped
			}
			if mc, _, _, err := dsnConfig(map[string]string{name: v}, true); err == nil {
				t.Errorf("%s=%s accepted (AllowAllFiles %v)", name, v, mc.AllowAllFiles)
			}
		}
		mc, _, _, err := dsnConfig(map[string]string{"connectionAttributes": v}, true)
		if err != nil {
			t.Errorf("connectionAttributes=%s: %v", v, err)
		} else if mc.AllowAllFiles || mc.ConnectionAttributes != v {
			t.Errorf("connectionAttributes=%s: AllowAllFiles %v, attributes %q", v, mc.AllowAllFiles, mc.ConnectionAttributes)
		}
	}
}

func TestDSNConfigKeepsValues(t *testing.T) {
	mc, given, vars, err := dsnConfig(map[string]string{"charset": "utf8mb4,utf8", "collation": "utf8mb4_unicode_ci",
		"loc": "Europe/Rome", "ReadTimeout": "30s", "connectionAttributes": "app:a/b&c", "allowAllFiles": "true",
		"init_connect": "a/b"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if mc.Collation != "utf8mb4_unicode_ci" || mc.ReadTimeout.String() != "30s" ||
		mc.ConnectionAttributes != "app:a/b&c" {
		t.Errorf("options not applied: %+v", mc)
	}
	if mc.AllowAllFiles || given["allowAllFiles"] {
		t.Error("allowAllFiles not ignored")
	}
	if mc.Loc.String() != "UTC" { // times are wall clocks: a zone would shift them when saved
		t.Error("loc not ignored")
	}
	if len(vars) != 1 || vars["init_connect"] != "a/b" {
		t.Errorf("session variables: %v", vars)
	}
}

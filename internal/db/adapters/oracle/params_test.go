package oracle

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sijms/go-ora/v2/configurations"

	"github.com/twoojoo/lumino/internal/db"
)

func options(t *testing.T, mode string, params map[string]string) (*configurations.ConnectionConfig, error) {
	t.Helper()
	cfg := &db.Config{Params: params}
	cfg.TLS.Mode = mode
	opts, err := driverOptions(cfg)
	if err != nil {
		return nil, err
	}
	dsn, err := dataSource("db.example", 1521, "svc", "u&x=1", "p?/#@&SSL=false", opts)
	if err != nil {
		return nil, err
	}
	cc, err := configurations.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("%v: go-ora refuses the URL: %v", params, err)
	}
	return cc, nil
}

// The driver creates the trace file before it connects: an existing file
// must survive a pasted URL.
func TestOpenKeepsFiles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // never dials
	file := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []*db.Config{
		{Host: "127.0.0.1", Port: 1, Params: map[string]string{"TRACE FILE": file}},
		{Host: "127.0.0.1", Port: 1, Params: map[string]string{"trace file": file}},
		{Host: "::1]:1/x?TRACE FILE=" + file + "&PROGRAM=", Port: 1},
	} {
		if _, err := (Driver{}).Open(ctx, cfg); err == nil {
			t.Errorf("%+v accepted", cfg)
		}
		if b, _ := os.ReadFile(file); string(b) != "mine" {
			t.Fatalf("%+v overwrote the file", cfg)
		}
	}
}

func TestParamsRefused(t *testing.T) {
	for _, k := range []string{"TRACE FILE", "Trace Dir", "TRACE FOLDER", "TRACE DIRECTORY", "SERVER", "connStr",
		"UNIX SOCKET", "TRACE%20FILE", "TRACE+FILE", "x&TRACE FILE", "PROGRAM=x&TRACE FILE"} {
		if _, err := options(t, "", map[string]string{k: "x"}); err == nil {
			t.Errorf("%s accepted", k)
		}
	}
	if _, err := options(t, "", map[string]string{"SSL": "true", "ssl": "false"}); err == nil {
		t.Error("the same parameter twice accepted")
	}
}

func TestParamsTLS(t *testing.T) {
	commas := strings.Repeat(",", 10001) // more options than net/url reads
	for _, mode := range []string{"require", "verify-ca", "verify-full"} {
		for _, p := range []map[string]string{
			{"SSL": "false"}, {"ssl": ""}, {"SSL": "true,false"}, {"PROGRAM": "x" + commas}, {"AUTH SERV": "x" + commas},
		} {
			if _, err := options(t, mode, p); err == nil {
				t.Errorf("%s: %.40v accepted", mode, p)
			}
		}
		cc, err := options(t, mode, map[string]string{"SSL VERIFY": "true", "AUTH SERV": "KERBEROS5,NTS"})
		if err != nil || !cc.SSL || !cc.SSLVerify {
			t.Errorf("%s: %v %+v", mode, err, cc)
		}
	}
	for _, mode := range []string{"verify-ca", "verify-full"} {
		if _, err := options(t, mode, map[string]string{"ssl verify": "false"}); err == nil {
			t.Errorf("%s: verification turned off", mode)
		}
	}
}

func TestParamsAccepted(t *testing.T) {
	cc, err := options(t, "", map[string]string{"program": "a&SSL=true", "SID": "XE", "Connect Timeout": "3", "LOB FETCH": "POST"})
	if err != nil {
		t.Fatal(err)
	}
	if cc.ProgramName != "a&SSL=true" || cc.SID != "XE" || cc.ConnectTimeout.Seconds() != 3 || cc.SSL {
		t.Errorf("%+v", cc)
	}
	if cc.UserID != "u&x=1" || cc.Password != "p?/#@&SSL=false" {
		t.Errorf("user %q password %q", cc.UserID, cc.Password)
	}
}

func TestHost(t *testing.T) {
	for host, ok := range map[string]bool{
		"localhost": true, "db-1.example.com": true, "my_db": true, "10.0.0.1": true, "::1": true, "città.example": true,
		"": false, "a/b": false, "a?x": false, "a#x": false, "a@b": false, "a b": false, "[::1]": false,
		"::1]:1/x?SSL=false&PROGRAM=": false, "fe80::1%x]?a=b": false,
	} {
		dsn, err := dataSource(host, 1521, "svc", "u", "p", nil)
		if (err == nil) != ok {
			t.Errorf("%q: %v", host, err)
			continue
		}
		if ok {
			if cc, err := configurations.ParseConfig(dsn); err != nil || len(cc.Servers) != 1 || cc.Servers[0].Addr != host {
				t.Errorf("%q: %v %+v", host, err, cc)
			}
		}
	}
}

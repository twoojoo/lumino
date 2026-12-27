package ai

import (
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/adapters/nats"
)

func TestRedactText(t *testing.T) {
	in := strings.Join([]string{
		`connecting with password=hunter22 to db`,
		`{"api_key": "abc123456", "user":"bob"}`,
		`Authorization: Bearer abc.def.ghi`,
		`postgres://admin:s3cr3t@db:5432/app`,
		`token eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U`,
		`AKIAIOSFODNN7EXAMPLE`,
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEow\n-----END RSA PRIVATE KEY-----",
		`normal line with level=info msg=ok`,
	}, "\n")
	out := RedactText(in)
	for _, leak := range []string{"hunter22", "abc123456", "abc.def.ghi", "s3cr3t", "eyJzdWIi", "AKIAIOSFODNN7EXAMPLE", "MIIEow"} {
		if strings.Contains(out, leak) {
			t.Errorf("leaked %q in:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "level=info msg=ok") || !strings.Contains(out, `"user":"bob"`) {
		t.Errorf("over-redacted:\n%s", out)
	}
}

func TestTextToolCalls(t *testing.T) {
	specs := []ToolSpec{{Name: "get_logs"}, {Name: "describe_resource"}}
	txt := "I'll check:\n```json\n{\"name\": \"get_logs\", \"parameters\": {\"name\": \"crasher\", \"namespace\": \"demo\"}}\n{\"name\": \"describe_resource\", \"parameters\": {\"kind\": \"pods\", \"name\": \"<pod_name>\"}}\n```"
	calls := textToolCalls(txt, specs)
	if len(calls) != 1 || calls[0].Name != "get_logs" {
		t.Fatalf("got %+v", calls)
	}
}

func TestSensitiveColumn(t *testing.T) {
	for name, want := range map[string]bool{"password": true, "requirepass": true, "masterauth": true, "primaryauth": true, "tls-key-file-pass": true,
		"tls-client-key-file-pass": true, "api_key": true, "user.pass.1": true, "Authorization": true, "app.jwt": true, "nkey": true, "seeds": false, "author": false, "authority": false, "passenger": false, "compass": false, "maxmemory": false, "tls-auth-clients": true} {
		if SensitiveColumn(name) != want {
			t.Errorf("%s: %v", name, !want)
		}
	}
}

func TestRedactCell(t *testing.T) {
	const seed = "SUACSSL3UAHUDXKFSNVUZRF5UHPMWZ6BFDTJ7M6USDXIEDNPPQYYYCU3VY"
	for _, v := range []any{
		`{"user": "ada", "a": [{"b": {"password": "leak"}}]}`,
		`{"user": "ada", "body": "{\"token\": \"leak\"}"}`,
		`{"user": "ada", "headers": [{"name": "Authorization", "value": "leak"}]}`,
		`{"user": "ada", "Authorization": ["leak", "leak2"], "n": 12345678901234567890}`,
		"{\"user\": \"ada\"}\n{\"secret\": {\"x\": \"leak\"}}",
		[]byte(`{"user": "ada", "api_key": "leak"}`),
	} {
		got := redactCell(v, db.KindText)
		if strings.Contains(got, "leak") || !strings.Contains(got, "ada") {
			t.Errorf("%s → %s", v, got)
		}
	}
	for _, v := range []any{seed, "ada -----BEGIN USER NKEY SEED-----\n" + seed + "\n------END USER NKEY SEED------", append([]byte{0, 0xff}, []byte("a secret in a binary")...)} {
		if got := redactCell(v, db.KindText); strings.Contains(got, seed) || strings.Contains(got, "secret") || strings.Contains(got, "736563726574") {
			t.Error(got)
		}
	}
	// nothing to hide: as it was
	const plain = `{"b": 1,  "a": "x"}`
	if got := redactCell(plain, db.KindText); got != plain {
		t.Error(got)
	}
}

func TestRedactStatement(t *testing.T) {
	in := `stream add A --config '{"metadata":{"password":"correct horse battery","passphrase":"hunter2x","nkey":"abcdefgh","db_auth":"zzzzzz"},"name":"A"}'`
	for _, s := range []string{in, strings.ReplaceAll(in, `horse`, `ho\"rse`)} {
		got := redactStatement(nats.Language(), s)
		for _, leak := range []string{"correct", "rse", "battery", "hunter2x", "abcdefgh", "zzzzzz"} {
			if strings.Contains(got, leak) {
				t.Errorf("leaked %s: %s", leak, got)
			}
		}
		if !strings.HasPrefix(got, "stream add A --config") {
			t.Error(got)
		}
	}
	for _, s := range []string{"password: correct horse battery", `x: 1, "passphrase": "correct horse battery"`, `secret = 'correct horse battery'`} {
		if got := RedactText(s); strings.Contains(got, "horse") || strings.Contains(got, "battery") {
			t.Error(got)
		}
	}
	if s := `"password": "", CREATE TABLE t (password text NOT NULL, note text)`; RedactText(s) != s {
		t.Error(RedactText(s))
	}
}

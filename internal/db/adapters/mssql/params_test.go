package mssql

import (
	"net/url"
	"testing"

	"github.com/microsoft/go-mssqldb/msdsn"
)

// A parameter written in another case replaces the default: the driver
// refused to connect with both ("encrypt" and "Encrypt").
func TestParamsCaseInsensitive(t *testing.T) {
	for range 5 {
		q := url.Values{"encrypt": {"false"}, "TrustServerCertificate": {"true"}, "database": {"x"}}
		setParams(q, map[string]string{"Encrypt": "true", "trustservercertificate": "false"})
		cfg, err := msdsn.Parse("sqlserver://sa:x@127.0.0.1:55433?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Encryption != msdsn.EncryptionRequired || cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify {
			t.Fatalf("encryption %v, TLS %+v", cfg.Encryption, cfg.TLSConfig)
		}
	}
}

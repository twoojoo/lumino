package postgres

import (
	"testing"

	"github.com/twoojoo/lumino/internal/db"
)

// libpq authentication keywords reach pgx instead of being dropped.
func TestConnConfigAuthParams(t *testing.T) {
	cfg := &db.Config{Driver: "postgres", Host: "localhost", User: "u", Params: map[string]string{
		"channel_binding": "require", "require_auth": "scram-sha-256", "max_protocol_version": "3.2", "min_protocol_version": "3.0",
	}}
	cc, err := ConnConfig(cfg, 5432, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	if cc.ChannelBinding != "require" || cc.RequireAuth != "scram-sha-256" || cc.MaxProtocolVersion != "3.2" || cc.MinProtocolVersion != "3.0" {
		t.Errorf("auth params not applied: %q %q %q %q", cc.ChannelBinding, cc.RequireAuth, cc.MinProtocolVersion, cc.MaxProtocolVersion)
	}
	for k := range cfg.Params {
		if _, ok := cc.RuntimeParams[k]; ok {
			t.Errorf("%s sent to the server", k)
		}
	}
	cfg.Params = map[string]string{"channel_binding": "bogus"}
	if _, err := ConnConfig(cfg, 5432, "postgres"); err == nil {
		t.Error("invalid channel_binding accepted")
	}
}

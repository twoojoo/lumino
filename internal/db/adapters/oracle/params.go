package oracle

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"

	go_ora "github.com/sijms/go-ora/v2"

	"github.com/twoojoo/lumino/internal/db"
)

// driverParams are the go-ora options a connection may set. Parameters can
// come from a pasted URL: the options that write local files (TRACE …) or
// connect somewhere else than the host of the form (SERVER, CONNSTR, UNIX
// SOCKET) are left out.
var driverParams = map[string]bool{
	"CID": true, "SERVICE NAME": true, "SID": true, "INSTANCE NAME": true, "WALLET": true, "WALLET PASSWORD": true,
	"AUTH TYPE": true, "OS USER": true, "OS PASS": true, "OS PASSWORD": true, "OS HASH": true, "OS PASSHASH": true,
	"OS PASSWORD HASH": true, "DOMAIN": true, "AUTH SERV": true, "ENCRYPTION": true, "DATA INTEGRITY": true,
	"SSL": true, "SSL VERIFY": true, "DBA PRIVILEGE": true, "TIMEOUT": true, "READ TIMEOUT": true,
	"SOCKET TIMEOUT": true, "CONNECT TIMEOUT": true, "CONNECTION TIMEOUT": true, "USE_OOB": true, "ENABLE_OOB": true,
	"ENABLE URGENT DATA TRANSPORT": true, "PREFETCH_ROWS": true, "PROXY CLIENT NAME": true, "LOB FETCH": true,
	"LANGUAGE": true, "TERRITORY": true, "CHARSET": true, "CLIENT CHARSET": true, "PROGRAM": true, "SERVER LOCATION": true,
}

// driverOptions returns the go-ora options of a connection: names in upper
// case, as go-ora compares them.
func driverOptions(cfg *db.Config) (map[string]string, error) {
	opts := map[string]string{"PROGRAM": "lumino", "CONNECT TIMEOUT": "15"}
	fixed := map[string]bool{} // TLS settings parameters can't turn off
	switch cfg.TLS.Mode {
	case "require":
		opts["SSL"], opts["SSL VERIFY"] = "true", "false"
		fixed["SSL"] = true
	case "verify-ca", "verify-full":
		opts["SSL"], opts["SSL VERIFY"] = "true", "true"
		fixed["SSL"], fixed["SSL VERIFY"] = true, true
		if cfg.TLS.CAFile != "" {
			return nil, errors.New("Oracle TLS with a custom CA needs a wallet: set the WALLET parameter to the wallet directory")
		}
	}
	seen := map[string]bool{}
	for k, v := range cfg.Params {
		name := strings.ToUpper(strings.TrimSpace(k))
		switch {
		case !driverParams[name]:
			return nil, fmt.Errorf("Oracle parameter %q is not supported", k)
		case seen[name]:
			return nil, fmt.Errorf("Oracle parameter %s is set twice", name)
		case strings.Contains(v, ",") && name != "AUTH SERV":
			// go-ora makes one option of each part and reads the first
			return nil, fmt.Errorf("Oracle parameter %s: commas are not supported", name)
		case fixed[name] && !isOn(v):
			return nil, fmt.Errorf("Oracle parameter %s=%s contradicts the TLS mode %s", name, v, cfg.TLS.Mode)
		}
		seen[name] = true
		opts[name] = v
	}
	return opts, nil
}

// isOn reads a boolean as go-ora does.
func isOn(v string) bool {
	switch strings.ToUpper(strings.TrimSpace(v)) {
	case "TRUE", "ENABLE", "ENABLED":
		return true
	}
	return false
}

var hostName = regexp.MustCompile(`^[\p{L}\p{N}._-]+$`)

// dataSource builds the go-ora URL. BuildUrl doesn't escape the host, and
// the driver ignores the errors of the query string (all the options are
// lost then, TLS included): both are checked here.
func dataSource(host string, port int, service, user, password string, opts map[string]string) (string, error) {
	if ip, err := netip.ParseAddr(host); !hostName.MatchString(host) && (err != nil || ip.Zone() != "") {
		return "", fmt.Errorf("invalid host %q", host)
	}
	dsn := go_ora.BuildUrl(host, port, service, user, password, opts)
	u, err := url.Parse(dsn)
	if err != nil {
		return "", errors.New("invalid Oracle connection settings")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q) != len(opts) {
		return "", errors.New("invalid Oracle connection parameters")
	}
	return dsn, nil
}

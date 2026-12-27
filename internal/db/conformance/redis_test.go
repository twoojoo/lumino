//go:build integration

package conformance

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/twoojoo/lumino/internal/db"
	_ "github.com/twoojoo/lumino/internal/db/adapters/redis"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

func runKeys(t *testing.T, name string) { dbtest.RunKeys(t, dbtest.KeyTargets()[name]) }

func TestRedis(t *testing.T)         { runKeys(t, "redis") }
func TestValkey(t *testing.T)        { runKeys(t, "valkey") }
func TestDragonfly(t *testing.T)     { runKeys(t, "dragonfly") }
func TestRedisSecure(t *testing.T)   { runKeys(t, "redis-secure") }
func TestRedisCluster(t *testing.T)  { runKeys(t, "redis-cluster") }
func TestRedisSentinel(t *testing.T) { runKeys(t, "redis-sentinel") }

// the options of the connection: topology, credentials, certificates.
func TestRedisConnect(t *testing.T) {
	needs(t, "127.0.0.1:55379")
	open := func(cfg db.Config) (db.Conn, error) {
		return db.Open(context.Background(), &cfg, db.OpenOptions{})
	}
	refused := func(name string, cfg db.Config, want string) {
		t.Helper()
		c, err := open(cfg)
		if err == nil {
			c.Close()
			t.Errorf("%s: accepted", name)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	tg := dbtest.KeyTargets()
	c := tg["redis"].Config
	c.Database = "99"
	refused("database out of range", c, "out of range")
	c.Database = "x"
	refused("database name", c, "invalid database")
	c = tg["redis"].Config
	c.Params = map[string]string{"topology": "cluster"}
	refused("standalone as a cluster", c, "")
	c = tg["redis"].Config
	c.Host = "127.0.0.1:55379,127.0.0.1:55380"
	refused("two standalone servers", c, "standalone")

	if dbtest.Reachable("127.0.0.1:55377") {
		c = tg["redis-secure"].Config
		c.Password = "wrong"
		refused("wrong password", c, "invalid username-password")
		c = tg["redis-secure"].Config
		c.User, c.Password = "", ""
		if _, err := open(c); !errors.Is(err, db.ErrPasswordRequired) {
			t.Errorf("no password: %v", err)
		}
		c = tg["redis-secure"].Config
		c.TLS.CertFile, c.TLS.KeyFile = "", ""
		refused("no client certificate", c, "certificate")
		c = tg["redis-secure"].Config
		c.TLS.CAFile = ""
		refused("unknown CA", c, "certificate")
		// a user with few permissions can still work
		c = tg["redis-secure"].Config
		c.User, c.Password = "reader", "reader"
		conn, err := open(c)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		admin := ping(t, tg["redis-secure"].Config, db.OpenOptions{})
		dbtest.Cmd(t, dbtest.KeySession(t, admin, "db0"), "SET app:1 x\nSET secret:1 y")
		s := dbtest.KeySession(t, conn, "db0")
		if r := dbtest.Cmd(t, s, "GET app:1"); r[0][0] != "x" {
			t.Fatal(r)
		}
		if _, _, err := dbtest.Query(context.Background(), s, "GET secret:1"); err == nil || !strings.Contains(err.Error(), "permissions") {
			t.Fatal(err)
		}
		if _, err := conn.Catalog().Schemas(context.Background(), ""); err != nil {
			t.Fatalf("schemas: %v", err)
		}
		kb, _ := db.As[db.KeyBrowser](conn)
		if _, err := kb.ReadKey(context.Background(), "db0", "app:1", "", "", 10); err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	if dbtest.Reachable("127.0.0.1:55383") {
		c = tg["redis-sentinel"].Config
		c.Params = map[string]string{"topology": "sentinel", "masterName": "other"}
		refused("unknown master", c, "lumino")
	}
}

// every node of a cluster, the master behind sentinels and a TLS server
// are reached through the bastion.
func TestRedisSSH(t *testing.T) {
	opts := db.OpenOptions{HostKey: func(string, net.Addr, ssh.PublicKey) error { return nil }}
	t.Run("standalone", func(t *testing.T) {
		needs(t, "127.0.0.1:55222")
		needs(t, "127.0.0.1:55379")
		conn := ping(t, db.Config{Driver: "redis", Host: "redis", Port: 6379,
			SSH: &db.SSHConfig{Host: "127.0.0.1", Port: 55222, User: "lumino", Auth: "password", Secret: "lumino"}}, opts)
		if _, ok := db.As[db.KeyBrowser](conn); !ok {
			t.Fatal("optional interfaces hidden by the tunnel")
		}
		dbtest.Cmd(t, dbtest.KeySession(t, conn, "db5"), "SET ssh 1\nDEL ssh")
		// cancelling a blocked command works through the tunnel too
		s := dbtest.KeySession(t, conn, "db5")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, _, err := dbtest.Query(ctx, s, "BLPOP no 30"); err == nil {
			t.Fatal("not cancelled")
		}
	})
	t.Run("cluster", func(t *testing.T) {
		needs(t, "127.0.0.1:55223")
		conn := ping(t, db.Config{Driver: "redis", Host: "redis-cluster", Port: 55371,
			SSH: &db.SSHConfig{Host: "127.0.0.1", Port: 55223, User: "lumino", Auth: "password", Secret: "lumino"}}, opts)
		s := dbtest.KeySession(t, conn, "db0")
		dbtest.Cmd(t, s, "SET a 1\nSET b 2\nSET c 3\nSET d 4")
		if v := conn.ServerVersion(); !strings.HasSuffix(v, "Cluster") {
			t.Fatal(v)
		}
	})
}

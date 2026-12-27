// Command natskeys writes the test credentials of the nats-secure service:
// an nkey user and a decentralized (operator, account, user) JWT chain.
// They are generated on each machine and never committed.
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/nats-io/nkeys"
)

type pair struct {
	kp        nkeys.KeyPair
	pub, seed string
}

func create(p nkeys.PrefixByte) pair {
	kp, err := nkeys.CreatePair(p)
	check(err)
	pub, err := kp.PublicKey()
	check(err)
	seed, err := kp.Seed()
	check(err)
	return pair{kp, pub, string(seed)}
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

// token signs the claims of sub with the key of its issuer.
func token(issuer pair, sub, name string, nats map[string]any) string {
	enc := func(v any) string {
		b, err := json.Marshal(v)
		check(err)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	nats["version"] = 2
	s := enc(map[string]any{"typ": "JWT", "alg": "ed25519-nkey"}) + "." +
		enc(map[string]any{"jti": sub, "iat": time.Now().Unix(), "iss": issuer.pub, "sub": sub, "name": name, "nats": nats})
	sig, err := issuer.kp.Sign([]byte(s))
	check(err)
	return s + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: natskeys <directory>")
	}
	dir := os.Args[1]
	check(os.MkdirAll(dir, 0o755))
	write := func(name, s string) { check(os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644)) }

	nk := create(nkeys.PrefixByteUser)
	write("nkey.seed", nk.seed)
	write("nkey.conf", fmt.Sprintf("NKEY_USER: %q\n", nk.pub))

	op, sys, app, user := create(nkeys.PrefixByteOperator), create(nkeys.PrefixByteAccount), create(nkeys.PrefixByteAccount), create(nkeys.PrefixByteUser)
	limits := func(js int) map[string]any {
		l := map[string]any{"subs": -1, "data": -1, "payload": -1, "imports": -1, "exports": -1, "wildcards": true, "conn": -1, "leaf": -1}
		if js != 0 {
			l["mem_storage"], l["disk_storage"], l["streams"], l["consumer"] = js, js, js, js
		}
		return map[string]any{"type": "account", "limits": l, "default_permissions": map[string]any{"pub": map[string]any{}, "sub": map[string]any{}}}
	}
	opJWT := token(op, op.pub, "lumino-test", map[string]any{"type": "operator", "system_account": sys.pub})
	write("operator.conf", fmt.Sprintf("operator: %q\nsystem_account: %q\nresolver: MEMORY\nresolver_preload: {\n  %s: %q\n  %s: %q\n}\n",
		opJWT, sys.pub, sys.pub, token(op, sys.pub, "SYS", limits(0)), app.pub, token(op, app.pub, "APP", limits(-1))))
	userJWT := token(app, user.pub, "lumino", map[string]any{"type": "user", "subs": -1, "data": -1, "payload": -1, "pub": map[string]any{}, "sub": map[string]any{}})
	write("user.creds", "-----BEGIN NATS USER JWT-----\n"+userJWT+"\n------END NATS USER JWT------\n\n"+
		"************************* IMPORTANT *************************\nNKEY Seed printed below can be used to sign and prove identity.\n\n"+
		"-----BEGIN USER NKEY SEED-----\n"+user.seed+"\n------END USER NKEY SEED------\n")
}

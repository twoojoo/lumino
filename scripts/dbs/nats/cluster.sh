#!/bin/sh
# Three nodes in one container, on the ports the clients of the host use
# too (the nodes announce 127.0.0.1). `kill $(cat /tmp/n2.pid)` stops one
# and `sh /conf/cluster.sh 2 &` starts it again.
node() {
  p=$((55412 + $1))
  cat > /tmp/n$1.conf <<C
port: $p
server_name: n$1
client_advertise: "127.0.0.1:$p"
pid_file: /tmp/n$1.pid
jetstream { store_dir: /tmp/n$1, max_mem: 256M, max_file: 1G }
cluster { name: lumino, port: $((6220 + $1)), routes: ["nats://127.0.0.1:6221", "nats://127.0.0.1:6222", "nats://127.0.0.1:6223"] }
accounts {
  SYS: { users: [{ user: sys, password: sys }] }
  APP: { jetstream: enabled, users: [{ user: app, password: app }] }
}
system_account: SYS
no_auth_user: app
C
  nats-server -c /tmp/n$1.conf
}
if [ -n "$1" ]; then
  node "$1"
  exit
fi
for i in 1 2 3; do node $i & done
exec tail -f /dev/null

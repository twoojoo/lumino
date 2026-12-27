#!/bin/sh
# A master (55381), its replica (55382) and three sentinels (55383-55385)
# in one container. The databases and the sentinels have passwords.
set -e
cd /tmp
common='--bind 0.0.0.0 --protected-mode no --save "" --appendonly no --daemonize yes'
eval redis-server --port 55381 --requirepass lumino --masterauth lumino --dbfilename a.rdb $common >/dev/null
eval redis-server --port 55382 --requirepass lumino --masterauth lumino --dbfilename b.rdb --replicaof 127.0.0.1 55381 $common >/dev/null
for p in 55383 55384 55385; do
  cat > s$p.conf <<EOF
port $p
bind 0.0.0.0
protected-mode no
requirepass lumino
sentinel sentinel-pass lumino
sentinel monitor lumino 127.0.0.1 55381 2
sentinel auth-pass lumino lumino
sentinel down-after-milliseconds lumino 2000
sentinel failover-timeout lumino 10000
EOF
  redis-server s$p.conf --sentinel --daemonize yes >/dev/null
done
exec tail -f /dev/null

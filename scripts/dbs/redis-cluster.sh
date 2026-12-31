#!/bin/sh
# Three masters and three replicas in one container, on the ports the
# clients of the host use too (the nodes announce 127.0.0.1).
set -e
cd /tmp
for p in 55371 55372 55373 55374 55375 55376; do
  redis-server --port $p --cluster-enabled yes --cluster-bus-port-protected-mode no --cluster-config-file nodes-$p.conf --cluster-node-timeout 5000 \
    --cluster-announce-ip 127.0.0.1 --bind 0.0.0.0 --protected-mode no --save "" --appendonly no --dbfilename $p.rdb --daemonize yes >/dev/null
done
for p in 55371 55372 55373 55374 55375 55376; do
  until redis-cli -p $p ping 2>/dev/null | grep -q PONG; do sleep 0.2; done
done
# a restarted container has its cluster already
if ! redis-cli -p 55371 cluster nodes | grep -q 55372; then
  redis-cli --cluster create 127.0.0.1:55371 127.0.0.1:55372 127.0.0.1:55373 127.0.0.1:55374 127.0.0.1:55375 127.0.0.1:55376 \
    --cluster-replicas 1 --cluster-yes
fi
exec tail -f /dev/null

#!/bin/sh
# Three servers in one container: their ways to authenticate exclude each other.
nats-server -c /conf/operator.conf &
nats-server -c /conf/token.conf &
exec nats-server -c /conf/secure.conf

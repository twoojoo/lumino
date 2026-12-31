#!/bin/sh
# Run by the image before sshd starts: tunnels are off by default. Done here
# and not with the image's "mod", which is downloaded at every first start.
sed -i 's/^AllowTcpForwarding no/AllowTcpForwarding yes/' /config/sshd/sshd_config
grep -q '^AllowTcpForwarding yes' /config/sshd/sshd_config

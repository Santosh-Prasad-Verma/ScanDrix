#!/bin/bash
# Deprecated: legacy Shadowsocks egress setup is disabled in P0-02/P0-03 hardened sandboxes.
# PR microVMs run non-root (uid=10001, no sudo) with E2B allow_internet_access=false + denyOut=["0.0.0.0/0"].
echo "Legacy Shadowsocks iptables script disabled (use hardened E2B network policy)" >&2
exit 1

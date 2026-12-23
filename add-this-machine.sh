#!/bin/sh
# Installs the agent on the machine that runs the master, from ./dist.
# Run it as your normal user; it asks for your sudo password.
# Run it again after ./build-release.sh to update.
set -eu
cd "$(dirname "$0")"
[ "$(id -u)" != 0 ] || { echo "run this without sudo" >&2; exit 1; }
[ -e dist/SHA256SUMS ] || ./build-release.sh
code=''
[ -e /etc/hwmon/agent.yaml ] || code=$(docker compose exec -T master /usr/local/bin/hwmon join-code -code)
sudo env HWMON_URL="file://$PWD/dist" sh ./install-agent.sh $code

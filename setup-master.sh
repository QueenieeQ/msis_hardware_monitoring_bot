#!/bin/sh
# Prepares ./master (config and data) and .env for Docker Compose.
# Safe to run again: existing files are kept.
set -eu
cd "$(dirname "$0")"
umask 077
mkdir -p master/data master/tsdb
if [ ! -e master/master.yaml ]; then
	# Tailscale's interface is tailscale0, ZeroTier's names start with zt.
	list=$(ip -o -4 addr show | awk '$2 ~ /^(tailscale|zt)/ {split($4, a, "/"); printf "%s\"%s:8443\"", sep, a[1]; sep=", "}')
	[ -n "$list" ] || { list='"127.0.0.1:8443"'; echo "No Tailscale or ZeroTier address found: set 'listen' in master/master.yaml yourself." >&2; }
	sed "s/^listen: .*/listen: [$list]/" master.example.yaml >master/master.yaml
fi
if [ ! -e .env ]; then
	tz=$(cat /etc/timezone 2>/dev/null || timedatectl show -p Timezone --value 2>/dev/null || echo UTC)
	printf 'HWMON_UID=%s\nHWMON_GID=%s\nHWMON_TZ=%s\n# How long readings are kept: 90d, 1y, ...\nHWMON_RETENTION=1y\n' \
		"$(id -u)" "$(id -g)" "$tz" >.env
fi
echo "If this machine has a firewall, allow TCP 8443 on those networks (see README)."
echo "Next: set telegram.bot_token and repo in master/master.yaml, then run: docker compose up -d --build"

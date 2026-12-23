#!/bin/sh
# Prepares ./master (config and data) and .env for Docker Compose.
# Safe to run again: existing files are kept.
set -eu
cd "$(dirname "$0")"
umask 077
mkdir -p master/data
if [ ! -e master/master.yaml ]; then
	ip=$(tailscale ip -4 2>/dev/null | head -n 1 || true)
	[ -n "$ip" ] || { ip=127.0.0.1; echo "Tailscale has no address: set 'listen' in master/master.yaml yourself." >&2; }
	sed "s/^listen: .*/listen: $ip:8443/" master.example.yaml >master/master.yaml
fi
if [ ! -e .env ]; then
	tz=$(cat /etc/timezone 2>/dev/null || timedatectl show -p Timezone --value 2>/dev/null || echo UTC)
	printf 'HWMON_UID=%s\nHWMON_GID=%s\nHWMON_TZ=%s\n' \
		"$(id -u)" "$(id -g)" "$tz" >.env
fi
echo "Next: set telegram.bot_token and repo in master/master.yaml, then run: docker compose up -d --build"

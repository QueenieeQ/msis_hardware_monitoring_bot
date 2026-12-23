#!/bin/sh
# Installs, updates or removes the hwmon agent on a Linux machine: PC,
# Raspberry Pi, Jetson and similar. This one file is all a device needs;
# it downloads the right program from the GitHub release.
#
#   sudo sh install-agent.sh CODE [NAME]   (send /add to the bot to get CODE)
#   sudo sh install-agent.sh               (update, keeps the registration)
#   sudo sh install-agent.sh --uninstall
#
# NAME defaults to the hostname.
set -eu

REPO=QueenieeQ/msis_hardware_monitoring_bot # the GitHub repository with the releases

main() {
	code='' uninstall=''
	case ${1:-} in
	--uninstall) uninstall=1 ;;
	-*) die "unknown option $1" ;;
	*) code=${1:-} ;;
	esac
	[ "$(id -u)" = 0 ] || die "run this with sudo"
	command -v systemctl >/dev/null || die "this machine does not use systemd"

	if [ -n "$uninstall" ]; then
		systemctl disable --now hwmon-agent 2>/dev/null || true
		rm -f /etc/systemd/system/hwmon-agent.service /usr/local/bin/hwmon /etc/hwmon/agent.yaml
		rmdir /etc/hwmon 2>/dev/null || true
		systemctl daemon-reload
		userdel hwmon-agent 2>/dev/null || true
		echo "hwmon agent removed."
		return
	fi

	# HWMON_URL replaces the GitHub release, e.g. with a local mirror.
	url=${HWMON_URL:-https://github.com/$REPO/releases/latest/download}
	conf=/etc/hwmon/agent.yaml
	[ -n "$code" ] || [ -e "$conf" ] || die "a first install needs the join CODE; send /add to the bot"
	case $(uname -m) in
	x86_64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	armv6l | armv7l | armv8l) arch=arm ;;
	*) die "no build for $(uname -m)" ;;
	esac

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	file=hwmon-linux-$arch
	echo "Downloading $file ..."
	fetch "$url/$file" "$tmp/$file"
	fetch "$url/SHA256SUMS" "$tmp/SHA256SUMS"
	(cd "$tmp" && grep " $file\$" SHA256SUMS | sha256sum -c - >/dev/null) || die "checksum mismatch, nothing was installed"

	id hwmon-agent >/dev/null 2>&1 ||
		useradd --system --user-group --no-create-home --shell /usr/sbin/nologin hwmon-agent
	install -d -m 755 /usr/local/bin /etc/hwmon
	install -m 755 "$tmp/$file" /usr/local/bin/hwmon.new
	mv /usr/local/bin/hwmon.new /usr/local/bin/hwmon # works while the old one runs
	if [ -n "$code" ]; then
		/usr/local/bin/hwmon join -config "$conf" "$code" ${2:+"$2"} || exit 1
		chown root:hwmon-agent "$conf"
		chmod 640 "$conf"
	fi
	unit >/etc/systemd/system/hwmon-agent.service
	systemctl daemon-reload
	systemctl enable hwmon-agent
	systemctl restart hwmon-agent
	echo "hwmon agent is running. Logs: journalctl -u hwmon-agent -f"
}

die() {
	echo "install-agent: $*" >&2
	exit 1
}

fetch() {
	if command -v curl >/dev/null; then
		curl -fsSL --retry 3 -o "$2" "$1" || die "cannot download $1"
	else
		wget -q -O "$2" "$1" || die "cannot download $1"
	fi
}

unit() {
	cat <<'EOF'
[Unit]
Description=hwmon agent
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
User=hwmon-agent
# These run as root ("+") and may fail ("-"). The power sensors of PCs and
# Jetsons are root-only and reset at boot; nvidia-smi creates the GPU device files on headless PCs.
ExecStartPre=-+/bin/sh -c 'chgrp hwmon-agent /sys/class/powercap/intel-rapl:*/energy_uj && chmod g+r /sys/class/powercap/intel-rapl:*/energy_uj'
ExecStartPre=-+/bin/sh -c 'cd /sys/bus/i2c/drivers/ina3221x && chgrp hwmon-agent */iio:device*/rail_name_? */iio:device*/in_power?_input && chmod g+r */iio:device*/rail_name_? */iio:device*/in_power?_input'
ExecStartPre=-+/bin/sh -c 'timeout 20 nvidia-smi -L >/dev/null 2>&1'
ExecStart=/usr/local/bin/hwmon agent -config /etc/hwmon/agent.yaml
Restart=always
RestartSec=5
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=read-only
PrivateTmp=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
MemoryMax=300M

[Install]
WantedBy=multi-user.target
EOF
}

# Called last, so a download cut short by the network runs nothing.
main "$@"

# hwmon

Monitors remote Linux machines. An agent on each machine (slave) reports to one
master over TLS. You ask for a health report, and get sustained-load and
temperature alerts, in Telegram.

Agents connect out to the master, so they need no open ports. They only send
readings: the master cannot run commands on them.

## Start the master (Docker)

1. In Telegram, send `/newbot` to @BotFather and copy the bot token.
2. Run `./setup-master.sh`. It creates `master/master.yaml`, listening on this
   machine's Tailscale and ZeroTier addresses, and `.env`.
3. Put the token in `telegram.bot_token` in `master/master.yaml`.
4. `docker compose up -d --build`, then send your bot any message.
   `docker compose logs` shows your chat ID. Put it in `telegram.chat_ids` and
   run `docker compose restart`.

Config, certificate and database live in `master/`. Keep that folder and `.env`
private; git ignores both.

ZeroTier traffic goes through the normal firewall. With ufw, allow it once,
using the interface name that `ip -br addr` shows:

    sudo ufw allow in on ztXXXXXXXX to any port 8443 proto tcp

To add a network later, add its address to `listen`, restart, and run the
command from `/add` again on devices that should learn it.

## Publish for the slaves (GitHub)

Push this project, then build and publish the programs:

    ./build-release.sh
    gh release create v1.0.1 dist/*   # the next version number

Set `REPO` at the top of `install-agent.sh` before pushing, and `repo` in
`master/master.yaml`. The one-line install needs a public repository. With a
private one, copy `install-agent.sh` to the device and serve `dist/` from a web
address given in `HWMON_URL`.

## Add a device

1. Join the device to the same Tailscale or ZeroTier network; one is enough,
   and with both it switches over if one fails. It also needs systemd.
2. Send `/add` to the bot, and paste the command it returns on the device.

That is all. The command is the same for every device. The script picks the
build for that machine (x86-64, ARM64 or 32-bit ARM), verifies its checksum,
registers the device under its hostname and starts the agent; the bot then
announces it. If two devices share a hostname, the second becomes `name-2`. Add
a name of your own after the code if you like.

- Update: `sudo sh install-agent.sh`
- Remove: `sudo sh install-agent.sh --uninstall`, then on the master
  `docker compose exec master hwmon token revoke NAME`

Anyone with the command who can reach the master can add devices, but cannot
read any data. `docker compose exec master hwmon join-code -new` cancels it and
prints a new one; devices that already joined are not affected.

To monitor the master's own machine too, run `./add-this-machine.sh` there. It
uses the programs in `dist/`, so it does not need GitHub.

## What each device reports

- **Linux PC**: CPU, NVMe and board temperatures; CPU package power; NVIDIA GPUs
  through `nvidia-smi`, AMD GPUs through the kernel. No Intel GPUs.
- **Raspberry Pi**: CPU temperature and load. No power reading.
- **Jetson**: CPU and GPU temperature, GPU load, and power of the whole board,
  CPU and GPU where the board has separate sensors for them.

All report RAM, disk, load average and top processes. A missing sensor shows as
n/a, with the reason in `/status NAME`.

## Use

In Telegram:

- `/status` asks every machine for a fresh reading and sends one report.
- `/status living-room-pi` adds disks and top processes.
- `/alerts` lists active alerts.
- `/add` shows how to add a device.

In a terminal: `hwmon status [-json] [MACHINE]`. It needs
`~/.config/hwmon/client.yaml` with `master`, `fingerprint` and a `token` made
with `docker compose exec master hwmon token add -operator NAME`. `hwmon probe` reads the local sensors only.

Report states: CRITICAL and WARN mean an active alert; WARN also covers a value
that is over its limit right now but not yet for long enough. OFFLINE means no
answer to this query.

## Alerts

Rules are in `master/master.yaml`; run `docker compose restart` after changing them. An alert
fires when every reading stays above `above` for the whole `for` time, repeats
every `remind`, and ends when a reading falls below `clear`. A single reading at
or below the limit restarts the timer, and so does a gap of more than 30 s
without data. Undelivered alerts are kept and retried.

A Raspberry Pi slows itself down from 80 °C, so its CPU limit is 77 °C unless you
set one.

If the master itself goes down, nobody is told. Watch it from elsewhere if that
matters.

## Limits

- On PCs, power is CPU package and GPU, not the whole machine.
- The agent service makes the CPU energy counters readable by its own group.
  Linux restricts them because they can leak information to local users.
- Per-process GPU memory covers compute processes on NVIDIA PCs only.
- Process names are sent, never command lines.
- Any board sensor reading of 100 °C or more is treated as unconnected.

## History

`master/data/hwmon.db` has one row per machine and minute, for 30 days,
as `{"metric": [average, maximum]}`:

    sqlite3 master/data/hwmon.db \
      "SELECT datetime(ts,'unixepoch','localtime'), json_extract(metrics,'$.cpu_temp[1]')
       FROM samples WHERE machine='living-room-pi' ORDER BY ts DESC LIMIT 60"

## Test

    CGO_ENABLED=0 go build -o hwmon .
    go test -race ./...
    test/e2e.py ./hwmon     # about a minute; briefly loads half the CPU cores

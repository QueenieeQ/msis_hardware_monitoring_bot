#!/usr/bin/env python3
"""End-to-end test: a real master, three real agents and a fake Telegram, all
on localhost. Takes about a minute. Usage: test/e2e.py ./hwmon"""
import http.server, json, os, queue, re, signal, subprocess, sys, tempfile, threading, time

BIN = os.path.abspath(sys.argv[1])
DIR = tempfile.mkdtemp(prefix="hwmon-e2e-")
PORT = 18443
procs, sent, inbox, logged = {}, [], queue.Queue(), []


class Telegram(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        raw = self.rfile.read(int(self.headers["Content-Length"]))
        if self.path == "/api/v1/import/prometheus":  # the time-series database
            logged.append(raw.decode())
            self.send_response(204)
            self.end_headers()
            return
        body = json.loads(raw)
        result = {}
        if self.path.endswith("getUpdates"):
            try:
                text = inbox.get(timeout=1)
                result = [{"update_id": int(time.time() * 1000), "message": {
                    "date": int(time.time()), "text": text, "chat": {"id": 7}}}]
            except queue.Empty:
                result = []
        elif self.path.endswith("sendMessage"):
            sent.append(body["text"])
        data = json.dumps({"ok": True, "result": result}).encode()
        try:
            self.send_response(200)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        except OSError:
            pass  # the master was restarted

    def log_message(self, *a): pass


def path(name): return os.path.join(DIR, name)

def put(name, text):
    with open(path(name), "w") as f:
        f.write(text)

def hwmon(*args, ok=True):
    r = subprocess.run([BIN, *args], capture_output=True, text=True, timeout=30)
    if ok and r.returncode:
        raise SystemExit(f"FAIL {args}: {r.stderr}")
    return (r.stdout if ok else r.stdout + r.stderr).strip()

def start(name, *args):
    log = open(path(name + ".log"), "a")
    procs[name] = subprocess.Popen([BIN, *args], stdout=log, stderr=log)

def check(what, cond, info=""):
    print(("ok    " if cond else "FAIL  ") + what, flush=True)
    if not cond:
        raise SystemExit(str(info))

def wait(what, cond, timeout):
    end = time.time() + timeout
    while time.time() < end:
        if cond():
            return check(what, True)
        time.sleep(0.2)
    check(what, False, "timed out; messages so far:\n" + "\n".join(sent))

def got(pattern): return [m for m in sent if re.search(pattern, m)]


def main():
    tg = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Telegram)
    threading.Thread(target=tg.serve_forever, daemon=True).start()
    put("master.yaml", f"""
listen: ["192.0.2.1:{PORT}", "127.0.0.1:{PORT}", "127.0.0.2:{PORT}"]
data_dir: {DIR}/data
query_timeout: 3s
tsdb_url: http://127.0.0.1:{tg.server_port}
telegram: {{bot_token: T, chat_ids: [7], api_url: "http://127.0.0.1:{tg.server_port}"}}
rules:
  offline: {{for: 30s}}
  busy: {{metric: cpu_load, above: 999, clear: 999, for: 6s}}
machines:
  a: {{rules: {{busy: {{above: 45, clear: 40}}}}}}
""")
    m = path("master.yaml")
    fp = hwmon("fingerprint", "-config", m)
    for n in ("a", "b", "c", "op"):
        role = ["-operator"] if n == "op" else []
        tok = hwmon("token", "-config", m, "add", *role, n)
        # b must skip a dead address and use the master's second one
        addr = f"https://127.0.0.1:{PORT}" if n != "b" else f'["https://127.0.0.3:{PORT}", "https://127.0.0.2:{PORT}"]'
        put(n + ".yaml", f"master: {addr}\ntoken: {tok}\nfingerprint: {fp}\ninterval: 2s\n")
    put("evil.yaml", open(path("op.yaml")).read().replace(fp, "00" * 32))

    def status(cfg="op", *a, ok=True): return hwmon("status", "-config", path(cfg + ".yaml"), *a, ok=ok)
    def states(): return {x["name"]: x for x in json.loads(status("op", "-json"))["machines"]}

    start("master", "master", "-config", m)
    for n in "abc":
        start(n, "agent", "-config", path(n + ".yaml"))
    wait("three agents connect", lambda: open(path("master.log")).read().count(": connected") == 3, 10)
    check("one falls over to the second address", "connected to https://127.0.0.2" in open(path("b.log")).read())
    s = states()
    check("all three answer a live query", all(x.get("snapshot") for x in s.values()) and len(s) == 3, s)
    check("wrong certificate fingerprint is refused", "fingerprint" in status("evil", ok=False))
    check("an agent token cannot query status", "invalid token" in status("a", ok=False))
    inbox.put("/status")
    wait("Telegram /status is answered", lambda: got("Health report"), 10)

    burn = [subprocess.Popen([sys.executable, "-c", "while True: pass"]) for _ in range(os.cpu_count() // 2)]
    for i, b in enumerate(burn):
        procs[f"burn{i}"] = b
    t = time.time()
    threading.Timer(0.8, procs["b"].kill).start()
    threading.Timer(0.8, lambda: procs["c"].send_signal(signal.SIGSTOP)).start()
    s = states()
    took = time.time() - t
    check("a query survives agents dying midway", s["a"]["state"] != "OFFLINE" and s["b"]["state"] == "OFFLINE"
          and s["c"]["state"] == "OFFLINE" and s["b"].get("last_seen"), s)
    check(f"and returns on time ({took:.1f}s)", took < 5)
    wait("sustained load fires", lambda: got("WARNING a: CPU load"), 20)
    for b in burn:
        b.kill()
    wait("and recovers", lambda: got("RECOVERED a: CPU load"), 15)
    wait("both dead agents are reported offline", lambda: got("OFFLINE b") and got("OFFLINE c"), 45)

    procs["master"].terminate()
    check("master stops cleanly", procs["master"].wait(10) == 0)
    start("master", "master", "-config", m)
    procs["c"].send_signal(signal.SIGCONT)
    wait("after a master restart, a resumed agent recovers", lambda: got("RECOVERED c: online"), 40)
    check("no duplicate alerts", len(got("OFFLINE b")) == 1 and len(got("OFFLINE c")) == 1
          and len(got("WARNING a")) == 1 and not got("OFFLINE a"), sent)
    check("readings of all machines are logged", all(f'hwmon_cpu_load{{machine="{n}"}}' in "".join(logged) for n in "abc"))
    hwmon("token", "-config", m, "revoke", "c")
    wait("a revoked agent is cut off", lambda: "rejected this token" in open(path("c.log")).read(), 15)
    check("and leaves the report", sorted(states()) == ["a", "b"])
    print("\nMessages sent:\n" + "\n".join(sent) + "\n\nDetail view:\n" + status("op", "a"))


try:
    main()
    print("\nPASS")
finally:
    for p in procs.values():
        if p.poll() is None:
            p.kill()
    print("logs:", DIR)

package master

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hwmon/internal/link"
	"hwmon/internal/proto"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const gap = 30 * time.Second

func config(t *testing.T, yaml string) *Config {
	t.Helper()
	p := filepath.Join(t.TempDir(), "m.yaml")
	if err := os.WriteFile(p, []byte("data_dir: "+t.TempDir()+"\n"+yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// feed sends v every 10 s from second `from` to second `to` and returns the
// events as "kind@second".
func feed(e *Engine, from, to int, v float64) (out []string) {
	for s := from; s <= to; s += 10 {
		now := t0.Add(time.Duration(s) * time.Second)
		for _, ev := range e.Observe("a", now, map[string]float64{proto.CPUTemp: v}, gap) {
			out = append(out, string(ev.Kind)+"@"+(time.Duration(s)*time.Second).String())
		}
	}
	return out
}

func expect(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestSustained(t *testing.T) {
	e := NewEngine(config(t, ""))
	expect(t, feed(e, 0, 110, 90)) // not long enough
	expect(t, feed(e, 120, 120, 90), "fired@2m0s")
	expect(t, feed(e, 130, 1910, 90)) // no repeats before 30 min
	expect(t, feed(e, 1920, 1920, 90), "reminder@32m0s")
	expect(t, feed(e, 1930, 1950, 82)) // below limit, above clear level
	expect(t, feed(e, 1960, 1960, 79), "resolved@32m40s")
}

func TestDipResetsTimer(t *testing.T) {
	e := NewEngine(config(t, ""))
	expect(t, feed(e, 0, 110, 90))
	expect(t, feed(e, 120, 120, 85)) // exactly at the limit is not above it
	expect(t, feed(e, 130, 240, 90))
	expect(t, feed(e, 250, 250, 90), "fired@4m10s")
}

func TestGapsAreNotHighLoad(t *testing.T) {
	e := NewEngine(config(t, ""))
	expect(t, feed(e, 0, 60, 90))
	expect(t, feed(e, 300, 410, 90)) // four silent minutes: the timer restarted
	expect(t, feed(e, 420, 420, 90), "fired@7m0s")
	// A reading without the metric neither clears nor repeats the alert.
	if ev := e.Observe("a", t0.Add(time.Hour), map[string]float64{}, gap); ev != nil {
		t.Fatal(ev)
	}
	if len(e.Firing("a")) != 1 {
		t.Fatal("alert lost during a sensor gap")
	}
}

func TestConfig(t *testing.T) {
	c := config(t, `
rules:
  cpu_load_high: {disabled: true}
  hot_drive: {metric: nvme_temp, above: 70, clear: 65, for: 5m}
machines:
  a: {rules: {cpu_temp_high: {above: 95}}}
`)
	names := ""
	for _, r := range c.RulesFor("a") {
		names += r.Name + " "
		if r.Name == "cpu_temp_high" && (r.Above != 95 || r.Clear != 90 || r.For != 2*time.Minute) {
			t.Errorf("override merged wrongly: %+v", r)
		}
	}
	if names != "cpu_temp_high gpu_temp_high hot_drive offline " {
		t.Error(names)
	}
	for _, bad := range []string{"rulez: {}", "rules: {x: {metric: nope, above: 1, for: 1m}}", "rules: {x: {metric: cpu_temp}}",
		"rules: {cpu_temp_high: {clear: 99}}", "machines: {a: {rules: {typo: {above: 1}}}}", "rules: {offline: {for: 1s}}"} {
		p := filepath.Join(t.TempDir(), "m.yaml")
		os.WriteFile(p, []byte(bad), 0o600)
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestRaspberryPiLimit(t *testing.T) {
	limit := func(c *Config) float64 {
		c.models["pi"] = "Raspberry Pi 4 Model B Rev 1.4"
		for _, r := range c.RulesFor("pi") {
			if r.Name == "cpu_temp_high" {
				return r.Above
			}
		}
		return 0
	}
	for yaml, want := range map[string]float64{
		"":                                    77,
		"rules: {cpu_temp_high: {above: 70}}": 70,
		"machines: {pi: {rules: {cpu_temp_high: {above: 81}}}}": 81,
	} {
		if got := limit(config(t, yaml)); got != want {
			t.Errorf("%q: limit %v, want %v", yaml, got, want)
		}
	}
}

func hub(t *testing.T, cfg *Config) *Hub {
	t.Helper()
	s, err := OpenStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h, err := NewHub(cfg, s)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

const tgYAML = "telegram: {bot_token: SECRET, chat_ids: [7]}\n"

func texts(t *testing.T, h *Hub) string {
	t.Helper()
	msgs, err := h.store.Outbox()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range msgs {
		out = append(out, m.Text)
	}
	return strings.Join(out, "\n")
}

func TestOfflineAcrossRestart(t *testing.T) {
	cfg := config(t, tgYAML)
	h := hub(t, cfg)
	h.store.AddToken("a", RoleAgent)
	h.store.AddToken("new", RoleAgent) // never connects: no alert
	h.baseline, h.lastTick = t0, t0
	h.telemetry("a", t0, &proto.Snapshot{})
	run := func(h *Hub, from, to int) {
		for s := from; s <= to; s += 5 {
			h.tick(t0.Add(time.Duration(s) * time.Second))
		}
	}
	run(h, 5, 55)
	if s := texts(t, h); s != "" {
		t.Fatal("early: " + s)
	}
	run(h, 60, 100)
	if s := texts(t, h); strings.Count(s, "OFFLINE a") != 1 || strings.Contains(s, "new") {
		t.Fatal(s)
	}
	h.store.Close()

	h = hub(t, cfg)
	h.baseline, h.lastTick = t0.Add(5*time.Minute), t0.Add(5*time.Minute)
	run(h, 305, 500)
	if s := texts(t, h); strings.Count(s, "OFFLINE") != 1 {
		t.Fatal("restart repeated or cleared the alert: " + s)
	}
	h.telemetry("a", t0.Add(510*time.Second), &proto.Snapshot{})
	if s := texts(t, h); !strings.Contains(s, "RECOVERED a: online again after 8m") {
		t.Fatal(s)
	}
}

func TestMasterSleepIsNotAnOutage(t *testing.T) {
	h := hub(t, config(t, tgYAML))
	h.store.AddToken("a", RoleAgent)
	h.baseline, h.lastTick = t0, t0
	h.telemetry("a", t0, &proto.Snapshot{})
	h.tick(t0.Add(time.Hour))
	h.tick(t0.Add(time.Hour + 30*time.Second))
	if s := texts(t, h); s != "" {
		t.Fatal(s)
	}
}

func TestTokens(t *testing.T) {
	h := hub(t, config(t, ""))
	tok, err := h.store.AddToken("a", RoleAgent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.AddToken("a", RoleAgent); err == nil {
		t.Error("replaced a live token")
	}
	if n, _ := h.store.Authenticate(hash(tok), RoleAgent); n != "a" {
		t.Error("valid token refused")
	}
	if n, _ := h.store.Authenticate(hash(tok), RoleOperator); n != "" {
		t.Error("an agent token must not query status")
	}
	h.store.Revoke("a")
	if n, _ := h.store.Authenticate(hash(tok), RoleAgent); n != "" {
		t.Error("revoked token accepted")
	}
	if _, err := h.store.AddToken("bad name\n", RoleAgent); err == nil {
		t.Error("bad name accepted")
	}
}

func TestJoin(t *testing.T) {
	cfg := config(t, tgYAML+"repo: o/n\n")
	h := hub(t, cfg)
	srv := httptest.NewUnstartedServer(h.Handler())
	cert, err := Certificate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()
	cfg.PublicURL = link.List{"https://127.0.0.1:1", srv.URL} // the first is dead
	code, err := JoinCode(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := JoinCode(cfg, false); again != code {
		t.Fatal("the code must stay the same")
	}
	path := filepath.Join(t.TempDir(), "agent.yaml")
	for range 2 { // installing again keeps the name
		if name, err := link.Join(t.Context(), code, "my pi!", path); err != nil || name != "my-pi-" {
			t.Fatal(name, err)
		}
	}
	c, err := link.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Master) != 2 || c.Master[0] != srv.URL {
		t.Fatal("the working address must come first, the other be kept: ", c.Master)
	}
	if n, _ := h.store.Authenticate(hash(c.Token), RoleAgent); n != "my-pi-" {
		t.Fatal("the new token does not work")
	}
	if n, _, _, _ := h.store.Join("my-pi-", strings.Repeat("a", 64)); n != "my-pi--2" {
		t.Fatal("another device took the name: ", n)
	}
	if s := texts(t, h); !strings.Contains(s, "NEW MACHINE my-pi- joined") || !strings.Contains(s, "installed again") {
		t.Fatal(s)
	}
	if _, err := JoinCode(cfg, true); err != nil {
		t.Fatal(err)
	}
	if _, err := link.Join(t.Context(), code, "x", path); err == nil {
		t.Fatal("a cancelled code still works")
	}
	if _, err := link.Join(t.Context(), code[:40], "x", path); err == nil {
		t.Fatal("a truncated code was accepted")
	}
}

func TestOldDatabaseUpgrade(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "hwmon.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE tokens (name TEXT PRIMARY KEY, role TEXT NOT NULL, hash TEXT NOT NULL UNIQUE,
		created INTEGER NOT NULL, revoked INTEGER NOT NULL DEFAULT 0, last_seen INTEGER NOT NULL DEFAULT 0);
		INSERT INTO tokens (name, role, hash, created) VALUES ('pc', 'agent', 'h', 1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, _ := s.Authenticate("h", RoleAgent); n != "pc" {
		t.Fatal("existing machine lost")
	}
	if n, _, _, err := s.Join("pc", strings.Repeat("b", 64)); err != nil || n != "pc-2" {
		t.Fatal(n, err)
	}
}

func TestHistory(t *testing.T) {
	var mu sync.Mutex
	down, got := true, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			w.WriteHeader(503)
			return
		}
		b, _ := io.ReadAll(r.Body)
		got += string(b)
		w.WriteHeader(204)
	}))
	defer srv.Close()
	load := 5.5
	h := NewHistory(srv.URL)
	h.Add("a", t0, &proto.Snapshot{
		Metrics: map[string]float64{proto.CPUTemp: 40, "made_up": 1},
		Temps:   []proto.Temp{{Chip: "ram", Label: "t", Celsius: 30}, {Chip: "ram", Label: "t", Celsius: 31}},
		GPUs:    []proto.GPU{{Name: "x\"} 1\nevil 2", Load: &load}}})
	h.Add("b", t0, &proto.Snapshot{Metrics: map[string]float64{proto.CPULoad: 0}})
	if h.flush(t.Context()) == nil {
		t.Fatal("an outage must be reported")
	}
	mu.Lock()
	down = false
	mu.Unlock()
	if err := h.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := `hwmon_cpu_temp{machine="a"} 40 1767225600000
hwmon_sensor_celsius{machine="a",chip="ram",sensor="t"} 30 1767225600000
hwmon_sensor_celsius{machine="a",chip="ram",sensor="t #2"} 31 1767225600000
hwmon_gpu_device_load{machine="a",gpu="0",model="x\"} 1?evil 2"} 5.5 1767225600000
hwmon_cpu_load{machine="b"} 0 1767225600000
`
	if got != want {
		t.Fatalf("got:\n%s", got)
	}
	if len(h.batches) != 0 || h.size != 0 {
		t.Fatal("queue not empty")
	}
}

func TestHistoryMemoryLimit(t *testing.T) {
	h := NewHistory("http://127.0.0.1:1")
	s := &proto.Snapshot{}
	for i := range 128 {
		s.Temps = append(s.Temps, proto.Temp{Chip: strings.Repeat("c", 80), Label: strings.Repeat("l", 70) + strconv.Itoa(i)})
	}
	for range 3000 { // about 75 MB
		h.Add("a", t0, s)
	}
	if h.size > maxWaiting || h.dropped == 0 {
		t.Fatal(h.size, h.dropped)
	}
}

func TestReportCannotBeForged(t *testing.T) {
	s := RenderSnapshot(&proto.Snapshot{TopCPU: []proto.Proc{{PID: 1, Name: "x\n🟢 other: OK", CPU: 5}}})
	if strings.Contains(s, "\n🟢") {
		t.Fatal(s)
	}
}

func TestTelegram(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	polls, failures := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/getUpdates") {
			if polls++; polls > 1 {
				mu.Unlock()
				time.Sleep(50 * time.Millisecond)
				mu.Lock()
				w.Write([]byte(`{"ok":true,"result":[]}`))
				return
			}
			msg := func(id, chat int, age time.Duration, text string) map[string]any {
				return map[string]any{"update_id": id, "message": map[string]any{"date": time.Now().Add(-age).Unix(), "text": text, "chat": map[string]any{"id": chat}}}
			}
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": []any{
				msg(1, 666, 0, "/status"), msg(2, 7, time.Hour, "/alerts"), msg(3, 7, 0, "/status@my_bot")}})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/setMyCommands") {
			w.Write([]byte(`{"ok":true,"result":true}`))
			return
		}
		var m struct {
			Chat int64  `json:"chat_id"`
			Text string `json:"text"`
		}
		json.NewDecoder(r.Body).Decode(&m)
		if m.Chat == 8 {
			w.WriteHeader(403)
			w.Write([]byte(`{"ok":false,"description":"blocked"}`))
			return
		}
		if strings.Contains(m.Text, "ALERT") && failures == 0 {
			failures++
			w.WriteHeader(502)
			return
		}
		if m.Chat != 7 {
			t.Errorf("wrote to chat %d", m.Chat)
		}
		sent = append(sent, m.Text)
		w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	defer srv.Close()
	cfg := config(t, tgYAML)
	cfg.Telegram.APIURL = srv.URL
	h := hub(t, cfg)
	h.store.SaveEvent(Event{Kind: Fired, Machine: "a", Rule: Rule{Name: "r"}}, []int64{8, 7}, "ALERT")
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	tg := NewTelegram(cfg.Telegram, h)
	go tg.Poll(ctx)
	tg.Deliver(ctx)
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(sent, "|")
	if len(sent) != 2 || !strings.Contains(all, "Health report") || !strings.Contains(all, "ALERT") {
		t.Fatalf("%q", sent)
	}

	tg.cfg.APIURL = "http://127.0.0.1:1"
	if err := tg.send(context.Background(), 7, "x"); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error leaks the bot token: %v", err)
	}
}

func TestSplit(t *testing.T) {
	text := strings.Repeat("🟢 line\n", 1000)
	parts := split(text, 4000)
	if strings.Join(parts, "") != text || len(parts) != 2 {
		t.Fatal(len(parts))
	}
}

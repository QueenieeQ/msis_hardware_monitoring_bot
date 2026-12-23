package master

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"hwmon/internal/proto"
)

const (
	tickEvery = 5 * time.Second
	minMaxGap = 30 * time.Second
)

// Hub owns all live state: connections, last readings and alerts.
type Hub struct {
	cfg   *Config
	store *Store
	wake  chan struct{} // the outbox has something to send

	mu       sync.Mutex
	engine   *Engine
	conns    map[string]*agentConn
	lastSeen map[string]time.Time
	baseline time.Time // offline timers never start before this
	lastTick time.Time
	pending  map[string]chan *proto.Snapshot // by machine + "/" + request ID
	minutes  map[string]*minute
}

type agentConn struct {
	name, hash string
	ws         *websocket.Conn
}

type minute struct {
	start time.Time
	sum   map[string]float64
	n     map[string]int
	max   map[string]float64
}

// wall strips the monotonic clock, which stops while the host is suspended.
func wall() time.Time { return time.Now().Round(0) }

func NewHub(cfg *Config, store *Store) (*Hub, error) {
	now := wall()
	h := &Hub{cfg: cfg, store: store, wake: make(chan struct{}, 1), engine: NewEngine(cfg),
		conns: map[string]*agentConn{}, lastSeen: map[string]time.Time{}, baseline: now, lastTick: now,
		pending: map[string]chan *proto.Snapshot{}, minutes: map[string]*minute{}}
	saved, err := store.Alerts()
	if err != nil {
		return nil, err
	}
	for k, st := range saved {
		if !h.engine.Restore(k, st) {
			if err := store.DropAlert(k); err != nil {
				return nil, err
			}
		}
	}
	return h, nil
}

func logErr(what string, err error) {
	if err != nil {
		log.Printf("%s: %v", what, err)
	}
}

// emit saves, logs and queues events. Call with mu held.
func (h *Hub) emit(events []Event) {
	for _, ev := range events {
		text := eventText(ev)
		log.Print(text)
		var chats []int64
		if h.cfg.Telegram.BotToken != "" {
			chats = h.cfg.Telegram.ChatIDs
		}
		logErr("save alert", h.store.SaveEvent(ev, chats, text))
		select {
		case h.wake <- struct{}{}:
		default:
		}
	}
}

// Run drives offline checks and history cleanup.
func (h *Hub) Run(ctx context.Context) {
	tick := time.NewTicker(tickEvery)
	defer tick.Stop()
	var pruned time.Time
	for {
		select {
		case <-ctx.Done():
			h.mu.Lock()
			for name := range h.minutes {
				h.flush(name)
			}
			h.mu.Unlock()
			return
		case <-tick.C:
		}
		now := wall()
		h.tick(now)
		if now.Sub(pruned) > time.Hour {
			pruned = now
			logErr("prune history", h.store.Prune(now.AddDate(0, 0, -h.cfg.RetentionDays)))
		}
	}
}

func (h *Hub) tick(now time.Time) {
	machines, err := h.store.Tokens(RoleAgent)
	if err != nil {
		logErr("list machines", err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// If the master itself was asleep, silence is not the agents' fault.
	if d := now.Sub(h.lastTick); d > minMaxGap || d < 0 {
		h.baseline = now
	}
	h.lastTick = now
	enrolled := map[string]bool{}
	for _, m := range machines {
		enrolled[m.Name] = true
		seen := h.lastSeen[m.Name]
		if m.LastSeen.After(seen) {
			seen = m.LastSeen
		}
		if seen.IsZero() {
			continue // never connected: shown in reports, not alerted
		}
		if seen.Before(h.baseline) {
			seen = h.baseline
		}
		h.emit(h.engine.CheckOffline(m.Name, now, seen))
	}
	for name, c := range h.conns {
		if !enrolled[name] {
			go c.ws.Close(websocket.StatusPolicyViolation, "token revoked")
		}
	}
	for k := range h.engine.states {
		if !enrolled[k.Machine] {
			h.engine.Forget(k.Machine)
			logErr("drop alerts", h.store.DropMachineAlerts(k.Machine))
		}
	}
}

// Serve handles one authenticated agent connection until it ends.
func (h *Hub) Serve(ctx context.Context, c *agentConn) {
	h.mu.Lock()
	old := h.conns[c.name]
	h.conns[c.name] = c
	h.mu.Unlock()
	if old != nil { // usually a half-open connection the agent has given up on
		log.Printf("%s: replaced by a newer connection", c.name)
		old.ws.CloseNow()
	}
	log.Printf("%s: connected", c.name)
	defer func() {
		h.mu.Lock()
		if h.conns[c.name] == c {
			delete(h.conns, c.name)
		}
		h.mu.Unlock()
		log.Printf("%s: disconnected", c.name)
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				pctx, done := context.WithTimeout(ctx, 10*time.Second)
				err := c.ws.Ping(pctx)
				done()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	for {
		var m proto.Message
		if err := wsjson.Read(ctx, c.ws, &m); err != nil {
			return
		}
		if m.Snapshot == nil {
			continue
		}
		// Checked per message, so revoking takes effect at once.
		if name, err := h.store.Authenticate(c.hash, RoleAgent); err != nil {
			logErr("check token", err)
			return
		} else if name != c.name {
			c.ws.Close(websocket.StatusPolicyViolation, "token revoked")
			return
		}
		switch m.Type {
		case proto.Telemetry:
			h.telemetry(c.name, wall(), m.Snapshot)
		case proto.StatusResp:
			h.mu.Lock()
			ch := h.pending[c.name+"/"+m.ID]
			delete(h.pending, c.name+"/"+m.ID)
			h.mu.Unlock()
			if ch != nil {
				ch <- m.Snapshot // buffered, one send per request
			}
		}
	}
}

// telemetry uses the master's clock, so agent clock errors do not matter.
func (h *Hub) telemetry(name string, now time.Time, s *proto.Snapshot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastSeen[name] = now
	h.cfg.models[name] = s.Model
	logErr("save last seen", h.store.Seen(name, now))
	h.emit(h.engine.SeenAgain(name, now))
	interval := min(max(s.Interval, 0), 30)
	gap := max(minMaxGap, time.Duration(3*interval*float64(time.Second)))
	h.emit(h.engine.Observe(name, now, s.Metrics, gap))

	start := now.Truncate(time.Minute)
	if m := h.minutes[name]; m != nil && !m.start.Equal(start) {
		h.flush(name)
	}
	m := h.minutes[name]
	if m == nil {
		m = &minute{start, map[string]float64{}, map[string]int{}, map[string]float64{}}
		h.minutes[name] = m
	}
	for _, k := range proto.Metrics { // ignores names we do not know
		if v, ok := s.Metrics[k]; ok {
			if m.n[k] == 0 || v > m.max[k] {
				m.max[k] = v
			}
			m.sum[k] += v
			m.n[k]++
		}
	}
}

// flush writes a finished minute to history. Call with mu held.
func (h *Hub) flush(name string) {
	m := h.minutes[name]
	delete(h.minutes, name)
	out := map[string][2]float64{}
	for k, n := range m.n {
		out[k] = [2]float64{m.sum[k] / float64(n), m.max[k]}
	}
	logErr("save history", h.store.AddSample(name, m.start, out))
}

// Status asks every agent (or just one) for a fresh reading and builds the
// consolidated report. It takes at most the configured query timeout.
func (h *Hub) Status(ctx context.Context, only string) (*Report, error) {
	machines, err := h.store.Tokens(RoleAgent)
	if err != nil {
		return nil, err
	}
	if only != "" {
		var found []TokenInfo
		for _, m := range machines {
			if m.Name == only {
				found = append(found, m)
			}
		}
		if found == nil {
			return nil, fmt.Errorf("no machine called %q", clean(only))
		}
		machines = found
	}
	ctx, cancel := context.WithTimeout(ctx, h.cfg.QueryTimeout)
	defer cancel()
	id := rand.Text()
	rep := &Report{Time: time.Now(), Machines: make([]MachineReport, len(machines)), Detail: only != ""}
	var wg sync.WaitGroup
	for i, m := range machines {
		wg.Go(func() {
			snap, why := h.ask(ctx, m.Name, id)
			rep.Machines[i] = h.judge(m, snap, why)
		})
	}
	wg.Wait()
	rep.render()
	return rep, nil
}

func (h *Hub) ask(ctx context.Context, name, id string) (*proto.Snapshot, string) {
	key := name + "/" + id
	ch := make(chan *proto.Snapshot, 1)
	h.mu.Lock()
	c := h.conns[name]
	if c != nil {
		h.pending[key] = ch
	}
	h.mu.Unlock()
	if c == nil {
		return nil, "not connected"
	}
	defer func() {
		h.mu.Lock()
		delete(h.pending, key)
		h.mu.Unlock()
	}()
	// The library closes a connection whose write context expires, so the
	// write gets its own deadline rather than the query's.
	go func() {
		wctx, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		_ = wsjson.Write(wctx, c.ws, proto.Message{Type: proto.StatusReq, ID: id})
	}()
	select {
	case s := <-ch:
		return s, ""
	case <-ctx.Done():
		return nil, fmt.Sprintf("connected, but no answer within %s", h.cfg.QueryTimeout)
	}
}

func (h *Hub) judge(m TokenInfo, snap *proto.Snapshot, why string) MachineReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := MachineReport{Name: m.Name, State: "OK", Snapshot: snap}
	seen := m.LastSeen
	if t := h.lastSeen[m.Name]; t.After(seen) {
		seen = t
	}
	if !seen.IsZero() {
		r.LastSeen = &seen
	}
	if snap == nil {
		r.State = "OFFLINE"
		if seen.IsZero() {
			r.Notes = append(r.Notes, why+"; never seen")
		} else {
			r.Notes = append(r.Notes, fmt.Sprintf("%s; last seen %s ago (%s)", why, span(wall().Sub(seen)), seen.Format("2006-01-02 15:04:05")))
		}
	}
	firing := map[string]bool{}
	for _, ev := range h.engine.Firing(m.Name) {
		if ev.Rule.Metric == proto.Offline {
			continue // the state above already says so
		}
		firing[ev.Rule.Name] = true
		ev.At = wall()
		r.Notes = append(r.Notes, fmt.Sprintf("%s alert active for %s: %s, last %s", ev.Rule.Severity,
			span(ev.At.Sub(ev.Since)), units[ev.Rule.Metric].label, metricText(ev.Rule.Metric, ev.Value)))
		if snap != nil && (r.State == "OK" || ev.Rule.Severity == Critical) {
			r.State = map[string]string{Warning: "WARN", Critical: "CRITICAL"}[ev.Rule.Severity]
		}
	}
	if snap == nil {
		return r
	}
	for _, rule := range h.cfg.RulesFor(m.Name) {
		if v, ok := snap.Metrics[rule.Metric]; ok && v > rule.Above && !firing[rule.Name] {
			r.Notes = append(r.Notes, fmt.Sprintf("%s is over its limit now: %s (limit %s); alerts after %s", units[rule.Metric].label,
				metricText(rule.Metric, v), metricText(rule.Metric, rule.Above), rule.For))
			if r.State == "OK" {
				r.State = "WARN"
			}
		}
	}
	return r
}

// ActiveAlerts lists firing alerts on all machines.
func (h *Hub) ActiveAlerts() string {
	machines, err := h.store.Tokens(RoleAgent)
	if err != nil {
		return "Could not read the machine list."
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := ""
	for _, m := range machines {
		for _, ev := range h.engine.Firing(m.Name) {
			ev.At = wall()
			out += eventText(ev) + "\n"
		}
	}
	if out == "" {
		return "No active alerts."
	}
	return out
}

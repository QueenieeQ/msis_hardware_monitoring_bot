package master

import (
	"time"

	"hwmon/internal/proto"
)

// Engine decides when alerts fire, repeat and clear. Every call takes the
// time explicitly; it does no I/O. Callers must serialise access.
type Engine struct {
	cfg    *Config
	states map[alertKey]*alertState
}

type alertKey struct{ Machine, Rule string }

type alertState struct {
	Since    time.Time // when the value first went over the limit
	Seen     time.Time // last reading of the metric
	Notified time.Time
	Value    float64
	Firing   bool
}

type EventKind string

const (
	Fired    EventKind = "fired"
	Reminder EventKind = "reminder"
	Resolved EventKind = "resolved"
)

type Event struct {
	Kind    EventKind
	Machine string
	Rule    Rule
	Value   float64
	Since   time.Time
	At      time.Time
}

func NewEngine(cfg *Config) *Engine {
	return &Engine{cfg: cfg, states: map[alertKey]*alertState{}}
}

// Observe evaluates one reading. A metric missing from the reading is not
// evaluated, so it neither starts, extends nor clears an alert. If the metric
// went unseen for longer than maxGap, a pending timer starts over.
func (e *Engine) Observe(machine string, now time.Time, metrics map[string]float64, maxGap time.Duration) []Event {
	var out []Event
	for _, r := range e.cfg.RulesFor(machine) {
		v, ok := metrics[r.Metric]
		if r.Metric == proto.Offline || !ok {
			continue
		}
		key := alertKey{machine, r.Name}
		st := e.states[key]
		if st != nil && st.Firing {
			if v < r.Clear || (r.Clear == r.Above && v <= r.Above) {
				delete(e.states, key)
				out = append(out, Event{Resolved, machine, r, v, st.Since, now})
				continue
			}
		} else {
			if v <= r.Above {
				delete(e.states, key)
				continue
			}
			if st == nil || now.Sub(st.Seen) > maxGap || now.Before(st.Seen) {
				st = &alertState{Since: now}
				e.states[key] = st
			}
		}
		st.Seen, st.Value = now, v
		out = e.notify(out, key, st, r, now)
	}
	return out
}

// CheckOffline evaluates the offline rules. lastSeen is the last telemetry.
func (e *Engine) CheckOffline(machine string, now, lastSeen time.Time) []Event {
	var out []Event
	for _, r := range e.cfg.RulesFor(machine) {
		if r.Metric != proto.Offline {
			continue
		}
		key := alertKey{machine, r.Name}
		st := e.states[key]
		if now.Sub(lastSeen) < r.For {
			// A restarted master sees a recent lastSeen baseline, not telemetry,
			// so a restored alert clears only through SeenAgain.
			continue
		}
		if st == nil {
			st = &alertState{Since: lastSeen}
			e.states[key] = st
		}
		out = e.notify(out, key, st, r, now)
	}
	return out
}

// SeenAgain clears offline alerts when telemetry arrives.
func (e *Engine) SeenAgain(machine string, now time.Time) []Event {
	var out []Event
	for _, r := range e.cfg.RulesFor(machine) {
		key := alertKey{machine, r.Name}
		if st := e.states[key]; r.Metric == proto.Offline && st != nil {
			delete(e.states, key)
			out = append(out, Event{Resolved, machine, r, 0, st.Since, now})
		}
	}
	return out
}

func (e *Engine) notify(out []Event, key alertKey, st *alertState, r Rule, now time.Time) []Event {
	kind := Reminder
	switch {
	case !st.Firing && now.Sub(st.Since) >= r.For:
		st.Firing, kind = true, Fired
	case st.Firing && r.Remind > 0 && now.Sub(st.Notified) >= r.Remind:
	default:
		return out
	}
	st.Notified = now
	return append(out, Event{kind, key.Machine, r, st.Value, st.Since, now})
}

// Firing returns the active alerts of a machine.
func (e *Engine) Firing(machine string) []Event {
	var out []Event
	for _, r := range e.cfg.RulesFor(machine) {
		if st := e.states[alertKey{machine, r.Name}]; st != nil && st.Firing {
			out = append(out, Event{Fired, machine, r, st.Value, st.Since, st.Notified})
		}
	}
	return out
}

// Restore loads an alert that was active before a restart. It reports false
// if the rule no longer exists for that machine.
func (e *Engine) Restore(key alertKey, st alertState) bool {
	for _, r := range e.cfg.RulesFor(key.Machine) {
		if r.Name == key.Rule {
			st.Firing = true
			e.states[key] = &st
			return true
		}
	}
	return false
}

// Forget drops all state of a machine.
func (e *Engine) Forget(machine string) {
	for k := range e.states {
		if k.Machine == machine {
			delete(e.states, k)
		}
	}
}

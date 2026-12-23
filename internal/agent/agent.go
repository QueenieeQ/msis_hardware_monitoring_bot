// Package agent runs on each monitored machine and reports to the master.
package agent

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"hwmon/internal/collect"
	"hwmon/internal/link"
	"hwmon/internal/proto"
)

const (
	minBackoff   = time.Second
	maxBackoff   = time.Minute
	pingEvery    = 15 * time.Second
	writeTimeout = 10 * time.Second
)

// Run reports until ctx ends, reconnecting with jittered backoff.
func Run(ctx context.Context, cfg *link.Config) error {
	col := collect.New(cfg.Interval)
	client := cfg.HTTPClient()
	backoff := minBackoff
	at := 0 // which address is in use
	for {
		start := time.Now()
		connected, err := session(ctx, cfg, cfg.Master[at], client, col)
		if ctx.Err() != nil {
			return nil
		}
		if !connected {
			// Try the next address at once; wait only after trying them all.
			if at = (at + 1) % len(cfg.Master); at != 0 {
				log.Printf("%v; trying %s", err, cfg.Master[at])
				continue
			}
		}
		if time.Since(start) > maxBackoff {
			backoff = minBackoff
		}
		wait := backoff/2 + rand.N(backoff/2+1)
		log.Printf("disconnected: %v; retrying in %s", err, wait.Round(100*time.Millisecond))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func session(parent context.Context, cfg *link.Config, master string, client *http.Client, col *collect.Collector) (connected bool, err error) {
	dialCtx, stop := context.WithTimeout(parent, 10*time.Second)
	conn, resp, err := websocket.Dial(dialCtx, master+"/v1/agent",
		&websocket.DialOptions{HTTPClient: client, HTTPHeader: cfg.Header()})
	stop()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return false, fmt.Errorf("the master rejected this token")
		}
		return false, err
	}
	defer conn.CloseNow()
	log.Printf("connected to %s", master)

	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)

	send := func(m proto.Message) {
		wctx, done := context.WithTimeout(ctx, writeTimeout)
		defer done()
		if err := wsjson.Write(wctx, conn, m); err != nil {
			cancel(err)
		}
	}
	go func() { // telemetry
		tick := time.NewTicker(cfg.Interval)
		defer tick.Stop()
		for {
			send(proto.Message{Type: proto.Telemetry, Snapshot: col.Periodic()})
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	go func() { // heartbeat: notices a dead network path
		tick := time.NewTicker(pingEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				pctx, done := context.WithTimeout(ctx, writeTimeout)
				err := conn.Ping(pctx)
				done()
				if err != nil {
					cancel(fmt.Errorf("heartbeat failed: %w", err))
				}
			}
		}
	}()

	// A status request is the only thing an agent accepts. The slot limits how
	// many readings can run at once.
	slots := make(chan struct{}, 4)
	for {
		var m proto.Message
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return true, cause
			}
			return true, err
		}
		if m.Type != proto.StatusReq {
			continue
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				send(proto.Message{Type: proto.StatusResp, ID: m.ID, Snapshot: col.Fresh()})
			}()
		default:
		}
	}
}

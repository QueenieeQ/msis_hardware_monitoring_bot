package master

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Telegram answers commands and delivers queued alerts. It only makes
// outgoing requests (long polling), so the master needs no public address.
type Telegram struct {
	cfg    TelegramConfig
	hub    *Hub
	client *http.Client
}

func NewTelegram(cfg TelegramConfig, hub *Hub) *Telegram {
	return &Telegram{cfg: cfg, hub: hub, client: &http.Client{Timeout: 70 * time.Second}}
}

type tgError struct {
	code  int
	desc  string
	retry time.Duration
}

func (e *tgError) Error() string { return fmt.Sprintf("telegram: %d %s", e.code, e.desc) }

func (t *Telegram) call(ctx context.Context, method string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", t.cfg.APIURL+"/bot"+t.cfg.BotToken+"/"+method, bytes.NewReader(body))
	if err != nil {
		return errors.New("telegram: invalid api_url or bot_token")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		// url.Error prints the URL, which contains the bot token.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("telegram: %w", err)
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return &tgError{code: resp.StatusCode, desc: "unreadable reply"}
	}
	if !r.OK {
		return &tgError{resp.StatusCode, r.Description, time.Duration(r.Parameters.RetryAfter) * time.Second}
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

func (t *Telegram) send(ctx context.Context, chat int64, text string) error {
	for _, part := range split(text, 4000) {
		if err := t.call(ctx, "sendMessage", map[string]any{"chat_id": chat, "text": part}, nil); err != nil {
			return err
		}
	}
	return nil
}

// split breaks text at line ends into parts of at most limit UTF-16 units,
// which is how Telegram counts its 4096 limit.
func split(text string, limit int) []string {
	var parts []string
	var cur strings.Builder
	size := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		n := 0
		for _, r := range line {
			n++
			if r > 0xFFFF {
				n++
			}
		}
		if size+n > limit && size > 0 {
			parts = append(parts, cur.String())
			cur.Reset()
			size = 0
		}
		cur.WriteString(line)
		size += n
	}
	if strings.TrimSpace(cur.String()) != "" {
		parts = append(parts, cur.String())
	}
	return parts
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// Deliver sends queued alerts, retrying until Telegram accepts them.
func (t *Telegram) Deliver(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		msgs, err := t.hub.store.Outbox()
		logErr("read outbox", err)
		for _, m := range msgs {
			err = t.send(ctx, m.Chat, m.Text)
			var te *tgError
			if errors.As(err, &te) && (te.code == 400 || te.code == 403) {
				// Wrong chat ID or blocked bot: retrying would hold up everyone else.
				log.Printf("alert for chat %d dropped: %v", m.Chat, err)
				err = nil
			}
			if err != nil {
				wait := backoff
				if te != nil && te.retry > wait {
					wait = te.retry
				}
				log.Printf("alert not delivered yet: %v; retrying in %s", err, wait)
				pause(ctx, wait)
				backoff = min(backoff*2, time.Minute)
				break
			}
			backoff = time.Second
			logErr("clear outbox", t.hub.store.Sent(m.ID))
		}
		if err == nil && len(msgs) == 0 {
			select {
			case <-ctx.Done():
			case <-t.hub.wake:
			case <-time.After(time.Minute):
			}
		}
	}
}

type update struct {
	ID      int64 `json:"update_id"`
	Message *struct {
		Date int64  `json:"date"`
		Text string `json:"text"`
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
	} `json:"message"`
}

// Poll receives commands.
func (t *Telegram) Poll(ctx context.Context) {
	// Fills the bot's command menu; commands work without it.
	logErr("set command menu", t.call(ctx, "setMyCommands", map[string]any{"commands": []map[string]string{
		{"command": "status", "description": "Check every machine now, or /status NAME for one"},
		{"command": "add", "description": "How to add a device"},
		{"command": "alerts", "description": "Active alerts"},
	}}, nil))
	var offset int64
	backoff := time.Second
	for ctx.Err() == nil {
		var ups []update
		err := t.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": 50, "allowed_updates": []string{"message"}}, &ups)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("%v; retrying in %s", err, backoff)
			}
			pause(ctx, backoff)
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
		for _, u := range ups {
			offset = u.ID + 1
			if u.Message == nil || u.Message.Text == "" {
				continue
			}
			chat := u.Message.Chat.ID
			if !slices.Contains(t.cfg.ChatIDs, chat) {
				log.Printf("ignored a Telegram message from chat %d, which is not in telegram.chat_ids", chat)
				continue
			}
			if time.Since(time.Unix(u.Message.Date, 0)) > 2*time.Minute {
				continue // sent while the master was down
			}
			if reply := t.answer(ctx, u.Message.Text); reply != "" {
				logErr("reply", t.send(ctx, chat, reply))
			}
		}
	}
}

func (t *Telegram) answer(ctx context.Context, text string) string {
	f := strings.Fields(text)
	if len(f) == 0 {
		return ""
	}
	cmd, _, _ := strings.Cut(strings.ToLower(f[0]), "@") // "/status@my_bot" in groups
	switch cmd {
	case "/status", "status":
		only := ""
		if len(f) > 1 {
			only = f[1]
		}
		rep, err := t.hub.Status(ctx, only)
		if err != nil {
			return "Status failed: " + err.Error()
		}
		return rep.Text
	case "/alerts":
		return t.hub.ActiveAlerts()
	case "/add":
		line, err := JoinCommand(t.hub.cfg, false)
		if err != nil {
			return "Cannot add devices yet: " + err.Error()
		}
		return "On the new device, join your Tailscale or ZeroTier network (either is enough), then paste this. It is the same for every device; keep it private.\n\n" + line
	case "/start", "/help":
		return "/add - add a device\n/status - check every machine now\n/status NAME - one machine, with processes\n/alerts - active alerts"
	}
	return ""
}

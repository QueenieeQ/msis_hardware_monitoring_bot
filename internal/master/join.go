package master

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"hwmon/internal/link"
)

// joinKey returns the key that lets new devices register, creating it on
// first use or when renew is set. It allows nothing but joining.
func joinKey(dir string, renew bool) (string, error) {
	path := filepath.Join(dir, "join.key")
	if !renew {
		if b, err := os.ReadFile(path); err == nil && len(b) >= 32 {
			return strings.TrimSpace(string(b)), nil
		} else if err != nil && !os.IsNotExist(err) {
			return "", err
		}
	}
	raw := make([]byte, 16)
	rand.Read(raw)
	key := hex.EncodeToString(raw)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path+".new", []byte(key+"\n"), 0o600); err != nil {
		return "", err
	}
	return key, os.Rename(path+".new", path)
}

// JoinCode builds the code that is the same for every new device.
func JoinCode(cfg *Config, renew bool) (string, error) {
	var urls []string
	for _, u := range cfg.PublicURL {
		urls = append(urls, strings.TrimRight(u, "/"))
	}
	if urls == nil {
		for _, a := range cfg.Listen {
			host, _, _ := net.SplitHostPort(a) // checked by LoadConfig
			if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
				return "", errors.New("set public_url in master.yaml, because listen names no single address")
			}
			urls = append(urls, "https://"+a)
		}
	}
	fp := ""
	if cfg.TLSCert == "" {
		cert, err := Certificate(cfg)
		if err != nil {
			return "", err
		}
		fp = Fingerprint(cert)
	}
	key, err := joinKey(cfg.DataDir, renew)
	if err != nil {
		return "", err
	}
	return link.EncodeJoin(urls, fp, key), nil
}

// JoinCommand is the full line to paste on a new device.
func JoinCommand(cfg *Config, renew bool) (string, error) {
	code, err := JoinCode(cfg, renew)
	if err != nil {
		return "", err
	}
	if cfg.Repo == "" {
		return "", errors.New("set repo: owner/name in master.yaml first, so that devices know where to download from")
	}
	return fmt.Sprintf("curl -fsSL https://raw.githubusercontent.com/%s/HEAD/install-agent.sh | sudo sh -s -- %s", cfg.Repo, code), nil
}

var badName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func (h *Hub) join(w http.ResponseWriter, r *http.Request) {
	key, err := joinKey(h.cfg.DataDir, false)
	if err != nil {
		logErr("read join key", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	got, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
		http.Error(w, "invalid join key", http.StatusUnauthorized)
		return
	}
	var req link.JoinRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || len(req.Device) != 64 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	name := strings.TrimLeft(badName.ReplaceAllString(req.Name, "-"), "._-")
	if name = name[:min(len(name), 50)]; name == "" {
		name = "device"
	}
	name, token, again, err := h.store.Join(name, req.Device)
	if err != nil {
		logErr("join", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	text := fmt.Sprintf("➕ NEW MACHINE %s joined", name)
	if again {
		text = fmt.Sprintf("♻️ %s was installed again", name)
	}
	log.Print(text)
	h.announce(text)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(link.JoinReply{Name: name, Token: token})
}

// announce queues a message for every chat.
func (h *Hub) announce(text string) {
	if h.cfg.Telegram.BotToken == "" {
		return
	}
	for _, c := range h.cfg.Telegram.ChatIDs {
		_, err := h.store.db.Exec(`INSERT INTO outbox (chat, text) VALUES (?,?)`, c, text)
		logErr("queue message", err)
	}
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// Join gives a device a token. A known device keeps its name and gets a new
// token; for a new one, a name already in use gets a number: pi, pi-2, pi-3.
func (s *Store) Join(want, device string) (name, token string, again bool, err error) {
	token = newToken()
	tx, err := s.db.Begin()
	if err != nil {
		return "", "", false, err
	}
	defer tx.Rollback()
	err = tx.QueryRow(`SELECT name FROM tokens WHERE device=? AND role=? AND revoked=0`, device, RoleAgent).Scan(&name)
	if err == nil {
		if _, err = tx.Exec(`UPDATE tokens SET hash=? WHERE name=?`, hash(token), name); err != nil {
			return "", "", false, err
		}
		return name, token, true, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", false, err
	}
	for i := 1; ; i++ {
		if name = want; i > 1 {
			name = fmt.Sprintf("%s-%d", want, i)
		}
		res, err := tx.Exec(insertToken, name, RoleAgent, hash(token), time.Now().Unix(), device)
		if err != nil {
			return "", "", false, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return name, token, false, tx.Commit()
		}
	}
}

package link

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A join code carries all a new device needs: the master's address, its
// certificate fingerprint and the key that allows joining. The same code works
// for every device.
const joinPrefix = "hwj_"

func EncodeJoin(master, fingerprint, key string) string {
	return joinPrefix + base64.RawURLEncoding.EncodeToString([]byte(key+"|"+fingerprint+"|"+master))
}

func decodeJoin(code string) (master, fingerprint, key string, err error) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(code), joinPrefix)
	b, err := base64.RawURLEncoding.DecodeString(raw)
	f := strings.SplitN(string(b), "|", 3)
	if !ok || err != nil || len(f) != 3 || !strings.HasPrefix(f[2], "https://") {
		return "", "", "", errors.New("this is not a complete join code; copy the whole command again")
	}
	if f[1] != "" {
		if _, err := parseFingerprint(f[1]); err != nil {
			return "", "", "", err
		}
	}
	return f[2], f[1], f[0], nil
}

type JoinRequest struct {
	Name   string `json:"name"`
	Device string `json:"device"`
}

type JoinReply struct {
	Name  string `json:"name"`
	Token string `json:"token"`
}

// deviceID recognises the same device when it is installed again. It mixes
// hardware serials into the machine ID, because copied SD cards share the
// latter. Only a hash leaves the device.
func deviceID() (string, error) {
	h := sha256.New()
	h.Write([]byte("hwmon device\x00"))
	found := false
	files := []string{"/etc/machine-id", "/proc/device-tree/serial-number", "/sys/class/dmi/id/product_uuid"}
	macs, _ := filepath.Glob("/sys/class/net/*/device/../address")
	for _, f := range append(files, spareMAC(macs)...) {
		if b, err := os.ReadFile(f); err == nil && len(bytes.TrimSpace(b)) > 0 {
			found = true
			fmt.Fprintf(h, "%s\x00%s\x00", filepath.Base(f), b)
		}
	}
	if !found {
		return "", errors.New("this device has no machine ID")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// spareMAC returns a network address file only if nothing else identifies the
// hardware: a network card can be unplugged, which would change the ID.
func spareMAC(macs []string) []string {
	for _, f := range []string{"/proc/device-tree/serial-number", "/sys/class/dmi/id/product_uuid"} {
		if b, err := os.ReadFile(f); err == nil && len(b) > 0 {
			return nil
		}
	}
	return macs[:min(1, len(macs))]
}

// Join registers this device and writes the agent config.
func Join(ctx context.Context, code, name, path string) (string, error) {
	master, fp, key, err := decodeJoin(code)
	if err != nil {
		return "", err
	}
	if name == "" {
		if name, err = os.Hostname(); err != nil {
			return "", err
		}
	}
	id, err := deviceID()
	if err != nil {
		return "", err
	}
	cfg := &Config{Master: master, Token: key, Fingerprint: fp}
	body, err := json.Marshal(JoinRequest{name, id})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", master+"/v1/join", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header = cfg.Header()
	resp, err := cfg.HTTPClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot reach the master at %s; is this device on the same Tailscale network?\n(%w)", master, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", errors.New("the master no longer accepts this join code; get a new one with /add in Telegram")
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return "", fmt.Errorf("the master refused: %s", strings.TrimSpace(string(msg)))
	}
	var r JoinReply
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10000)).Decode(&r); err != nil {
		return "", err
	}
	text := fmt.Sprintf("master: %q\ntoken: %q\nfingerprint: %q\ninterval: 10s\n", master, r.Token, fp)
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return "", err
	}
	return r.Name, os.Rename(tmp, path)
}

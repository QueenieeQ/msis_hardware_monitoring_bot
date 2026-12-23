// Package master receives telemetry, evaluates alerts and answers queries.
package master

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Certificate loads the configured certificate, or creates a self-signed one
// in the data directory on first use.
func Certificate(cfg *Config) (tls.Certificate, error) {
	if cfg.TLSCert != "" {
		return tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
	}
	certFile, keyFile := filepath.Join(cfg.DataDir, "cert.pem"), filepath.Join(cfg.DataDir, "key.pem")
	if _, err := os.Stat(certFile); err == nil {
		return tls.LoadX509KeyPair(certFile, keyFile)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return tls.Certificate{}, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "hwmon master"},
		DNSNames: []string{"hwmon-master"}, NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().AddDate(20, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	// Key first: the certificate's existence marks the pair as complete.
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return tls.Certificate{}, err
	}
	return tls.LoadX509KeyPair(certFile, keyFile)
}

func Fingerprint(c tls.Certificate) string {
	sum := sha256.Sum256(c.Certificate[0])
	return hex.EncodeToString(sum[:])
}

// Handler serves agents and operators.
func (h *Hub) Handler() http.Handler {
	auth := func(role string, next func(http.ResponseWriter, *http.Request, string, string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			sum := hash(token)
			name := ""
			if ok {
				var err error
				if name, err = h.store.Authenticate(sum, role); err != nil {
					logErr("authenticate", err)
					http.Error(w, "internal error", http.StatusInternalServerError)
					return
				}
			}
			if name == "" {
				http.Error(w, "invalid token", http.StatusUnauthorized)
				return
			}
			next(w, r, name, sum)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/agent", auth(RoleAgent, func(w http.ResponseWriter, r *http.Request, name, sum string) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(1 << 20)
		h.Serve(r.Context(), &agentConn{name: name, hash: sum, ws: ws})
	}))
	mux.HandleFunc("GET /v1/status", auth(RoleOperator, func(w http.ResponseWriter, r *http.Request, _, _ string) {
		rep, err := h.Status(r.Context(), r.URL.Query().Get("machine"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rep)
	}))
	mux.HandleFunc("POST /v1/join", h.join)
	return mux
}

// Run starts the master and blocks until ctx ends.
func Run(ctx context.Context, cfg *Config) error {
	store, err := OpenStore(cfg.DataDir)
	if err != nil {
		return err
	}
	defer store.Close()
	cert, err := Certificate(cfg)
	if err != nil {
		return err
	}
	hub, err := NewHub(cfg, store)
	if err != nil {
		return err
	}
	if cfg.TLSCert == "" {
		log.Printf("certificate fingerprint: %s", Fingerprint(cert))
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { hub.Run(ctx) })
	wg.Go(func() { hub.history.Run(ctx) })
	if cfg.Telegram.BotToken != "" {
		tg := NewTelegram(cfg.Telegram, hub)
		wg.Go(func() { tg.Deliver(ctx) })
		wg.Go(func() { tg.Poll(ctx) })
	} else {
		log.Print("telegram.bot_token is not set: alerts go to this log only")
	}

	srv := &http.Server{Handler: hub.Handler(), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
		// WebSockets need HTTP/1.1.
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}}
	for _, addr := range cfg.Listen {
		wg.Go(func() { serve(ctx, srv, addr) })
	}
	<-ctx.Done()
	srv.Close()
	wg.Wait()
	return nil
}

// serve listens on one address. It keeps retrying, because a VPN address may
// appear only after the master starts, and must not hold up the others.
func serve(ctx context.Context, srv *http.Server, addr string) {
	last := ""
	for ctx.Err() == nil {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			last = ""
			log.Printf("listening on https://%s", ln.Addr())
			err = srv.ServeTLS(ln, "", "")
		}
		if errors.Is(err, http.ErrServerClosed) {
			return
		}
		if err.Error() != last {
			last = err.Error()
			log.Printf("%s: %v; retrying", addr, err)
		}
		pause(ctx, 5*time.Second)
	}
}

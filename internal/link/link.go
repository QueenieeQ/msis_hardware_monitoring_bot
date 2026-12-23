// Package link holds the client side of a connection to the master: its
// config file and TLS verification.
package link

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// List is a YAML value that may be one string or several.
type List []string

func (l *List) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*l = nil
		if n.Value != "" {
			*l = List{n.Value}
		}
		return nil
	}
	var v []string
	if err := n.Decode(&v); err != nil {
		return err
	}
	*l = v
	return nil
}

// Config is used by both `hwmon agent` and `hwmon status`.
type Config struct {
	Master      List          `yaml:"master"`      // https://host:port, one or several to try in turn
	Token       string        `yaml:"token"`       // from `hwmon token add`
	Fingerprint string        `yaml:"fingerprint"` // SHA-256 of a self-signed master certificate
	Interval    time.Duration `yaml:"interval"`    // agent only
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &Config{Interval: 10 * time.Second}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(c.Master) == 0 {
		return nil, fmt.Errorf("%s: master is missing", path)
	}
	for i, m := range c.Master {
		m = strings.TrimRight(m, "/")
		if u, err := url.Parse(m); err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, fmt.Errorf("%s: master must look like https://host:8443", path)
		}
		c.Master[i] = m
	}
	switch {
	case c.Token == "":
		return nil, fmt.Errorf("%s: token is missing", path)
	case c.Interval < 2*time.Second || c.Interval > 30*time.Second:
		return nil, fmt.Errorf("%s: interval must be between 2s and 30s", path)
	}
	if c.Fingerprint != "" {
		if _, err := parseFingerprint(c.Fingerprint); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return c, nil
}

func parseFingerprint(s string) ([]byte, error) {
	b, err := hex.DecodeString(strings.ReplaceAll(s, ":", ""))
	if err != nil || len(b) != sha256.Size {
		return nil, errors.New("fingerprint must be a SHA-256 value in hex")
	}
	return b, nil
}

// HTTPClient verifies the master by pinned fingerprint if one is configured,
// otherwise by the system certificate authorities.
func (c *Config) HTTPClient() *http.Client {
	conf := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.Fingerprint != "" {
		want, _ := parseFingerprint(c.Fingerprint) // checked by Load
		conf.InsecureSkipVerify = true             // replaced by the exact match below
		conf.VerifyConnection = func(cs tls.ConnectionState) error {
			got := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(got[:], want) != 1 {
				return errors.New("master certificate does not match the configured fingerprint")
			}
			return nil
		}
	}
	return &http.Client{
		Transport: &http.Transport{TLSClientConfig: conf, Proxy: http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second},
		// Never carry the token to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (c *Config) Header() http.Header {
	return http.Header{"Authorization": {"Bearer " + c.Token}}
}

package master

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"hwmon/internal/link"
	"hwmon/internal/proto"
)

type Config struct {
	Listen        link.List                 `yaml:"listen"`
	PublicURL     link.List                 `yaml:"public_url"` // if agents must use another address than listen
	Repo          string                    `yaml:"repo"`       // GitHub owner/name that devices install from
	DataDir       string                    `yaml:"data_dir"`
	TLSCert       string                    `yaml:"tls_cert"` // empty: self-signed, pinned by agents
	TLSKey        string                    `yaml:"tls_key"`
	RetentionDays int                       `yaml:"retention_days"`
	QueryTimeout  time.Duration             `yaml:"query_timeout"`
	Telegram      TelegramConfig            `yaml:"telegram"`
	Rules         map[string]RulePatch      `yaml:"rules"`
	Machines      map[string]MachinePatches `yaml:"machines"`

	rules  map[string]Rule   // merged defaults and Rules
	models map[string]string // board model by machine; guarded by Hub.mu
}

type TelegramConfig struct {
	BotToken string  `yaml:"bot_token"`
	ChatIDs  []int64 `yaml:"chat_ids"`
	APIURL   string  `yaml:"api_url"`
}

type MachinePatches struct {
	Rules map[string]RulePatch `yaml:"rules"`
}

// Rule fires once Metric has stayed above Above for For.
type Rule struct {
	Name, Metric, Severity string
	Above, Clear           float64
	For, Remind            time.Duration
	Disabled               bool
}

// RulePatch changes only the fields that are set.
type RulePatch struct {
	Metric   *string        `yaml:"metric"`
	Above    *float64       `yaml:"above"`
	Clear    *float64       `yaml:"clear"`
	For      *time.Duration `yaml:"for"`
	Severity *string        `yaml:"severity"`
	Remind   *time.Duration `yaml:"remind"`
	Disabled *bool          `yaml:"disabled"`
}

const (
	Warning  = "warning"
	Critical = "critical"
)

func defaultRules() map[string]Rule {
	half := 30 * time.Minute
	return map[string]Rule{
		"cpu_load_high": {Metric: proto.CPULoad, Above: 90, Clear: 80, For: 10 * time.Minute, Severity: Warning, Remind: half},
		"cpu_temp_high": {Metric: proto.CPUTemp, Above: 85, Clear: 80, For: 2 * time.Minute, Severity: Critical, Remind: half},
		"gpu_temp_high": {Metric: proto.GPUTemp, Above: 83, Clear: 78, For: 2 * time.Minute, Severity: Critical, Remind: half},
		"offline":       {Metric: proto.Offline, For: time.Minute, Severity: Critical, Remind: half},
	}
}

func (p RulePatch) apply(r Rule) Rule {
	set(&r.Metric, p.Metric)
	if p.Above != nil {
		// Moving only the limit keeps the same distance to the clear level.
		r.Clear += *p.Above - r.Above
		r.Above = *p.Above
	}
	set(&r.Clear, p.Clear)
	set(&r.For, p.For)
	set(&r.Severity, p.Severity)
	set(&r.Remind, p.Remind)
	set(&r.Disabled, p.Disabled)
	return r
}

func set[T any](dst, src *T) {
	if src != nil {
		*dst = *src
	}
}

func (r Rule) validate() error {
	switch {
	case !slices.Contains(proto.Metrics, r.Metric):
		return fmt.Errorf("rule %s: unknown metric %q (use one of %v)", r.Name, r.Metric, proto.Metrics)
	case r.Severity != Warning && r.Severity != Critical:
		return fmt.Errorf("rule %s: severity must be warning or critical", r.Name)
	case r.Clear > r.Above:
		return fmt.Errorf("rule %s: clear (%g) must not be higher than above (%g)", r.Name, r.Clear, r.Above)
	case r.For < 0 || r.Remind < 0:
		return fmt.Errorf("rule %s: durations must not be negative", r.Name)
	case r.Metric == proto.Offline && r.For < 30*time.Second:
		return fmt.Errorf("rule %s: offline needs a duration of at least 30s", r.Name)
	}
	return nil
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &Config{Listen: link.List{"127.0.0.1:8443"}, DataDir: "/var/lib/hwmon", RetentionDays: 30, QueryTimeout: 5 * time.Second}
	c.Telegram.APIURL = "https://api.telegram.org"
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.prepare(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func (c *Config) prepare() error {
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return errors.New("set both tls_cert and tls_key, or neither")
	}
	if c.Repo != "" && !regexp.MustCompile(`^[\w.-]+/[\w.-]+$`).MatchString(c.Repo) {
		return errors.New("repo must look like owner/name")
	}
	if len(c.Listen) == 0 {
		return errors.New("listen is empty")
	}
	for _, a := range c.Listen {
		if _, _, err := net.SplitHostPort(a); err != nil {
			return fmt.Errorf("listen: %w", err)
		}
	}
	for _, u := range c.PublicURL {
		if !strings.HasPrefix(u, "https://") {
			return errors.New("public_url must start with https://")
		}
	}
	if c.RetentionDays < 1 || c.QueryTimeout < 2*time.Second || c.QueryTimeout > time.Minute {
		return errors.New("retention_days must be at least 1 and query_timeout between 2s and 1m")
	}
	c.models = map[string]string{}
	c.rules = defaultRules()
	for name, p := range c.Rules {
		base, ok := c.rules[name]
		if !ok {
			if p.Metric == nil || p.For == nil || (p.Above == nil && *p.Metric != proto.Offline) {
				return fmt.Errorf("new rule %s needs metric, above and for", name)
			}
			base = Rule{Severity: Warning, Remind: 30 * time.Minute}
		}
		c.rules[name] = p.apply(base)
	}
	for name, r := range c.rules {
		r.Name = name
		c.rules[name] = r
		if err := r.validate(); err != nil {
			return err
		}
	}
	for machine, mp := range c.Machines {
		for name := range mp.Rules {
			if _, ok := c.rules[name]; !ok {
				return fmt.Errorf("machine %s: no rule called %s", machine, name)
			}
		}
		for _, r := range c.RulesFor(machine) {
			if err := r.validate(); err != nil {
				return fmt.Errorf("machine %s: %w", machine, err)
			}
		}
	}
	return nil
}

// RulesFor returns the enabled rules of a machine, sorted by name.
func (c *Config) RulesFor(machine string) []Rule {
	var out []Rule
	for _, name := range slices.Sorted(maps.Keys(c.rules)) {
		r := c.rules[name]
		// A Raspberry Pi slows itself down from 80 °C to stay below 85 °C, so
		// the normal limit might never be reached. A limit set in the config wins.
		if name == "cpu_temp_high" && c.Rules[name].Above == nil && strings.HasPrefix(c.models[machine], "Raspberry Pi") {
			r = RulePatch{Above: new(77.0)}.apply(r)
		}
		if p, ok := c.Machines[machine].Rules[name]; ok {
			r = p.apply(r)
		}
		if !r.Disabled {
			out = append(out, r)
		}
	}
	return out
}

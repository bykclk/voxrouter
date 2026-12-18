// Package config loads voxrouter.yaml: server, routing, projects (API keys)
// and the list of STT providers with their prices and limits.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Server    Server     `yaml:"server"`
	Routing   Routing    `yaml:"routing"`
	Storage   Storage    `yaml:"storage"`
	Projects  []Project  `yaml:"projects"`
	Providers []Provider `yaml:"providers"`
}

type Server struct {
	Addr        string `yaml:"addr"`
	MaxUploadMB int64  `yaml:"maxUploadMB"`
}

// Project is a caller of the gateway. Every request is recorded under its
// project; that is the base for per-customer usage and billing later.
// With no projects configured, the gateway is open and records everything
// under "default". A configured project must have a non-empty key.
type Project struct {
	Name   string `yaml:"name"`
	APIKey string `yaml:"apiKey"`
	// Admin projects may read provider status and everyone's usage.
	Admin bool `yaml:"admin"`
}

type Routing struct {
	// Strategy: priority | cheapest | fastest | balanced.
	Strategy    string         `yaml:"strategy"`
	MaxAttempts int            `yaml:"maxAttempts"`
	Timeout     Duration       `yaml:"timeout"`
	Weights     Weights        `yaml:"weights"`
	Circuit     CircuitBreaker `yaml:"circuitBreaker"`
}

// Weights tune the balanced strategy. Higher means that factor matters more.
type Weights struct {
	Cost        float64 `yaml:"cost"`
	Latency     float64 `yaml:"latency"`
	Reliability float64 `yaml:"reliability"`
	Headroom    float64 `yaml:"headroom"`
}

type CircuitBreaker struct {
	FailureThreshold int      `yaml:"failureThreshold"`
	OpenFor          Duration `yaml:"openFor"`
	MaxOpenFor       Duration `yaml:"maxOpenFor"`
}

type Storage struct {
	// Path of the SQLite database; ":memory:" keeps nothing on disk.
	Path string `yaml:"path"`
}

type Provider struct {
	ID      string `yaml:"id"`
	Type    string `yaml:"type"`
	Enabled *bool  `yaml:"enabled"`
	Model   string `yaml:"model"`
	APIKey  string `yaml:"apiKey"`
	BaseURL string `yaml:"baseURL"`

	// Lower is tried first by the priority strategy and breaks ties in others.
	Priority int `yaml:"priority"`
	// Pricing, used by the cheapest and balanced strategies and for cost records.
	CostPerMinute    float64 `yaml:"costPerMinute"`
	MinBilledSeconds float64 `yaml:"minBilledSeconds"`
	// FreeSecondsPerMonth is a free allowance (e.g. AWS free tier): audio
	// within it is priced at zero.
	FreeSecondsPerMonth float64 `yaml:"freeSecondsPerMonth"`
	Limits              Limits  `yaml:"limits"`

	MaxFileMB      float64           `yaml:"maxFileMB"`
	MaxDurationSec float64           `yaml:"maxDurationSec"`
	Languages      StringList        `yaml:"languages"`
	Timeout        Duration          `yaml:"timeout"`
	Options        map[string]string `yaml:"options"`

	// cloudflare
	AccountID string `yaml:"accountId"`

	// aws-transcribe
	Region string `yaml:"region"`
	Bucket string `yaml:"bucket"`
	Prefix string `yaml:"prefix"`
	// LanguageOptions narrow AWS language identification when a request
	// names no language, e.g. [ru-RU, en-US, tr-TR].
	LanguageOptions StringList `yaml:"languageOptions"`

	// mock
	Mock Mock `yaml:"mock"`
}

// Limits are hard caps the router never exceeds for a provider. Zero means
// no limit. Set them to the provider's plan limits so the router moves
// traffic elsewhere before the provider starts answering 429.
type Limits struct {
	RPM                  int     `yaml:"rpm" json:"rpm,omitzero"`
	RPD                  int     `yaml:"rpd" json:"rpd,omitzero"`
	AudioSecondsPerHour  float64 `yaml:"audioSecondsPerHour" json:"audioSecondsPerHour,omitzero"`
	AudioSecondsPerDay   float64 `yaml:"audioSecondsPerDay" json:"audioSecondsPerDay,omitzero"`
	AudioSecondsPerMonth float64 `yaml:"audioSecondsPerMonth" json:"audioSecondsPerMonth,omitzero"`
	Concurrency          int     `yaml:"concurrency" json:"concurrency,omitzero"`
	MonthlyBudgetUSD     float64 `yaml:"monthlyBudgetUSD" json:"monthlyBudgetUSD,omitzero"`
}

type Mock struct {
	Latency  Duration `yaml:"latency"`
	FailRate float64  `yaml:"failRate"`
	FailWith string   `yaml:"failWith"`
	Text     string   `yaml:"text"`
}

// Duration accepts Go duration strings in YAML ("30s", "2m").
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration %q (use e.g. 30s, 2m)", n.Line, n.Value)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) Std() time.Duration { return time.Duration(d) }

// StringList accepts a YAML list or one comma-separated string, so that a
// list can come from a single ${VAR}.
type StringList []string

func (l *StringList) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.SequenceNode:
		var s []string
		if err := n.Decode(&s); err != nil {
			return err
		}
		*l = s
	case yaml.ScalarNode:
		*l = nil
		for part := range strings.SplitSeq(n.Value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				*l = append(*l, part)
			}
		}
	default:
		return fmt.Errorf("line %d: expected a list or a comma-separated string", n.Line)
	}
	return nil
}

// IsEnabled reports whether the provider is switched on in the config.
func (p *Provider) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

// Load reads a YAML file, expands ${VAR} and ${VAR:-default} from the
// environment in every value, applies defaults and validates.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}

func Parse(raw []byte) (*Config, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	expandEnv(&root)
	expanded, err := yaml.Marshal(&root)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(expanded))
	dec.KnownFields(true) // typos in keys are errors, not silently ignored
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

func expandEnv(n *yaml.Node) {
	if n.Kind == yaml.ScalarNode {
		v := envRef.ReplaceAllStringFunc(n.Value, func(ref string) string {
			m := envRef.FindStringSubmatch(ref)
			if v, ok := os.LookupEnv(m[1]); ok && v != "" {
				return v
			}
			return m[2]
		})
		if v != n.Value {
			// Let the expanded text resolve its own type, so that
			// "rpm: ${RPM:-20}" still decodes as a number, quoted or not.
			// The encoder re-quotes values that cannot stay plain.
			n.Value, n.Tag, n.Style = v, "", 0
		}
		return
	}
	for _, c := range n.Content {
		expandEnv(c)
	}
}

func (c *Config) applyDefaults() {
	if c.Server.Addr == "" {
		c.Server.Addr = ":8080"
	}
	if c.Server.MaxUploadMB == 0 {
		c.Server.MaxUploadMB = 200
	}
	r := &c.Routing
	if r.Strategy == "" {
		r.Strategy = "balanced"
	}
	if r.MaxAttempts == 0 {
		r.MaxAttempts = 3
	}
	if r.Timeout == 0 {
		r.Timeout = Duration(2 * time.Minute)
	}
	if r.Weights == (Weights{}) {
		r.Weights = Weights{Cost: 1, Latency: 1, Reliability: 2, Headroom: 0.5}
	}
	if r.Circuit.FailureThreshold == 0 {
		r.Circuit.FailureThreshold = 3
	}
	if r.Circuit.OpenFor == 0 {
		r.Circuit.OpenFor = Duration(30 * time.Second)
	}
	if r.Circuit.MaxOpenFor == 0 {
		r.Circuit.MaxOpenFor = Duration(5 * time.Minute)
	}
	if c.Storage.Path == "" {
		c.Storage.Path = "data/voxrouter.db"
	}
}

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

var strategies = []string{"priority", "cheapest", "fastest", "balanced"}

func (c *Config) validate() error {
	var errs []error
	if !slices.Contains(strategies, c.Routing.Strategy) {
		errs = append(errs, fmt.Errorf("routing.strategy %q: must be one of %v", c.Routing.Strategy, strategies))
	}
	if len(c.Providers) == 0 {
		errs = append(errs, errors.New("providers: at least one provider is required"))
	}
	seen := map[string]bool{}
	for i, p := range c.Providers {
		switch {
		case !idPattern.MatchString(p.ID):
			errs = append(errs, fmt.Errorf("providers[%d].id %q: use lower-case letters, digits, - and _", i, p.ID))
		case seen[p.ID]:
			errs = append(errs, fmt.Errorf("providers[%d].id %q: duplicate", i, p.ID))
		case p.ID == "auto" || p.ID == "whisper-1":
			errs = append(errs, fmt.Errorf("providers[%d].id %q: reserved name", i, p.ID))
		}
		seen[p.ID] = true
		if p.Type == "" {
			errs = append(errs, fmt.Errorf("providers[%d] (%s): type is required", i, p.ID))
		}
		if p.Mock.FailRate < 0 || p.Mock.FailRate > 1 {
			errs = append(errs, fmt.Errorf("providers[%d] (%s): mock.failRate must be between 0 and 1", i, p.ID))
		}
	}
	names := map[string]bool{}
	keys := map[string]bool{}
	for i, p := range c.Projects {
		if p.Name == "" {
			errs = append(errs, fmt.Errorf("projects[%d]: name is required", i))
		}
		if names[p.Name] {
			errs = append(errs, fmt.Errorf("projects[%d] %q: duplicate name", i, p.Name))
		}
		if p.APIKey == "" {
			// Usually an unset ${VAR}: without this check the gateway
			// would silently run without authentication.
			errs = append(errs, fmt.Errorf("projects[%d] %q: apiKey is empty (set it, or remove all projects to run without keys)", i, p.Name))
		} else if keys[p.APIKey] {
			errs = append(errs, fmt.Errorf("projects[%d] %q: API key used by another project", i, p.Name))
		}
		names[p.Name], keys[p.APIKey] = true, true
	}
	return errors.Join(errs...)
}

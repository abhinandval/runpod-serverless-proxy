// Package config loads the gateway's YAML configuration: the gateway itself,
// the fleet credentials, the units (one serverless endpoint each) and the
// models clients ask for.
package config

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the whole configuration file.
type Config struct {
	Gateway Gateway          `yaml:"gateway"`
	Fleet   Fleet            `yaml:"fleet"`
	Units   map[string]Unit  `yaml:"units"`
	Models  map[string]Model `yaml:"models"`
}

// Gateway configures the client-facing server.
type Gateway struct {
	Listen   string   `yaml:"listen"`
	APIKeys  []string `yaml:"api_keys"`
	Database string   `yaml:"database"`
}

// Fleet holds the provider credentials and ownership settings.
type Fleet struct {
	Provider      string `yaml:"provider"`
	ManagementKey string `yaml:"management_key"`
	InferenceKey  string `yaml:"inference_key"`
	HFToken       string `yaml:"hf_token"`
	NamePrefix    string `yaml:"name_prefix"`
}

// Unit is one serverless endpoint running one engine with one model.
type Unit struct {
	Engine string `yaml:"engine"`
	// EngineVersion is the tag of our image for the engine.
	EngineVersion string `yaml:"engine_version"`
	// EndpointID names the RunPod endpoint serving this unit. A unit with a spec
	// does not need it: `fleet apply` records the endpoint it creates.
	EndpointID string `yaml:"endpoint_id"`
	// URL overrides the address derived from EndpointID (local testing).
	URL   string    `yaml:"url"`
	Model UnitModel `yaml:"model"`
	// EngineArgs are engine settings by long name with underscores, for example
	// ctx_size for llama.cpp's --ctx-size or context for Strata's CONTEXT.
	EngineArgs map[string]any `yaml:"engine_args"`
	// Spec is the hardware to deploy on. A unit without one is not deployed by
	// the fleet commands.
	Spec     *Spec    `yaml:"spec"`
	Scaling  Scaling  `yaml:"scaling"`
	Timeouts Timeouts `yaml:"timeouts"`
}

// UnitModel says which model files a unit downloads.
type UnitModel struct {
	Source string   `yaml:"source"` // huggingface, the default
	Repo   string   `yaml:"repo"`
	Files  []string `yaml:"files"`
	// Cached has RunPod keep the whole repository on the hosts it uses.
	Cached    bool       `yaml:"cached"`
	Projector *ModelFile `yaml:"projector"`
	Draft     *Draft     `yaml:"draft"`
	Family    string     `yaml:"family"` // Strata only
	Size      string     `yaml:"size"`   // Strata only
}

// ModelFile is one file in a Hugging Face repository.
type ModelFile struct {
	Repo string `yaml:"repo"`
	File string `yaml:"file"`
}

// Draft configures speculative decoding, which is on by default. SpecType alone
// picks another type, or "none" to turn it off.
type Draft struct {
	Repo     string `yaml:"repo"`
	File     string `yaml:"file"`
	SpecType string `yaml:"spec_type"`
}

// Spec is the hardware a unit runs on.
type Spec struct {
	GPU       GPU       `yaml:"gpu"`
	DiskGB    int       `yaml:"disk_gb"`
	FlashBoot FlashBoot `yaml:"flashboot"`
}

// GPU selects serverless GPU pools, minus the excluded card types.
type GPU struct {
	Pools        []string `yaml:"pools"`
	ExcludeTypes []string `yaml:"exclude_types"`
	Count        int      `yaml:"count"`
	MinCUDA      string   `yaml:"min_cuda"`
}

// Scaling bounds a unit's workers. Nil means the default.
type Scaling struct {
	MinWorkers           *int `yaml:"min_workers"`
	MaxWorkers           *int `yaml:"max_workers"`
	ConcurrencyPerWorker *int `yaml:"concurrency_per_worker"`
}

// FlashBoot is RunPod's name for the mode, written as on, off or priority.
type FlashBoot string

// UnmarshalYAML implements yaml.Unmarshaler.
func (f *FlashBoot) UnmarshalYAML(n *yaml.Node) error {
	switch strings.ToLower(n.Value) {
	case "on", "true":
		*f = "FLASHBOOT"
	case "off", "false":
		*f = "OFF"
	case "priority":
		*f = "PRIORITY_FLASHBOOT"
	default:
		return fmt.Errorf("line %d: flashboot is %q, want on, off or priority", n.Line, n.Value)
	}
	return nil
}

// Timeouts bound how long a request may wait and run. Zero means "use the
// engine's baseline".
type Timeouts struct {
	ColdStart Duration `yaml:"cold_start"`
	Idle      Duration `yaml:"idle"`
	Request   Duration `yaml:"request"`
}

// Model is a name clients can request, served by one unit.
type Model struct {
	Unit    string   `yaml:"unit"`
	Aliases []string `yaml:"aliases"`
}

// Duration is a time.Duration written as "90s", "5m" and so on.
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %q is not a duration (use forms like 90s or 5m)", n.Line, n.Value)
	}
	*d = Duration(v)
	return nil
}

// baselines are the per-engine timeouts used when a unit sets none. They come
// from the measured cold starts in docs/spike-findings.md.
var baselines = map[string]Timeouts{
	"llama.cpp": {ColdStart: Duration(5 * time.Minute), Idle: Duration(60 * time.Second), Request: Duration(10 * time.Minute)},
	"strata":    {ColdStart: Duration(20 * time.Minute), Idle: Duration(15 * time.Minute), Request: Duration(10 * time.Minute)},
}

// Engines lists the engines a unit may use.
func Engines() []string {
	out := make([]string, 0, len(baselines))
	for k := range baselines {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var envRef = regexp.MustCompile(`\$\{env\.([A-Za-z_][A-Za-z0-9_]*)\}`)

// Load reads and validates the configuration file at path.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw, os.Getenv)
}

// Parse validates configuration text. ${env.NAME} is replaced with the value
// of that environment variable, so secrets stay out of the file.
func Parse(raw []byte, getenv func(string) string) (*Config, error) {
	text := envRef.ReplaceAllStringFunc(string(raw), func(m string) string {
		return getenv(envRef.FindStringSubmatch(m)[1])
	})
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(text))
	dec.KnownFields(true) // a misspelt key is an error, not a silently ignored setting
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &c, nil
}

func (c *Config) validate() error {
	if c.Gateway.Listen == "" {
		c.Gateway.Listen = ":8080"
	}
	keys := c.Gateway.APIKeys[:0]
	for _, k := range c.Gateway.APIKeys {
		if k = strings.TrimSpace(k); k != "" {
			keys = append(keys, k)
		}
	}
	c.Gateway.APIKeys = keys
	if c.Fleet.InferenceKey == "" { // one key with full access can do both
		c.Fleet.InferenceKey = c.Fleet.ManagementKey
	}
	for name, u := range c.Units {
		base, ok := baselines[u.Engine]
		if !ok {
			return fmt.Errorf("units.%s.engine: %q is not one of %s", name, u.Engine, strings.Join(Engines(), ", "))
		}
		if u.Timeouts.ColdStart == 0 {
			u.Timeouts.ColdStart = base.ColdStart
		}
		if u.Timeouts.Idle == 0 {
			u.Timeouts.Idle = base.Idle
		}
		if u.Timeouts.Request == 0 {
			u.Timeouts.Request = base.Request
		}
		c.Units[name] = u
	}
	seen := map[string]string{}
	for name, m := range c.Models {
		if _, ok := c.Units[m.Unit]; !ok {
			return fmt.Errorf("models.%s.unit: no unit named %q", name, m.Unit)
		}
		for _, n := range append([]string{name}, m.Aliases...) {
			if other, dup := seen[n]; dup {
				return fmt.Errorf("model name %q is used by both %s and %s", n, other, name)
			}
			seen[n] = name
		}
	}
	return nil
}

// CheckServing reports what is missing to serve clients. The fleet commands
// need none of it, so Parse does not insist.
func (c *Config) CheckServing() error {
	switch {
	case len(c.Gateway.APIKeys) == 0:
		return fmt.Errorf("gateway.api_keys is empty: set at least one key (is the environment variable it refers to set?)")
	case c.Fleet.InferenceKey == "":
		return fmt.Errorf("fleet.inference_key is empty, and so is fleet.management_key (is the environment variable it refers to set?)")
	case len(c.Units) == 0:
		return fmt.Errorf("no units defined")
	case len(c.Models) == 0:
		return fmt.Errorf("no models defined")
	}
	return nil
}

// BaseURL returns where the unit's agent is reached, or "" if the unit has no
// endpoint yet.
func (u Unit) BaseURL() string {
	if u.URL != "" {
		return strings.TrimRight(u.URL, "/")
	}
	if u.EndpointID != "" {
		return "https://" + u.EndpointID + ".api.runpod.ai"
	}
	return ""
}

package daemon

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"
)

// DaemonYAML is <daemon home>/daemon.yaml: daemon-level lifetime settings
// saved by the user so an auto-started daemon (started with no flags)
// keeps the values a hand-started one would have had. Every field is
// optional; a missing field means the built-in default. Pointer fields
// distinguish "present" from a zero value (idle_exit: 0s, lsp_max_rss_mb:
// 0 are real settings, not absence).
//
// Only lifetime settings may live here. Security boundaries and
// per-connection policy (socket, allow, read-only, validate), index
// excludes/includes/budget (per-client, via /open) and anything naming a
// child LSP command (servers.yaml) are rejected as unknown keys.
//
// Precedence: CLI flag set on the command line > daemon.yaml > built-in
// default. Duration keys are kept as *string and parsed once, in
// canonicalize, shared by flag application and effective-value
// computation, so a bad duration is a whole-file error.
type DaemonYAML struct {
	IdleRootsMB         *int64   `yaml:"idle_roots_mb"`
	IdleExit            *string  `yaml:"idle_exit"`
	RootLSPGrace        *string  `yaml:"root_lsp_grace"`
	IndexConcurrency    *int     `yaml:"index_concurrency"`
	MemoryLimitMB       *int64   `yaml:"memory_limit_mb"`
	LSPIdleStop         *string  `yaml:"lsp_idle_stop"`
	LSPMaxRSSMB         *int64   `yaml:"lsp_max_rss_mb"`
	LSPPSIThreshold     *float64 `yaml:"lsp_psi_threshold"`
	LSPMaxChildren      *int     `yaml:"lsp_max_children"`
	LSPRSSBudgetPct     *int     `yaml:"lsp_rss_budget_pct"`
	LSPMacPressureLevel *int     `yaml:"lsp_mac_pressure_level"`
}

type yamlValueKind int

const (
	kindDuration yamlValueKind = iota
	kindInt
	kindInt64
	kindFloat64
)

// daemonYAMLFields is the single table of allowed keys: yaml key, flag
// name, kind, built-in default (canonical flag form), and accessors.
// Defaults mirror the flag definitions in cmd_daemon.go / cmd_mcp.go
// (lifecycleFlags).
var daemonYAMLFields = []struct {
	key, flag string
	kind      yamlValueKind
	def       string
	present   func(*DaemonYAML) bool
	raw       func(*DaemonYAML) string
	setRaw    func(*DaemonYAML, string)
}{
	{"idle_roots_mb", "idle-roots-mb", kindInt64, strconv.FormatInt(DefaultIdleRootsMB, 10),
		func(c *DaemonYAML) bool { return c.IdleRootsMB != nil },
		func(c *DaemonYAML) string { return strconv.FormatInt(*c.IdleRootsMB, 10) },
		func(c *DaemonYAML, v string) {
			c.IdleRootsMB = new(int64)
			*c.IdleRootsMB, _ = strconv.ParseInt(v, 10, 64)
		}},
	{"idle_exit", "idle-exit", kindDuration, time.Hour.String(),
		func(c *DaemonYAML) bool { return c.IdleExit != nil },
		func(c *DaemonYAML) string { return *c.IdleExit },
		func(c *DaemonYAML, v string) { c.IdleExit = &v }},
	{"root_lsp_grace", "root-lsp-grace", kindDuration, DefaultRootLSPGrace.String(),
		func(c *DaemonYAML) bool { return c.RootLSPGrace != nil },
		func(c *DaemonYAML) string { return *c.RootLSPGrace },
		func(c *DaemonYAML, v string) { c.RootLSPGrace = &v }},
	{"index_concurrency", "index-concurrency", kindInt, "1",
		func(c *DaemonYAML) bool { return c.IndexConcurrency != nil },
		func(c *DaemonYAML) string { return strconv.Itoa(*c.IndexConcurrency) },
		func(c *DaemonYAML, v string) { c.IndexConcurrency = new(int); *c.IndexConcurrency, _ = strconv.Atoi(v) }},
	{"memory_limit_mb", "memory-limit-mb", kindInt64, "0",
		func(c *DaemonYAML) bool { return c.MemoryLimitMB != nil },
		func(c *DaemonYAML) string { return strconv.FormatInt(*c.MemoryLimitMB, 10) },
		func(c *DaemonYAML, v string) {
			c.MemoryLimitMB = new(int64)
			*c.MemoryLimitMB, _ = strconv.ParseInt(v, 10, 64)
		}},
	{"lsp_idle_stop", "lsp-idle-stop", kindDuration, (10 * time.Minute).String(),
		func(c *DaemonYAML) bool { return c.LSPIdleStop != nil },
		func(c *DaemonYAML) string { return *c.LSPIdleStop },
		func(c *DaemonYAML, v string) { c.LSPIdleStop = &v }},
	{"lsp_max_rss_mb", "lsp-max-rss-mb", kindInt64, "-1",
		func(c *DaemonYAML) bool { return c.LSPMaxRSSMB != nil },
		func(c *DaemonYAML) string { return strconv.FormatInt(*c.LSPMaxRSSMB, 10) },
		func(c *DaemonYAML, v string) {
			c.LSPMaxRSSMB = new(int64)
			*c.LSPMaxRSSMB, _ = strconv.ParseInt(v, 10, 64)
		}},
	{"lsp_psi_threshold", "lsp-psi-threshold", kindFloat64, "20",
		func(c *DaemonYAML) bool { return c.LSPPSIThreshold != nil },
		func(c *DaemonYAML) string { return strconv.FormatFloat(*c.LSPPSIThreshold, 'g', -1, 64) },
		func(c *DaemonYAML, v string) {
			c.LSPPSIThreshold = new(float64)
			*c.LSPPSIThreshold, _ = strconv.ParseFloat(v, 64)
		}},
	{"lsp_max_children", "lsp-max-children", kindInt, "4",
		func(c *DaemonYAML) bool { return c.LSPMaxChildren != nil },
		func(c *DaemonYAML) string { return strconv.Itoa(*c.LSPMaxChildren) },
		func(c *DaemonYAML, v string) { c.LSPMaxChildren = new(int); *c.LSPMaxChildren, _ = strconv.Atoi(v) }},
	{"lsp_rss_budget_pct", "lsp-rss-budget-pct", kindInt, "25",
		func(c *DaemonYAML) bool { return c.LSPRSSBudgetPct != nil },
		func(c *DaemonYAML) string { return strconv.Itoa(*c.LSPRSSBudgetPct) },
		func(c *DaemonYAML, v string) { c.LSPRSSBudgetPct = new(int); *c.LSPRSSBudgetPct, _ = strconv.Atoi(v) }},
	{"lsp_mac_pressure_level", "lsp-mac-pressure-level", kindInt, "2",
		func(c *DaemonYAML) bool { return c.LSPMacPressureLevel != nil },
		func(c *DaemonYAML) string { return strconv.Itoa(*c.LSPMacPressureLevel) },
		func(c *DaemonYAML, v string) {
			c.LSPMacPressureLevel = new(int)
			*c.LSPMacPressureLevel, _ = strconv.Atoi(v)
		}},
}

var knownDaemonYAMLKeys = func() map[string]bool {
	m := map[string]bool{}
	for _, f := range daemonYAMLFields {
		m[f.key] = true
	}
	return m
}()

// LoadDaemonYAML reads the daemon.yaml at path. A missing file is an
// empty config, no error. Unknown keys (including socket, allow,
// read-only, validate and any child-command key) are rejected
// individually by name — in file order — and the known fields still
// apply; the caller logs each rejected key. A file that does not parse,
// or whose known field has the wrong type or an unparseable duration,
// is malformed as a whole: an error, no fields applied (nil config).
func LoadDaemonYAML(path string) (*DaemonYAML, []string, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &DaemonYAML{}, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return &DaemonYAML{}, nil, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Tag == "!!null" {
		return &DaemonYAML{}, nil, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("%s: want a mapping of daemon settings", path)
	}
	var rejected []string
	filtered := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode, valNode := root.Content[i], root.Content[i+1]
		if keyNode.Tag != "!!str" {
			return nil, nil, fmt.Errorf("%s: non-string key %q", path, keyNode.Value)
		}
		if !knownDaemonYAMLKeys[keyNode.Value] {
			rejected = append(rejected, keyNode.Value)
			continue
		}
		filtered.Content = append(filtered.Content, keyNode, valNode)
	}
	var cfg DaemonYAML
	if err := filtered.Decode(&cfg); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.canonicalize(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, rejected, nil
}

// canonicalize parses every present duration once and rewrites it in
// canonical form ("1h" -> "1h0m0s"), so flag application and
// effective-value computation see the same value. Numeric fields are
// already typed by decoding. A bad duration is an error.
func (c *DaemonYAML) canonicalize() error {
	if c == nil {
		return nil
	}
	for _, f := range daemonYAMLFields {
		if f.kind != kindDuration || !f.present(c) {
			continue
		}
		d, err := time.ParseDuration(f.raw(c))
		if err != nil {
			return fmt.Errorf("%s: %w", f.key, err)
		}
		f.setRaw(c, d.String())
	}
	return nil
}

// ApplyToFlags pre-parses everything (canonicalize), then sets each
// present field's flag value via flag.Value.Set only when the flag was
// not set on the command line. It must not mark the flag changed, or
// replayFlags would bake file values into daemon.json Args and doctor
// would misattribute them as flags. A pre-parse error applies nothing.
func (c *DaemonYAML) ApplyToFlags(fs *pflag.FlagSet) error {
	if c == nil || fs == nil {
		return nil
	}
	if err := c.canonicalize(); err != nil {
		return err
	}
	for _, f := range daemonYAMLFields {
		if !f.present(c) {
			continue
		}
		fl := fs.Lookup(f.flag)
		if fl == nil || fl.Changed {
			continue
		}
		if err := fl.Value.Set(f.raw(c)); err != nil {
			return fmt.Errorf("%s (%s): %w", f.key, f.flag, err)
		}
	}
	return nil
}

// EffectiveSetting is one daemon.yaml field's effective value: the yaml
// key, the flag it feeds, the canonical effective value, and where it
// came from ("flag", "daemon.yaml" or "default").
type EffectiveSetting struct {
	Key    string `json:"key"`
	Flag   string `json:"flag"`
	Value  string `json:"value"`
	Source string `json:"source"`
}

// EffectiveDaemonSettings returns one row per daemon.yaml field, in
// daemonYAMLFields order. flagArgs is the running daemon's recorded
// Args from daemon.json (always --name=value form from replayFlags); a
// flag present there wins, then the file, then the built-in default.
// Doctor and status are pure renderers of this. A nil cfg means no
// file. Canonicalizing a bad cfg or flag value is an error.
func EffectiveDaemonSettings(flagArgs []string, cfg *DaemonYAML) ([]EffectiveSetting, error) {
	if cfg != nil {
		if err := cfg.canonicalize(); err != nil {
			return nil, err
		}
	}
	byFlag := map[string]string{}
	for _, a := range flagArgs {
		if !strings.HasPrefix(a, "--") {
			continue
		}
		if name, val, ok := strings.Cut(a[2:], "="); ok && name != "" {
			byFlag[name] = val
		}
	}
	rows := make([]EffectiveSetting, 0, len(daemonYAMLFields))
	for _, f := range daemonYAMLFields {
		row := EffectiveSetting{Key: f.key, Flag: f.flag, Value: f.def, Source: "default"}
		if cfg != nil && f.present(cfg) {
			row.Value, row.Source = f.raw(cfg), "daemon.yaml"
		}
		if v, ok := byFlag[f.flag]; ok {
			canon, err := canonicalFlagValue(f.kind, v)
			if err != nil {
				return nil, fmt.Errorf("--%s: %w", f.flag, err)
			}
			row.Value, row.Source = canon, "flag"
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func canonicalFlagValue(kind yamlValueKind, v string) (string, error) {
	switch kind {
	case kindDuration:
		d, err := time.ParseDuration(v)
		if err != nil {
			return "", err
		}
		return d.String(), nil
	case kindInt:
		n, err := strconv.Atoi(v)
		if err != nil {
			return "", err
		}
		return strconv.Itoa(n), nil
	case kindInt64:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return "", err
		}
		return strconv.FormatInt(n, 10), nil
	case kindFloat64:
		n, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return "", err
		}
		return strconv.FormatFloat(n, 'g', -1, 64), nil
	}
	return v, nil
}

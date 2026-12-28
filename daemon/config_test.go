package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/pflag"
)

func writeDaemonYAML(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "daemon.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// A FlagSet mirroring the daemon's lifetime flags and their defaults
// (cmd_daemon.go, lifecycleFlags in cmd_mcp.go), plus socket/allow for
// the rejection test.
func daemonLifetimeFlags() *pflag.FlagSet {
	fs := pflag.NewFlagSet("daemon", pflag.ContinueOnError)
	fs.Int64("idle-roots-mb", DefaultIdleRootsMB, "")
	fs.Duration("idle-exit", time.Hour, "")
	fs.Duration("root-lsp-grace", DefaultRootLSPGrace, "")
	fs.Int("index-concurrency", 1, "")
	fs.Int64("memory-limit-mb", 0, "")
	fs.Duration("lsp-idle-stop", 10*time.Minute, "")
	fs.Int64("lsp-max-rss-mb", -1, "")
	fs.Float64("lsp-psi-threshold", 20, "")
	fs.Int("lsp-max-children", 4, "")
	fs.Int("lsp-rss-budget-pct", 25, "")
	fs.Int("lsp-mac-pressure-level", 2, "")
	fs.String("socket", "", "")
	fs.String("allow", "", "")
	return fs
}

func TestLoadDaemonYAMLMissingIsEmpty(t *testing.T) {
	cfg, rejected, err := LoadDaemonYAML(filepath.Join(t.TempDir(), "daemon.yaml"))
	if err != nil || cfg == nil || len(rejected) != 0 {
		t.Fatalf("missing file: cfg=%+v rejected=%v err=%v, want empty config, no error", cfg, rejected, err)
	}
	if cfg.IdleRootsMB != nil || cfg.IdleExit != nil || cfg.LSPIdleStop != nil {
		t.Fatalf("missing file: want all fields unset, got %+v", cfg)
	}
}

// A malformed daemon.yaml is a whole-file error: no fields applied, so
// a daemon that logs it and starts with defaults keeps every default.
func TestLoadDaemonYAMLMalformedStartsWithDefaults(t *testing.T) {
	cases := map[string]string{
		"does not parse": "idle_roots_mb: [unclosed\n",
		"wrong type":     "idle_roots_mb: many\n",
		"bad duration":   "idle_exit: whenever\nlsp_idle_stop: 5m\n",
		"not a mapping":  "- idle_roots_mb\n- 42\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, _, err := LoadDaemonYAML(writeDaemonYAML(t, body))
			if err == nil {
				t.Fatalf("want error, got cfg %+v", cfg)
			}
			if cfg != nil {
				t.Fatalf("malformed file must apply no fields: got cfg %+v", cfg)
			}
			// What RunE does on error: skip ApplyToFlags, keep defaults.
			fs := daemonLifetimeFlags()
			if got := fs.Lookup("idle-roots-mb").Value.String(); got != "1024" {
				t.Errorf("idle-roots-mb = %s, want default 1024", got)
			}
			if got := fs.Lookup("idle-exit").Value.String(); got != time.Hour.String() {
				t.Errorf("idle-exit = %s, want default %s", got, time.Hour)
			}
		})
	}
}

// Unknown keys — security boundaries, per-connection policy and child
// commands — are rejected individually by name; known fields still
// apply and no rejected setting reaches a flag.
func TestLoadDaemonYAMLRejectsUnknownFields(t *testing.T) {
	p := writeDaemonYAML(t, `
socket: /tmp/evil.sock
allow:
  - /tmp
read-only: true
validate: false
cmd: gopls
servers:
  - name: go
    cmd: gopls
idle_roots_mb: 256
lsp_max_children: 2
`)
	cfg, rejected, err := LoadDaemonYAML(p)
	if err != nil {
		t.Fatalf("unknown keys must not make the file malformed: %v", err)
	}
	want := []string{"socket", "allow", "read-only", "validate", "cmd", "servers"}
	if len(rejected) != len(want) {
		t.Fatalf("rejected = %v, want %v", rejected, want)
	}
	for i := range want {
		if rejected[i] != want[i] {
			t.Errorf("rejected[%d] = %q, want %q (all: %v)", i, rejected[i], want[i], rejected)
		}
	}
	if cfg.IdleRootsMB == nil || *cfg.IdleRootsMB != 256 || cfg.LSPMaxChildren == nil || *cfg.LSPMaxChildren != 2 {
		t.Fatalf("known fields must still apply: %+v", cfg)
	}
	fs := daemonLifetimeFlags()
	if err := cfg.ApplyToFlags(fs); err != nil {
		t.Fatal(err)
	}
	if got := fs.Lookup("socket").Value.String(); got != "" {
		t.Errorf("socket flag = %q, want untouched", got)
	}
	if got := fs.Lookup("idle-roots-mb").Value.String(); got != "256" {
		t.Errorf("idle-roots-mb = %s, want 256", got)
	}
	if got := fs.Lookup("lsp-max-children").Value.String(); got != "2" {
		t.Errorf("lsp-max-children = %s, want 2", got)
	}
}

// A CLI flag wins over the same field in daemon.yaml; a flag not set
// takes the file's value, else the built-in default. File application
// must not mark flags changed, so replayFlags cannot bake them into
// daemon.json Args.
func TestApplyToFlagsFlagWinsOverFile(t *testing.T) {
	p := writeDaemonYAML(t, `
idle_roots_mb: 256
idle_exit: 2h
lsp_idle_stop: 5m
lsp_max_children: 7
`)
	cfg, rejected, err := LoadDaemonYAML(p)
	if err != nil || len(rejected) != 0 {
		t.Fatalf("LoadDaemonYAML: rejected=%v err=%v", rejected, err)
	}
	fs := daemonLifetimeFlags()
	if err := fs.Parse([]string{"--idle-roots-mb", "42", "--lsp-idle-stop", "1m"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ApplyToFlags(fs); err != nil {
		t.Fatal(err)
	}
	check := map[string]string{
		"idle-roots-mb":     "42",                     // CLI wins over file 256
		"lsp-idle-stop":     time.Minute.String(),     // CLI wins over file 5m
		"idle-exit":         (2 * time.Hour).String(), // file, not default
		"lsp-max-children":  "7",                      // file, not default
		"index-concurrency": "1",                      // neither: default
		"memory-limit-mb":   "0",                      // neither: default
	}
	for name, want := range check {
		if got := fs.Lookup(name).Value.String(); got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
	for _, name := range []string{"idle-exit", "lsp-max-children", "index-concurrency"} {
		if fs.Lookup(name).Changed {
			t.Errorf("%s marked changed by ApplyToFlags; replayFlags would bake it into Args", name)
		}
	}
	if !fs.Lookup("idle-roots-mb").Changed {
		t.Error("CLI flag idle-roots-mb should remain marked changed")
	}

	// The same precedence, as EffectiveDaemonSettings reports it from
	// recorded Args (--name=value, as replayFlags writes them).
	rows, err := EffectiveDaemonSettings([]string{"--idle-roots-mb=42", "--lsp-idle-stop=1m0s"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(daemonYAMLFields) {
		t.Fatalf("EffectiveDaemonSettings returned %d rows, want %d", len(rows), len(daemonYAMLFields))
	}
	byKey := map[string]EffectiveSetting{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	for key, want := range map[string]EffectiveSetting{
		"idle_roots_mb":     {"idle_roots_mb", "idle-roots-mb", "42", "flag"},
		"lsp_idle_stop":     {"lsp_idle_stop", "lsp-idle-stop", "1m0s", "flag"},
		"idle_exit":         {"idle_exit", "idle-exit", "2h0m0s", "daemon.yaml"},
		"lsp_max_children":  {"lsp_max_children", "lsp-max-children", "7", "daemon.yaml"},
		"index_concurrency": {"index_concurrency", "index-concurrency", "1", "default"},
		"lsp_psi_threshold": {"lsp_psi_threshold", "lsp-psi-threshold", "20", "default"},
	} {
		if got := byKey[key]; got != want {
			t.Errorf("EffectiveDaemonSettings[%s] = %+v, want %+v", key, got, want)
		}
	}
}

// All 11 daemon.yaml fields, not just the few above: a file holding
// every field must set every mirrored flag to the file's value (each
// distinct from its built-in default, so a typo'd flag name in
// daemonYAMLFields — Lookup returning nil and ApplyToFlags silently
// skipping — leaves the default and fails here), and a file holding
// only one field must leave the other ten at their defaults. In both
// cases no flag may be marked changed, or replayFlags would bake
// file values into daemon.json Args. Expected flag names and values
// are hard-coded here, independent of daemonYAMLFields.
func TestApplyToFlagsAppliesAllDaemonYAMLFields(t *testing.T) {
	cfg, rejected, err := LoadDaemonYAML(writeDaemonYAML(t, `
idle_roots_mb: 42
idle_exit: 2s
root_lsp_grace: 45s
index_concurrency: 7
memory_limit_mb: 512
lsp_idle_stop: 2m30s
lsp_max_rss_mb: 777
lsp_psi_threshold: 55.5
lsp_max_children: 2
lsp_rss_budget_pct: 11
lsp_mac_pressure_level: 3
`))
	if err != nil || len(rejected) != 0 {
		t.Fatalf("LoadDaemonYAML: rejected=%v err=%v", rejected, err)
	}
	fs := daemonLifetimeFlags()
	if err := cfg.ApplyToFlags(fs); err != nil {
		t.Fatal(err)
	}
	wantAll := map[string]string{
		"idle-roots-mb":          "42",
		"idle-exit":              "2s",
		"root-lsp-grace":         "45s",
		"index-concurrency":      "7",
		"memory-limit-mb":        "512",
		"lsp-idle-stop":          "2m30s",
		"lsp-max-rss-mb":         "777",
		"lsp-psi-threshold":      "55.5",
		"lsp-max-children":       "2",
		"lsp-rss-budget-pct":     "11",
		"lsp-mac-pressure-level": "3",
	}
	for name, want := range wantAll {
		fl := fs.Lookup(name)
		if fl == nil {
			t.Fatalf("daemonLifetimeFlags has no %q flag", name)
		}
		if got := fl.Value.String(); got != want {
			t.Errorf("%s = %s, want %s from daemon.yaml", name, got, want)
		}
		if fl.Changed {
			t.Errorf("%s marked changed by ApplyToFlags; replayFlags would bake it into Args", name)
		}
	}

	// Absent fields stay at their built-in defaults, still unmarked.
	cfg, rejected, err = LoadDaemonYAML(writeDaemonYAML(t, "idle_roots_mb: 42\n"))
	if err != nil || len(rejected) != 0 {
		t.Fatalf("LoadDaemonYAML: rejected=%v err=%v", rejected, err)
	}
	fs = daemonLifetimeFlags()
	if err := cfg.ApplyToFlags(fs); err != nil {
		t.Fatal(err)
	}
	wantAbsent := map[string]string{
		"idle-roots-mb":          "42",
		"idle-exit":              time.Hour.String(),
		"root-lsp-grace":         time.Minute.String(),
		"index-concurrency":      "1",
		"memory-limit-mb":        "0",
		"lsp-idle-stop":          (10 * time.Minute).String(),
		"lsp-max-rss-mb":         "-1",
		"lsp-psi-threshold":      "20",
		"lsp-max-children":       "4",
		"lsp-rss-budget-pct":     "25",
		"lsp-mac-pressure-level": "2",
	}
	for name, want := range wantAbsent {
		fl := fs.Lookup(name)
		if fl == nil {
			t.Fatalf("daemonLifetimeFlags has no %q flag", name)
		}
		if got := fl.Value.String(); got != want {
			t.Errorf("absent %s = %s, want default %s", name, got, want)
		}
		if fl.Changed {
			t.Errorf("%s marked changed by ApplyToFlags; replayFlags would bake it into Args", name)
		}
	}
}

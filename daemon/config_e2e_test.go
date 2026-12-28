package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestDaemonYAMLAutoStartAppliesSavedSettings is the composition proof for
// <daemon home>/daemon.yaml: a real binary, a temp daemon home, and a
// real `mcp --daemon` proxy auto-starting the daemon through
// EnsureRunning(nil) — no flags. Live observation proves the RunE
// wiring for two fields: idle_roots_mb via /health and idle_exit via
// the idle exit. The other present fields, and the defaults for the
// two absent ones, are proved jointly by that wiring plus
// TestApplyToFlagsAppliesAllDaemonYAMLFields, which checks all 11
// file-to-flag mappings; the EffectiveDaemonSettings block below is a
// rendering check, not a live-daemon observation. No file value may
// be recorded in daemon.json Args (the file is re-read on every
// start, not replayed).
func TestDaemonYAMLAutoStartAppliesSavedSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := buildOne(t, t.TempDir())
	env, home := e2eEnv(t)
	ws, err := resolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "f.go"), []byte("package main\n\nfunc F0() int { return 0 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A subset: index_concurrency and lsp_mac_pressure_level are
	// deliberately absent, so their built-in defaults must show.
	const yamlBody = `
idle_roots_mb: 42
idle_exit: 2s
root_lsp_grace: 45s
memory_limit_mb: 512
lsp_idle_stop: 2m30s
lsp_max_rss_mb: 777
lsp_psi_threshold: 55.5
lsp_max_children: 2
lsp_rss_budget_pct: 11
`
	if err := os.WriteFile(filepath.Join(home, "daemon.yaml"), []byte(yamlBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadState(); ok {
		t.Fatal("daemon.json present before any proxy ran")
	}

	proxy := exec.Command(bin, "mcp", "--daemon", "--root", ws)
	proxy.Env, proxy.Dir = env, home
	stdin, err := proxy.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := proxy.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	proxyLog, err := os.Create(filepath.Join(home, "test-proxy.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLog.Close()
	proxy.Stderr = proxyLog
	if err := proxy.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = proxy.Process.Kill()
		_ = proxy.Wait()
		if st, ok := ReadState(); ok && PidAlive(st.PID) {
			_ = exec.Command("kill", "-TERM", strconv.Itoa(st.PID)).Run()
			WaitPidGone(st.PID, 10*time.Second)
		}
		if t.Failed() {
			if b, _ := os.ReadFile(filepath.Join(home, "test-proxy.log")); len(b) > 0 {
				t.Logf("proxy log:\n%s", b)
			}
			if b, _ := os.ReadFile(LogPath()); len(b) > 0 {
				t.Logf("%s:\n%s", LogPath(), b)
			}
		}
	}()

	h := newHarness(t, stdin, stdout)
	h.reply(h.request("initialize", map[string]any{}), 10*time.Second)
	m := h.reply(h.request("tools/call", map[string]any{"name": "node_query", "arguments": map[string]any{"selector": "#F0"}}), 2*time.Minute)
	if text, isErr := callText(t, m); isErr || !strings.Contains(text, "F0") {
		t.Fatalf("node_query against the auto-started daemon: isErr=%v %q", isErr, text)
	}

	st := waitState(t, 20*time.Second, "the auto-started daemon", func(s State) bool { return PidAlive(s.PID) })

	// File values must not be baked into daemon.json Args: the daemon
	// was started with no flags, and ApplyToFlags sets flag values
	// without marking them changed.
	for _, a := range st.Args {
		for _, flag := range []string{"idle-roots-mb", "idle-exit", "root-lsp-grace", "index-concurrency",
			"memory-limit-mb", "lsp-idle-stop", "lsp-max-rss-mb", "lsp-psi-threshold",
			"lsp-max-children", "lsp-rss-budget-pct", "lsp-mac-pressure-level"} {
			if strings.HasPrefix(a, "--"+flag+"=") {
				t.Fatalf("daemon.json Args baked a daemon.yaml value: %q (args %v)", a, st.Args)
			}
		}
	}

	// Live proof for idle_roots_mb: /health reports the cap in bytes,
	// 42 MiB from the file, not the 1024 MiB default.
	c := NewClient(st.Socket)
	deadline := time.Now().Add(20 * time.Second)
	for {
		hlt, herr := c.Health(2 * time.Second)
		if herr == nil && hlt.PID == st.PID && hlt.IdleRootsCap == 42<<20 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("health IdleRootsCap never became 42 MiB: last %+v err=%v", hlt, herr)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Rendering check only, not a live-daemon observation: this
	// recomputes effective settings from the file just written plus
	// st.Args, which contains no file values (checked above). It
	// proves LoadDaemonYAML/EffectiveDaemonSettings render the file
	// and fall back to defaults for the two absent fields; it does
	// not prove the daemon applied the other present fields — that
	// is the live /health and idle-exit proof above (wiring) plus
	// TestApplyToFlagsAppliesAllDaemonYAMLFields (all 11 mappings).
	cfg, rejected, err := LoadDaemonYAML(DaemonConfigPath())
	if err != nil || len(rejected) != 0 {
		t.Fatalf("LoadDaemonYAML(%s): rejected=%v err=%v", DaemonConfigPath(), rejected, err)
	}
	rows, err := EffectiveDaemonSettings(st.Args, cfg)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]EffectiveSetting{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	for _, want := range []EffectiveSetting{
		{"idle_roots_mb", "idle-roots-mb", "42", "daemon.yaml"},
		{"idle_exit", "idle-exit", "2s", "daemon.yaml"},
		{"root_lsp_grace", "root-lsp-grace", "45s", "daemon.yaml"},
		{"memory_limit_mb", "memory-limit-mb", "512", "daemon.yaml"},
		{"lsp_idle_stop", "lsp-idle-stop", "2m30s", "daemon.yaml"},
		{"lsp_max_rss_mb", "lsp-max-rss-mb", "777", "daemon.yaml"},
		{"lsp_psi_threshold", "lsp-psi-threshold", "55.5", "daemon.yaml"},
		{"lsp_max_children", "lsp-max-children", "2", "daemon.yaml"},
		{"lsp_rss_budget_pct", "lsp-rss-budget-pct", "11", "daemon.yaml"},
		{"index_concurrency", "index-concurrency", "1", "default"},
		{"lsp_mac_pressure_level", "lsp-mac-pressure-level", "2", "default"},
	} {
		if got := byKey[want.Key]; got != want {
			t.Errorf("effective %s = %+v, want %+v", want.Key, got, want)
		}
	}

	// Behavioural proof for idle_exit: with the proxy gone, the daemon
	// exits after the file's 2s, not the 1h default.
	h.request("shutdown", nil)
	_ = stdin.Close()
	deadline = time.Now().Add(20 * time.Second)
	for PidAlive(st.PID) {
		if time.Now().After(deadline) {
			t.Fatalf("daemon pid %d still alive 20s after its proxy left; idle_exit 2s from daemon.yaml was not applied", st.PID)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// bogusConfig is a repository's poly-lsp-mcp.yaml that, if loaded, would
// replace the registry and give .go a made-up child LSP command. The daemon
// logs which config it loaded; that line is what the test checks.
const bogusConfig = `languages:
  - name: bogus
    extensions: [".go"]
    lsp:
      cmd: poly-lsp-bogus-child
`

// A shared daemon does not load the poly-lsp-mcp.yaml of the directory it
// was started from: not when `mcp --daemon` auto-starts it from a repo, and
// not when a person runs `daemon` there by hand.
func TestDaemonIgnoresTheStartDirectoryConfig(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := buildBinary(t)
	ws, err := resolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "f.go"), []byte("package main\n\nfunc Seven() int { return 7 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, how := range []string{"auto-start", "by-hand"} {
		t.Run(how, func(t *testing.T) {
			env, home := e2eEnv(t)
			t.Cleanup(func() { stopIn(home) })
			repo := t.TempDir()
			if err := os.WriteFile(filepath.Join(repo, "poly-lsp-mcp.yaml"), []byte(bogusConfig), 0o644); err != nil {
				t.Fatal(err)
			}
			// The daemon's log: daemon.log when auto-started, its stderr
			// when run by hand.
			dlogPath := filepath.Join(home, "daemon.log")
			if how == "by-hand" {
				dlogPath = filepath.Join(t.TempDir(), "daemon-stderr.log")
				dlogf, err := os.Create(dlogPath)
				if err != nil {
					t.Fatal(err)
				}
				defer dlogf.Close()
				d := exec.Command(bin, "daemon")
				d.Env, d.Dir, d.Stderr = env, repo, dlogf
				if err := d.Start(); err != nil {
					t.Fatal(err)
				}
				go func() { _ = d.Wait() }()
				waitStateIn(t, home, 20*time.Second)
			}
			logPath := filepath.Join(t.TempDir(), "test-mcp.log")
			logf, err := os.Create(logPath)
			if err != nil {
				t.Fatal(err)
			}
			defer logf.Close()
			srv := exec.Command(bin, "mcp", "--daemon", "--root", ws)
			srv.Env, srv.Dir, srv.Stderr = env, repo, logf
			stdin, _ := srv.StdinPipe()
			stdout, _ := srv.StdoutPipe()
			if err := srv.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = stdin.Close()
				_ = srv.Process.Kill()
				_ = srv.Wait()
			}()
			h := newHarness(t, stdin, stdout)
			h.reply(h.request("initialize", map[string]any{}), 20*time.Second)
			m := h.reply(h.request("tools/call", map[string]any{"name": "node_query", "arguments": map[string]any{"selector": "#Seven"}}), 2*time.Minute)
			text, isErr := callText(t, m)
			dlog, _ := os.ReadFile(dlogPath)
			if isErr || !strings.Contains(text, "Seven") {
				b, _ := os.ReadFile(logPath)
				t.Fatalf("node_query: isErr=%v %q\nmcp:\n%s\ndaemon:\n%s", isErr, text, b, dlog)
			}
			if strings.Contains(string(dlog), "config: loaded") || !strings.Contains(string(dlog), "no config file") {
				t.Errorf("the daemon loaded a config file:\n%s", dlog)
			}
			// Linux shows a process's working directory: the auto-started
			// daemon's is the daemon home.
			st := waitStateIn(t, home, 10*time.Second)
			if cwd, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(st.PID), "cwd")); err == nil && how == "auto-start" {
				want, _ := filepath.EvalSymlinks(home)
				if cwd != want && cwd != home {
					t.Errorf("auto-started daemon runs in %s, want the daemon home %s", cwd, home)
				}
			}
		})
	}
}

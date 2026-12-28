package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/iodesystems/poly-lsp-mcp/config"
	"github.com/iodesystems/poly-lsp-mcp/daemon"
	"github.com/iodesystems/poly-lsp-mcp/internal/git"
	"github.com/iodesystems/poly-lsp-mcp/mcp"
)

// daemonCmd runs (or controls) the shared per-user daemon: one process
// hosting many workspace roots over a unix socket, gated by peer
// credentials and declared root prefixes. --stop / --restart control an
// already-running daemon and exit.
func daemonCmd(l *loader) *cobra.Command {
	var (
		socket     string
		readOnly   bool
		validate   bool
		noValidate bool
		stop       bool
		restart    bool
		buildID    bool
		allow      multiFlag
	)
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run, stop or restart the shared per-user daemon",
		Example: `  poly-lsp-mcp daemon
  poly-lsp-mcp daemon --stop
  poly-lsp-mcp daemon --restart`,
		Long: `Run the shared per-user daemon: one process hosting many workspace roots
over a unix socket. 'poly-lsp-mcp mcp' (daemon mode is its default) starts it
on demand and proxies to it. --stop and --restart control a running daemon and
exit.

The daemon reads no poly-lsp-mcp.yaml from the directory it runs in (an
auto-started one runs in the daemon home): its languages are the built-in ones
and <daemon home>/servers.yaml (lsp add). --config takes an absolute path only.`,
		Args: cobra.NoArgs,
	}
	f := cmd.Flags()
	f.StringVar(&socket, "socket", "", "unix socket path (default $XDG_RUNTIME_DIR/poly-lsp/daemon.sock)")
	f.BoolVar(&readOnly, "read-only", false, "host every root read-only (mutating tools hidden)")
	// Same default as the stdio server (see mcpCmd): on, degrading to
	// apply-and-flag where diagnostics are unavailable.
	f.BoolVar(&validate, "validate", true, "revert-on-new-diagnostics for every hosted root's edits")
	f.BoolVar(&noValidate, "no-validate", false, "turn OFF revert-on-new-diagnostics for hosted roots")
	f.BoolVar(&stop, "stop", false, "stop the running daemon and exit")
	f.BoolVar(&restart, "restart", false, "restart the running daemon (replaying its flags) and exit")
	f.Var(&allow, "allow", "directory prefix a client may address roots under (repeatable; default $HOME); a root a client opens outside them is added")
	// Asked of a candidate binary before an upgrade runs it (ProbeBuild):
	// it says which build it is, and that it runs at all.
	f.BoolVar(&buildID, "build-id", false, "print this binary's build identity and exit")
	_ = f.MarkHidden("build-id")
	lifecycle := lifecycleFlags(f)
	proactiveOpen := proactiveOpenFlag(f)
	rootsFlag := lspRootsFlags(f)
	daemonHome := daemonHomeFlag(f)
	// For every hosted root; a client's /open adds its own excludes and
	// includes and may set the rest (mcp --daemon passes those it is given).
	idx := indexFlags(f)
	// A root's lifetime follows its clients; see daemon/registry.go.
	lspGrace := f.Duration("root-lsp-grace", daemon.DefaultRootLSPGrace, "stop a root's child LSPs this long after its last client disconnected (its index stays; the children start again on demand)")
	idleRootsMB := f.Int64("idle-roots-mb", daemon.DefaultIdleRootsMB, "keep the indexes of roots with no client up to this many MiB (estimated), least recently used evicted first; a root with a client is never evicted. 0 = keep none, -1 = no limit")
	idleExit := f.Duration("idle-exit", time.Hour, "exit after this long with no client; with no client and no root kept, exit within seconds. The next `mcp` client starts it again. 0 = never")
	warmRecent := f.Duration("warm-recent", 30*time.Minute, "an upgrade's new daemon warms the roots requested within this long before it takes over; older roots come up on their next request")
	indexConc := f.Int("index-concurrency", 1, "index builds running at once across roots; others wait. Min 1")
	memLimitMB := f.Int64("memory-limit-mb", 0, "the daemon's Go memory limit (GOMEMLIMIT) in MiB; $GOMEMLIMIT, when set, wins. 0 = auto: min(2 GiB, 10% of RAM)")
	// Set by a daemon starting its replacement (blue/green; daemon/takeover.go).
	takeoverFrom := f.Int("takeover-from", 0, "pid of the daemon this one replaces")
	var warm, allowed multiFlag
	f.Var(&warm, "warm", "root to bring up before taking over (repeatable)")
	f.Var(&allowed, "allowed", "root the replaced daemon added to its allow list (repeatable)")
	_ = f.MarkHidden("takeover-from")
	_ = f.MarkHidden("warm")
	_ = f.MarkHidden("allowed")

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if buildID {
			fmt.Println(daemon.BuildID())
			return nil
		}
		if _, err := daemonHome(); err != nil {
			return err
		}
		if stop {
			return daemon.Stop()
		}
		// Saved lifetime settings, read after daemonHome() so
		// DaemonConfigPath() is the right home. ApplyToFlags sets
		// only flags not given on the command line, without marking
		// them changed, so replayFlags does not bake file values
		// into daemon.json Args. A malformed file is logged and the
		// daemon starts with defaults, as with servers.yaml;
		// rejected keys are logged by name, known fields still apply.
		// --restart and blue/green takeovers re-exec through RunE,
		// so they re-read the file on every start.
		if dcfg, rejected, err := daemon.LoadDaemonYAML(daemon.DaemonConfigPath()); err != nil {
			log.Printf("daemon: %s: %v; starting with defaults", daemon.DaemonConfigPath(), err)
		} else {
			for _, k := range rejected {
				log.Printf("daemon: %s: rejecting %q: daemon.yaml holds only daemon-level lifetime settings", daemon.DaemonConfigPath(), k)
			}
			if err := dcfg.ApplyToFlags(cmd.Flags()); err != nil {
				log.Printf("daemon: %s: %v; starting with defaults", daemon.DaemonConfigPath(), err)
			}
		}
		cfgPath, err := daemonConfigPath(cmd)
		if err != nil {
			return err
		}
		roots, err := rootsFlag()
		if err != nil {
			return err
		}
		if noValidate {
			validate = false
		}
		// What this daemon was started with, recorded in daemon.json: a bare
		// --restart replays it, and a takeover starts the new build with it.
		// A takeover daemon's --socket is its side socket, not a choice to
		// replay; it records the main one when it takes over. The daemon
		// home travels as $POLY_LSP_HOME (SetHome), not as a flag: a
		// `--restart --daemon-home X` must still replay the recorded flags.
		skip := []string{"stop", "restart", "help", "build-id", "takeover-from", "warm", "allowed", "daemon-home"}
		if *takeoverFrom != 0 {
			skip = append(skip, "socket")
		}
		args := replayFlags(cmd.Flags(), skip...)
		if restart {
			if len(args) == 0 {
				if st, ok := daemon.ReadState(); ok {
					args = st.Args
				}
			}
			return daemon.Restart(args)
		}
		for _, d := range idx.excludes {
			if git.CleanExclude(d) == "" {
				return fmt.Errorf("--exclude %q: want a directory inside the root, relative to it", d)
			}
		}
		if idx.symlinkDepth < 0 {
			return fmt.Errorf("--symlink-depth %d: want 0 or more", idx.symlinkDepth)
		}
		if err := mcp.New(nil, "", nil, nil).SetIndexBudget(idx.budget); err != nil {
			return err
		}

		cfg, reg, err := loadConfig(cfgPath, true)
		if err != nil {
			return err
		}

		prefixes := []string(allow)
		if len(prefixes) == 0 {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				prefixes = []string{home}
			}
		}
		al := daemon.NewAllowList(prefixes)
		if len(al.Prefixes()) == 0 {
			return errors.New("daemon: no usable --allow prefix (and no home dir); refusing to start with an empty allow-list")
		}
		for _, r := range allowed {
			_, _, _ = al.Admit(r)
		}

		dreg := daemon.NewRegistry(cfg, reg, readOnly, validate)
		// servers.yaml is re-read on each client open, unless the config
		// file's languages: replace the registry.
		if !cfg.ProjectLanguages {
			dreg.SetServersFile(daemon.ServersPath(), config.Default().Languages)
		}
		dreg.SetLifecycle(lifecycle())
		dreg.SetLSPRoots(roots.auto, roots.max)
		dreg.SetProactiveOpen(proactiveOpen())
		dreg.SetIndexConcurrency(*indexConc)
		dreg.SetStatusDir(daemon.StatusDir())
		dreg.SetUsageLog(daemon.UsagePath())
		dreg.SetIndexDefaults(daemon.IndexDefaults{Excludes: idx.excludes, Includes: idx.includes,
			Budget: idx.budget, Anyway: idx.anyway, SymlinkDepth: idx.symlinkDepth, MaxFiles: idx.maxFiles})
		idleCap := *idleRootsMB << 20
		if *idleRootsMB < 0 {
			idleCap = -1
		}
		dreg.SetRootLifetime(*lspGrace, idleCap)
		return daemon.Serve(daemon.Config{Socket: socket, Allow: al, Reg: dreg, Args: args,
			TakeoverFrom: *takeoverFrom, MemoryLimitMB: *memLimitMB, Warm: warm, WarmRecent: *warmRecent, IdleExit: *idleExit})
	}
	return cmd
}

// daemonConfigPath is the config file a daemon loads: none unless --config
// was given, and then only an absolute path. The daemon is shared by every
// client, so a file in the directory it was started from (a repository's
// poly-lsp-mcp.yaml, which can set child LSP commands) must not configure
// it; a relative --config would name such a file. The user's servers.yaml
// in the daemon home applies either way.
func daemonConfigPath(cmd *cobra.Command) (string, error) {
	f := cmd.Flag("config")
	if f == nil || !f.Changed {
		return "", nil
	}
	p := f.Value.String()
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("daemon: --config %q is a relative path; give an absolute path. The daemon reads no config file from its working directory, and without --config it uses the built-in languages and %s", p, daemon.ServersPath())
	}
	return p, nil
}

// daemonHomeUsage is --daemon-home's help (the backquoted `dir` names the
// value in --help). dun-style clients look for
// "$POLY_LSP_HOME" in `mcp --help` to learn the flag exists.
const daemonHomeUsage = "`dir`ectory for the daemon's state, log, lock, socket, status files and usage log instead of ~/.poly-lsp (and $XDG_RUNTIME_DIR); $" + daemon.HomeEnv + " fallback, the flag wins; a daemon started from here uses it too. Relative paths are made absolute; created 0700 if missing"

// daemonHomeFlag registers --daemon-home; call the result after parsing,
// before any daemon path is read. It returns the daemon home in use, ""
// for the default.
func daemonHomeFlag(f *pflag.FlagSet) func() (string, error) {
	dir := f.String("daemon-home", "", daemonHomeUsage)
	return func() (string, error) { return daemon.SetHome(*dir) }
}

// replayFlags returns the flags set on this command line as --name=value
// arguments, without the named control flags, so --restart can relaunch the
// daemon with the same configuration. A repeatable flag replays each value.
func replayFlags(fs *pflag.FlagSet, skip ...string) []string {
	drop := map[string]bool{}
	for _, n := range skip {
		drop[n] = true
	}
	var out []string
	fs.Visit(func(fl *pflag.Flag) {
		if drop[fl.Name] {
			return
		}
		if m, ok := fl.Value.(*multiFlag); ok {
			for _, v := range *m {
				out = append(out, "--"+fl.Name+"="+v)
			}
			return
		}
		// A StringArray (--include) prints as "[a,b]"; replay each value.
		if s, ok := fl.Value.(pflag.SliceValue); ok {
			for _, v := range s.GetSlice() {
				out = append(out, "--"+fl.Name+"="+v)
			}
			return
		}
		out = append(out, "--"+fl.Name+"="+fl.Value.String())
	})
	return out
}

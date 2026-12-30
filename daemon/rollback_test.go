package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A build that fails to come up is tried again, and after
// MaxUpgradeFailures refused — the old daemon serving all along — and the
// serving binary is kept as exe.prev to go back to.
func TestSaveUpgradeFailuresCreatesMissingDaemonHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "missing", "home")
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("precondition: daemon home %s exists (stat err=%v)", home, err)
	}
	t.Setenv(HomeEnv, home)
	if got := ConfigHome(); got != home {
		t.Fatalf("ConfigHome = %q, want %q", got, home)
	}

	saveUpgradeFailures(map[string]UpgradeFailure{
		"bad/00000003": {Failures: 1, Error: "exited before it was warm", At: "2026-01-01T00:00:00Z"},
	})
	if fi, err := os.Stat(home); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("daemon home not created 0700: %v", err)
	}
	if _, err := os.Stat(UpgradeFailuresPath()); err != nil {
		t.Fatalf("upgrade-failures.json not written under missing home: %v", err)
	}
	if f := LoadUpgradeFailures()["bad/00000003"]; f.Failures != 1 || !strings.Contains(f.Error, "exited") {
		t.Fatalf("recorded failure: %+v", f)
	}

	if n := recordUpgradeFailure("bad/00000003", errors.New("exited before it was warm")); n != 2 {
		t.Fatalf("recordUpgradeFailure = %d, want 2", n)
	}
	if upgradeRefused("bad/00000003") == "" {
		t.Fatal("build not refused after two recorded failures in a created home")
	}
}

func TestFailingBuildIsRefusedAfterTwoAttempts(t *testing.T) {
	realHome := t.TempDir()
	t.Setenv("HOME", realHome)
	realPoly := filepath.Join(realHome, ".poly-lsp")
	if err := os.MkdirAll(realPoly, 0o700); err != nil {
		t.Fatal(err)
	}
	root, resolved := goWorkspace(t)
	socket := serveInProcess(t, resolved)
	sandbox := os.Getenv(HomeEnv)
	if sandbox == "" || sandbox == realPoly {
		t.Fatalf("sandboxed daemon home = %q, real home is %q", sandbox, realPoly)
	}
	c := NewClient(socket)
	h := startProxy(t, c, root, OpenOptions{})
	h.reply(h.request("initialize", map[string]any{}), 5*time.Second)
	h.logged(indexLogger, 30*time.Second, nil)

	const bad = "bad/00000002"
	exe := badBuild(t, bad)
	ask := func() UpgradeAnswer {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			a, err := c.RequestUpgrade(UpgradeRequest{Exe: exe, Build: bad, Why: "test"})
			if err != nil {
				t.Fatal(err)
			}
			// The previous attempt is still finishing.
			if a.Accepted || !strings.HasPrefix(a.Reason, "already upgrading") || time.Now().After(deadline) {
				return a
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	for attempt := 1; attempt <= MaxUpgradeFailures; attempt++ {
		if a := ask(); !a.Accepted {
			t.Fatalf("attempt %d refused: %s", attempt, a.Reason)
		}
		n := float64(attempt)
		failed := h.logged(daemonLogger, 30*time.Second, func(d map[string]any) bool { return d["state"] == "failed" && d["attempt"] == n })
		if refused := failed["refused"] == true; refused != (attempt == MaxUpgradeFailures) {
			t.Errorf("attempt %d: refused=%v: %v", attempt, failed["refused"], failed)
		}
	}
	if a := ask(); a.Accepted || !strings.Contains(a.Reason, "failed to come up 2 times") {
		t.Fatalf("a twice-failed build was not refused: %+v", a)
	}
	if f := LoadUpgradeFailures()[bad]; f.Failures != 2 || !strings.Contains(f.Error, "exited") {
		t.Errorf("failure record: %+v", f)
	}

	// Upgrade writes stayed under the sandboxed POLY_LSP_HOME, not the
	// real $HOME/.poly-lsp.
	for _, name := range []string{"daemon.log", "upgrade-failures.json"} {
		if _, err := os.Stat(filepath.Join(sandbox, name)); err != nil {
			t.Errorf("%s not under sandboxed home %s: %v", name, sandbox, err)
		}
		if _, err := os.Stat(filepath.Join(realPoly, name)); !os.IsNotExist(err) {
			t.Errorf("%s written to real home %s (stat err=%v)", name, realPoly, err)
		}
	}

	// exe.prev is the serving binary.
	prev, err := HashFile(PrevExePath())
	if err != nil || prev != ExeHash() {
		t.Errorf("exe.prev: %v, hash match %v", err, prev == ExeHash())
	}
	if st, err := os.Stat(PrevExePath()); err != nil || st.Mode().Perm()&0o100 == 0 {
		t.Errorf("exe.prev is not executable: %v", err)
	}

	// Still serving, still this build.
	if hl, err := c.health(); err != nil || hl.Build != BuildID() {
		t.Fatalf("health: %+v %v", hl, err)
	}

	// A build that takes over clears its own record.
	clearUpgradeFailures(bad)
	if upgradeRefused(bad) != "" {
		t.Fatal("record not cleared")
	}
}

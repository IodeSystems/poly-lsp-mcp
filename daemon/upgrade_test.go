package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBuildDecision(t *testing.T) {
	for _, c := range []struct {
		mine, daemon, onDisk string
		want                 buildAction
	}{
		{"a", "a", "a", buildsAgree},
		{"a", "", "a", buildsAgree},   // a daemon too old to say
		{"a", "b", "b", proxyIsStale}, // this proxy's file is the daemon's build now
		{"a", "b", "a", upgradeDaemon},
		{"a", "b", "", upgradeDaemon}, // the file would not say: ask anyway
		{"a", "b", "c", buildsDiffer},
	} {
		if got := buildDecision(c.mine, c.daemon, c.onDisk); got != c.want {
			t.Errorf("buildDecision(%q, %q, %q) = %d, want %d", c.mine, c.daemon, c.onDisk, got, c.want)
		}
	}
}

// fakeBinary is a regular file standing in for a candidate binary.
func fakeBinary(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "poly-lsp-mcp")
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// An upgrade is vetted before anything runs: not to this build, not to an
// older commit, not to a missing file, not to a file that says another
// build than claimed, one at a time.
func TestUpgradeRequestIsVetted(t *testing.T) {
	t.Setenv(HomeEnv, t.TempDir()) // the refused-builds record
	ran := make(chan UpgradeRequest, 4)
	release := make(chan struct{})
	u := newUpgrader(func(r UpgradeRequest) error { ran <- r; <-release; return nil })
	u.selfTime = "2026-10-24T00:00:00Z"
	probed := "new/00000000"
	u.probe = func(string) string { return probed }
	exe := fakeBinary(t, "x")

	refused := func(req UpgradeRequest, why string) {
		t.Helper()
		if a := u.request(req); a.Accepted || !strings.Contains(a.Reason, why) {
			t.Fatalf("request %+v = %+v, want refused: %s", req, a, why)
		}
	}
	refused(UpgradeRequest{Exe: exe, Build: BuildID()}, "already this build")
	refused(UpgradeRequest{Exe: exe, Build: "old/1", Time: "2026-01-01T00:00:00Z"}, "older commit")
	refused(UpgradeRequest{Exe: filepath.Join(t.TempDir(), "gone"), Build: "x/1"}, "no binary")

	// The file says another build than claimed: nothing runs.
	if a := u.request(UpgradeRequest{Exe: exe, Build: "claimed/1"}); !a.Accepted {
		t.Fatalf("not accepted: %+v", a)
	}
	waitIdle(t, u)
	select {
	case r := <-ran:
		t.Fatalf("ran an upgrade to a mismatched build: %+v", r)
	default:
	}

	// A good one runs, with the build the file says; a second waits its turn.
	if a := u.request(UpgradeRequest{Exe: exe, Build: probed, Why: "test"}); !a.Accepted {
		t.Fatalf("not accepted: %+v", a)
	}
	r := <-ran
	if r.Build != probed || r.Exe != exe {
		t.Fatalf("ran %+v", r)
	}
	refused(UpgradeRequest{Exe: exe, Build: probed}, "already upgrading")
	close(release)
	waitIdle(t, u)
}

func waitIdle(t *testing.T, u *upgrader) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		u.mu.Lock()
		idle := u.pending == nil
		u.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("upgrade still pending")
}

// A daemon whose binary is replaced by another build asks itself to move
// to it; a touch that leaves the content alone does not.
func TestWatchSelfAsksForAnUpgradeWhenTheBinaryIsReplaced(t *testing.T) {
	t.Setenv(HomeEnv, t.TempDir()) // the refused-builds record
	old := selfCheck
	selfCheck = 10 * time.Millisecond
	defer func() { selfCheck = old }()

	ran := make(chan UpgradeRequest, 1)
	u := newUpgrader(func(r UpgradeRequest) error { ran <- r; return nil })
	u.probe = func(string) string { return "replaced/12345678" }
	exe := fakeBinary(t, "v1")
	// The watched file must start as "this binary": its hash is the test
	// binary's, so copy the test binary there.
	self, _ := selfExe()
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, b, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchSelf(ctx, u, exe)

	// Touched, same content: no upgrade.
	time.Sleep(30 * time.Millisecond)
	now := time.Now().Add(time.Second)
	_ = os.Chtimes(exe, now, now)
	select {
	case r := <-ran:
		t.Fatalf("upgraded on a touch: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}

	// Replaced by a rename, as `make install` does.
	tmp := exe + ".tmp"
	if err := os.WriteFile(tmp, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-ran:
		if r.Build != "replaced/12345678" || r.Exe != exe || !strings.Contains(r.Why, "replaced") {
			t.Fatalf("ran %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no upgrade after the binary was replaced")
	}
}

// Every vetting refusal reaches connected clients through noticeRefused
// (one notice per refusal, carrying the build and the reason), except a
// second ask while an upgrade is already running. The /upgrade reply
// keeps its Reason unchanged.
func TestUpgradeRefusalNotices(t *testing.T) {
	t.Setenv(HomeEnv, t.TempDir()) // the refused-builds record
	ran := make(chan UpgradeRequest, 4)
	u := newUpgrader(func(r UpgradeRequest) error { ran <- r; return nil })
	u.selfTime = "2026-10-24T00:00:00Z"
	u.refused = func(build string) string {
		if build == "banned/1" {
			return "build banned/1 failed to come up 2 times; it is refused"
		}
		return ""
	}
	type notice struct{ build, reason string }
	var mu sync.Mutex
	var notices []notice
	u.noticeRefused = func(build, reason string) {
		mu.Lock()
		notices = append(notices, notice{build, reason})
		mu.Unlock()
	}
	snapshot := func() []notice {
		mu.Lock()
		defer mu.Unlock()
		return append([]notice(nil), notices...)
	}
	want := 0
	check := func(build, reason string) {
		t.Helper()
		got := snapshot()
		if len(got) != want+1 {
			t.Fatalf("notices = %v, want %d (one more)", got, want+1)
		}
		want++
		if last := got[len(got)-1]; last.build != build || !strings.Contains(last.reason, reason) {
			t.Fatalf("notice = %+v, want build %q reason containing %q", last, build, reason)
		}
	}
	exe := fakeBinary(t, "x")

	refused := func(req UpgradeRequest, build, reason string) {
		t.Helper()
		a := u.request(req)
		if a.Accepted || !strings.Contains(a.Reason, reason) {
			t.Fatalf("request %+v = %+v, want refused containing %q", req, a, reason)
		}
		check(build, reason)
		if last := snapshot()[len(snapshot())-1]; last.reason != a.Reason {
			t.Fatalf("notice reason %q != reply reason %q", last.reason, a.Reason)
		}
	}
	refused(UpgradeRequest{Exe: exe, Build: BuildID()}, BuildID(), "already this build")
	refused(UpgradeRequest{Exe: exe, Build: "old/1", Time: "2026-01-01T00:00:00Z"}, "old/1", "older commit")
	refused(UpgradeRequest{Exe: exe, Build: "banned/1"}, "banned/1", "failed to come up 2 times")
	refused(UpgradeRequest{Exe: filepath.Join(t.TempDir(), "gone"), Build: "missing/1"}, "missing/1", "no binary at")

	// Already upgrading: a second asker gets a refusal, but no notice.
	started := make(chan struct{}, 1)
	releaseProbe := make(chan struct{})
	u.probe = func(string) string { started <- struct{}{}; <-releaseProbe; return "pending/1" }
	if a := u.request(UpgradeRequest{Exe: exe, Build: "pending/1", Why: "test"}); !a.Accepted {
		t.Fatalf("pending upgrade not accepted: %+v", a)
	}
	<-started
	if a := u.request(UpgradeRequest{Exe: exe, Build: "other/2", Why: "test"}); a.Accepted ||
		!strings.Contains(a.Reason, "already upgrading to pending/1") {
		t.Fatalf("second request = %+v, want already upgrading", a)
	}
	if n := len(snapshot()); n != want {
		t.Fatalf("pending refusal notified: %d notices, want %d", n, want)
	}
	close(releaseProbe)
	waitIdle(t, u)
	select {
	case r := <-ran:
		if r.Build != "pending/1" {
			t.Fatalf("ran %+v", r)
		}
	default:
		t.Fatal("pending upgrade did not run")
	}

	// Probe-goroutine refusals: accepted synchronously, refused once
	// the candidate says what it is. An empty claimed build reaches the
	// probed-build checks, which the sync and mismatch checks pre-empt
	// for a named claim.
	probeRefused := func(probed, claimed, build, reason string) {
		t.Helper()
		u.probe = func(string) string { return probed }
		if a := u.request(UpgradeRequest{Exe: exe, Build: claimed, Why: "test"}); !a.Accepted {
			t.Fatalf("request for %q not accepted synchronously: %+v", claimed, a)
		}
		waitIdle(t, u)
		check(build, reason)
		select {
		case r := <-ran:
			t.Fatalf("ran an upgrade the probe refused: %+v", r)
		default:
		}
	}
	probeRefused("", "silent/1", "silent/1", "did not say which build it is")
	probeRefused("actual/2", "claimed/1", "actual/2", "is build actual/2, not claimed/1")
	probeRefused(BuildID(), "", BuildID(), "already this build")
	probeRefused("banned/1", "", "banned/1", "failed to come up 2 times")
}

// Two dirty builds of one commit share vcs.time, so the older-commit
// guard ties and they would hand the daemon back and forth. An upgrade
// between them is refused, naming the commit, and the refusal is
// noticed; clean-to-dirty and dirty-to-clean upgrades of the same
// commit still run.
func TestDirtyToDirtyUpgradeIsRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		a, b string
		want string // shared revision when refused, "" when allowed
	}{
		{"dirty-dirty same revision", "abc123456789+dirty/aaaaaaaa", "abc123456789+dirty/bbbbbbbb", "abc123456789"},
		{"dirty-dirty different revisions", "abc123456789+dirty/aaaaaaaa", "def987654321+dirty/bbbbbbbb", ""},
		{"clean to dirty", "abc123456789/aaaaaaaa", "abc123456789+dirty/bbbbbbbb", ""},
		{"dirty to clean", "abc123456789+dirty/aaaaaaaa", "abc123456789/bbbbbbbb", ""},
		{"clean to clean", "abc123456789/aaaaaaaa", "abc123456789/bbbbbbbb", ""},
		{"no slash", "abc123456789+dirty", "abc123456789+dirty", ""},
		{"empty", "", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if rev, ok := dirtyPair(c.a, c.b); rev != c.want || ok != (c.want != "") {
				t.Errorf("dirtyPair(%q, %q) = %q, %v, want %q, %v", c.a, c.b, rev, ok, c.want, c.want != "")
			}
			if rev, ok := dirtyPair(c.b, c.a); rev != c.want || ok != (c.want != "") {
				t.Errorf("dirtyPair(%q, %q) = %q, %v, want %q, %v (symmetric)", c.b, c.a, rev, ok, c.want, c.want != "")
			}
		})
	}

	t.Setenv(HomeEnv, t.TempDir()) // the refused-builds record
	ran := make(chan UpgradeRequest, 4)
	u := newUpgrader(func(r UpgradeRequest) error { ran <- r; return nil })
	u.refused = func(string) string { return "" }
	u.selfTime = "2026-10-24T00:00:00Z"
	type notice struct{ build, reason string }
	var mu sync.Mutex
	var notices []notice
	u.noticeRefused = func(build, reason string) {
		mu.Lock()
		notices = append(notices, notice{build, reason})
		mu.Unlock()
	}
	exe := fakeBinary(t, "x")

	// Synchronous refusal: a dirty self-build asked to move to another
	// dirty build of the same commit.
	u.selfBuild = "abc123456789+dirty/aaaaaaaa"
	u.probe = func(string) string { return "abc123456789+dirty/bbbbbbbb" }
	a := u.request(UpgradeRequest{Exe: exe, Build: "abc123456789+dirty/bbbbbbbb", Why: "test"})
	if a.Accepted || !strings.Contains(a.Reason, "abc123456789") || !strings.Contains(a.Reason, "dirty") {
		t.Fatalf("dirty-to-dirty request = %+v, want refusal naming abc123456789", a)
	}
	mu.Lock()
	if len(notices) != 1 || notices[0].build != "abc123456789+dirty/bbbbbbbb" || notices[0].reason != a.Reason {
		t.Fatalf("notices = %v, want one for %q with the reply reason", notices, "abc123456789+dirty/bbbbbbbb")
	}
	mu.Unlock()
	select {
	case r := <-ran:
		t.Fatalf("ran a dirty-to-dirty upgrade: %+v", r)
	default:
	}

	// Probe-goroutine refusal: the claim is empty, so only the probed
	// build can show the pair.
	u.probe = func(string) string { return "abc123456789+dirty/cccccccc" }
	if a := u.request(UpgradeRequest{Exe: exe, Build: "", Why: "test"}); !a.Accepted {
		t.Fatalf("probe dirty-to-dirty not accepted synchronously: %+v", a)
	}
	waitIdle(t, u)
	mu.Lock()
	if len(notices) != 2 || notices[1].build != "abc123456789+dirty/cccccccc" ||
		!strings.Contains(notices[1].reason, "abc123456789") {
		t.Fatalf("notices = %v, want a second naming abc123456789", notices)
	}
	mu.Unlock()
	select {
	case r := <-ran:
		t.Fatalf("ran a probed dirty-to-dirty upgrade: %+v", r)
	default:
	}

	// Clean-to-dirty of the same commit still runs.
	u.selfBuild = "abc123456789/eeeeeeee"
	u.probe = func(string) string { return "abc123456789+dirty/dddddddd" }
	if a := u.request(UpgradeRequest{Exe: exe, Build: "abc123456789+dirty/dddddddd", Why: "test"}); !a.Accepted {
		t.Fatalf("clean-to-dirty not accepted: %+v", a)
	}
	waitIdle(t, u)
	select {
	case r := <-ran:
		if r.Build != "abc123456789+dirty/dddddddd" {
			t.Fatalf("ran %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("clean-to-dirty upgrade did not run")
	}

	// Dirty-to-clean of the same commit still runs.
	u.selfBuild = "abc123456789+dirty/aaaaaaaa"
	u.probe = func(string) string { return "abc123456789/ffffffff" }
	if a := u.request(UpgradeRequest{Exe: exe, Build: "abc123456789/ffffffff", Why: "test"}); !a.Accepted {
		t.Fatalf("dirty-to-clean not accepted: %+v", a)
	}
	waitIdle(t, u)
	select {
	case r := <-ran:
		if r.Build != "abc123456789/ffffffff" {
			t.Fatalf("ran %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dirty-to-clean upgrade did not run")
	}
}

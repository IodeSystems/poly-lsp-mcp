package mcp

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iodesystems/poly-lsp-mcp/config"
	"github.com/iodesystems/poly-lsp-mcp/symbols"
)

// newIndexedServer builds a registry + index over dir and returns a
// Server wired to them, with the LSP manager and the git/proactive
// kicks left off so tests exercise only the index path.
func newIndexedServer(t *testing.T, dir string) *Server {
	t.Helper()
	reg, err := config.Default().Build()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	srv := New(reg, dir, nil, nil)
	srv.SetGitPrewarm(false)
	srv.SetProactiveOpen(false)
	idx, err := symbols.Build(dir, reg)
	if err != nil {
		t.Fatalf("build index: %v", err)
	}
	srv.setIndex(idx)
	return srv
}

func TestWatchableFile(t *testing.T) {
	srv := newIndexedServer(t, t.TempDir())
	cases := map[string]bool{
		"a.go": true, "b.ts": true, "c.py": true,
		"notes.txt": false, "data.bin": false, "noext": false,
	}
	for name, want := range cases {
		if got := srv.watchableFile(filepath.Join("/x", name)); got != want {
			t.Errorf("watchableFile(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestWatchRefreshFileUpdatesIndex(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte("package p\nfunc Foo() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newIndexedServer(t, dir)
	idx := srv.getIndex()
	if len(idx.Lookup("Foo")) == 0 {
		t.Fatal("setup: Foo not indexed")
	}

	// Rewrite the file out-of-band, then refresh as the watcher would.
	if err := os.WriteFile(path, []byte("package p\nfunc Bar() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.watchRefreshFile(path)

	if len(idx.Lookup("Bar")) == 0 {
		t.Error("Bar not in index after refresh")
	}
	if len(idx.Lookup("Foo")) != 0 {
		t.Error("stale Foo still in index after refresh")
	}
	// The refreshed entry must match a fresh build of the same content.
	reg, err := config.Default().Build()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	fresh, err := symbols.Build(dir, reg)
	if err != nil {
		t.Fatalf("fresh build: %v", err)
	}
	if got, want := idx.Lookup("Bar"), fresh.Lookup("Bar"); !reflect.DeepEqual(got, want) {
		t.Errorf("refreshed Bar sites = %+v, want fresh build %+v", got, want)
	}
}

func TestWatchRefreshFileLeftOutIsRemoval(t *testing.T) {
	t.Run("minified", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "app.min.js")
		body := []byte("function MinName(){}\n")
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
		srv := newIndexedServer(t, dir)
		// Seed a stale entry as a forced (--include) build would have
		// left: the watcher has no include awareness, so it must evict.
		srv.refreshFileInIndex(path, body)
		if len(srv.getIndex().Lookup("MinName")) == 0 {
			t.Fatal("setup: MinName not seeded")
		}
		srv.watchRefreshFile(path)
		if got := srv.getIndex().Lookup("MinName"); len(got) != 0 {
			t.Errorf("MinName still indexed after minified refresh: %+v", got)
		}
	})
	t.Run("lfs pointer", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "a.go")
		if err := os.WriteFile(path, []byte("package p\nfunc Foo() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		srv := newIndexedServer(t, dir)
		if len(srv.getIndex().Lookup("Foo")) == 0 {
			t.Fatal("setup: Foo not indexed")
		}
		lfs := "version https://git-lfs.github.com/spec/v1\noid sha256:abc\nsize 123\n"
		if err := os.WriteFile(path, []byte(lfs), 0o644); err != nil {
			t.Fatal(err)
		}
		srv.watchRefreshFile(path)
		if got := srv.getIndex().Lookup("Foo"); len(got) != 0 {
			t.Errorf("Foo still indexed after LFS-pointer refresh: %+v", got)
		}
	})
	t.Run("over size", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "a.go")
		if err := os.WriteFile(path, []byte("package p\nfunc Big() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		srv := newIndexedServer(t, dir)
		if len(srv.getIndex().Lookup("Big")) == 0 {
			t.Fatal("setup: Big not indexed")
		}
		if err := os.WriteFile(path, []byte("package p\nfunc Big() {}\n"+strings.Repeat(" ", maxScanSize)), 0o644); err != nil {
			t.Fatal(err)
		}
		srv.watchRefreshFile(path)
		if got := srv.getIndex().Lookup("Big"); len(got) != 0 {
			t.Errorf("Big still indexed after over-size refresh: %+v", got)
		}
	})
}

func TestWatchRefreshFileVanishedIsRemoval(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	if err := os.WriteFile(path, []byte("package p\nfunc Zed() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newIndexedServer(t, dir)
	if len(srv.getIndex().Lookup("Zed")) == 0 {
		t.Fatal("setup: Zed not indexed")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	srv.watchRefreshFile(path) // read fails → treated as removal
	if got := srv.getIndex().Lookup("Zed"); len(got) != 0 {
		t.Errorf("Zed still indexed after its file vanished: %+v", got)
	}
}

// TestFileWatchEndToEnd drives the real fsnotify path: a file created
// after the watcher starts should land in the index without any tool
// call. Polled with a generous deadline so a slow box is slow, not
// flaky.
func TestFileWatchEndToEnd(t *testing.T) {
	dir := t.TempDir()
	srv := newIndexedServer(t, dir)
	srv.kickFileWatch()
	defer func() {
		srv.stopFileWatch()
		_ = srv.WaitForFileWatch(mustCtx(t, time.Second))
	}()

	// Give the watcher a moment to register its watch descriptors.
	time.Sleep(100 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(dir, "new.go"), []byte("package p\nfunc Fresh() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.getIndex().LookupExisting("Fresh")) > 0 {
			return // success
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("watcher did not index a newly-created file within 3s")
}

func mustCtx(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

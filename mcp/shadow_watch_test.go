package mcp

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// waitForWatch polls cond until it holds or a generous deadline passes.
// The debounced callback fires 200ms after the event, but under a
// whole-repo test run a loaded scheduler can delay it well past the
// 150ms margin settle() allowed, so asserting on a fixed sleep fails
// correct evictions. Polling still fails — after the deadline — if
// the callback never produces the state.
func waitForWatch(what string, cond func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestWatchShadowCreateEvictsHiddenSibling drives the watcher event
// for a stronger file created beside an already-indexed hidden one:
// foo.ts beside foo.js must evict JsName from the index (and, by the
// notifyChildOfExternalDelete path, didClose the child LSP's open on
// foo.js) while TsName lands.
func TestWatchShadowCreateEvictsHiddenSibling(t *testing.T) {
	dir := t.TempDir()
	js := filepath.Join(dir, "foo.js")
	ts := filepath.Join(dir, "foo.ts")
	if err := os.WriteFile(js, []byte("export const JsName = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newIndexedServer(t, dir)
	if len(srv.getIndex().Lookup("JsName")) == 0 {
		t.Fatal("setup: JsName not indexed")
	}
	if err := os.WriteFile(ts, []byte("export const TsName = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	pending := map[string]*time.Timer{}
	srv.handleWatchEvent(nil, fsnotify.Event{Name: ts, Op: fsnotify.Create}, pending, &mu)
	if !waitForWatch("foo.ts creation to index TsName and evict JsName", func() bool {
		return len(srv.getIndex().Lookup("TsName")) > 0 && len(srv.getIndex().Lookup("JsName")) == 0
	}) {
		t.Errorf("after foo.ts creation: TsName=%+v JsName=%+v", srv.getIndex().Lookup("TsName"), srv.getIndex().Lookup("JsName"))
	}
}

// TestWatchShadowDeleteRestoresHiddenSibling drives creation then
// deletion of the stronger file: removing foo.ts must re-index the
// hidden foo.js (watchRefreshFile re-pushes its bytes, re-didOpening
// the child LSP) and drop TsName.
func TestWatchShadowDeleteRestoresHiddenSibling(t *testing.T) {
	dir := t.TempDir()
	js := filepath.Join(dir, "foo.js")
	ts := filepath.Join(dir, "foo.ts")
	if err := os.WriteFile(js, []byte("export const JsName = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newIndexedServer(t, dir)
	if len(srv.getIndex().Lookup("JsName")) == 0 {
		t.Fatal("setup: JsName not indexed")
	}
	var mu sync.Mutex
	pending := map[string]*time.Timer{}

	if err := os.WriteFile(ts, []byte("export const TsName = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.handleWatchEvent(nil, fsnotify.Event{Name: ts, Op: fsnotify.Create}, pending, &mu)
	if !waitForWatch("foo.ts creation to evict JsName", func() bool {
		return len(srv.getIndex().Lookup("JsName")) == 0
	}) {
		t.Fatal("setup: JsName not evicted by foo.ts creation")
	}

	if err := os.Remove(ts); err != nil {
		t.Fatal(err)
	}
	srv.handleWatchEvent(nil, fsnotify.Event{Name: ts, Op: fsnotify.Remove}, pending, &mu)
	if !waitForWatch("foo.ts deletion to restore JsName and drop TsName", func() bool {
		return len(srv.getIndex().Lookup("JsName")) > 0 && len(srv.getIndex().Lookup("TsName")) == 0
	}) {
		t.Errorf("after foo.ts deletion: JsName=%+v TsName=%+v", srv.getIndex().Lookup("JsName"), srv.getIndex().Lookup("TsName"))
	}
}

// Deleting one stronger file must not restore a sibling another
// stronger file still hides: with foo.d.ts present, removing foo.ts
// restores foo.d.ts but keeps foo.js evicted.
func TestWatchShadowDeleteKeepsHiddenByRemainingStronger(t *testing.T) {
	dir := t.TempDir()
	js := filepath.Join(dir, "foo.js")
	dts := filepath.Join(dir, "foo.d.ts")
	ts := filepath.Join(dir, "foo.ts")
	if err := os.WriteFile(js, []byte("export const JsName = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newIndexedServer(t, dir)
	if len(srv.getIndex().Lookup("JsName")) == 0 {
		t.Fatal("setup: JsName not indexed")
	}
	if err := os.WriteFile(dts, []byte("export const DtsName = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ts, []byte("export const TsName = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	pending := map[string]*time.Timer{}
	srv.handleWatchEvent(nil, fsnotify.Event{Name: ts, Op: fsnotify.Create}, pending, &mu)
	if !waitForWatch("foo.ts creation to evict JsName", func() bool {
		return len(srv.getIndex().Lookup("JsName")) == 0
	}) {
		t.Fatal("setup: JsName not evicted by foo.ts creation")
	}
	if err := os.Remove(ts); err != nil {
		t.Fatal(err)
	}
	srv.handleWatchEvent(nil, fsnotify.Event{Name: ts, Op: fsnotify.Remove}, pending, &mu)
	// Waiting for DtsName proves the delete callback ran: restore
	// visits the foo.js decision before the foo.d.ts one in the same
	// loop, so the negative JsName check below is not racing it.
	if !waitForWatch("foo.ts deletion to restore DtsName", func() bool {
		return len(srv.getIndex().Lookup("DtsName")) > 0
	}) {
		t.Errorf("DtsName not restored after foo.ts deletion: %+v", srv.getIndex().Lookup("DtsName"))
	}
	if got := srv.getIndex().Lookup("JsName"); len(got) != 0 {
		t.Errorf("JsName restored though foo.d.ts still hides it: %+v", got)
	}
}

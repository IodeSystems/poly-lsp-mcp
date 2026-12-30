package mcp

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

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
	settle(fileWatchDebounce)
	if got := srv.getIndex().Lookup("JsName"); len(got) != 0 {
		t.Errorf("JsName still indexed after foo.ts creation: %+v", got)
	}
	if len(srv.getIndex().Lookup("TsName")) == 0 {
		t.Error("TsName not indexed after foo.ts creation")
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
	settle(fileWatchDebounce)
	if len(srv.getIndex().Lookup("JsName")) != 0 {
		t.Fatal("setup: JsName not evicted by foo.ts creation")
	}

	if err := os.Remove(ts); err != nil {
		t.Fatal(err)
	}
	srv.handleWatchEvent(nil, fsnotify.Event{Name: ts, Op: fsnotify.Remove}, pending, &mu)
	settle(fileWatchDebounce)
	if len(srv.getIndex().Lookup("JsName")) == 0 {
		t.Error("JsName not restored after foo.ts deletion")
	}
	if got := srv.getIndex().Lookup("TsName"); len(got) != 0 {
		t.Errorf("TsName still indexed after foo.ts deletion: %+v", got)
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
	settle(fileWatchDebounce)
	if len(srv.getIndex().Lookup("JsName")) != 0 {
		t.Fatal("setup: JsName not evicted by foo.ts creation")
	}
	if err := os.Remove(ts); err != nil {
		t.Fatal(err)
	}
	srv.handleWatchEvent(nil, fsnotify.Event{Name: ts, Op: fsnotify.Remove}, pending, &mu)
	settle(fileWatchDebounce)
	if got := srv.getIndex().Lookup("JsName"); len(got) != 0 {
		t.Errorf("JsName restored though foo.d.ts still hides it: %+v", got)
	}
	if len(srv.getIndex().Lookup("DtsName")) == 0 {
		t.Error("DtsName not restored after foo.ts deletion")
	}
}

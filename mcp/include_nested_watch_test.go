package mcp

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsnotify"
)

// A subpath include into a nested repo watches only the included
// subpath: the nested repo itself stays in the ignore set, so
// addWatchDirs steps through it without watching it, and child events
// outside the subpath are rejected.
func TestIncludeSubpathScopesNestedRepoWatch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir := writeTree(t, map[string]string{
		"app.go":           "package p\n\nfunc App() {}\n",
		"clone/c.go":       "package c\n\nfunc Cloned() {}\n",
		"clone/sub/s.go":   "package sub\n\nfunc Sub() {}\n",
		"clone/.gitignore": "gen/\n",
		"clone/gen/g.go":   "package gen\n\nfunc Gen() {}\n",
	})
	for _, d := range []string{dir, filepath.Join(dir, "clone")} {
		if out, err := exec.Command("git", "-C", d, "init", "-q").CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	srv := New(newTestRegistry(t), dir, nil, nil)
	srv.SetIncludes([]string{"clone/sub"})
	if err := srv.BuildIndex(); err != nil {
		t.Fatal(err)
	}
	srv.watchBudget = newWatchBudget(100000)
	w := &fakeAdder{}
	srv.addWatchDirs(w, dir)
	added := map[string]bool{}
	for _, p := range w.added {
		added[p] = true
	}
	if !added[dir] {
		t.Errorf("root not watched: %v", w.added)
	}
	if added[filepath.Join(dir, "clone")] {
		t.Errorf("clone itself should not be watched: %v", w.added)
	}
	if !added[filepath.Join(dir, "clone", "sub")] {
		t.Errorf("clone/sub should be watched: %v", w.added)
	}
	if added[filepath.Join(dir, "clone", "gen")] {
		t.Errorf("clone/gen should not be watched: %v", w.added)
	}

	if _, ok := srv.childFileEvent(fsnotify.Event{Name: filepath.Join(dir, "clone", "sub", "s.go"), Op: fsnotify.Write}); !ok {
		t.Error("childFileEvent under clone/sub should be delivered")
	}
	if _, ok := srv.childFileEvent(fsnotify.Event{Name: filepath.Join(dir, "clone", "c.go"), Op: fsnotify.Write}); ok {
		t.Error("childFileEvent under clone/ outside sub should be rejected")
	}
	if _, ok := srv.childFileEvent(fsnotify.Event{Name: filepath.Join(dir, "clone", "gen", "g.go"), Op: fsnotify.Write}); ok {
		t.Error("childFileEvent under clone/gen should be rejected")
	}
}

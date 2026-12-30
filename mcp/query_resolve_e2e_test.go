package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iodesystems/poly-lsp-mcp/config"
	"github.com/iodesystems/poly-lsp-mcp/multiplex"
)

// ensureGoplsOnPath puts an installed gopls on PATH for this test when
// the ambient PATH omits the usual install dir (e.g. a sandboxed test
// runner whose PATH lacks ~/go/bin). requireGopls gates on LookPath, so
// without this the live assertions below would skip even though gopls
// is installed. It changes no assertion: with no gopls anywhere,
// requireGopls still skips.
func ensureGoplsOnPath(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("gopls"); err == nil {
		return
	}
	var dirs []string
	if home := os.Getenv("HOME"); home != "" {
		dirs = append(dirs, filepath.Join(home, "go", "bin"))
	}
	if gobin := os.Getenv("GOBIN"); gobin != "" {
		dirs = append(dirs, gobin)
	}
	if out, err := exec.Command("go", "env", "GOPATH").Output(); err == nil {
		if gp := strings.TrimSpace(string(out)); gp != "" {
			for _, entry := range filepath.SplitList(gp) {
				if entry != "" {
					dirs = append(dirs, filepath.Join(entry, "bin"))
				}
			}
		}
	}
	for _, dir := range dirs {
		if fi, err := os.Stat(filepath.Join(dir, "gopls")); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			return
		}
	}
}

// query --resolve against a REAL gopls, through the same bring-up runQuery
// uses (InitResolve, QueryText, Shutdown).
//
// The fixture is the collision only a language server settles: two
// packages each declare Save, and each Save has exactly one caller. Name-
// keyed, store.Save's callers are BOTH Run and Flush; resolved, only Run,
// and the edge says lsp.
func TestQueryResolveListsOnlyTheAskedFunctionsCallersLabelledLSP(t *testing.T) {
	ensureGoplsOnPath(t)
	requireGopls(t)
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		abs := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module collide\ngo 1.21\n")
	write("store/store.go", "package store\n\nfunc Save(v string) string {\n\treturn \"store:\" + v\n}\n")
	write("cache/cache.go", "package cache\n\nfunc Save(v string) string {\n\treturn \"cache:\" + v\n}\n")
	write("main.go", "package main\n\nimport \"collide/store\"\n\nfunc Run() string {\n\treturn store.Save(\"x\")\n}\n")
	write("flush.go", "package main\n\nimport \"collide/cache\"\n\nfunc Flush() string {\n\treturn cache.Save(\"y\")\n}\n")

	reg, err := config.Default().Build()
	if err != nil {
		t.Fatal(err)
	}
	run := func(srv *Server, sel string) string {
		t.Helper()
		var b strings.Builder
		if err := srv.QueryText(sel, 0, 0, "", &b); err != nil {
			t.Fatalf("%s: %v", sel, err)
		}
		return b.String()
	}
	const callers = `#'store/store.go#Save'::in.call > *`
	const edges = `#'store/store.go#Save'::in.call`

	// Control: without --resolve the fixture IS a collision, so the name-
	// keyed answer lists the other Save's caller too. Without this the
	// resolved assertions below could pass on a fixture that never collided.
	lex := New(reg, dir, nil, nil)
	lex.SetQuiet(true)
	if out := run(lex, callers); !strings.Contains(out, "func Flush") {
		t.Fatalf("fixture does not collide: name-keyed callers of store.Save should include Flush\n%s", out)
	}

	srv := New(reg, dir, nil, nil)
	srv.SetQuiet(true)
	mgr := multiplex.NewManager(reg)
	if err := srv.InitResolve(mgr); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	// Readiness-wait before the first resolved QueryText. A cold gopls
	// under full-package load can still be indexing when InitResolve
	// returns; QueryText's per-round-trip cap is only 2s, so an early
	// query would time out, fall back to lexical, and cache that
	// no-answer in defCache — retrying QueryText on this Server would
	// never re-ask gopls. Poll a direct textDocument/definition probe
	// through the retained Manager instead: it bypasses defCache, and
	// unlike manager.Languages() (which counts stopped/lazy slots) it
	// only passes when gopls actually resolves the call site.
	{
		probeURI := pathToURI(filepath.Join(dir, "main.go"))
		want := filepath.Join(dir, "store", "store.go")
		deadline := time.Now().Add(90 * time.Second)
		var last string
		for {
			child := mgr.RouteByURI(probeURI)
			if child != nil {
				if content, err := os.ReadFile(filepath.Join(dir, "main.go")); err == nil {
					srv.notifyChildOfOpen(child, probeURI, content)
				}
				// main.go:6 is `return store.Save("x")`; character 14
				// (0-based) is the S of Save.
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				raw, err := child.Call(ctx, "textDocument/definition", map[string]any{
					"textDocument": map[string]any{"uri": probeURI},
					"position":     map[string]any{"line": 5, "character": 14},
				})
				cancel()
				switch {
				case err != nil:
					last = err.Error()
				default:
					if da, _, ok := firstDefinition(raw); ok {
						if da == want {
							goto ready
						}
						last = "resolved to " + da
					} else {
						last = "no definition in reply: " + string(raw)
					}
				}
			} else {
				last = "no child routed for main.go"
			}
			if time.Now().After(deadline) {
				t.Fatalf("gopls did not resolve store.Save before asserting (last probe: %s)", last)
			}
			time.Sleep(250 * time.Millisecond)
		}
	ready:
	}

	out := run(srv, callers)
	if !strings.Contains(out, "func Run") {
		t.Errorf("Run calls store.Save — it must be listed\n%s", out)
	}
	if strings.Contains(out, "Flush") {
		t.Errorf("Flush calls cache.Save, not store.Save — listed only by name\n%s", out)
	}

	out = run(srv, edges)
	// F5: a bare-edge selector lands on the far node (the caller), not
	// the edge row. The far node is a plain func, rendered without a
	// [conf:] label (that is an edge-row field). The LSP resolution is
	// proven by the far node being Run (not Flush).
	if !strings.Contains(out, "func Run") {
		t.Errorf("the far node must be Run (the LSP-resolved caller)\n%s", out)
	}
	if strings.Contains(out, "Flush") {
		t.Errorf("the far node lists cache.Save's caller\n%s", out)
	}
	// A child LSP served, so the no-LSP caveat would be false here.
	if strings.Contains(out, "name-keyed (lexical) here") {
		t.Errorf("lexical-edge note printed although a child LSP served\n%s", out)
	}
}

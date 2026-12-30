package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rawQuery returns the node_query tool payload verbatim, so a test can
// compare bare ::conflict / side rows byte-for-byte rather than through
// the parsed queryResult, which would forgive field additions or
// reordering the raw bytes would expose.
func rawQuery(t *testing.T, s *mcpSession, sel string) string {
	t.Helper()
	r := s.callTool("node_query", map[string]any{"selector": sel, "limit": 10})
	if r.IsError {
		t.Fatalf("%s errored: %s", sel, r.Content[0].Text)
	}
	return r.Content[0].Text
}

// Hanging side-symbol children off the side nodes must not change what a
// bare ::conflict / ::mine / ::theirs query reports: the region and side
// nodes are the pre-existing surface, and a descendant query is what
// materializes the children. Snapshot the bare rows, exercise the
// descendant queries that mint children, then require the bare rows to
// come back byte-for-byte identical — and free of any side-tagged child
// address leaking into a bare row.
func TestConflictOutputUnchangedWithSideChildren(t *testing.T) {
	s, _ := startSideConflicted(t)
	defer s.close()

	sels := []string{
		"#'side.go'::conflict",
		"#'side.go'::mine",
		"#'side.go'::theirs",
	}
	before := make(map[string]string, len(sels))
	for _, sel := range sels {
		before[sel] = rawQuery(t, s, sel)
	}

	// Precondition: the children really do exist. Without this the
	// before/after comparison below would pass vacuously on a tree
	// that never minted a side symbol.
	if q := query(t, s, map[string]any{"selector": "#'side.go'::mine func", "limit": 10}); len(q.Matches) != 3 {
		t.Fatalf("precondition: mine func should mint 3 children; got %v", nodes(q))
	}
	if q := query(t, s, map[string]any{"selector": "#'side.go'::theirs type", "limit": 10}); len(q.Matches) != 1 {
		t.Fatalf("precondition: theirs type should mint 1 child; got %v", nodes(q))
	}

	for _, sel := range sels {
		after := rawQuery(t, s, sel)
		if after != before[sel] {
			t.Errorf("%s changed once side children were minted:\nbefore: %s\nafter:  %s", sel, before[sel], after)
		}
		if strings.Contains(after, "::mine#") || strings.Contains(after, "::theirs#") {
			t.Errorf("bare %s leaked a side-tagged child address: %s", sel, after)
		}
	}

	// Pin the bare surface itself, not just its stability: one region
	// and one side node per conflict in sideSrc, with region text
	// verbatim from disk, markers included.
	if q := query(t, s, map[string]any{"selector": "#'side.go'::conflict", "limit": 10}); len(q.Matches) != 2 {
		t.Fatalf("want one ::conflict row per region; got %v", nodes(q))
	} else if !strings.Contains(q.Matches[0].Text, "<<<<<<< HEAD") ||
		!strings.Contains(q.Matches[0].Text, "func MineOnly() {}") ||
		!strings.Contains(q.Matches[0].Text, "func TheirsOnly() {}") ||
		!strings.HasSuffix(q.Matches[0].Text, ">>>>>>> feature/x") {
		t.Errorf("first region text should be its disk bytes verbatim; got %q", q.Matches[0].Text)
	}
	if q := query(t, s, map[string]any{"selector": "#'side.go'::mine", "limit": 10}); len(q.Matches) != 2 {
		t.Errorf("bare ::mine should return the 2 side nodes, not their children; got %v", nodes(q))
	}
	if q := query(t, s, map[string]any{"selector": "#'side.go'::theirs", "limit": 10}); len(q.Matches) != 2 {
		t.Errorf("bare ::theirs should return the 2 side nodes, not their children; got %v", nodes(q))
	}
}

// A reconstruction that does not parse cleanly must mint no side
// children for that side: the names in a broken reconstruction are not
// trustworthy declarations. The side node itself still reports (its
// text is the raw disk bytes), and a sibling side whose reconstruction
// parses still mints children — the gate is per side.
func TestUnparseableSideReconstructionYieldsNoChildren(t *testing.T) {
	src := "package guard\n\n" +
		"<<<<<<< HEAD\n" +
		"func Broken() {\n" +
		"=======\n" +
		"func Good() {}\n" +
		">>>>>>> feature/x\n"
	s, dir := startModern(t)
	defer s.close()
	if err := os.WriteFile(filepath.Join(dir, "guard.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	if q := query(t, s, map[string]any{"selector": "#'guard.go'::conflict", "limit": 5}); len(q.Matches) != 1 {
		t.Fatalf("want the conflict region reported; got %v", nodes(q))
	}
	if q := query(t, s, map[string]any{"selector": "#'guard.go'::mine", "limit": 5}); len(q.Matches) != 1 ||
		!strings.Contains(q.Matches[0].Text, "func Broken() {") {
		t.Fatalf("bare ::mine should still report the broken side verbatim; got %+v", q.Matches)
	}
	if q := query(t, s, map[string]any{"selector": "#'guard.go'::mine func", "limit": 5}); len(q.Matches) != 0 {
		t.Errorf("unparseable mine reconstruction must yield no children; got %v", nodes(q))
	}
	// Positive control: theirs reconstructs cleanly, so its child
	// must mint — a blanket suppression on a conflicted file would
	// fail here, not just the broken side.
	q := query(t, s, map[string]any{"selector": "#'guard.go'::theirs func", "limit": 5})
	if len(q.Matches) != 1 || q.Matches[0].Node != "guard.go::theirs#Good" {
		t.Errorf("parseable theirs reconstruction should mint Good; got %v", nodes(q))
	}
}

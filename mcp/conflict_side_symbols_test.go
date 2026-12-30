package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Two conflicts: mine/theirs declare different funcs, both declare
// SharedMine and Shared (in different forms), mine alone declares a
// method on Shared, and Common sits outside any conflict.
const sideSrc = "package side\n\n" +
	"<<<<<<< HEAD\n" +
	"func MineOnly() {}\n" +
	"func SharedMine() {}\n" +
	"type Shared int\n" +
	"func (Shared) Help() {}\n" +
	"=======\n" +
	"func TheirsOnly() {}\n" +
	"func SharedMine() {}\n" +
	"type Shared string\n" +
	">>>>>>> feature/x\n\n" +
	"func Common() {}\n\n" +
	"<<<<<<< HEAD\n" +
	"func MineSecond() {}\n" +
	"=======\n" +
	"func TheirsSecond() {}\n" +
	">>>>>>> other\n"

func startSideConflicted(t *testing.T) (*mcpSession, string) {
	t.Helper()
	s, dir := startModern(t)
	if err := os.WriteFile(filepath.Join(dir, "side.go"), []byte(sideSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func TestConflictSideMineFuncReturnsOnlyMine(t *testing.T) {
	s, _ := startSideConflicted(t)
	defer s.close()

	q := query(t, s, map[string]any{"selector": "#'side.go'::mine func", "limit": 10})
	want := []string{"side.go::mine#MineOnly", "side.go::mine#SharedMine", "side.go::mine#MineSecond"}
	if len(q.Matches) != len(want) {
		t.Fatalf("mine func: got %v, want %v", nodes(q), want)
	}
	for i, m := range q.Matches {
		if m.Node != want[i] || m.Class != "func" {
			t.Errorf("mine func[%d] = %s (%s), want %s (func)", i, m.Node, m.Class, want[i])
		}
	}
	// Disk-mapped spans: mine lines 4, 5 and the second region's 17.
	for i, at := range [][]int{{4, 4}, {5, 5}, {17, 17}} {
		if len(q.Matches[i].At) != 2 || q.Matches[i].At[0] != at[0] || q.Matches[i].At[1] != at[1] {
			t.Errorf("mine func[%d] @ = %v, want %v", i, q.Matches[i].At, at)
		}
	}
	// A theirs-only name, and common code outside the conflicts, are not mine.
	if hasNode(q, "side.go::mine#TheirsOnly") || hasNode(q, "side.go::mine#Common") {
		t.Errorf("mine func leaked a non-mine symbol: %v", nodes(q))
	}
	// Nesting mirrors loadFileSymbols: the method hangs off Shared.
	m := query(t, s, map[string]any{"selector": "#'side.go'::mine method", "limit": 5})
	if len(m.Matches) != 1 || m.Matches[0].Node != "side.go::mine#Shared.Help" {
		t.Errorf("mine method: got %v, want [side.go::mine#Shared.Help]", nodes(m))
	}
}

func TestConflictSideTheirsTypeDedups(t *testing.T) {
	s, _ := startSideConflicted(t)
	defer s.close()

	// Shared is declared on both sides; the theirs query returns it once.
	q := query(t, s, map[string]any{"selector": "#'side.go'::theirs type", "limit": 10})
	if len(q.Matches) != 1 {
		t.Fatalf("theirs type: got %v, want exactly one Shared", nodes(q))
	}
	m := q.Matches[0]
	if m.Node != "side.go::theirs#Shared" || m.Class != "type" {
		t.Errorf("theirs type = %s (%s), want side.go::theirs#Shared (type)", m.Node, m.Class)
	}
	if len(m.At) != 2 || m.At[0] != 11 || m.At[1] != 11 {
		t.Errorf("theirs Shared @ = %v, want [11 11] (its disk line)", m.At)
	}
	// The other side's type is not a theirs result.
	if q2 := query(t, s, map[string]any{"selector": "#'side.go'::mine type", "limit": 10}); len(q2.Matches) != 1 || q2.Matches[0].Node != "side.go::mine#Shared" {
		t.Errorf("mine type: got %v, want [side.go::mine#Shared]", nodes(q2))
	}
}

// Side rows carry exactly the keys a merged-file row carries: node,
// type, @ — no file/kind/confidence fields invented for sides.
func TestConflictSideRowShapeMatchesMergedFile(t *testing.T) {
	s, _ := startSideConflicted(t)
	defer s.close()

	raw := func(sel string) []map[string]any {
		r := s.callTool("node_query", map[string]any{"selector": sel, "limit": 10})
		if r.IsError {
			t.Fatalf("%s errored: %s", sel, r.Content[0].Text)
		}
		var payload struct {
			Matches []map[string]any `json:"matches"`
		}
		if err := json.Unmarshal([]byte(r.Content[0].Text), &payload); err != nil {
			t.Fatalf("%s decode: %v", sel, err)
		}
		return payload.Matches
	}
	merged := raw("#'side.go' func") // Common, outside any conflict
	side := raw("#'side.go'::mine func")
	if len(merged) == 0 || len(side) == 0 {
		t.Fatalf("merged=%v side=%v", merged, side)
	}
	keys := func(m map[string]any) map[string]bool {
		out := map[string]bool{}
		for k := range m {
			out[k] = true
		}
		return out
	}
	for _, m := range side {
		node, ok := m["node"].(string)
		if !ok || m["type"] != "func" {
			t.Errorf("side row lacks a side-tagged address/type: %v", m)
		} else if !strings.Contains(node, "::mine#") {
			t.Errorf("side row address %q is not side-tagged ::mine#", node)
		}
		if _, ok := m["@"].([]any); !ok {
			t.Errorf("side row lacks @: %v", m)
		}
		if ks, mk := keys(m), keys(merged[0]); len(ks) != len(mk) {
			t.Errorf("side row keys %v != merged row keys %v", ks, mk)
		} else {
			for k := range ks {
				if !mk[k] {
					t.Errorf("side row has extra key %q not on merged rows: %v", k, m)
				}
			}
		}
	}
}

// The same name declared in two regions of one side mints exactly one
// side-tagged row (first occurrence wins), not one per region.
func TestConflictSideDuplicateAcrossRegionsDedups(t *testing.T) {
	src := "package side\n\n" +
		"<<<<<<< HEAD\n" + // 3
		"type Dup int\n" + // 4
		"func DupFunc() {}\n" + // 5
		"=======\n" + // 6
		"func TheirsOnly() {}\n" + // 7
		">>>>>>> feature/x\n\n" + // 8, 9 blank
		"<<<<<<< HEAD\n" + // 10
		"type Dup int\n" + // 11
		"func DupFunc() {}\n" + // 12
		"=======\n" + // 13
		"func TheirsSecond() {}\n" + // 14
		">>>>>>> other\n" // 15
	s, dir := startModern(t)
	defer s.close()
	if err := os.WriteFile(filepath.Join(dir, "dup.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	qt := query(t, s, map[string]any{"selector": "#'dup.go'::mine type", "limit": 10})
	if len(qt.Matches) != 1 || qt.Matches[0].Node != "dup.go::mine#Dup" || qt.Matches[0].Class != "type" {
		t.Fatalf("mine type: got %v, want exactly one dup.go::mine#Dup (type)", nodes(qt))
	}
	if len(qt.Matches[0].At) != 2 || qt.Matches[0].At[0] != 4 || qt.Matches[0].At[1] != 4 {
		t.Errorf("mine Dup @ = %v, want [4 4] (first region)", qt.Matches[0].At)
	}
	qf := query(t, s, map[string]any{"selector": "#'dup.go'::mine func", "limit": 10})
	if len(qf.Matches) != 1 || qf.Matches[0].Node != "dup.go::mine#DupFunc" || qf.Matches[0].Class != "func" {
		t.Fatalf("mine func: got %v, want exactly one dup.go::mine#DupFunc (func)", nodes(qf))
	}
	if len(qf.Matches[0].At) != 2 || qf.Matches[0].At[0] != 5 || qf.Matches[0].At[1] != 5 {
		t.Errorf("mine DupFunc @ = %v, want [5 5] (first region)", qf.Matches[0].At)
	}
}

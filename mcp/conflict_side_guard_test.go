package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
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

// goldenDecl / goldenRow are the pre-F12 bare-row shape, hand-derived
// from sideSrc and from queryRow/conflictSideNode (node, type, @, in,
// text, ref on side rows; plus sides/mineParses/theirsParses/
// mineDeclares/theirsDeclares on ::conflict rows, and no other keys).
// They are NOT captured from the current tree: a field added, dropped,
// reordered in the declares lists, or re-texted by the side-tree work
// fails DeepEqual against these literals even though a before/after
// snapshot taken on the same tree would agree with itself.
type goldenDecl struct {
	Sym   string `json:"sym"`
	Class string `json:"class"`
}

type goldenRow struct {
	Node           string            `json:"node"`
	Type           string            `json:"type"`
	At             []int             `json:"@"`
	In             string            `json:"in"`
	Text           string            `json:"text"`
	Ref            string            `json:"ref"`
	Sides          map[string]string `json:"sides"`
	MineParses     bool              `json:"mineParses"`
	TheirsParses   bool              `json:"theirsParses"`
	MineDeclares   []goldenDecl      `json:"mineDeclares"`
	TheirsDeclares []goldenDecl      `json:"theirsDeclares"`
}

func assertBareRows(t *testing.T, sel, raw string, want []goldenRow) {
	t.Helper()
	var payload struct {
		Matches []json.RawMessage `json:"matches"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("%s: decode raw payload: %v", sel, err)
	}
	if len(payload.Matches) != len(want) {
		t.Fatalf("%s: got %d bare rows, want %d:\n%s", sel, len(payload.Matches), len(want), raw)
	}
	conflictKeys := map[string]bool{"node": true, "type": true, "@": true, "in": true, "text": true,
		"sides": true, "mineParses": true, "theirsParses": true, "mineDeclares": true, "theirsDeclares": true}
	sideKeys := map[string]bool{"node": true, "type": true, "@": true, "in": true, "text": true, "ref": true}
	for i, rawRow := range payload.Matches {
		var got goldenRow
		if err := json.Unmarshal(rawRow, &got); err != nil {
			t.Fatalf("%s row %d: decode: %v", sel, i, err)
		}
		if !reflect.DeepEqual(got, want[i]) {
			t.Errorf("%s row %d:\n got %+v\nwant %+v", sel, i, got, want[i])
		}
		var keys map[string]any
		if err := json.Unmarshal(rawRow, &keys); err != nil {
			t.Fatalf("%s row %d: decode keys: %v", sel, i, err)
		}
		wantKeys := sideKeys
		if want[i].Type == "::conflict" {
			wantKeys = conflictKeys
		}
		var gotKeys, wantKeyList []string
		for k := range keys {
			gotKeys = append(gotKeys, k)
		}
		for k := range wantKeys {
			wantKeyList = append(wantKeyList, k)
		}
		sort.Strings(gotKeys)
		sort.Strings(wantKeyList)
		if !reflect.DeepEqual(gotKeys, wantKeyList) {
			t.Errorf("%s row %d keys = %v, want exactly %v", sel, i, gotKeys, wantKeyList)
		}
	}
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

	// Pin the bare surface itself, not just its stability: the
	// before snapshots (taken before any descendant query minted a
	// child) must equal the pre-F12 rows derived by hand from
	// sideSrc — see assertBareRows. Both regions report the SAME
	// whole-file mine/theirs declares lists: queryRow calls
	// sideSymbols on the whole reconstruction, not per region.
	mineDeclares := []goldenDecl{
		{Sym: "MineOnly", Class: "func"},
		{Sym: "SharedMine", Class: "func"},
		{Sym: "Shared", Class: "type"},
		{Sym: "Shared.Help", Class: "method"},
		{Sym: "Common", Class: "func"},
		{Sym: "MineSecond", Class: "func"},
	}
	theirsDeclares := []goldenDecl{
		{Sym: "TheirsOnly", Class: "func"},
		{Sym: "SharedMine", Class: "func"},
		{Sym: "Shared", Class: "type"},
		{Sym: "Common", Class: "func"},
		{Sym: "TheirsSecond", Class: "func"},
	}
	assertBareRows(t, "#'side.go'::conflict", before["#'side.go'::conflict"], []goldenRow{
		{
			Node: "side.go@3-12", Type: "::conflict", At: []int{3, 12}, In: "side.go",
			Text:       "<<<<<<< HEAD\nfunc MineOnly() {}\nfunc SharedMine() {}\ntype Shared int\nfunc (Shared) Help() {}\n=======\nfunc TheirsOnly() {}\nfunc SharedMine() {}\ntype Shared string\n>>>>>>> feature/x",
			Sides:      map[string]string{"mine": "HEAD", "theirs": "feature/x"},
			MineParses: true, TheirsParses: true,
			MineDeclares: mineDeclares, TheirsDeclares: theirsDeclares,
		},
		{
			Node: "side.go@16-20", Type: "::conflict", At: []int{16, 20}, In: "side.go",
			Text:       "<<<<<<< HEAD\nfunc MineSecond() {}\n=======\nfunc TheirsSecond() {}\n>>>>>>> other",
			Sides:      map[string]string{"mine": "HEAD", "theirs": "other"},
			MineParses: true, TheirsParses: true,
			MineDeclares: mineDeclares, TheirsDeclares: theirsDeclares,
		},
	})
	assertBareRows(t, "#'side.go'::mine", before["#'side.go'::mine"], []goldenRow{
		{
			Node: "side.go@4-7", Type: "::mine", At: []int{4, 7}, In: "side.go@3-12",
			Text: "func MineOnly() {}\nfunc SharedMine() {}\ntype Shared int\nfunc (Shared) Help() {}", Ref: "HEAD",
		},
		{
			Node: "side.go@17-17", Type: "::mine", At: []int{17, 17}, In: "side.go@16-20",
			Text: "func MineSecond() {}", Ref: "HEAD",
		},
	})
	assertBareRows(t, "#'side.go'::theirs", before["#'side.go'::theirs"], []goldenRow{
		{
			Node: "side.go@9-11", Type: "::theirs", At: []int{9, 11}, In: "side.go@3-12",
			Text: "func TheirsOnly() {}\nfunc SharedMine() {}\ntype Shared string", Ref: "feature/x",
		},
		{
			Node: "side.go@19-19", Type: "::theirs", At: []int{19, 19}, In: "side.go@16-20",
			Text: "func TheirsSecond() {}", Ref: "other",
		},
	})
	// The golden asserts above cover the counts, text and key sets
	// this test previously checked separately.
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

// The diff3Src fixture in conflict_nodes_test.go (cv.go) is a single
// diff3-style conflict: the ||||||| section gives the region a base
// side, which sideSrc (plain two-way markers) never exercises.
// Hand-derived rows below follow the same pre-F12 shape as sideSrc:
// ::conflict gains a "base" entry in sides (and still no baseParses
// key — queryRow reports only mine/theirs parses), while bare ::base
// is an ordinary side row.
func TestConflictBaseBareRowsUnchangedWithSideChildren(t *testing.T) {
	s, _ := startConflicted(t)
	defer s.close()

	sels := []string{
		"#'cv.go'::conflict",
		"#'cv.go'::mine",
		"#'cv.go'::theirs",
		"#'cv.go'::base",
	}
	before := make(map[string]string, len(sels))
	for _, sel := range sels {
		before[sel] = rawQuery(t, s, sel)
	}

	// Precondition: the base side tree really mints a child (at its
	// disk line 8, not its reconstruction line 5), so the bare-row
	// stability below is not vacuous for ::base.
	q := query(t, s, map[string]any{"selector": "#'cv.go'::base func", "limit": 10})
	if len(q.Matches) != 1 || q.Matches[0].Node != "cv.go::base#Pick" ||
		len(q.Matches[0].At) != 2 || q.Matches[0].At[0] != 8 || q.Matches[0].At[1] != 8 {
		t.Fatalf("precondition: ::base func should mint Pick at [8 8]; got %v", nodes(q))
	}
	if q := query(t, s, map[string]any{"selector": "#'cv.go'::mine func", "limit": 10}); len(q.Matches) != 1 || q.Matches[0].Node != "cv.go::mine#Pick" {
		t.Fatalf("precondition: ::mine func should mint Pick; got %v", nodes(q))
	}

	for _, sel := range sels {
		after := rawQuery(t, s, sel)
		if after != before[sel] {
			t.Errorf("%s changed once side children were minted:\nbefore: %s\nafter:  %s", sel, before[sel], after)
		}
		if strings.Contains(after, "::mine#") || strings.Contains(after, "::theirs#") || strings.Contains(after, "::base#") {
			t.Errorf("bare %s leaked a side-tagged child address: %s", sel, after)
		}
	}

	assertBareRows(t, "#'cv.go'::conflict", before["#'cv.go'::conflict"], []goldenRow{
		{
			Node: "cv.go@5-11", Type: "::conflict", At: []int{5, 11}, In: "cv.go",
			Text:       "<<<<<<< HEAD\nfunc Pick() string { return \"ours\" }\n||||||| merged common ancestors\nfunc Pick() string { return \"base\" }\n=======\nfunc Pick() string { return \"theirs\" }\n>>>>>>> feature/x",
			Sides:      map[string]string{"mine": "HEAD", "theirs": "feature/x", "base": "merged common ancestors"},
			MineParses: true, TheirsParses: true,
			MineDeclares:   []goldenDecl{{Sym: "Keep", Class: "func"}, {Sym: "Pick", Class: "func"}, {Sym: "Also", Class: "func"}},
			TheirsDeclares: []goldenDecl{{Sym: "Keep", Class: "func"}, {Sym: "Pick", Class: "func"}, {Sym: "Also", Class: "func"}},
		},
	})
	assertBareRows(t, "#'cv.go'::mine", before["#'cv.go'::mine"], []goldenRow{
		{
			Node: "cv.go@6-6", Type: "::mine", At: []int{6, 6}, In: "cv.go@5-11",
			Text: `func Pick() string { return "ours" }`, Ref: "HEAD",
		},
	})
	assertBareRows(t, "#'cv.go'::theirs", before["#'cv.go'::theirs"], []goldenRow{
		{
			Node: "cv.go@10-10", Type: "::theirs", At: []int{10, 10}, In: "cv.go@5-11",
			Text: `func Pick() string { return "theirs" }`, Ref: "feature/x",
		},
	})
	assertBareRows(t, "#'cv.go'::base", before["#'cv.go'::base"], []goldenRow{
		{
			Node: "cv.go@8-8", Type: "::base", At: []int{8, 8}, In: "cv.go@5-11",
			Text: `func Pick() string { return "base" }`, Ref: "merged common ancestors",
		},
	})
}

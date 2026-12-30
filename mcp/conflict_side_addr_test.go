package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A side-tagged address round-trips: node_query mints
// side.go::mine#MineOnly, node_read returns the symbol's text from the
// mine reconstruction (no markers) with "@" as its on-disk span.
func TestNodeReadMineSideAddressRoundTrips(t *testing.T) {
	s, _ := startSideConflicted(t)
	defer s.close()

	q := query(t, s, map[string]any{"selector": "#'side.go'::mine func", "limit": 10})
	if !hasNode(q, "side.go::mine#MineOnly") {
		t.Fatalf("mine func query should mint side.go::mine#MineOnly; got %v", nodes(q))
	}
	m, isErr := readNode(t, s, map[string]any{"node": "side.go::mine#MineOnly"})
	if isErr {
		t.Fatalf("node_read side.go::mine#MineOnly errored: %+v", m)
	}
	if got := m["text"]; got != "func MineOnly() {}" {
		t.Errorf("side read returns reconstruction text; got %q", got)
	}
	if got := m["node"]; got != "side.go::mine#MineOnly" {
		t.Errorf("side read echoes the side-tagged address; got %v", got)
	}
	at, _ := m["@"].([]any)
	if len(at) != 2 || at[0].(float64) != 4 || at[1].(float64) != 4 {
		t.Errorf("@ should be the disk span [4 4]; got %v", m["@"])
	}

	// Nested: the method hangs off Shared, at disk line 7.
	mm, isErr := readNode(t, s, map[string]any{"node": "side.go::mine#Shared.Help"})
	if isErr {
		t.Fatalf("node_read side.go::mine#Shared.Help errored: %+v", mm)
	}
	if got := mm["text"]; got != "func (Shared) Help() {}" {
		t.Errorf("method read returns reconstruction text; got %q", got)
	}
	if at, _ := mm["@"].([]any); len(at) != 2 || at[0].(float64) != 7 || at[1].(float64) != 7 {
		t.Errorf("method @ should be [7 7]; got %v", mm["@"])
	}

	// Absence: a theirs-only name is not a mine symbol, and must not
	// resolve against the disk bytes (where the chimera index sees it).
	if _, isErr := readNode(t, s, map[string]any{"node": "side.go::mine#TheirsOnly"}); !isErr {
		t.Error("side.go::mine#TheirsOnly must not resolve")
	}
	// Range form: disk span 4-4 maps back to the same reconstruction line.
	mr, isErr := readNode(t, s, map[string]any{"node": "side.go::mine@4-4"})
	if isErr {
		t.Fatalf("node_read side.go::mine@4-4 errored: %+v", mr)
	}
	if got := mr["text"]; got != "func MineOnly() {}" {
		t.Errorf("range side read returns reconstruction text; got %q", got)
	}
}

// node_edit on a side-tagged address is refused before any write:
// reconstruction coordinates must never land on disk bytes. The refusal
// names the conflict and offers accept on a file/range address.
func TestNodeEditTheirsSideAddressRefused(t *testing.T) {
	s, dir := startSideConflicted(t)
	defer s.close()
	before, err := os.ReadFile(filepath.Join(dir, "side.go"))
	if err != nil {
		t.Fatal(err)
	}

	r := s.callTool("node_edit", map[string]any{
		"node":    "side.go::theirs#TheirsOnly",
		"oldText": "func TheirsOnly() {}",
		"newText": "func TheirsOnly() { _ = 1 }",
	})
	if !r.IsError {
		t.Fatalf("edit of a side-tagged address must be refused; got %s", r.Content[0].Text)
	}
	msg := r.Content[0].Text
	if !strings.Contains(msg, `accept:"mine"|"theirs"`) || !strings.Contains(msg, "3-12") {
		t.Errorf("refusal must name the conflict (3-12) and offer accept:\"mine\"|\"theirs\"; got %q", msg)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "side.go")); string(after) != string(before) {
		t.Error("refused side edit must leave the file byte-for-byte unchanged")
	}

	// The legacy resolver must likewise never resolve a side tag
	// against disk bytes.
	if _, err := s.srv.resolveNodeAddr("side.go::theirs#TheirsOnly"); err == nil || !strings.Contains(err.Error(), `accept:"mine"|"theirs"`) {
		t.Errorf("legacy resolveNodeAddr must refuse a side tag with an accept offer; got %v", err)
	}

	// delete:true on a side address is refused the same way.
	r = s.callTool("node_edit", map[string]any{"node": "side.go::theirs#TheirsOnly", "delete": true})
	if !r.IsError {
		t.Fatalf("delete of a side-tagged address must be refused; got %s", r.Content[0].Text)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "side.go")); string(after) != string(before) {
		t.Error("refused side delete must leave the file byte-for-byte unchanged")
	}
}

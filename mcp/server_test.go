package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iodesystems/poly-lsp-mcp/config"
	"github.com/iodesystems/poly-lsp-mcp/internal/jsonrpc"
)

// mcpSession drives a live MCP server through io.Pipe pairs using
// newline-delimited JSON-RPC framing.
type mcpSession struct {
	t       *testing.T
	srv     *Server
	srvIn   *io.PipeWriter
	clientR *json.Decoder
	clientW *io.PipeWriter
	done    chan error
	nextID  int64

	notesMu sync.Mutex
	notes   []jsonrpc.Message

	// Writes go through one goroutine so the test never blocks on them.
	// io.Pipe has no buffer: a Write returns only when the reader has taken
	// every byte. The decoder on either side can return a complete message
	// without reading its trailing newline, so a blocking write left the
	// test waiting on that newline while the server waited to write its
	// reply. Which test hung depended on message size against the decoder's
	// buffer.
	writeOnce sync.Once
	writeQ    chan []byte
	writeDone chan struct{}
}

func startSession(t *testing.T, root string) *mcpSession {
	return startSessionFull(t, root, nil, nil)
}

func startSessionFull(t *testing.T, root string, bs []config.Binding, ss []config.Schema) *mcpSession {
	t.Helper()
	return startSessionWith(t, root, bs, ss, nil)
}

// startSessionWith runs configure on the server before Serve starts, for
// setters that must not race the serving goroutine.
func startSessionWith(t *testing.T, root string, bs []config.Binding, ss []config.Schema, configure func(*Server)) *mcpSession {
	t.Helper()
	reg, err := config.Default().Build()
	if err != nil {
		t.Fatal(err)
	}
	srv := New(reg, root, bs, ss)
	if configure != nil {
		configure(srv)
	}

	sIn, cOut := io.Pipe()
	cIn, sOut := io.Pipe()

	done := make(chan error, 1)
	go func() { done <- srv.Serve(sIn, sOut) }()

	return &mcpSession{
		t:       t,
		srv:     srv,
		srvIn:   cOut,
		clientR: json.NewDecoder(cIn),
		clientW: cOut,
		done:    done,
	}
}

func (s *mcpSession) sendMessage(msg *jsonrpc.Message) {
	s.t.Helper()
	b, err := json.Marshal(msg)
	if err != nil {
		s.t.Fatalf("encode: %v", err)
	}
	s.startWriter()
	s.writeQ <- append(b, '\n')
}

func (s *mcpSession) startWriter() {
	s.writeOnce.Do(func() {
		s.writeQ = make(chan []byte, 64)
		s.writeDone = make(chan struct{})
		go func() {
			defer close(s.writeDone)
			for b := range s.writeQ {
				if _, err := s.clientW.Write(b); err != nil {
					// The server is gone; drain so senders never block.
					for range s.writeQ {
					}
					return
				}
			}
		}()
	})
}

// closeWriter delivers every queued message, then closes the server's input.
func (s *mcpSession) closeWriter() {
	s.startWriter()
	close(s.writeQ)
	<-s.writeDone
	s.clientW.Close()
}

func (s *mcpSession) request(method string, params any) *jsonrpc.Message {
	s.t.Helper()
	id := atomic.AddInt64(&s.nextID, 1)
	rawID, _ := json.Marshal(id)
	var rawParams json.RawMessage
	if params != nil {
		rawParams, _ = json.Marshal(params)
	}
	s.sendMessage(&jsonrpc.Message{
		JSONRPC: "2.0", ID: rawID, Method: method, Params: rawParams,
	})
	// The server pushes unsolicited notifications (binding failures, conflict
	// transitions), which can land ahead of the reply. Set them aside rather
	// than mistaking one for the response.
	for {
		var resp jsonrpc.Message
		if err := s.clientR.Decode(&resp); err != nil {
			s.t.Fatalf("decode response for %s: %v", method, err)
		}
		if len(resp.ID) == 0 && resp.Method != "" {
			s.notesMu.Lock()
			s.notes = append(s.notes, resp)
			s.notesMu.Unlock()
			continue
		}
		if string(resp.ID) != string(rawID) {
			s.t.Fatalf("id mismatch on %s: sent %s got %s", method, rawID, resp.ID)
		}
		return &resp
	}
}

// serverNotes returns the unsolicited notifications seen so far.
func (s *mcpSession) serverNotes(method string) []jsonrpc.Message {
	s.notesMu.Lock()
	defer s.notesMu.Unlock()
	var out []jsonrpc.Message
	for _, n := range s.notes {
		if n.Method == method {
			out = append(out, n)
		}
	}
	return out
}

func (s *mcpSession) notify(method string, params any) {
	s.t.Helper()
	var rawParams json.RawMessage
	if params != nil {
		rawParams, _ = json.Marshal(params)
	}
	s.sendMessage(&jsonrpc.Message{JSONRPC: "2.0", Method: method, Params: rawParams})
}

func (s *mcpSession) close() {
	s.t.Helper()
	s.request("shutdown", nil)
	s.closeWriter()
	// Poll for exit instead of asserting it within one fixed deadline:
	// under full-package load Serve can take longer than 2s to notice
	// the shutdown, but a genuine hang still fails, after a generous
	// bound rather than immediately.
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-poll.C:
		case <-deadline.C:
			s.srvIn.Close()
			s.t.Fatal("MCP server did not exit within 30s")
		}
	}
}

// callTool issues a tools/call request and returns the decoded
// content + isError flag. Most tool tests use this.
type toolResp struct {
	Content []Content `json:"content"`
	IsError bool      `json:"isError"`
}

func (s *mcpSession) callTool(name string, args any) toolResp {
	s.t.Helper()
	resp := s.request("tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	var out toolResp
	if resp.Error != nil {
		s.t.Fatalf("tools/call %s JSON-RPC error: %+v", name, resp.Error)
	}
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		s.t.Fatalf("decode tools/call %s result: %v", name, err)
	}
	return out
}

func polyglotFixture(t *testing.T) string {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	abs, err := filepath.Abs(filepath.Join(filepath.Dir(here), "..", "testdata", "fixtures", "polyglot"))
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// ---- protocol lifecycle ----

func TestInitializeReturnsProtocolVersionAndServerInfo(t *testing.T) {
	s := startSession(t, "")
	defer s.close()

	resp := s.request("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "0.0"},
	})
	if resp.Error != nil {
		t.Fatalf("initialize errored: %+v", resp.Error)
	}
	var got struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools     any `json:"tools"`
			Resources any `json:"resources"`
		} `json:"capabilities"`
		ServerInfo struct {
			Name string `json:"name"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatal(err)
	}
	if got.ProtocolVersion != "2024-11-05" {
		t.Errorf("protocolVersion = %q, want 2024-11-05", got.ProtocolVersion)
	}
	if got.Capabilities.Tools == nil {
		t.Error("tools capability missing")
	}
	// `resources` is surface-dependent (the modern surface serves none), so it
	// is asserted in TestResourcesCapabilityMatchesWhatIsServed rather than
	// here, where the subject is the protocol version and server identity.
	if got.ServerInfo.Name != "poly-lsp-mcp" {
		t.Errorf("serverInfo.name = %q, want poly-lsp-mcp", got.ServerInfo.Name)
	}
}

func TestPreInitMethodsAreRejected(t *testing.T) {
	s := startSession(t, "")
	defer func() {
		s.closeWriter()
		<-s.done
	}()
	resp := s.request("tools/list", nil)
	if resp.Error == nil || resp.Error.Code != -32002 {
		t.Errorf("expected -32002 ServerNotInitialized, got %+v", resp.Error)
	}
}

func TestDoubleInitializeRejected(t *testing.T) {
	s := startSession(t, "")
	defer s.close()
	s.request("initialize", map[string]any{})
	resp := s.request("initialize", map[string]any{})
	if resp.Error == nil || resp.Error.Code != -32600 {
		t.Errorf("expected -32600 InvalidRequest on second init, got %+v", resp.Error)
	}
}

func TestEOFWithoutShutdownReturnsSentinel(t *testing.T) {
	s := startSession(t, "")
	s.closeWriter()
	select {
	case got := <-s.done:
		if !errors.Is(got, ErrExitWithoutShutdown) {
			t.Errorf("Serve returned %v, want ErrExitWithoutShutdown", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return")
	}
}

// ---- tools/list ----

func TestToolsListAdvertisesLegacyNineToolSurface(t *testing.T) {
	s := startSession(t, "")
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	resp := s.request("tools/list", nil)
	var got struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"structure":        false,
		"node_references":  false,
		"node_read":        false,
		"node_edit":        false,
		"node_delete":      false,
		"node_refactor":    false,
		"search":           false,
		"node_rename_file": false,
		"node_query":       false,
	}
	for _, tool := range got.Tools {
		if _, ok := want[tool.Name]; ok {
			want[tool.Name] = true
		} else {
			t.Errorf("unexpected tool in catalog: %q", tool.Name)
		}
		if tool.Description == "" {
			t.Errorf("tool %q has empty description", tool.Name)
		}
		if len(tool.InputSchema) == 0 {
			t.Errorf("tool %q has empty inputSchema", tool.Name)
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("tool %q missing from catalog", name)
		}
	}
}

// TestToolsListAdvertisesThreeToolSurface: the DEFAULT surface (no
// SetLegacyTools call) is the trimmed 3-tool set — this is the whole
// point of the redesign, since tool-definition JSON is re-sent every
// turn by the MCP protocol.
func TestToolsListAdvertisesThreeToolSurface(t *testing.T) {
	s := startSession(t, "")
	defer s.close()
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	resp := s.request("tools/list", nil)
	var got struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"node_query": false,
		"node_read":  false,
		"node_edit":  false,
	}
	for _, tool := range got.Tools {
		if _, ok := want[tool.Name]; ok {
			want[tool.Name] = true
		} else {
			t.Errorf("unexpected tool in modern catalog: %q", tool.Name)
		}
		if tool.Description == "" {
			t.Errorf("tool %q has empty description", tool.Name)
		}
		if len(tool.InputSchema) == 0 {
			t.Errorf("tool %q has empty inputSchema", tool.Name)
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("tool %q missing from modern catalog", name)
		}
	}

	// The 3 legacy resources are gone from the default surface too.
	rresp := s.request("resources/list", nil)
	var rgot struct {
		Resources []struct {
			URI string `json:"uri"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(rresp.Result, &rgot); err != nil {
		t.Fatal(err)
	}
	if len(rgot.Resources) != 0 {
		t.Errorf("expected no resources on the modern surface, got %+v", rgot.Resources)
	}
}

// ---- structure ----

// wireEntry is the polymorphic structure / grouped-match shape: a
// directory carries `dir` + `/`, a file carries `file` + `#`.
// Truncation metadata rides on the root object.
type wireEntry struct {
	Dir   string      `json:"dir"`
	File  string      `json:"file"`
	Lang  string      `json:"lang"`
	Slash []wireEntry `json:"/"`
	Hash  []wireSym   `json:"#"`

	Truncated       bool   `json:"truncated"`
	TruncatedReason string `json:"truncatedReason"`
	TotalNodes      int    `json:"totalNodes"`
	ShownNodes      int    `json:"shownNodes"`
	NodeLimit       int    `json:"nodeLimit"`
	Hint            string `json:"hint"`
}

// wireSym is one symbol / grouped hit: {"sym":…, "class":…, "@":[a,b]}.
type wireSym struct {
	Sym   string `json:"sym"`
	Class string `json:"class"`
	At    []int  `json:"@"`
}

// findFile walks a dir tree for the first file whose basename == base.
func findFile(e wireEntry, base string) *wireEntry {
	if e.File != "" && filepath.Base(e.File) == base {
		out := e
		return &out
	}
	for i := range e.Slash {
		if f := findFile(e.Slash[i], base); f != nil {
			return f
		}
	}
	return nil
}

// findSym returns the symbol with the given dotted sym, or nil.
func findSym(f wireEntry, sym string) *wireSym {
	for i := range f.Hash {
		if f.Hash[i].Sym == sym {
			return &f.Hash[i]
		}
	}
	return nil
}

// anySym reports whether any file anywhere in the tree carries a symbol
// with the given dotted sym.
func anySym(e wireEntry, sym string) bool {
	if findSym(e, sym) != nil {
		return true
	}
	for _, c := range e.Slash {
		if anySym(c, sym) {
			return true
		}
	}
	return false
}

func TestStructureWorkspaceListsTopLevelEntries(t *testing.T) {
	root := polyglotFixture(t)
	s := startSessionFull(t, root, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{"path": ".", "depth": 1})
	if r.IsError {
		t.Fatalf("structure errored: %+v", r.Content)
	}
	var entry wireEntry
	if err := json.Unmarshal([]byte(r.Content[0].Text), &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Dir == "" {
		t.Errorf("root should be a dir shape, got %+v", entry)
	}
	if len(entry.Slash) == 0 {
		t.Fatal("empty workspace listing")
	}
	if findFile(entry, "main.go") == nil {
		t.Errorf("main.go missing from workspace listing: %+v", entry.Slash)
	}
}

func TestStructureFileReturnsFlatSymbolsWithClassAndRange(t *testing.T) {
	root := polyglotFixture(t)
	s := startSessionFull(t, root, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{"path": "main.go", "depth": 1})
	if r.IsError {
		t.Fatalf("structure errored: %+v", r.Content)
	}
	var entry wireEntry
	if err := json.Unmarshal([]byte(r.Content[0].Text), &entry); err != nil {
		t.Fatal(err)
	}
	if entry.File == "" {
		t.Errorf("root should be a file shape, got %+v", entry)
	}
	greet := findSym(entry, "GreetUser")
	if greet == nil {
		t.Fatalf("GreetUser missing from structure: %+v", entry.Hash)
	}
	if greet.Class != "func" {
		t.Errorf("GreetUser class = %q, want func", greet.Class)
	}
	if len(greet.At) != 2 || greet.At[0] < 1 || greet.At[1] < greet.At[0] {
		t.Errorf("GreetUser @ malformed: %+v", greet.At)
	}
	if typ := findSym(entry, "UserID"); typ == nil || typ.Class != "type" {
		t.Errorf("UserID should be class type, got %+v", typ)
	}
}

func TestStructureFileWithoutTreeSitterGrammar(t *testing.T) {
	// YAML has no tree-sitter grammar wired (lexical-only). The
	// fallback returns a single "text" node covering the whole file
	// so agents can node_read / node_edit / node_delete it the same
	// way they would any other node.
	//
	// This used to exercise README.md, which stopped demonstrating the
	// fallback once markdown gained a grammar and started yielding
	// section nodes. The behaviour under test is the FALLBACK, so it
	// moved to a file that still has no grammar rather than being
	// deleted.
	root := polyglotFixture(t)
	s := startSessionFull(t, root, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{"path": "config.yaml"})
	if r.IsError {
		t.Fatalf("config.yaml structure errored: %+v", r.Content)
	}
	var entry wireEntry
	json.Unmarshal([]byte(r.Content[0].Text), &entry)
	if entry.File == "" {
		t.Errorf("root should be a file shape, got %+v", entry)
	}
	if len(entry.Hash) != 1 {
		t.Fatalf("got %d symbols, want 1 text symbol: %+v", len(entry.Hash), entry.Hash)
	}
	tn := entry.Hash[0]
	if tn.Class != "text" || tn.Sym != "" {
		t.Errorf("text fallback shape wrong: %+v", tn)
	}
	if len(tn.At) != 2 || tn.At[0] != 1 || tn.At[1] < 1 {
		t.Errorf("text symbol @ malformed: %+v", tn.At)
	}
}

func TestStructureUnknownExtensionReturnsTextNode(t *testing.T) {
	// Files in extensions poly-lsp-mcp doesn't recognize (Dockerfile,
	// .toml, .env) still surface as text nodes so the agent can
	// edit them.
	dir := t.TempDir()
	path := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(path, []byte("FROM golang:1.26\nCOPY . /app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{"path": "Dockerfile"})
	if r.IsError {
		t.Fatalf("structure errored: %+v", r.Content)
	}
	var entry wireEntry
	json.Unmarshal([]byte(r.Content[0].Text), &entry)
	if len(entry.Hash) != 1 || entry.Hash[0].Class != "text" {
		t.Errorf("expected one text symbol for Dockerfile, got %+v", entry.Hash)
	}
	// Agent reads the whole file via the node address "<file>#" (empty
	// sym addresses the whole file).
	rd := s.callTool("node_read", map[string]any{"node": "Dockerfile#"})
	var payload struct {
		Text string `json:"text"`
	}
	json.Unmarshal([]byte(rd.Content[0].Text), &payload)
	if payload.Text != "FROM golang:1.26\nCOPY . /app\n" {
		t.Errorf("whole-file node_read returned %q, want full Dockerfile body", payload.Text)
	}
}

func TestStructureRejectsNegativeDepth(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{"path": ".", "depth": -1})
	if !r.IsError {
		t.Errorf("expected isError on negative depth, got %+v", r)
	}
}

// TestStructureGrepMatchesIdentifier exercises the symbol-search
// case: grep="UserID" against the polyglot fixture should surface
// the file containing UserID's declaration, with the matching
// node entries retained.
func TestStructureGrepMatchesIdentifier(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{
		"path": ".",
		"grep": "UserID",
	})
	if r.IsError {
		t.Fatalf("structure grep errored: %+v", r.Content)
	}
	var got wireEntry
	json.Unmarshal([]byte(r.Content[0].Text), &got)
	if !anySym(got, "UserID") {
		t.Errorf("grep=UserID didn't surface a matching symbol; tree=%+v", got)
	}
}

// TestStructureGrepMatchesFileBasename: grep="main.go" should keep
// the main.go entry across the workspace tree.
func TestStructureGrepMatchesFileBasename(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{
		"path": ".",
		"grep": `^main\.go$`,
	})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var got wireEntry
	json.Unmarshal([]byte(r.Content[0].Text), &got)
	if findFile(got, "main.go") == nil {
		t.Errorf("expected main.go in pruned tree; got %+v", got)
	}
}

// TestStructureGrepNoMatchReturnsEmpty: a regex that matches nothing
// returns the root entry with no children — not an error.
func TestStructureGrepNoMatchReturnsEmpty(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{
		"path": ".",
		"grep": "DefinitelyNotARealNameAnywhereInThisFixture",
	})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var got wireEntry
	json.Unmarshal([]byte(r.Content[0].Text), &got)
	if len(got.Slash) != 0 {
		t.Errorf("expected no children when grep matches nothing; got %+v", got.Slash)
	}
}

// TestStructureGrepInvalidRegexIsError: malformed regex must surface
// as an error, not return zero results silently.
func TestStructureGrepInvalidRegexIsError(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{
		"path": ".",
		"grep": "[invalid(",
	})
	if !r.IsError {
		t.Errorf("expected isError for invalid regex, got %+v", r)
	}
}

// TestStructureNodeLimitAutoCapEmitsHint: a directory with many
// files should trigger the auto node-count cap and surface the
// truncation metadata so the agent can narrow.
func TestStructureNodeLimitAutoCapEmitsHint(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 400; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%03d.txt", i)), []byte("x\n"), 0o644)
	}
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{"path": "."})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var payload struct {
		Truncated       bool   `json:"truncated"`
		TruncatedReason string `json:"truncatedReason"`
		TotalNodes      int    `json:"totalNodes"`
		ShownNodes      int    `json:"shownNodes"`
		NodeLimit       int    `json:"nodeLimit"`
		Hint            string `json:"hint"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if !payload.Truncated || payload.TruncatedReason != "auto" {
		t.Errorf("expected auto-cap truncation; got %+v", payload)
	}
	if payload.TotalNodes < 400 {
		t.Errorf("totalNodes = %d, want >= 400", payload.TotalNodes)
	}
	if payload.NodeLimit != 250 {
		t.Errorf("nodeLimit = %d, want 250 (default)", payload.NodeLimit)
	}
	if payload.ShownNodes > payload.NodeLimit {
		t.Errorf("shownNodes %d exceeds nodeLimit %d", payload.ShownNodes, payload.NodeLimit)
	}
	if payload.Hint == "" {
		t.Errorf("hint missing on auto-cap")
	}
}

// TestStructureNodeLimitExplicit: when the agent passes nodeLimit,
// the reason flips from "auto" to "nodeLimit" so the agent knows
// they were in control.
func TestStructureNodeLimitExplicit(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 30; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d.txt", i)), []byte("x"), 0o644)
	}
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{
		"path":      ".",
		"nodeLimit": 5,
	})
	var payload struct {
		Truncated       bool   `json:"truncated"`
		TruncatedReason string `json:"truncatedReason"`
		TotalNodes      int    `json:"totalNodes"`
		Hint            string `json:"hint"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if payload.TruncatedReason != "nodeLimit" {
		t.Errorf("reason = %q, want nodeLimit", payload.TruncatedReason)
	}
	if !strings.Contains(payload.Hint, "nodeLimit") {
		t.Errorf("hint should mention nodeLimit; got %q", payload.Hint)
	}
}

// TestStructureUnderLimitNoTruncation: small directories return
// without truncation metadata polluting the payload.
func TestStructureUnderLimitNoTruncation(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("x"), 0o644)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("structure", map[string]any{"path": "."})
	var payload struct {
		Truncated bool   `json:"truncated"`
		Hint      string `json:"hint"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if payload.Truncated {
		t.Errorf("small tree should not be truncated; got %+v", payload)
	}
	if payload.Hint != "" {
		t.Errorf("no hint expected on small tree; got %q", payload.Hint)
	}
}

// ---- search ----

// TestSearchFindsAcrossFiles exercises the search tool's primary job:
// regex over file contents, sorted hits with positions.
func TestSearchFindsAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	for path, body := range map[string]string{
		"a.go":     "package main\n// TODO: clean this up\nfunc foo() {}\n",
		"sub/b.go": "package sub\n// TODO(carl): another\n",
		"c.md":     "# Header\n\nTODO write docs\n",
	} {
		full := filepath.Join(dir, path)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(body), 0o644)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("search", map[string]any{"pattern": "TODO"})
	if r.IsError {
		t.Fatalf("search errored: %+v", r.Content)
	}
	var payload struct {
		TotalMatches int             `json:"totalMatches"`
		Matches      []wireFileMatch `json:"matches"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if payload.TotalMatches != 3 {
		t.Errorf("totalMatches = %d, want 3", payload.TotalMatches)
	}
	for _, m := range payload.Matches {
		for _, h := range m.Hash {
			if h.Class != "match" {
				t.Errorf("hit class = %q, want match", h.Class)
			}
			if h.Col < 1 {
				t.Errorf("bad col: %+v", h)
			}
			if !strings.Contains(h.Text, "TODO") {
				t.Errorf("text %q missing TODO", h.Text)
			}
		}
	}
}

// wireFileMatch is the grouped search / references shape:
// {"file":…, "lang":…, "#":[ {sym,class,@,col,text,before,after} ]}.
type wireFileMatch struct {
	File string `json:"file"`
	Lang string `json:"lang"`
	Hash []struct {
		Sym    string   `json:"sym"`
		Class  string   `json:"class"`
		At     []int    `json:"@"`
		Col    int      `json:"col"`
		Text   string   `json:"text"`
		Before []string `json:"before"`
		After  []string `json:"after"`
	} `json:"#"`
}

// TestSearchGlobFilter scopes the walk by basename pattern.
func TestSearchGlobFilter(t *testing.T) {
	dir := t.TempDir()
	for path, body := range map[string]string{
		"a.go": "TODO go\n",
		"b.py": "TODO py\n",
		"c.md": "TODO md\n",
	} {
		os.WriteFile(filepath.Join(dir, path), []byte(body), 0o644)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("search", map[string]any{
		"pattern": "TODO",
		"glob":    "*.go",
	})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var payload struct {
		TotalMatches int             `json:"totalMatches"`
		Matches      []wireFileMatch `json:"matches"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if payload.TotalMatches != 1 || len(payload.Matches) != 1 || payload.Matches[0].File != "a.go" {
		t.Errorf("glob didn't restrict to *.go: %+v", payload)
	}
}

// TestSearchLimitOverflowReported makes sure droppedMatches surfaces
// the overflow count.
func TestSearchLimitOverflowReported(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("X\nX\nX\nX\nX\n"), 0o644)

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("search", map[string]any{
		"pattern": "X",
		"limit":   2,
	})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var payload struct {
		TotalMatches   int `json:"totalMatches"`
		DroppedMatches int `json:"droppedMatches"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if payload.TotalMatches != 2 {
		t.Errorf("totalMatches = %d, want 2", payload.TotalMatches)
	}
	if payload.DroppedMatches != 3 {
		t.Errorf("droppedMatches = %d, want 3", payload.DroppedMatches)
	}
}

// TestSearchContextLines verifies the optional context-window field
// is populated when requested.
func TestSearchContextLines(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"),
		[]byte("line 1\nline 2\nMATCH\nline 4\nline 5\n"), 0o644)

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("search", map[string]any{
		"pattern":      "MATCH",
		"contextLines": 2,
	})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var payload struct {
		Matches []wireFileMatch `json:"matches"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if len(payload.Matches) != 1 || len(payload.Matches[0].Hash) != 1 {
		t.Fatalf("want 1 match, got %+v", payload.Matches)
	}
	h := payload.Matches[0].Hash[0]
	if len(h.Before) != 2 || len(h.After) != 2 {
		t.Errorf("Before/After = %+v / %+v", h.Before, h.After)
	}
}

// TestSearchEmptyPatternIsError + TestSearchInvalidRegexIsError —
// the agent should hear about bad input clearly.
func TestSearchEmptyPatternIsError(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("search", map[string]any{})
	if !r.IsError {
		t.Errorf("expected isError for empty pattern, got %+v", r)
	}
}

func TestSearchInvalidRegexIsError(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("search", map[string]any{"pattern": "[invalid("})
	if !r.IsError {
		t.Errorf("expected isError for invalid regex, got %+v", r)
	}
}

// ---- node_references ----

func TestNodeReferencesByIdentifierRange(t *testing.T) {
	root := polyglotFixture(t)
	s := startSessionFull(t, root, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	// Address the identifier directly via the node "<file>#<sym>".
	r := s.callTool("node_references", map[string]any{"node": "main.go#UserID"})
	if r.IsError {
		t.Fatalf("node_references errored: %+v", r.Content)
	}
	var payload struct {
		Matches []wireFileMatch `json:"matches"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	total := 0
	for _, m := range payload.Matches {
		for _, h := range m.Hash {
			total++
			if h.Sym != "UserID" {
				t.Errorf("hit sym = %q, want UserID", h.Sym)
			}
		}
	}
	if total < 5 {
		t.Errorf("got %d UserID refs, want >= 5 across polyglot", total)
	}
}

func TestNodeReferencesIncludesAtRefMarker(t *testing.T) {
	// Comment markers in a .go file: tree-sitter doesn't index inside
	// comments, so without the universal scanner the .go file would
	// have zero hits for these names. The scanner adds:
	//   @see Foo  → comment-confidence site
	//   @ref Bar  → declared-confidence site
	// Both should surface via node_references when queried from the
	// peer file that defines the target name.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package main\n\n// @see TsHelper for the frontend impl.\n// @ref types.ts:SharedType\nfunc DoStuff() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "types.ts"),
		[]byte("export const TsHelper = 1;\nexport type SharedType = string;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	// Reference confidence is carried in each hit's `class`.
	r := s.callTool("node_references", map[string]any{"node": "types.ts#TsHelper"})
	if r.IsError {
		t.Fatalf("node_references TsHelper errored: %+v", r.Content)
	}
	if !refHasClassInFile(r.Content[0].Text, "main.go", "comment") {
		t.Errorf("expected comment-confidence hit in main.go for TsHelper (from @see); got %s", r.Content[0].Text)
	}

	// SharedType: the @ref site in main.go must show up as declared.
	r2 := s.callTool("node_references", map[string]any{"node": "types.ts#SharedType"})
	if r2.IsError {
		t.Fatalf("node_references SharedType errored: %+v", r2.Content)
	}
	if !refHasClassInFile(r2.Content[0].Text, "main.go", "declared") {
		t.Errorf("expected declared-confidence hit in main.go for SharedType (from @ref); got %s", r2.Content[0].Text)
	}
}

// refHasClassInFile reports whether a grouped node_references payload has
// a hit in the given file basename with the given class (confidence).
func refHasClassInFile(payloadJSON, fileBase, class string) bool {
	var payload struct {
		Matches []wireFileMatch `json:"matches"`
	}
	json.Unmarshal([]byte(payloadJSON), &payload)
	for _, m := range payload.Matches {
		if filepath.Base(m.File) != fileBase {
			continue
		}
		for _, h := range m.Hash {
			if h.Class == class {
				return true
			}
		}
	}
	return false
}

func TestNodeReferencesEmptyRangeIsError(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	// Zero-width range (same start and end position) — empty text.
	r := s.callTool("node_references", map[string]any{
		"file":      "main.go",
		"startLine": 1, "startCol": 1,
		"endLine": 1, "endCol": 1,
	})
	if !r.IsError {
		t.Errorf("expected isError on zero-width range, got %+v", r)
	}
}

// ---- node_read / node_edit / node_delete ----

func TestNodeReadReturnsExactText(t *testing.T) {
	dir := t.TempDir()
	body := "package main\n\nfunc Foo() {\n\treturn\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_read", map[string]any{
		"file":      "main.go",
		"startLine": 3, "startCol": 1,
		"endLine": 5, "endCol": 2,
	})
	if r.IsError {
		t.Fatalf("node_read errored: %+v", r.Content)
	}
	var payload struct {
		Text string `json:"text"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	want := "func Foo() {\n\treturn\n}"
	if payload.Text != want {
		t.Errorf("text = %q, want %q", payload.Text, want)
	}
}

// TestNodeReadWholeFile exercises the {file} shape: no positions →
// entire contents, replaces the agent's read_file shim.
func TestNodeReadWholeFile(t *testing.T) {
	dir := t.TempDir()
	body := "line one\nline two\nline three\n"
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_read", map[string]any{"file": "a.txt"})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var payload struct {
		Text string `json:"text"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if payload.Text != body {
		t.Errorf("text = %q, want %q", payload.Text, body)
	}
}

// TestNodeReadLinePreview exercises the {file, line, offset?, limit?}
// shape — sed -n equivalent.
func TestNodeReadLinePreview(t *testing.T) {
	dir := t.TempDir()
	// 10 lines numbered 1..10
	body := ""
	for i := 1; i <= 10; i++ {
		body += fmt.Sprintf("line %d\n", i)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	t.Run("line + limit", func(t *testing.T) {
		r := s.callTool("node_read", map[string]any{
			"file":  "a.txt",
			"line":  3,
			"limit": 2,
		})
		if r.IsError {
			t.Fatalf("errored: %+v", r.Content)
		}
		var payload struct {
			StartLine int    `json:"startLine"`
			EndLine   int    `json:"endLine"`
			Text      string `json:"text"`
		}
		json.Unmarshal([]byte(r.Content[0].Text), &payload)
		if payload.Text != "line 3\nline 4" {
			t.Errorf("text = %q", payload.Text)
		}
		if payload.StartLine != 3 || payload.EndLine != 4 {
			t.Errorf("returned range = %d..%d, want 3..4", payload.StartLine, payload.EndLine)
		}
	})

	t.Run("line + offset", func(t *testing.T) {
		r := s.callTool("node_read", map[string]any{
			"file":   "a.txt",
			"line":   2,
			"offset": 3,
			"limit":  1,
		})
		if r.IsError {
			t.Fatalf("errored: %+v", r.Content)
		}
		var payload struct {
			Text string `json:"text"`
		}
		json.Unmarshal([]byte(r.Content[0].Text), &payload)
		if payload.Text != "line 5" {
			t.Errorf("text = %q, want \"line 5\" (line=2 + offset=3 = 5)", payload.Text)
		}
	})

	t.Run("line past EOF returns empty", func(t *testing.T) {
		r := s.callTool("node_read", map[string]any{
			"file": "a.txt",
			"line": 100,
		})
		if r.IsError {
			t.Fatalf("errored: %+v", r.Content)
		}
		var payload struct {
			Text string `json:"text"`
		}
		json.Unmarshal([]byte(r.Content[0].Text), &payload)
		if payload.Text != "" {
			t.Errorf("text past EOF = %q, want empty", payload.Text)
		}
	})

	t.Run("line + default limit", func(t *testing.T) {
		// Default limit 50 with file of only 10 lines → return rest.
		r := s.callTool("node_read", map[string]any{
			"file": "a.txt",
			"line": 7,
		})
		if r.IsError {
			t.Fatalf("errored: %+v", r.Content)
		}
		var payload struct {
			Text string `json:"text"`
		}
		json.Unmarshal([]byte(r.Content[0].Text), &payload)
		// Trailing newline preserved because we read through EOF and
		// the source ends with \n.
		if payload.Text != "line 7\nline 8\nline 9\nline 10\n" {
			t.Errorf("text = %q", payload.Text)
		}
	})
}

// TestNodeReadAutoCapHintGuidesWidening: when a whole-file read hits the
// auto char-cap, the hint must steer the agent to the EFFICIENT options
// (widen with lineLimit=<totalLines>, or target with search) rather than
// only "continue" — otherwise the agent pages chunk-by-chunk, one tool
// call per slice, burning turns to read a single file.
func TestNodeReadAutoCapHintGuidesWidening(t *testing.T) {
	dir := t.TempDir()
	var body strings.Builder
	for i := 1; i <= 400; i++ {
		fmt.Fprintf(&body, "line %d of the source file\n", i) // well over the ~2k cap
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_read", map[string]any{"file": "big.txt"})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var payload struct {
		Truncated       bool   `json:"truncated"`
		TruncatedReason string `json:"truncatedReason"`
		TotalLines      int    `json:"totalLines"`
		Hint            string `json:"hint"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if !payload.Truncated || payload.TruncatedReason != "auto" {
		t.Fatalf("expected auto-cap truncation; got %+v", payload)
	}
	for _, want := range []string{
		fmt.Sprintf("lineLimit=%d", payload.TotalLines), // widen to the whole file
		"search tool", // target instead of read-all
		"startLine=",  // paging fallback still offered
	} {
		if !strings.Contains(payload.Hint, want) {
			t.Errorf("auto-cap hint missing %q; got: %s", want, payload.Hint)
		}
	}
}

// TestNodeEditCreateFile exercises the {file, newText} no-range
// shape against a path that doesn't exist yet.
func TestNodeEditCreateFile(t *testing.T) {
	dir := t.TempDir()
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_edit", map[string]any{
		"file":    "new/sub/file.txt",
		"newText": "hello world\n",
	})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var payload struct {
		Created      bool `json:"created"`
		BytesAdded   int  `json:"bytesAdded"`
		BytesRemoved int  `json:"bytesRemoved"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if !payload.Created {
		t.Errorf("expected created=true, got %+v", payload)
	}
	got, err := os.ReadFile(filepath.Join(dir, "new/sub/file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello world\n" {
		t.Errorf("file contents = %q", got)
	}
}

// TestNodeEditOverwriteFile uses {file, newText} on an existing file
// — full-contents rewrite.
func TestNodeEditOverwriteFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("old contents\n"), 0o600)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_edit", map[string]any{
		"file":    "a.txt",
		"newText": "new contents\n",
	})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
	if string(got) != "new contents\n" {
		t.Errorf("file = %q", got)
	}
	// Mode should be preserved across the overwrite.
	info, _ := os.Stat(filepath.Join(dir, "a.txt"))
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want 0600", info.Mode().Perm())
	}
}

// TestNodeEditEmptyNewTextWholeFileOverwriteIsError guards against the
// destructive-empty-overwrite failure mode: {file, newText:""} (or
// newText absent) with no range must be REJECTED rather than
// truncating the file to zero bytes. This was observed in practice —
// an unrecognized field name resolved to an empty newText and
// silently blanked a file.
func TestNodeEditEmptyNewTextWholeFileOverwriteIsError(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("keep me\n"), 0o644)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	cases := []map[string]any{
		{"file": "a.txt", "newText": ""},
		{"file": "a.txt"}, // newText absent entirely
	}
	for _, c := range cases {
		r := s.callTool("node_edit", c)
		if !r.IsError {
			t.Errorf("expected isError for %+v (empty whole-file overwrite), got %+v", c, r)
		}
		got, err := os.ReadFile(filepath.Join(dir, "a.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "keep me\n" {
			t.Errorf("file was modified despite rejected empty overwrite: %q", got)
		}
	}
}

// TestNodeEditDiff exercises the {file, diff} shape on a multi-hunk
// unified diff.
func TestNodeEditDiff(t *testing.T) {
	dir := t.TempDir()
	orig := "alpha\nbravo\ncharlie\ndelta\necho\n"
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte(orig), 0o644)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	diff := "@@ -1,1 +1,1 @@\n-alpha\n+ALPHA\n@@ -4,1 +4,1 @@\n-delta\n+DELTA\n"
	r := s.callTool("node_edit", map[string]any{
		"file": "a.txt",
		"diff": diff,
	})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
	if string(got) != "ALPHA\nbravo\ncharlie\nDELTA\necho\n" {
		t.Errorf("file = %q", got)
	}
}

// TestNodeEditDiffContextMismatchIsError: a stale patch surfaces a
// clear error so the agent regenerates.
func TestNodeEditDiffContextMismatchIsError(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\nbravo\n"), 0o644)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	diff := "@@ -1,2 +1,2 @@\n-NOT REAL\n+changed\n bravo\n"
	r := s.callTool("node_edit", map[string]any{
		"file": "a.txt",
		"diff": diff,
	})
	if !r.IsError {
		t.Errorf("expected isError on context mismatch, got %+v", r)
	}
}

// TestNodeEditDiffAmbiguousContextIsGuidedError: a diff hunk whose
// context matches 2+ locations must NOT apply (no guessing), must
// leave the file untouched, and must return an actionable error —
// every matching line number, plus a steer toward re-issuing as a
// precise range edit (startLine/endLine), the shape an LLM gets right
// without header line-arithmetic.
func TestNodeEditDiffAmbiguousContextIsGuidedError(t *testing.T) {
	dir := t.TempDir()
	orig := "same\nfiller\nsame\nfiller\nsame\n"
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte(orig), 0o644)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	// Header claims line 99 — doesn't disambiguate any of the 3 real
	// "same" matches (lines 1, 3, 5).
	diff := "@@ -99,1 +99,1 @@\n-same\n+CHANGED\n"
	r := s.callTool("node_edit", map[string]any{
		"file": "a.txt",
		"diff": diff,
	})
	if !r.IsError {
		t.Fatalf("expected isError on ambiguous context, got %+v", r)
	}
	msg := r.Content[0].Text
	for _, want := range []string{"1", "3", "5", "startLine", "endLine"} {
		if !strings.Contains(msg, want) {
			t.Errorf("expected error to mention %q, got: %s", want, msg)
		}
	}

	got, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != orig {
		t.Errorf("file modified despite ambiguous/rejected diff: got %q, want %q", got, orig)
	}
}

// TestNodeEditMixedShapesIsError: rejecting conflicting input shapes.
func TestNodeEditMixedShapesIsError(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi\n"), 0o644)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	cases := []map[string]any{
		{"file": "a.txt", "diff": "stuff", "startLine": 1, "startCol": 1, "endLine": 1, "endCol": 1},
		{"file": "a.txt", "diff": "stuff", "newText": "hi"},
	}
	for _, c := range cases {
		r := s.callTool("node_edit", c)
		if !r.IsError {
			t.Errorf("expected isError for %+v, got %+v", c, r)
		}
	}
}

// TestNodeReadAutoCapEmitsHint: a file larger than the auto-cap
// triggers truncatedReason="auto" + totals + hint when the agent
// didn't specify any limit.
func TestNodeReadAutoCapEmitsHint(t *testing.T) {
	dir := t.TempDir()
	// 300 lines × ~20 chars each ≈ 6000 chars — well past the 2k
	// budget so the auto-cap fires.
	var buf strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&buf, "this is line %d of the file\n", i)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(buf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_read", map[string]any{"file": "big.txt"})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var payload struct {
		Truncated       bool   `json:"truncated"`
		TruncatedReason string `json:"truncatedReason"`
		Hint            string `json:"hint"`
		TotalLines      int    `json:"totalLines"`
		TotalChars      int    `json:"totalChars"`
		MaxLineLength   int    `json:"maxLineLength"`
		StartLine       int    `json:"startLine"`
		EndLine         int    `json:"endLine"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if !payload.Truncated || payload.TruncatedReason != "auto" {
		t.Errorf("expected auto-cap truncation; got %+v", payload)
	}
	if payload.TotalLines != 300 {
		t.Errorf("totalLines = %d, want 300", payload.TotalLines)
	}
	if payload.Hint == "" {
		t.Errorf("hint missing on auto-cap")
	}
	if payload.EndLine >= payload.TotalLines {
		t.Errorf("endLine %d should be less than totalLines on auto-cap", payload.EndLine)
	}
}

// TestNodeReadUserLimitEmitsLimitReason: when the agent set lineLimit
// explicitly, the truncation reason reflects that (not "auto") and
// the hint still tells them how to continue.
func TestNodeReadUserLimitEmitsLimitReason(t *testing.T) {
	dir := t.TempDir()
	var buf strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&buf, "line %d\n", i)
	}
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte(buf.String()), 0o644)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_read", map[string]any{
		"file":      "a.txt",
		"lineLimit": 3,
	})
	var payload struct {
		Truncated       bool   `json:"truncated"`
		TruncatedReason string `json:"truncatedReason"`
		Hint            string `json:"hint"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if payload.TruncatedReason != "lineLimit" {
		t.Errorf("reason = %q, want lineLimit", payload.TruncatedReason)
	}
	if !strings.Contains(payload.Hint, "startLine=4") {
		t.Errorf("hint should suggest startLine=4 to continue; got %q", payload.Hint)
	}
}

// TestNodeReadLineLengthTruncation: lineLength clips long lines and
// reports it.
func TestNodeReadLineLengthTruncation(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"),
		[]byte("short\n"+strings.Repeat("X", 500)+"\nalso short\n"), 0o644)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_read", map[string]any{
		"file":       "a.txt",
		"lineLimit":  10,
		"lineLength": 20,
	})
	var payload struct {
		Truncated       bool   `json:"truncated"`
		TruncatedReason string `json:"truncatedReason"`
		Text            string `json:"text"`
		MaxLineLength   int    `json:"maxLineLength"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if payload.TruncatedReason != "lineLength" {
		t.Errorf("reason = %q, want lineLength", payload.TruncatedReason)
	}
	if !strings.Contains(payload.Text, "…") {
		t.Errorf("expected ellipsis on truncated long line; got %q", payload.Text)
	}
	if payload.MaxLineLength != 500 {
		t.Errorf("maxLineLength = %d, want 500", payload.MaxLineLength)
	}
}

// TestNodeReadStartLineOnly: agent passes only startLine, expects
// auto-cap from that line forward.
func TestNodeReadStartLineOnly(t *testing.T) {
	dir := t.TempDir()
	var buf strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&buf, "line %d\n", i)
	}
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte(buf.String()), 0o644)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_read", map[string]any{
		"file":      "a.txt",
		"startLine": 5,
	})
	var payload struct {
		StartLine int    `json:"startLine"`
		EndLine   int    `json:"endLine"`
		Text      string `json:"text"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if payload.StartLine != 5 || payload.EndLine != 10 {
		t.Errorf("startLine/endLine = %d..%d, want 5..10", payload.StartLine, payload.EndLine)
	}
	if !strings.HasPrefix(payload.Text, "line 5\n") {
		t.Errorf("text should start at line 5; got %q", payload.Text)
	}
}

// TestNodeReadMixedShapesIsError: can't combine line-based caps
// (lineLimit / lineLength) with the byte-precise range form.
func TestNodeReadMixedShapesIsError(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi\n"), 0o644)
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_read", map[string]any{
		"file":      "a.txt",
		"lineLimit": 1,
		"startLine": 1, "startCol": 1, "endLine": 1, "endCol": 2,
	})
	if !r.IsError {
		t.Errorf("expected isError when both shapes set, got %+v", r)
	}
}

func TestNodeEditRewritesFileAtomicallyAndRefreshesIndex(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainPath,
		[]byte("package main\n\nfunc Original() {}\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	// Sanity: Original is in the structure.
	sr := s.callTool("structure", map[string]any{"path": "main.go"})
	var f wireEntry
	json.Unmarshal([]byte(sr.Content[0].Text), &f)
	if findSym(f, "Original") == nil {
		t.Fatal("Original missing from initial structure")
	}

	// Rewrite the function via node addressing — the node resolves to
	// the whole DECL range for node_edit.
	r := s.callTool("node_edit", map[string]any{
		"node":    "main.go#Original",
		"newText": "func Updated() {}",
	})
	if r.IsError {
		t.Fatalf("node_edit errored: %+v", r.Content)
	}

	got, _ := os.ReadFile(mainPath)
	if !strings.Contains(string(got), "Updated") {
		t.Errorf("file after edit missing Updated:\n%s", got)
	}
	if strings.Contains(string(got), "Original") {
		t.Errorf("file still contains Original:\n%s", got)
	}

	// Mode preserved.
	info, _ := os.Stat(mainPath)
	if info.Mode().Perm() != 0o755 {
		t.Errorf("file mode = %o, want 0755", info.Mode().Perm())
	}

	// Index auto-refreshed: structure now shows Updated, not Original.
	sr = s.callTool("structure", map[string]any{"path": "main.go"})
	json.Unmarshal([]byte(sr.Content[0].Text), &f)
	if findSym(f, "Updated") == nil || findSym(f, "Original") != nil {
		t.Errorf("structure after edit didn't refresh: %+v", f.Hash)
	}

	// No multiplex manager attached in this session: the response
	// must signal diagnosticsAvailable=false (and never silently
	// claim "no errors").
	var payload struct {
		DiagnosticsAvailable bool `json:"diagnosticsAvailable"`
		DiagnosticsTimedOut  bool `json:"diagnosticsTimedOut"`
		Diagnostics          []struct {
			Message string `json:"message"`
		} `json:"diagnostics"`
	}
	if err := json.Unmarshal([]byte(r.Content[0].Text), &payload); err != nil {
		t.Fatalf("decode node_edit response: %v", err)
	}
	if payload.DiagnosticsAvailable {
		t.Errorf("diagnosticsAvailable=true without a manager; want false")
	}
	if len(payload.Diagnostics) != 0 {
		t.Errorf("diagnostics non-empty without manager: %+v", payload.Diagnostics)
	}
}

func TestNodeDeleteRemovesRange(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainPath, []byte("AXB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_delete", map[string]any{
		"file":      "main.go",
		"startLine": 1, "startCol": 2,
		"endLine": 1, "endCol": 3,
	})
	if r.IsError {
		t.Fatalf("node_delete errored: %+v", r.Content)
	}
	got, _ := os.ReadFile(mainPath)
	if string(got) != "AB\n" {
		t.Errorf("after delete = %q, want %q", got, "AB\n")
	}
}

// TestNodeDeleteWholeFile uses the {file} no-range shape to remove
// the file from disk.
func TestNodeDeleteWholeFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "doomed.txt")
	if err := os.WriteFile(path, []byte("bye\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_delete", map[string]any{"file": "doomed.txt"})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	var payload struct {
		Deleted      bool  `json:"deleted"`
		BytesRemoved int64 `json:"bytesRemoved"`
	}
	json.Unmarshal([]byte(r.Content[0].Text), &payload)
	if !payload.Deleted || payload.BytesRemoved != 4 {
		t.Errorf("payload = %+v", payload)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("file still exists after whole-file delete: %v", err)
	}
}

// TestNodeDeleteWholeFileMissingIsError: deleting a path that
// doesn't exist surfaces an error instead of silent success.
func TestNodeDeleteWholeFileMissingIsError(t *testing.T) {
	dir := t.TempDir()
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_delete", map[string]any{"file": "no-such.txt"})
	if !r.IsError {
		t.Errorf("expected isError for missing file, got %+v", r)
	}
}

// TestNodeDeleteWholeFileDirectoryIsError: rejecting whole-file
// delete on a directory (we don't recurse).
func TestNodeDeleteWholeFileDirectoryIsError(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_delete", map[string]any{"file": "sub"})
	if !r.IsError {
		t.Errorf("expected isError for directory, got %+v", r)
	}
}

// ---- node_refactor ----

type refactorResult struct {
	Kind         string        `json:"kind"`
	OldName      string        `json:"oldName"`
	NewName      string        `json:"newName"`
	FilesChanged int           `json:"filesChanged"`
	Results      []applyResult `json:"results"`
}

func TestNodeRefactorRenameAcrossLanguages(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.go")
	helperPath := filepath.Join(dir, "helper.go")
	if err := os.WriteFile(mainPath,
		[]byte("package main\n\ntype UserID int\n\nfunc f(id UserID) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helperPath,
		[]byte("package main\n\nfunc g(x UserID) UserID { return x }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"node":    "main.go#UserID",
		"kind":    "rename",
		"newName": "PersonID",
	})
	if r.IsError {
		t.Fatalf("node_refactor errored: %+v", r.Content)
	}
	var result refactorResult
	json.Unmarshal([]byte(r.Content[0].Text), &result)
	if result.Kind != "rename" || result.OldName != "UserID" || result.NewName != "PersonID" {
		t.Errorf("result header wrong: %+v", result)
	}
	if result.FilesChanged != 2 {
		t.Errorf("filesChanged = %d, want 2", result.FilesChanged)
	}
	// Files on disk reflect the rename.
	mainAfter, _ := os.ReadFile(mainPath)
	helperAfter, _ := os.ReadFile(helperPath)
	if strings.Contains(string(mainAfter), "UserID") || strings.Contains(string(helperAfter), "UserID") {
		t.Errorf("UserID still present:\nmain.go: %s\nhelper.go: %s", mainAfter, helperAfter)
	}
}

func TestNodeRefactorMissingKindIsError(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"file":      "main.go",
		"startLine": 6, "startCol": 6,
		"endLine": 6, "endCol": 12,
		// no kind and no refactor
	})
	if !r.IsError {
		t.Errorf("expected isError on missing kind/refactor, got %+v", r)
	}
}

// TestNodeRefactorNestedShapeRenameIsEquivalent verifies the new
// refactor:{rename: ...} shape produces the same result as the
// legacy kind=rename, newName=... shape.
func TestNodeRefactorNestedShapeRenameIsEquivalent(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainPath,
		[]byte("package main\n\ntype UserID int\n\nvar u UserID = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"node": "main.go#UserID",
		"refactor": map[string]any{
			"rename": "PersonID",
		},
	})
	if r.IsError {
		t.Fatalf("nested-shape rename errored: %+v", r.Content)
	}
	var result refactorResult
	json.Unmarshal([]byte(r.Content[0].Text), &result)
	if result.OldName != "UserID" || result.NewName != "PersonID" {
		t.Errorf("result header wrong: %+v", result)
	}
	got, _ := os.ReadFile(mainPath)
	if strings.Contains(string(got), "UserID") {
		t.Errorf("UserID still present after nested-shape rename: %s", got)
	}
	if !strings.Contains(string(got), "PersonID") {
		t.Errorf("PersonID missing after nested-shape rename: %s", got)
	}
}

// TestNodeRefactorConflictingShapesIsError makes sure callers don't
// pass kind=rename, newName=X AND refactor:{rename: Y} with disagreeing
// names — that ambiguity is rejected.
func TestNodeRefactorConflictingShapesIsError(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"file":      "main.go",
		"startLine": 6, "startCol": 6,
		"endLine": 6, "endCol": 12,
		"kind":     "rename",
		"newName":  "X",
		"refactor": map[string]any{"rename": "Y"},
	})
	if !r.IsError {
		t.Errorf("expected isError on conflicting names, got %+v", r)
	}
}

// TestNodeRefactorSignatureChangeParams rewrites a Go function's
// parameter list via the nested refactor shape and verifies the
// declaration on disk reflects the new params.
func TestNodeRefactorSignatureChangeParams(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.go")
	src := "package main\n\nfunc Greet(name string) string {\n\treturn name\n}\n"
	if err := os.WriteFile(mainPath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"node": "main.go#Greet",
		"refactor": map[string]any{
			"params": []map[string]any{
				{"name": "name", "type": "string"},
				{"name": "age", "type": "int"},
			},
		},
	})
	if r.IsError {
		t.Fatalf("signature refactor errored: %+v", r.Content)
	}
	got, _ := os.ReadFile(mainPath)
	if !strings.Contains(string(got), "func Greet(name string, age int) string") {
		t.Errorf("declaration not rewritten:\n%s", got)
	}
}

// TestNodeRefactorSignatureChangeReturn rewrites the return type.
// Covers both the "replace existing result" and "insert when void"
// branches.
func TestNodeRefactorSignatureChangeReturn(t *testing.T) {
	t.Run("replace-existing", func(t *testing.T) {
		dir := t.TempDir()
		mainPath := filepath.Join(dir, "main.go")
		if err := os.WriteFile(mainPath,
			[]byte("package main\n\nfunc Greet() string {\n\treturn \"hi\"\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"),
			[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		s := startSessionFull(t, dir, nil, nil)
		defer s.close()
		s.srv.SetLegacyTools(true)
		s.request("initialize", map[string]any{})
		s.notify("notifications/initialized", map[string]any{})

		r := s.callTool("node_refactor", map[string]any{
			"file":      "main.go",
			"startLine": 3, "startCol": 6,
			"endLine": 3, "endCol": 11,
			"refactor": map[string]any{"return": "(string, error)"},
		})
		if r.IsError {
			t.Fatalf("errored: %+v", r.Content)
		}
		got, _ := os.ReadFile(mainPath)
		if !strings.Contains(string(got), "func Greet() (string, error)") {
			t.Errorf("return type not rewritten:\n%s", got)
		}
	})

	t.Run("insert-into-void", func(t *testing.T) {
		dir := t.TempDir()
		mainPath := filepath.Join(dir, "main.go")
		if err := os.WriteFile(mainPath,
			[]byte("package main\n\nfunc Greet() {\n\t_ = \"hi\"\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"),
			[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		s := startSessionFull(t, dir, nil, nil)
		defer s.close()
		s.srv.SetLegacyTools(true)
		s.request("initialize", map[string]any{})
		s.notify("notifications/initialized", map[string]any{})

		r := s.callTool("node_refactor", map[string]any{
			"file":      "main.go",
			"startLine": 3, "startCol": 6,
			"endLine": 3, "endCol": 11,
			"refactor": map[string]any{"return": "error"},
		})
		if r.IsError {
			t.Fatalf("errored: %+v", r.Content)
		}
		got, _ := os.ReadFile(mainPath)
		if !strings.Contains(string(got), "func Greet() error {") {
			t.Errorf("void → typed return not inserted correctly:\n%s", got)
		}
	})
}

// TestNodeRefactorSignatureCallSiteAddArg adds a parameter to a
// function that's called from a sibling file. The call site should
// be rewritten with a zero-value placeholder for the new arg.
func TestNodeRefactorSignatureCallSiteAddArg(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lib.go"),
		[]byte("package main\n\nfunc Greet(name string) string {\n\treturn name\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "caller.go"),
		[]byte("package main\n\nfunc init() {\n\t_ = Greet(\"hi\")\n\t_ = Greet(\"there\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"file":      "lib.go",
		"startLine": 3, "startCol": 6,
		"endLine": 3, "endCol": 11,
		"refactor": map[string]any{
			"params": []map[string]any{
				{"name": "name", "type": "string"},
				{"name": "count", "type": "int"},
			},
		},
	})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "caller.go"))
	if !strings.Contains(string(got), `Greet("hi", 0)`) {
		t.Errorf("expected first call rewritten to Greet(\"hi\", 0); got:\n%s", got)
	}
	if !strings.Contains(string(got), `Greet("there", 0)`) {
		t.Errorf("expected second call rewritten to Greet(\"there\", 0); got:\n%s", got)
	}
}

// TestNodeRefactorSignatureCallSiteDropArg removes a parameter; call
// sites drop their trailing arg accordingly.
func TestNodeRefactorSignatureCallSiteDropArg(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lib.go"),
		[]byte("package main\n\nfunc Greet(name string, count int) string {\n\treturn name\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "caller.go"),
		[]byte("package main\n\nfunc init() {\n\t_ = Greet(\"hi\", 3)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"file":      "lib.go",
		"startLine": 3, "startCol": 6,
		"endLine": 3, "endCol": 11,
		"refactor": map[string]any{
			"params": []map[string]any{
				{"name": "name", "type": "string"},
			},
		},
	})
	if r.IsError {
		t.Fatalf("errored: %+v", r.Content)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "caller.go"))
	if !strings.Contains(string(got), `Greet("hi")`) {
		t.Errorf("expected trailing arg dropped: %s", got)
	}
	if strings.Contains(string(got), `, 3`) {
		t.Errorf("dropped arg still present: %s", got)
	}
}

// TestNodeRefactorSignatureCombinedRename rewrites params AND renames
// the function in the same call. The rename should also touch any
// callers in the workspace (here: another file using the function).
func TestNodeRefactorSignatureCombinedRename(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package main\n\nfunc Greet(name string) string {\n\treturn name\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "caller.go"),
		[]byte("package main\n\nfunc init() {\n\t_ = Greet(\"world\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"file":      "main.go",
		"startLine": 3, "startCol": 6,
		"endLine": 3, "endCol": 11,
		"refactor": map[string]any{
			"rename": "Hello",
			"params": []map[string]any{
				{"name": "name", "type": "string"},
				{"name": "age", "type": "int"},
			},
		},
	})
	if r.IsError {
		t.Fatalf("combined refactor errored: %+v", r.Content)
	}
	mainGot, _ := os.ReadFile(filepath.Join(dir, "main.go"))
	callerGot, _ := os.ReadFile(filepath.Join(dir, "caller.go"))
	if !strings.Contains(string(mainGot), "func Hello(name string, age int) string") {
		t.Errorf("main.go declaration wrong:\n%s", mainGot)
	}
	// Call-site rewriting padded the second arg with the int zero
	// value. Best-effort: the agent might tweak it after seeing
	// diagnostics, but the call compiles and gopls can type-check.
	if !strings.Contains(string(callerGot), `Hello("world", 0)`) {
		t.Errorf("caller.go expected Hello(\"world\", 0) after rename + param-add; got:\n%s", callerGot)
	}
}

// TestNodeRefactorTSSignature exercises the TypeScript path: rewrite
// a function declaration's params + return type via the same nested
// refactor shape, plus call-site rewriting in a sibling file.
func TestNodeRefactorTSSignature(t *testing.T) {
	dir := t.TempDir()
	libPath := filepath.Join(dir, "lib.ts")
	if err := os.WriteFile(libPath,
		[]byte("export function greet(name: string): string {\n\treturn name;\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	callerPath := filepath.Join(dir, "caller.ts")
	if err := os.WriteFile(callerPath,
		[]byte("import {greet} from \"./lib\";\nconst out = greet(\"hi\");\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	// greet's name starts at line 1 col 17 (after "export function ").
	r := s.callTool("node_refactor", map[string]any{
		"file":      "lib.ts",
		"startLine": 1, "startCol": 17,
		"endLine": 1, "endCol": 22,
		"refactor": map[string]any{
			"params": []map[string]any{
				{"name": "name", "type": "string"},
				{"name": "age", "type": "number"},
			},
			"return": "string",
		},
	})
	if r.IsError {
		t.Fatalf("TS signature refactor errored: %+v", r.Content)
	}
	libGot, _ := os.ReadFile(libPath)
	callerGot, _ := os.ReadFile(callerPath)
	if !strings.Contains(string(libGot), "function greet(name: string, age: number): string {") {
		t.Errorf("lib.ts declaration wrong:\n%s", libGot)
	}
	if !strings.Contains(string(callerGot), `greet("hi", 0)`) {
		t.Errorf("caller.ts call-site padding wrong; got:\n%s", callerGot)
	}
}

// TestNodeRefactorPythonSignature exercises Python: rewrite params +
// return type. Python uses `-> T:` for the return type, and the test
// covers both inserting one (untyped → typed) and call-site padding.
func TestNodeRefactorPythonSignature(t *testing.T) {
	dir := t.TempDir()
	libPath := filepath.Join(dir, "lib.py")
	if err := os.WriteFile(libPath,
		[]byte("def greet(name):\n    return name\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	callerPath := filepath.Join(dir, "caller.py")
	if err := os.WriteFile(callerPath,
		[]byte("from lib import greet\nprint(greet(\"hi\"))\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	// greet's name starts at line 1 col 5 (`def greet(`).
	r := s.callTool("node_refactor", map[string]any{
		"file":      "lib.py",
		"startLine": 1, "startCol": 5,
		"endLine": 1, "endCol": 10,
		"refactor": map[string]any{
			"params": []map[string]any{
				{"name": "name", "type": "str"},
				{"name": "items", "type": "list"},
			},
			"return": "str",
		},
	})
	if r.IsError {
		t.Fatalf("Python signature refactor errored: %+v", r.Content)
	}
	libGot, _ := os.ReadFile(libPath)
	callerGot, _ := os.ReadFile(callerPath)
	if !strings.Contains(string(libGot), "def greet(name: str, items: list) -> str:") {
		t.Errorf("lib.py declaration wrong:\n%s", libGot)
	}
	if !strings.Contains(string(callerGot), `greet("hi", [])`) {
		t.Errorf("caller.py call-site padding wrong; got:\n%s", callerGot)
	}
}

func TestNodeRefactorUnknownKindIsError(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"file":      "main.go",
		"startLine": 6, "startCol": 6,
		"endLine": 6, "endCol": 12,
		"kind": "make_better",
	})
	if !r.IsError {
		t.Errorf("expected isError on unknown kind, got %+v", r)
	}
}

func TestNodeRefactorRenameIncludeCommentsFalseSkipsComments(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainPath,
		[]byte("package main\n\n// UserID is the canonical id\ntype UserID int\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"node":    "main.go#UserID",
		"kind":    "rename",
		"newName": "PersonID",
		// Rewriting comments is the default now; false is the code-only rename.
		"includeComments": false,
	})
	if r.IsError {
		t.Fatalf("rename errored: %+v", r.Content)
	}
	got, _ := os.ReadFile(mainPath)
	// Explicit false: the comment is preserved (still says UserID).
	if !strings.Contains(string(got), "// UserID is the canonical id") {
		t.Errorf("comment was rewritten with includeComments:false:\n%s", got)
	}
	if !strings.Contains(string(got), "type PersonID int") {
		t.Errorf("type declaration not renamed:\n%s", got)
	}
}

func TestNodeRefactorRenameIncludeCommentsTouchesComments(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainPath,
		[]byte("package main\n\n// UserID is the canonical id\n// thisUserID stays as-is (partial word)\ntype UserID int\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A README in markdown — also has a UserID reference in prose.
	readmePath := filepath.Join(dir, "README.md")
	if err := os.WriteFile(readmePath,
		[]byte("# polyglot\n\nThe `UserID` identifier crosses languages.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"node":            "main.go#UserID",
		"kind":            "rename",
		"newName":         "PersonID",
		"includeComments": true,
	})
	if r.IsError {
		t.Fatalf("rename errored: %+v", r.Content)
	}

	main, _ := os.ReadFile(mainPath)
	readme, _ := os.ReadFile(readmePath)

	if !strings.Contains(string(main), "// PersonID is the canonical id") {
		t.Errorf("comment line not renamed:\n%s", main)
	}
	// Partial-word match MUST be preserved.
	if !strings.Contains(string(main), "thisUserID") {
		t.Errorf("partial-word match was wrongly renamed:\n%s", main)
	}
	if strings.Contains(string(main), "thisPersonID") {
		t.Errorf("partial-word match was wrongly renamed:\n%s", main)
	}
	if !strings.Contains(string(readme), "The `PersonID` identifier") {
		t.Errorf("markdown prose not renamed under includeComments:\n%s", readme)
	}
}

func TestNodeRefactorRenameIncludeCommentsDedupesWithDeclaredSites(t *testing.T) {
	// Declared sites already include the type declaration. The
	// comment-scan must not produce a duplicate edit at that
	// position (which would corrupt the file by replacing the same
	// bytes twice).
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainPath,
		[]byte("package main\n\n// UserID note\ntype UserID int\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := startSessionFull(t, dir, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	r := s.callTool("node_refactor", map[string]any{
		"node":            "main.go#UserID",
		"kind":            "rename",
		"newName":         "PersonID",
		"includeComments": true,
	})
	if r.IsError {
		t.Fatalf("rename errored: %+v", r.Content)
	}
	got, _ := os.ReadFile(mainPath)
	want := "package main\n\n// PersonID note\ntype PersonID int\n"
	if string(got) != want {
		t.Errorf("rename + includeComments produced unexpected content:\nGOT:\n%s\nWANT:\n%s", got, want)
	}
}

// ---- resources (unchanged surface) ----

func TestInitializeAdvertisesResourcesCapability(t *testing.T) {
	s := startSession(t, "")
	defer s.close()
	// The surface that HAS resources. The modern one ships none on purpose and
	// must not claim the capability — see
	// TestResourcesCapabilityMatchesWhatIsServed.
	s.srv.SetLegacyTools(true)
	resp := s.request("initialize", map[string]any{})
	var got struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	json.Unmarshal(resp.Result, &got)
	if got.Capabilities["resources"] == nil {
		t.Errorf("resources capability not advertised: %+v", got.Capabilities)
	}
}

func TestResourcesListReturnsCatalog(t *testing.T) {
	s := startSession(t, "")
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	resp := s.request("resources/list", nil)
	var got struct {
		Resources []struct {
			URI         string `json:"uri"`
			Name        string `json:"name"`
			Description string `json:"description"`
			MimeType    string `json:"mimeType"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatal(err)
	}
	uris := map[string]bool{}
	for _, r := range got.Resources {
		uris[r.URI] = true
	}
	for _, want := range []string{"poly-lsp-mcp://workspace", "poly-lsp-mcp://bindings", "poly-lsp-mcp://diagnostics"} {
		if !uris[want] {
			t.Errorf("resource %q missing from catalog", want)
		}
	}
}

// poly-lsp-mcp://diagnostics with no manager attached: diagnosticsAvailable
// must be false. The agent must NOT infer "compiles clean" from an
// empty list when no LSP is talking to us.
func TestResourcesReadDiagnosticsWithoutManager(t *testing.T) {
	root := polyglotFixture(t)
	s := startSessionFull(t, root, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	resp := s.request("resources/read", map[string]any{"uri": "poly-lsp-mcp://diagnostics"})
	var got struct {
		Contents []resourceContent `json:"contents"`
	}
	json.Unmarshal(resp.Result, &got)
	if len(got.Contents) != 1 {
		t.Fatalf("got %d contents, want 1", len(got.Contents))
	}
	var payload struct {
		DiagnosticsAvailable bool             `json:"diagnosticsAvailable"`
		Languages            []string         `json:"languages"`
		Diagnostics          []map[string]any `json:"diagnostics"`
	}
	if err := json.Unmarshal([]byte(got.Contents[0].Text), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.DiagnosticsAvailable {
		t.Errorf("diagnosticsAvailable=true without a manager; want false")
	}
	if len(payload.Diagnostics) != 0 {
		t.Errorf("diagnostics non-empty without manager: %+v", payload.Diagnostics)
	}
}

func TestResourcesReadWorkspaceSummary(t *testing.T) {
	root := polyglotFixture(t)
	s := startSessionFull(t, root, nil, nil)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	resp := s.request("resources/read", map[string]any{"uri": "poly-lsp-mcp://workspace"})
	var got struct {
		Contents []resourceContent `json:"contents"`
	}
	json.Unmarshal(resp.Result, &got)
	if len(got.Contents) != 1 {
		t.Fatalf("got %d contents, want 1", len(got.Contents))
	}
	var summary struct {
		Root      string   `json:"root"`
		Languages []string `json:"languages"`
		Names     int      `json:"names"`
	}
	json.Unmarshal([]byte(got.Contents[0].Text), &summary)
	if summary.Root != root {
		t.Errorf("root = %q, want %q", summary.Root, root)
	}
	if summary.Names == 0 || len(summary.Languages) == 0 {
		t.Errorf("expected non-zero names + languages: %+v", summary)
	}
}

func TestResourcesReadBindingsCatalogWithSchemas(t *testing.T) {
	root := polyglotFixture(t)
	schemas := []config.Schema{{File: "api.proto", Dialect: "proto"}}
	s := startSessionFull(t, root, nil, schemas)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	resp := s.request("resources/read", map[string]any{"uri": "poly-lsp-mcp://bindings"})
	var got struct {
		Contents []resourceContent `json:"contents"`
	}
	json.Unmarshal(resp.Result, &got)
	var catalog []bindingSummary
	json.Unmarshal([]byte(got.Contents[0].Text), &catalog)
	if len(catalog) == 0 {
		t.Fatal("expected catalog entries with proto schema declared")
	}
}

func TestResourcesReadUnknownURIReturnsInvalidParams(t *testing.T) {
	s := startSession(t, "")
	defer s.close()
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	resp := s.request("resources/read", map[string]any{"uri": "poly-lsp-mcp://no-such"})
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Errorf("error = %+v, want -32602", resp.Error)
	}
}

// ---- cache persistence ----

func TestSetCachePathPersistsAcrossSessions(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package main\n\nfunc Persisted() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module x\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(dir, ".poly-lsp-mcp", "cache.gob")

	// Session 1.
	{
		reg, _ := config.Default().Build()
		srv := New(reg, dir, nil, nil)
		srv.SetCachePath(cachePath)
		sIn, cOut := io.Pipe()
		cIn, sOut := io.Pipe()
		done := make(chan error, 1)
		go func() { done <- srv.Serve(sIn, sOut) }()
		s := &mcpSession{
			t: t, srv: srv, srvIn: cOut,
			clientR: json.NewDecoder(cIn), clientW: cOut, done: done,
		}
		s.request("initialize", map[string]any{})
		s.notify("notifications/initialized", map[string]any{})
		if srv.parseCache.Len() == 0 {
			t.Fatal("session 1: cache empty after initialize")
		}
		s.close()
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("cache file not written: %v", err)
	}
	// Session 2.
	{
		reg, _ := config.Default().Build()
		srv := New(reg, dir, nil, nil)
		srv.SetCachePath(cachePath)
		sIn, cOut := io.Pipe()
		cIn, sOut := io.Pipe()
		done := make(chan error, 1)
		go func() { done <- srv.Serve(sIn, sOut) }()
		s := &mcpSession{
			t: t, srv: srv, srvIn: cOut,
			clientR: json.NewDecoder(cIn), clientW: cOut, done: done,
		}
		s.request("initialize", map[string]any{})
		s.notify("notifications/initialized", map[string]any{})
		if srv.parseCache.Len() == 0 {
			t.Error("session 2: cache empty after load (persistence not effective)")
		}
		s.close()
	}
}

// ---- generic error paths ----

func TestUnknownToolReturnsInvalidParams(t *testing.T) {
	s := startSession(t, "")
	defer s.close()
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	resp := s.request("tools/call", map[string]any{
		"name":      "no_such_tool",
		"arguments": map[string]any{},
	})
	if resp.Error == nil || resp.Error.Code != -32602 {
		t.Errorf("expected -32602, got %+v", resp.Error)
	}
}

// ---- declared-binding health ----

// A binding site that does not resolve is the expected failure for
// hand-written config, and from the query side it is INDISTINGUISHABLE from a
// binding nobody declared: ::in/::out simply does not cross. Both the
// initialize response and the pushed warning have to say so.
func TestBindingFailureSurfacesOnInitializeAndAsNotification(t *testing.T) {
	root := polyglotFixture(t)
	bs := []config.Binding{{
		Name: "UserID",
		Sites: []config.BindingSite{
			{File: "main.go", Symbol: "UserID"},
			{File: "main.go", Symbol: "NoSuchSymbolAnywhere"},
		},
	}}
	s := startSessionFull(t, root, bs, nil)
	defer s.close()

	resp := s.request("initialize", map[string]any{})
	var got struct {
		Bindings struct {
			Bindings int      `json:"bindings"`
			Sites    int      `json:"sites"`
			Failed   []string `json:"failed"`
		} `json:"bindings"`
	}
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatal(err)
	}
	if got.Bindings.Bindings != 1 || got.Bindings.Sites != 2 {
		t.Errorf("bindings=%d sites=%d, want 1 and 2 (counts are different units)",
			got.Bindings.Bindings, got.Bindings.Sites)
	}
	if len(got.Bindings.Failed) != 1 {
		t.Fatalf("failed = %v, want the one unresolvable site", got.Bindings.Failed)
	}
	if !strings.Contains(got.Bindings.Failed[0], "UserID") {
		t.Errorf("failure %q does not name the binding", got.Bindings.Failed[0])
	}

	notes := s.serverNotes("notifications/message")
	var found bool
	for _, n := range notes {
		var p struct {
			Level  string `json:"level"`
			Logger string `json:"logger"`
			Data   string `json:"data"`
		}
		json.Unmarshal(n.Params, &p)
		if p.Logger != "poly-lsp-mcp/bindings" {
			continue
		}
		found = true
		if p.Level != "warning" {
			t.Errorf("level = %q, want warning", p.Level)
		}
		if !strings.Contains(p.Data, "NoSuchSymbolAnywhere") {
			t.Errorf("notification does not name the bad site: %q", p.Data)
		}
	}
	if !found {
		t.Errorf("no bindings notification among %d server note(s)", len(notes))
	}
}

// All sites resolving must stay quiet on the notification channel — a warning
// per startup would train the model to ignore the channel.
func TestBindingSuccessReportsCountsAndSendsNoWarning(t *testing.T) {
	root := polyglotFixture(t)
	bs := []config.Binding{{
		Name:  "UserID",
		Sites: []config.BindingSite{{File: "main.go", Symbol: "UserID"}},
	}}
	s := startSessionFull(t, root, bs, nil)
	defer s.close()

	resp := s.request("initialize", map[string]any{})
	var got struct {
		Bindings map[string]any `json:"bindings"`
	}
	json.Unmarshal(resp.Result, &got)
	if got.Bindings == nil {
		t.Fatal("declared bindings but no report on initialize")
	}
	if _, bad := got.Bindings["failed"]; bad {
		t.Errorf("report claims a failure: %v", got.Bindings)
	}
	for _, n := range s.serverNotes("notifications/message") {
		if strings.Contains(string(n.Params), "poly-lsp-mcp/bindings") {
			t.Errorf("warned on a clean binding set: %s", n.Params)
		}
	}
}

// No declared bindings means no report at all, rather than a zeroed one that
// reads as "bindings exist and none applied".
func TestNoDeclaredBindingsOmitsReport(t *testing.T) {
	s := startSession(t, polyglotFixture(t))
	defer s.close()
	resp := s.request("initialize", map[string]any{})
	var got map[string]any
	json.Unmarshal(resp.Result, &got)
	if _, present := got["bindings"]; present {
		t.Errorf("report present with nothing declared: %v", got["bindings"])
	}
}

// ---- unknown tool arguments ----

// An argument the tool does not have used to be DROPPED by encoding/json, so
// the tool answered a different question than the one asked — and the answer
// looked right, which is what made it bad.
func TestUnknownToolArgumentIsRefused(t *testing.T) {
	root := polyglotFixture(t)
	s := startSession(t, root)
	defer s.close()
	s.srv.SetLegacyTools(true)
	s.request("initialize", map[string]any{})
	s.notify("notifications/initialized", map[string]any{})

	cases := []struct {
		tool string
		args map[string]any
		bad  string
		near string // suggested spelling, "" when none is close
	}{
		// structure scopes with `path`; `file` silently returned the whole
		// workspace listing.
		{"structure", map[string]any{"file": "main.go"}, "file", ""},
		// search scopes with `path`; `file` returned hits from other files.
		{"search", map[string]any{"pattern": "func", "file": "main.go"}, "file", ""},
		// A plain misspelling of an optional arg: the cap was ignored.
		{"node_read", map[string]any{"node": "main.go", "lineLimt": 2}, "lineLimt", "lineLimit"},
	}
	for _, c := range cases {
		t.Run(c.tool+"/"+c.bad, func(t *testing.T) {
			r := s.callTool(c.tool, c.args)
			if !r.IsError {
				t.Fatalf("%s accepted unknown %q: %s", c.tool, c.bad, r.Content[0].Text)
			}
			msg := r.Content[0].Text
			if !strings.Contains(msg, c.bad) {
				t.Errorf("error does not name the offending argument: %s", msg)
			}
			if !strings.Contains(msg, "Nothing was run") {
				t.Errorf("error does not say the call was refused: %s", msg)
			}
			if c.near != "" && !strings.Contains(msg, c.near) {
				t.Errorf("error does not suggest %q: %s", c.near, msg)
			}
		})
	}

	// The declared arguments still work.
	if r := s.callTool("structure", map[string]any{"path": "main.go"}); r.IsError {
		t.Errorf("valid args rejected: %s", r.Content[0].Text)
	}
	// Protocol-level keys are not tool arguments and must pass through.
	if r := s.callTool("structure", map[string]any{"path": "main.go", "_meta": map[string]any{"x": 1}}); r.IsError {
		t.Errorf("_meta rejected: %s", r.Content[0].Text)
	}
}

// The Undeclared list is a deliberate exception to checkToolArgs, so it has to
// stay honest: a name that IS in the schema does not belong there (it would
// hide a real declaration behind an exception), and a stale entry silently
// re-opens the hole this check exists to close.
func TestUndeclaredArgsAreNotAlsoInTheSchema(t *testing.T) {
	for _, tools := range []map[string]Tool{registerLegacyTools(), registerModernTools()} {
		for name, tool := range tools {
			var schema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			}
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				t.Errorf("%s: schema does not parse: %v", name, err)
				continue
			}
			for _, u := range tool.Undeclared {
				if _, dup := schema.Properties[u]; dup {
					t.Errorf("%s: %q is declared in the schema and listed as Undeclared", name, u)
				}
			}
		}
	}
}

// A description that names a tool this server does not have sends the model
// after something that cannot be called. The bindings resource advertised a
// `list_bindings` tool that exists on neither surface.
func TestResourceDescriptionsOnlyNameRealTools(t *testing.T) {
	tools := map[string]bool{}
	for _, reg := range []map[string]Tool{registerLegacyTools(), registerModernTools()} {
		for name := range reg {
			tools[name] = true
		}
	}
	// Tool-shaped words appearing in prose: snake_case identifiers.
	toolish := regexp.MustCompile(`\b[a-z]+(?:_[a-z]+)+\b`)
	for uri, r := range registerResources() {
		for _, word := range toolish.FindAllString(r.Description, -1) {
			if strings.HasPrefix(word, "poly_lsp") || strings.Contains(r.Description, word+".yaml") {
				continue
			}
			if !tools[word] {
				t.Errorf("%s describes itself with %q, which is not a tool on any surface", uri, word)
			}
		}
	}
}

// Claiming `resources` while serving none sent every client to resources/list
// for an empty array — and some of them to a permanently empty Resources
// panel. The modern surface ships no resources on purpose.
func TestResourcesCapabilityMatchesWhatIsServed(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		s := startSession(t, "")
		s.srv.SetLegacyTools(legacy)
		resp := s.request("initialize", map[string]any{})
		var got struct {
			Capabilities map[string]json.RawMessage `json:"capabilities"`
		}
		if err := json.Unmarshal(resp.Result, &got); err != nil {
			t.Fatal(err)
		}
		_, advertised := got.Capabilities["resources"]
		if advertised != legacy {
			t.Errorf("legacy=%v: resources capability advertised=%v, want %v",
				legacy, advertised, legacy)
		}
		// And what it claims is what resources/list returns.
		lst := s.request("resources/list", map[string]any{})
		var res struct {
			Resources []json.RawMessage `json:"resources"`
		}
		json.Unmarshal(lst.Result, &res)
		if advertised != (len(res.Resources) > 0) {
			t.Errorf("legacy=%v: advertised=%v but resources/list returned %d",
				legacy, advertised, len(res.Resources))
		}
		s.close()
	}
}

// Tier-3 has the same silent-failure shape as Tier-2 and needed the same
// treatment: a declared schema whose path is wrong, whose dialect is
// misspelled, or which the dialect cannot read anchors NOTHING — and no
// anchors is exactly what declaring no schemas produces. The stderr
// diagnostic is excellent and the model never sees it.
func TestSchemaFailureSurfacesOnInitializeAndAsNotification(t *testing.T) {
	root := polyglotFixture(t)
	cases := []struct {
		name   string
		schema config.Schema
		want   string
	}{
		{"missing file", config.Schema{File: "nope.proto", Dialect: "proto"}, "no such file"},
		{"unknown dialect", config.Schema{File: "api.proto", Dialect: "nonsense"}, "unknown dialect"},
		{"dialect cannot read it", config.Schema{File: "openapi.yaml", Dialect: "proto"}, "no entities"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := startSessionFull(t, root, nil, []config.Schema{c.schema})
			defer s.close()
			resp := s.request("initialize", map[string]any{})
			var got struct {
				Schemas struct {
					Declared int      `json:"declared"`
					Sites    int      `json:"sites"`
					Failed   []string `json:"failed"`
				} `json:"schemas"`
			}
			if err := json.Unmarshal(resp.Result, &got); err != nil {
				t.Fatal(err)
			}
			if got.Schemas.Declared != 1 || got.Schemas.Sites != 0 {
				t.Errorf("declared=%d sites=%d, want 1 and 0",
					got.Schemas.Declared, got.Schemas.Sites)
			}
			if len(got.Schemas.Failed) != 1 || !strings.Contains(got.Schemas.Failed[0], c.want) {
				t.Fatalf("failed = %v, want one naming %q", got.Schemas.Failed, c.want)
			}
			var warned bool
			for _, n := range s.serverNotes("notifications/message") {
				if strings.Contains(string(n.Params), "poly-lsp-mcp/schemas") {
					warned = true
					if !strings.Contains(string(n.Params), "anchored NOTHING") {
						t.Errorf("notification does not say nothing was anchored: %s", n.Params)
					}
				}
			}
			if !warned {
				t.Error("no schemas notification pushed")
			}
		})
	}
}

// A schema that DOES anchor must stay quiet — a warning every startup teaches
// the model to ignore the channel.
func TestWorkingSchemaReportsSitesAndSendsNoWarning(t *testing.T) {
	s := startSessionFull(t, polyglotFixture(t), nil,
		[]config.Schema{{File: "api.proto", Dialect: "proto"}})
	defer s.close()
	resp := s.request("initialize", map[string]any{})
	var got struct {
		Schemas map[string]any `json:"schemas"`
	}
	json.Unmarshal(resp.Result, &got)
	if got.Schemas == nil {
		t.Fatal("declared a schema but no report on initialize")
	}
	if _, bad := got.Schemas["failed"]; bad {
		t.Errorf("working schema reported as failed: %v", got.Schemas)
	}
	if n, _ := got.Schemas["sites"].(float64); n <= 0 {
		t.Errorf("anchored %v sites, want > 0", got.Schemas["sites"])
	}
	for _, n := range s.serverNotes("notifications/message") {
		if strings.Contains(string(n.Params), "poly-lsp-mcp/schemas") {
			t.Errorf("warned on a working schema: %s", n.Params)
		}
	}
}

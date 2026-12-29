// Package mcp serves the Model Context Protocol layer of poly-lsp-mcp.
// Unlike the LSP layer (which exists to talk to editors), MCP exposes
// the same cross-language symbol/bindings/schemas machinery to LLM
// agents through a small set of typed tools.
//
// Transport: newline-delimited JSON-RPC 2.0 over stdio. We share the
// jsonrpc.Message struct with the LSP layer for the on-the-wire shape
// but skip the LSP-style Content-Length framing — MCP servers stream
// one JSON value per line.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"time"

	"github.com/iodesystems/poly-lsp-mcp/config"
	"github.com/iodesystems/poly-lsp-mcp/internal/bindings"
	"github.com/iodesystems/poly-lsp-mcp/internal/git"
	"github.com/iodesystems/poly-lsp-mcp/internal/jsonrpc"
	"github.com/iodesystems/poly-lsp-mcp/internal/pathpat"
	"github.com/iodesystems/poly-lsp-mcp/multiplex"
	"github.com/iodesystems/poly-lsp-mcp/symbols"
)

// protocolVersion is the date-coded MCP protocol revision we advertise.
const protocolVersion = "2024-11-05"

// JSON-RPC / MCP error codes we surface explicitly.
const (
	errInvalidRequest = -32600
	errMethodNotFound = -32601
	errInvalidParams  = -32602
	errInternal       = -32603
	errServerNotInit  = -32002
)

// ErrExitWithoutShutdown matches the LSP-side sentinel: returned from
// Serve when the client stream closes without an orderly shutdown.
var ErrExitWithoutShutdown = errors.New("mcp: stream closed before shutdown")

// Server holds the per-session state for one MCP connection: the
// workspace registry/bindings/schemas the symbol index will be built
// from, lifecycle flags, and the tool table populated by registerTools.
type Server struct {
	registry *config.Registry
	bindings []config.Binding
	schemas  []config.Schema

	// quiet suppresses the workspace bring-up commentary. For a server that
	// commentary is a startup record, written once and read when something
	// looks wrong. For the one-shot query CLI the same lines print on every
	// invocation, ahead of the answer, and say nothing the caller can act on
	// — and stderr is also where selector errors land, so training a reader
	// to skip it has a cost. Set before the server is used; never mutated
	// concurrently.
	quiet bool

	rootMu sync.RWMutex
	root   string

	// symCache memoizes FileSymbols across QUERIES. buildTree makes a fresh
	// engine per node_query, so without a server-level cache every query
	// re-read and re-parsed every file its selector descended into —
	// measured at 64% of a cold query's CPU, all of it repeat work.
	symCache *symbols.SymbolCache

	writeMu sync.Mutex
	enc     *json.Encoder

	// bindings report from the last BuildIndex, surfaced on initialize and
	// pushed as a warning when any site failed. See setBindingReport.
	bindingMu     sync.Mutex
	bindingReport bindingReport
	schemaReport  schemaReport

	// conflicted tracks which files currently hold merge markers, so the
	// watcher announces the TRANSITION rather than every save of a file
	// that was already conflicted. Keyed workspace-relative.
	conflictMu sync.Mutex
	conflicted map[string]bool

	stateMu     sync.Mutex
	gotInit     bool
	initialized bool
	shutdown    bool
	// ready is closed when an asynchronous bring-up ends; nil when the
	// bring-up was synchronous. initErr is its outcome, either way. Both
	// guarded by stateMu. See async_init.go.
	ready       chan struct{}
	initErr     error
	asyncInit   bool
	indexBudget symbols.Budget
	usageLog    string // see usage.go
	// lspOnce: the child LSPs start at most once per server (StartLSPs).
	lspOnce sync.Once
	// notifier, when set, receives notifications in place of the stdio
	// stream (a daemon-hosted root); see SetNotifier.
	notifier func(method string, params map[string]any)

	indexMu     sync.RWMutex
	index       *symbols.Index
	indexCost   symbols.CostReport // guarded by indexMu
	excludes    []string           // client-chosen dirs to drop; see SetExcludes
	includes    *pathpat.Set       // client-chosen paths to index anyway; see SetIncludes
	symlinkDep  int                // --symlink-depth; see SetSymlinkDepth
	indexAnyway bool               // index a root that is not a project; see SetIndexAnyway
	nested      []git.Nested       // nested repos left out by the last build; guarded by indexMu
	indexBuilds int                // count of BuildIndex calls; a test seam for "did this process build the index itself"
	// ignores is the workspace's gitignore set, guarded by indexMu
	// alongside the index it was resolved with.
	ignores *git.IgnoreSet

	// classCount tallies symbols per class (func/type/…) for the query-cost
	// estimator's a-priori bare-class figure. It needs the SYMBOL TREE (the
	// index has names, not classes), so it is a one-time full-symbol walk
	// memoized against the index generation — recomputed only when the
	// index actually changes. See classCounts.
	statsMu    sync.Mutex
	statsGen   uint64
	statsClass map[string]int

	// derivRoots maps a symbol name → the @derived sources registered for it
	// (gat operation / sqlc column). node_refactor consults this to detect when
	// a rename touches a derivation graph and must resolve a mode (the variance
	// model) rather than acting blindly. Rebuilt on every index build.
	derivMu    sync.RWMutex
	derivRoots map[string][]bindings.DerivRoot

	// parseCache is shared across all Build calls on this server so
	// refresh() and refresh(workspace_root=…) only re-parse files
	// whose bytes actually changed. See symbols.ParseCache.
	parseCache *symbols.ParseCache

	// cachePath is where parseCache is persisted between runs. Empty
	// disables persistence (the cache lives only as long as the
	// process). Production main.go sets this; tests typically don't.
	cachePath string

	// manager owns child LSPs. Optional: nil means "index-only", in
	// which case node_edit/node_delete/node_refactor return
	// diagnosticsAvailable=false (no compiler talking to us). When
	// present, edits route didOpen/didChange/didSave through the
	// matching child and we wait briefly for publishDiagnostics.
	manager *multiplex.Manager

	// --lsp-roots; see lsp_roots.go. roots is the project-root search,
	// run at most once (guarded by rootsMu). memHinted: languages whose
	// memory stop already re-sent the setup notification (hintMu).
	lspRootsAuto bool
	lspRootsMax  int
	rootsMu      sync.Mutex
	roots        *symbols.ProjectRoots
	hintMu       sync.Mutex
	memHinted    map[string]bool

	// openDocs tracks which (URI, version) we've informed the child
	// about. First write to a URI sends didOpen; subsequent writes
	// send didChange. The version monotonically increases per LSP
	// spec.
	openDocsMu sync.Mutex
	openDocs   map[string]int32

	// sentDocs is the SHA-256 of the text last pushed to the child for
	// each URI. The file watcher consults it to answer "does the child
	// already have this?" — which both suppresses the echo of our own
	// writes (fsnotify fires ~200ms after every node_edit) and lets a
	// genuine out-of-band change through. Same lock as openDocs: the two
	// are written together on every notification.
	sentDocs map[string][32]byte

	// openGen is the diagnostic store's generation for a URI at the
	// moment we last sent it didOpen. A publish without a document
	// version that is the FIRST since that didOpen is not taken as an
	// edit's result: sourcekit-lsp publishes a just-opened file about a
	// second later, computed before its build settings load, so a broken
	// edit reads clean (see waitForEditedText). Same lock as openDocs.
	openGen map[string]uint64

	// defCache memoizes textDocument/definition answers across queries: a
	// warm session resolves the same site (an ::in target with N callers,
	// a :recursive self-call) once instead of per query. Keyed on the
	// site position and valid for ONE index generation — any workspace
	// mutation bumps the gen and drops the whole cache, so a stale
	// definition can't survive an edit.
	defCacheMu  sync.Mutex
	defCache    map[string]defEntry
	defCacheGen uint64
	defMisses   int64 // count of real round-trips (cache misses) — for tests/measurement

	// implCache memoizes textDocument/implementation answers (.implements
	// edges), same gen-keyed discipline as defCache.
	implCacheMu  sync.Mutex
	implCache    map[string][]implLoc
	implCacheGen uint64

	// editMu serializes node_edit operations (and thus all batch/claim
	// state): one edit — or one staged batch step — at a time, across every
	// session. Commits are brief, so a single per-root serializer is enough
	// (correctness over cross-session edit concurrency).
	editMu sync.Mutex
	// batches holds each session's open commit:false transaction. stdio has
	// one implicit session (localSession); the daemon keys by the client's
	// X-Poly-Session id so two clients on one root can't commit or revert
	// each other's staged edits. See session.go.
	batches map[sessionID]*editBatch
	// claims records which session has a file staged (uri → owner), so a
	// second session staging the same file is rejected instead of silently
	// clobbering the first's staged bytes on revert.
	claims map[string]sessionID
	// activeSession is the session of the edit currently holding editMu. Set
	// by the node_edit handler right after it locks; read by the shared write
	// funnels (applyBytes / beginValidationTxn → currentBatch / closeBatch)
	// so the session need not be threaded through every apply signature. Only
	// meaningful under editMu; the zero value is localSession.
	activeSession sessionID

	// staleBaseline, when set, is the error fingerprint before an edit
	// whose revert got no diagnostics of the reverted text within the wait
	// (awaitRevert): the store may still hold the reverted error. The next
	// edit's baseline counts an error only as often as both hold it
	// (editBaseline). Under staleMu: a legacy edit path is not under editMu.
	staleMu       sync.Mutex
	staleBaseline map[string]int

	// diagnosticSettle is how long the sibling rollup waits for the
	// publish stream to go quiet before sampling; see
	// waitForDiagnosticsToSettle. diagnosticSettleSet distinguishes
	// "explicitly zero" (disable) from "unset" (use the default).
	diagnosticSettle    time.Duration
	diagnosticSettleSet bool

	// diagnosticWait is the per-edit deadline for the child's diagnostics
	// of the edited text (--validate-wait). 0 means use the default.
	diagnosticWait time.Duration
	// sessionWaits overrides diagnosticWait per daemon session: each
	// proxy carries its own --validate-wait (CallOptions.ValidateWait).
	sessionWaitsMu sync.Mutex
	sessionWaits   map[sessionID]time.Duration

	// pathPolicy: the directories outside the root node_read / node_edit
	// reach (--allow-path minus --exclude-path); nil = none. sessionPaths
	// overrides it per daemon connection, under sessionWaitsMu. See
	// outside.go.
	pathPolicy   *pathPolicy
	sessionPaths map[sessionID]*pathPolicy

	// sessionLSP: each client's lsp_on / lsp_off, under sessionWaitsMu.
	// A stdio server's client is localSession (SetLSPPrefs). See
	// lsp_off.go.
	sessionLSP map[sessionID]LSPPrefs

	// sessionHints: per-session tool-call count and when the staging hint
	// was last shown, under sessionWaitsMu. See stagingHintDue.
	sessionHints map[sessionID]*hintState

	// proactiveOpen controls whether handleInitialize, after spawning
	// the manager, walks the workspace and sends didOpen for every
	// file with a child LSP. This is how the poly-lsp-mcp://diagnostics
	// resource becomes useful before any edits — gopls (and most LSPs)
	// only publish after didOpen / didSave. Default true.
	proactiveOpen bool
	// maxFiles is --max-files: the index's per-root file-count cap, 0 = none.
	maxFiles int
	// buildSem bounds concurrent index builds across roots; nil = unbounded.
	buildSem BuildSlots

	// legacyTools / readOnly are remembered so SetLegacyTools and SetReadOnly
	// compose in either call order: each re-registers the base surface, then
	// re-applies the read-only filter.
	legacyTools bool
	readOnly    bool
	// validateEdits: when true, node_edit reverts any write that introduces a
	// new error (revert-on-new-diagnostics). Set by --validate. See validate.go.
	validateEdits bool

	// fileAccessHook: when set, consulted before node_read / node_edit touch
	// a file. The host's executable may cancel the operation and inject a
	// note into the result. See hook.go. nil = no hook (default behavior).
	fileAccessHook *FileHook

	// queryWorkBudget caps one node_query evaluation's WORK (nodes
	// visited + edges crossed + sites/lines scanned). 0 = the default.
	// See engine.spend — tripping it is loud, never silent.
	queryWorkBudget int

	// queryRev, when non-empty, makes a node_query read its tree and every
	// file from that git ref (git ls-tree + git show) instead of the working
	// tree, so a batch caller can query a commit with no checkout. Empty =
	// the working tree (the default). Set by the CLI --rev flag.
	queryRev string

	// lspResolveCap bounds child-LSP round-trips per query (see
	// precision.go). 0 = tune it from the workspace collision rate.
	lspResolveCap int

	// proactiveOpenDoneMu guards proactiveOpenDone. The channel is
	// (re)created at the start of each proactive walk and closed when
	// it finishes. WaitForProactiveOpen reads it under the lock so a
	// caller that races with initialize doesn't see a nil channel.
	proactiveOpenDoneMu sync.Mutex
	proactiveOpenDone   chan struct{}

	// gitPrewarm controls whether handleInitialize walks ancestor
	// branches in git and seeds the parse cache from their contents.
	// Lets later branch-switches re-use parses for unchanged files
	// without having to visit those branches first. Default true;
	// no-op when not in a git repo or git binary missing.
	gitPrewarm bool

	// gitPrewarmDoneMu guards gitPrewarmDone — same dance as
	// proactiveOpenDone.
	gitPrewarmDoneMu sync.Mutex
	gitPrewarmDone   chan struct{}

	// fileWatch controls the post-initialize filesystem watcher that
	// keeps the symbol index in sync with on-disk changes made outside
	// the tool's own edits (git checkout / mv, another editor). Default
	// true; no-op if the watcher fails to start.
	fileWatch bool

	watcherMu sync.Mutex
	watcher   io.Closer
	// watchBudget caps inotify watches this server holds; set by
	// kickFileWatch, or by a test before addWatchDirs.
	watchBudget *watchBudget

	// fileWatchDoneMu guards fileWatchDone — same dance as
	// gitPrewarmDone; closed when the watcher goroutine exits.
	fileWatchDoneMu sync.Mutex
	fileWatchDone   chan struct{}

	// childEvents batches file events for the child LSPs
	// (child_watch.go).
	childEvents childEventBatch

	// ignoreReload debounces the re-resolve a .gitignore event starts
	// (gitignore_reload.go).
	ignoreReload gitignoreReload

	// activity is this root's work counters and runaway guard
	// (activity.go); made by act on first use.
	activityOnce sync.Once
	activity     *rootActivity

	tools     map[string]Tool
	resources map[string]Resource
}

// defaultDiagnosticWait caps how long an edit waits for diagnostics of
// the edited text (--validate-wait). Past it the edit is kept and
// reported as not validated (validationSkipped: lsp-timeout).
const defaultDiagnosticWait = 2 * time.Second

// defaultDiagnosticSettle is the quiet window the SIBLING rollup waits
// out before sampling the store. It is the price of not racing gopls:
// the edited file and the file that breaks because of it arrive in
// separate publishes, and LSP offers no "analysis finished" signal to
// wait on instead. 150ms is comfortably longer than the gap inside one
// gopls burst and small beside the round-trip already paid, and it is
// only spent when sibling rollup is on.
const defaultDiagnosticSettle = 150 * time.Millisecond

// New constructs an MCP server bound to a workspace. The root is the
// directory whose files the symbol index will cover; bindings and
// schemas are applied (Tier 2 then Tier 3) once `initialize` arrives.
func New(reg *config.Registry, root string, declared []config.Binding, schemas []config.Schema) *Server {
	s := &Server{
		registry:      reg,
		root:          root,
		bindings:      declared,
		schemas:       schemas,
		openDocs:      map[string]int32{},
		sentDocs:      map[string][32]byte{},
		openGen:       map[string]uint64{},
		proactiveOpen: false,
		gitPrewarm:    true,
		fileWatch:     true,
		symlinkDep:    symbols.DefaultSymlinkDepth,
	}
	s.SetLegacyTools(false)
	s.parseCache = symbols.NewParseCache()
	s.symCache = symbols.NewSymbolCache()
	return s
}

// SetLegacyTools swaps the tool/resource surface. false (the default
// New() leaves it in) is the modern 3-tool surface (node_query,
// node_read, node_edit) with no resources — tool-definition JSON is
// re-sent every turn by the MCP protocol, so the trimmed surface is
// the dominant lever on prompt-token cost. true restores today's
// 9-tool surface (structure, node_references, node_read, node_edit,
// node_delete, node_refactor, search, node_rename_file, node_query)
// plus its 3 resources (workspace/bindings/diagnostics). Call before
// Serve.
func (s *Server) SetLegacyTools(enabled bool) {
	s.legacyTools = enabled
	if enabled {
		s.tools = registerLegacyTools()
		s.resources = registerResources()
	} else {
		s.tools = registerModernTools()
		s.resources = map[string]Resource{}
	}
	s.applyReadOnly()
}

// SetReadOnly removes every mutating tool from the surface, leaving
// navigation and reading. Call before Serve; composes with
// SetLegacyTools in either order.
//
// This is enforcement, not a hint: a tool the model cannot see is a tool it
// cannot call, which is stronger than any instruction not to. For exploration,
// review, or an agent pointed at a repo you don't want written to, that removes
// the whole class of "it edited something" outcomes.
//
// It's also cheaper. node_edit is ~370 of the surface's ~995 tokens — the
// refactor fields (rename/params/return/resolution) are most of its schema —
// so read-only is a ~37% smaller surface for a job that never needed them.
// SetValidateEdits toggles revert-on-new-diagnostics for every mutating edit.
func (s *Server) SetValidateEdits(enabled bool) { s.validateEdits = enabled }

// SetFileAccessHook installs the host's file-access hook (nil disables it).
// Set before the server handles any request.
func (s *Server) SetFileAccessHook(h *FileHook) { s.fileAccessHook = h }

func (s *Server) SetReadOnly(enabled bool) {
	s.readOnly = enabled
	s.SetLegacyTools(s.legacyTools) // re-register, then re-filter
}

// mutatingToolNames is the single source of truth for "what can write" — the
// tools SetReadOnly hides and the daemon boundary rejects for a read-only
// connection. Filtered by NAME rather than a flag on Tool because the legacy
// and modern surfaces share handlers, and a name list keeps it auditable in
// one line.
var mutatingToolNames = []string{
	"node_edit", "node_delete", "node_refactor", "node_rename_file",
}

// IsMutatingTool reports whether a tool writes to the workspace. Exported so
// the daemon can enforce a per-connection read-only policy at its boundary
// (the shared Server stays read-write for other clients).
func IsMutatingTool(name string) bool {
	for _, m := range mutatingToolNames {
		if m == name {
			return true
		}
	}
	return false
}

// applyReadOnly strips mutating tools from whatever surface is registered.
func (s *Server) applyReadOnly() {
	if !s.readOnly {
		return
	}
	for _, name := range mutatingToolNames {
		delete(s.tools, name)
	}
}

// SetProactiveOpen toggles the post-initialize workspace walk that
// sends didOpen to every child LSP for every indexed file. Default
// false (opt-in via --proactive-open); enable it to make
// poly-lsp-mcp://diagnostics populated before any edits, at an
// up-front cost proportional to workspace size.
func (s *Server) SetProactiveOpen(enabled bool) {
	s.proactiveOpen = enabled
}

// WaitForProactiveOpen blocks until the most recent proactive-open
// walk finishes, or ctx is done. Returns ctx.Err() on timeout, nil
// otherwise. Safe to call before initialize: if no walk has started,
// returns immediately with nil. Primarily for tests that need to
// observe post-open state deterministically.
func (s *Server) WaitForProactiveOpen(ctx context.Context) error {
	s.proactiveOpenDoneMu.Lock()
	ch := s.proactiveOpenDone
	s.proactiveOpenDoneMu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetQueryWorkBudget overrides the per-query work cap (nodes visited +
// edges crossed + sites/lines scanned; default 200000). A tripped
// budget returns PARTIAL results loudly flagged with the repair recipe
// — never an error, never a silent cut. Mainly for tests and for
// monstrous workspaces in either direction.
func (s *Server) SetQueryWorkBudget(n int) {
	s.queryWorkBudget = n
}

// SetQueryRev makes node_query read its tree and files from a git ref
// instead of the working tree — a commit read without a checkout. Empty
// clears it (back to the working tree). See queryRev.
func (s *Server) SetQueryRev(rev string) {
	s.queryRev = rev
}

// SetLSPResolveCap bounds how many child-LSP round-trips ONE query may
// spend settling ambiguous reference edges (default 200; see
// precision.go). 0 restores the default. Past the cap the remaining
// edges stay lexical and the result says so — same contract as the work
// budget: partial, flagged, never silent. Mainly for tests.
func (s *Server) SetLSPResolveCap(n int) {
	s.lspResolveCap = n
}

// SetGitPrewarm toggles the post-initialize ancestor-branch walk
// that seeds the parse cache from each ancestor's contents. Default
// true. Disable when working outside a git repo (the walk no-ops
// anyway), in CI workloads that don't benefit from branch reuse, or
// in monstrously huge stacks where the up-front cost outweighs the
// later switch-time saving.
func (s *Server) SetGitPrewarm(enabled bool) {
	s.gitPrewarm = enabled
}

// SetFileWatch toggles the post-initialize filesystem watcher that
// keeps the symbol index in sync with on-disk changes made outside the
// tool's own edits (git checkout / mv, another editor). Default true.
// Disable in tests that want deterministic index state, or in huge
// trees where the watch-descriptor cost isn't worth it.
func (s *Server) SetFileWatch(enabled bool) {
	s.fileWatch = enabled
}

// WaitForGitPrewarm blocks until the most recent ancestor-branch
// prewarm finishes, or ctx is done. Returns nil if no walk was
// kicked (git unavailable, prewarm disabled, etc.). Used by tests.
func (s *Server) WaitForGitPrewarm(ctx context.Context) error {
	s.gitPrewarmDoneMu.Lock()
	ch := s.gitPrewarmDone
	s.gitPrewarmDoneMu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetManager attaches a multiplex.Manager so node_edit / node_delete /
// node_refactor can route didOpen/didChange/didSave to child LSPs and
// pick up publishDiagnostics. Call once after New, before Serve.
// Manager.Start is invoked from handleInitialize so child spawn waits
// until we know which languages the workspace actually has.
func (s *Server) SetManager(mgr *multiplex.Manager) {
	s.manager = mgr
	if mgr != nil {
		mgr.OnStart = s.replayOpenDocs
		mgr.OnStop = s.onChildStop
	}
}

// Manager returns the child-LSP manager the server routes to, or nil when
// the server is index-only. Read by callers that need the manager's own
// state (child statuses, fleet) without the server's routing.
func (s *Server) Manager() *multiplex.Manager { return s.manager }

// SetDiagnosticWait sets how long an edit waits for the child LSP's
// diagnostics of the edited text (--validate-wait; default 2s).
func (s *Server) SetDiagnosticWait(d time.Duration) {
	s.diagnosticWait = d
}

// setSessionWait records a daemon session's --validate-wait; 0 leaves
// the server's own.
func (s *Server) setSessionWait(sess sessionID, d time.Duration) {
	if d <= 0 {
		return
	}
	s.sessionWaitsMu.Lock()
	defer s.sessionWaitsMu.Unlock()
	if s.sessionWaits == nil {
		s.sessionWaits = map[sessionID]time.Duration{}
	}
	s.sessionWaits[sess] = d
}

// diagWaitDuration is the active session's wait (the edit holding
// editMu), else the server's, else the default.
func (s *Server) diagWaitDuration() time.Duration {
	s.sessionWaitsMu.Lock()
	d, ok := s.sessionWaits[s.activeSession]
	s.sessionWaitsMu.Unlock()
	if ok {
		return d
	}
	if s.diagnosticWait > 0 {
		return s.diagnosticWait
	}
	return defaultDiagnosticWait
}

// SetDiagnosticSettle overrides how long the sibling rollup waits for
// the publish stream to go QUIET before sampling. Zero disables the
// wait (and restores the old race).
func (s *Server) SetDiagnosticSettle(d time.Duration) {
	s.diagnosticSettle = d
	s.diagnosticSettleSet = true
}

func (s *Server) diagSettleDuration() time.Duration {
	if s.diagnosticSettleSet {
		return s.diagnosticSettle
	}
	return defaultDiagnosticSettle
}

// SetCachePath configures persistence: on Serve start the cache loads
// from path if it exists; on Serve return (clean or otherwise) the
// current cache is written back atomically via a temp file. Empty
// path disables persistence (the default — tests get an in-memory-
// only cache). main.go sets this for production runs.
func (s *Server) SetCachePath(path string) {
	s.cachePath = path
}

// Serve reads framed JSON-RPC messages from in and writes responses to
// out until the stream closes or shutdown is observed.
func (s *Server) Serve(in io.Reader, out io.Writer) error {
	s.enc = json.NewEncoder(out)
	dec := json.NewDecoder(in)
	if !s.asyncInit {
		s.maybeLoadCache()
	}
	defer s.maybeSaveCache()
	defer s.stopFileWatch()
	// Runs first: a bring-up still going would start a watcher after
	// stopFileWatch and write the cache while it is being saved.
	defer func() { _ = s.waitReady() }()
	for {
		var msg jsonrpc.Message
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				s.stateMu.Lock()
				clean := s.shutdown
				s.stateMu.Unlock()
				if clean {
					return nil
				}
				return ErrExitWithoutShutdown
			}
			return fmt.Errorf("read: %w", err)
		}
		s.dispatch(&msg)
	}
}

// dispatch enforces the MCP lifecycle (only `initialize` allowed before
// it has been processed; nothing but `shutdown` allowed after a prior
// shutdown) and then routes to per-method handlers.
func (s *Server) dispatch(req *jsonrpc.Message) {
	if req.JSONRPC != "2.0" {
		if req.IsNotification() {
			return
		}
		s.replyError(req, errInvalidRequest, `jsonrpc field must be "2.0"`)
		return
	}

	s.stateMu.Lock()
	gotInit := s.gotInit
	shutdown := s.shutdown
	s.stateMu.Unlock()

	if !gotInit && req.Method != "initialize" {
		if !req.IsNotification() {
			s.replyError(req, errServerNotInit, "server not initialized")
		}
		return
	}
	if gotInit && req.Method == "initialize" {
		s.replyError(req, errInvalidRequest, "server already initialized")
		return
	}
	if shutdown && req.Method != "shutdown" {
		if !req.IsNotification() {
			s.replyError(req, errInvalidRequest, "server is shutting down")
		}
		return
	}

	switch req.Method {
	case "initialize":
		s.handleInitialize(req)
		s.stateMu.Lock()
		s.gotInit = true
		s.stateMu.Unlock()
	case "notifications/initialized":
		s.stateMu.Lock()
		s.initialized = true
		s.stateMu.Unlock()
	case "tools/list":
		s.handleToolsList(req)
	case "tools/call":
		s.handleToolsCall(req)
	case "resources/list":
		s.handleResourcesList(req)
	case "resources/read":
		s.handleResourcesRead(req)
	case "shutdown":
		s.stateMu.Lock()
		s.shutdown = true
		s.stateMu.Unlock()
		_ = s.waitReady() // the bring-up may still be starting the manager
		s.stopManagerIfPresent()
		s.stopFileWatch()
		s.reply(req, json.RawMessage("null"))
	default:
		if req.IsNotification() {
			return
		}
		s.replyError(req, errMethodNotFound, fmt.Sprintf("method not found: %s", req.Method))
	}
}

// IndexBuilds reports how many times BuildIndex has run on this server.
// A query that answers through the daemon never builds in its OWN process,
// so the CLI's process count staying at 0 is the proof the daemon served.
func (s *Server) IndexBuilds() int { return s.indexBuilds }

// logf is log.Printf unless the server was put in quiet mode. Only bring-up
// commentary goes through it — anything a caller must act on is returned as an
// error or written to the answer stream, never demoted to a log line.
func (s *Server) logf(format string, args ...any) {
	if s.quiet {
		return
	}
	log.Printf(format, args...)
}

// SetQuiet silences workspace bring-up logging. The query CLI sets it so a
// successful query prints its answer and nothing else.
func (s *Server) SetQuiet(q bool) { s.quiet = q }

// BuildIndex builds the symbol index for the workspace root and runs
// the binding passes over it: Tier-2 declared, Tier-3 schema-anchored,
// and the Tier-3 @derived/sqlc auto-bindings that feed the
// derivation-root registry the variance model reads.
//
// Every entry point that queries the workspace must come through here.
// Reference edges (::in/::out) resolve through s.index, so a caller
// that builds the tree WITHOUT this gets a tree that answers
// containment queries normally and silently reports no references at
// all — the failure looks like an empty result, not an error.
func (s *Server) BuildIndex() error {
	// A refusal is instant: it neither waits for a build slot nor takes one.
	if root := s.getRoot(); root != "" && !s.indexAnyway {
		if np := symbols.CheckProjectRoot(root); np != nil {
			s.setIndexCost(symbols.CostReport{})
			return np
		}
	}
	return s.runBuild(s.buildIndex)
}

func (s *Server) buildIndex() error {
	root := s.getRoot()
	if root == "" {
		return errors.New("no workspace root configured")
	}
	// Before anything costs time: a home directory or a directory of clones
	// is not one project. See symbols.CheckProjectRoot.
	if !s.indexAnyway {
		if np := symbols.CheckProjectRoot(root); np != nil {
			s.setIndexCost(symbols.CostReport{})
			return np
		}
	}
	defer s.act().start(opIndexWalk)()
	// Resolved alongside the walk so the watcher filters by exactly the
	// same set the build used, and re-resolved on every rebuild so a
	// branch switch that changes .gitignore is picked up.
	//
	// In a git repository the file set is git's own (tracked + untracked
	// not ignored): the build iterates it and walks nothing. Nested
	// repositories git reports are left out with the reason, and join the
	// ignore set so every other walk (proactive open, watcher, bindings)
	// skips them too.
	manifest := git.LoadManifest(root)
	if manifest != nil {
		// A nested repo an include covers is not left out: it
		// leaves the ignore set and the query tree's skips. An
		// include that only leads into it (OnWay) keeps it listed,
		// so the watcher and query tree stay scoped to the
		// included subpath; the build walk steps in on its own.
		var nested []git.Nested
		for _, n := range manifest.Nested {
			if s.includes.Covers(n.Dir) {
				continue
			}
			nested = append(nested, n)
		}
		s.setNested(nested)
	} else {
		s.setNested(nil)
	}
	snapshot := git.LoadIgnores(root)
	ignoredDirs := snapshot.IgnoredDirs() // before excludes join the set
	// The build scopes an OnWay nested repo itself (Covers||OnWay gate,
	// Covers as the file predicate), so its ignore set must not carry
	// such a repo: DirIgnored/KnownIgnored would prune the covered
	// subpath before that predicate runs. The watcher set below keeps
	// every nested repo and steps through OnWay ones instead. A fresh
	// LoadIgnores: WithExcludes mutates its set in place. Only when a
	// nested repo actually needs scoping: otherwise the build uses
	// the watcher set, as before, and no second git run is spent.
	ign := s.withClientDirs(root, snapshot)
	buildIgn := ign
	if manifest != nil {
		for _, n := range manifest.Nested {
			if s.includes.Covers(n.Dir) || s.includes.OnWay(n.Dir) {
				buildIgn = s.withNestedDirs(root, git.LoadIgnores(root), func(n git.Nested) bool {
					return !s.includes.Covers(n.Dir) && !s.includes.OnWay(n.Dir)
				})
				break
			}
		}
	}
	s.setIgnores(ign)
	s.indexBuilds++
	cost := symbols.NewBuildCost()
	if manifest != nil {
		for _, n := range manifest.Nested {
			// Opened only along a path: the rest of it is still left out.
			if !s.includes.Covers(n.Dir) {
				cost.LeaveOut(n.Dir, n.Reason)
			}
		}
	}
	for _, d := range ignoredDirs {
		cost.LeaveOut(d, symbols.LeftIgnored)
	}
	for _, d := range s.excludes {
		cost.LeaveOut(git.CleanExclude(d), symbols.LeftExcluded)
	}
	idx, err := symbols.Build(root, s.registry, symbols.WithCache(s.parseCache), symbols.WithCost(cost),
		symbols.WithIgnores(buildIgn), symbols.WithBudget(s.indexBudget), symbols.WithManifest(manifest),
		symbols.WithInclude(s.includes), symbols.WithSymlinkDepth(s.symlinkDep),
		symbols.WithMaxFiles(s.maxFiles))
	if err != nil {
		var be *symbols.BudgetError
		if errors.As(err, &be) {
			s.setIndexCost(be.Report) // the trace
		}
		var tm *symbols.TooManyFilesError
		if errors.As(err, &tm) {
			s.setIndexCost(symbols.CostReport{})
			return tm
		}
		return fmt.Errorf("index build failed for %s: %w", root, err)
	}
	s.setIndex(idx)
	s.setIndexCost(cost.Report())
	s.logf("index: indexed %d names from %s", len(idx.Names()), root)
	for _, line := range strings.Split(strings.TrimSpace(s.IndexCost().Text()), "\n") {
		s.logf("%s", line)
	}
	s.seedConflicted(root)

	resolver := bindings.NewResolverWithIgnores(root, buildIgn)
	if len(s.bindings) > 0 {
		n, err := resolver.Apply(idx, s.bindings)
		if err != nil {
			s.logf("index: some bindings failed validation: %v", err)
		}
		s.logf("index: applied %d declared binding site(s)", n)
		// Surface the outcome to the CLIENT, not just the log. A declared
		// cross-language link that silently did not happen is
		// indistinguishable from one nobody declared, and bindings are
		// hand-written config — a typo'd symbol or jsonpath is the expected
		// failure, not an exotic one.
		sites := 0
		for _, b := range s.bindings {
			sites += len(b.Sites)
		}
		s.setBindingReport(bindingReport{
			Bindings: len(s.bindings),
			Sites:    sites,
			Links:    n,
			Failures: resolver.Failures(),
		})
	}
	if len(s.schemas) > 0 {
		n := resolver.ApplySchemas(idx, s.schemas)
		s.logf("index: applied %d schema-anchored site(s)", n)
		// Tier-3 has the same silent-failure shape as Tier-2: a declared
		// schema that anchored nothing looks exactly like no schema at all.
		s.setSchemaReport(schemaReport{
			Declared: len(s.schemas),
			Sites:    n,
			Failures: resolver.SchemaFailures(),
		})
	}
	// Tier-3 auto: gat @derived(operationId) + sqlc derived:"table.column"
	// edges → declared source bindings, and the derivation-root registry the
	// variance model reads.
	var derivRoots []bindings.DerivRoot
	if roots := resolver.ApplyDerived(idx); len(roots) > 0 {
		derivRoots = append(derivRoots, roots...)
		s.logf("index: applied %d @derived source binding(s)", len(roots))
	}
	if roots := resolver.ApplyDerivedSQL(idx); len(roots) > 0 {
		derivRoots = append(derivRoots, roots...)
		s.logf("index: applied %d sqlc @derived column binding(s)", len(roots))
	}
	if roots := resolver.ApplyAndroid(idx); len(roots) > 0 {
		derivRoots = append(derivRoots, roots...)
		s.logf("index: applied %d Android resource binding(s)", len(roots))
	}
	s.setDerivRoots(derivRoots)
	return nil
}

// handleInitialize builds the symbol index for s.getRoot(), applies any
// Tier-2 and Tier-3 bindings, and advertises tool capability.
func (s *Server) handleInitialize(req *jsonrpc.Message) {
	building := false
	if s.getRoot() != "" && s.asyncInit {
		s.startAsyncInit()
		building = true
	} else if s.getRoot() != "" {
		// Init is the shared workspace bring-up (index + manager +
		// prewarm + watch); the daemon calls it directly. BuildIndex
		// stays out of it deliberately — a one-shot query needs none of
		// the lifecycle goroutines.
		if err := s.Init(); err != nil {
			log.Printf("mcp initialize: %v", err)
			s.setInitErr(err)
		}
	} else {
		log.Print("mcp initialize: no workspace root configured; tools will return errors")
	}

	caps := map[string]any{
		"tools": map[string]any{},
		// logging is what lets this server SPEAK unprompted. Everything
		// else here is request/response, so a conflict appearing under a
		// running agent could only be reported the next time it happened
		// to ask. A client that ignores notifications is unaffected —
		// they carry no state and nothing waits on them.
		"logging": map[string]any{},
	}
	// Advertise `resources` only when there ARE any. The modern surface ships
	// none on purpose — the 3-tool surface exists to cut prompt-token cost —
	// so claiming the capability sent every client to resources/list for an
	// empty array, and some of them to a permanently empty Resources panel.
	if len(s.resources) > 0 {
		caps["resources"] = map[string]any{}
	}

	res := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    caps,
		"serverInfo": map[string]any{
			"name":    "poly-lsp-mcp",
			"version": "0.0.0",
		},
	}
	// Declared-binding outcome, for a client that connects after the index is
	// built and so never sees the warning notification.
	if b := s.bindingHealth(); b != nil {
		res["bindings"] = b
	}
	if sc := s.schemaHealth(); sc != nil {
		res["schemas"] = sc
	}
	// What the index cost, by directory, so the client can decide what to
	// ignore. Absent when no index was built (no root). Building: the
	// report arrives in the notification that ends the bring-up.
	if building {
		res["index"] = map[string]any{"state": "building", "notification": indexLogger}
	} else if c := s.IndexCost(); c.Files > 0 {
		res["index"] = c
		err := s.waitReady()
		if data := s.setupData(err); data != nil {
			res["setup"] = data
		}
		if err != nil {
			res["indexError"] = s.indexFailure(err)
		}
	}
	s.reply(req, res)
}

// handleToolsList returns the registered tool catalog. Order is
// deterministic by name so LLM-side prompt caches don't churn.
func (s *Server) handleToolsList(req *jsonrpc.Message) {
	type listEntry struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"inputSchema"`
	}
	out := make([]listEntry, 0, len(s.tools))
	for _, t := range s.tools {
		out = append(out, listEntry{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
		})
	}
	// Sort alphabetically.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].Name > out[j].Name; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	s.reply(req, map[string]any{"tools": out})
}

// handleResourcesList returns the registered resource catalog. Output
// is sorted by URI so prompt caches don't churn across runs.
func (s *Server) handleResourcesList(req *jsonrpc.Message) {
	type listEntry struct {
		URI         string `json:"uri"`
		Name        string `json:"name"`
		Description string `json:"description"`
		MimeType    string `json:"mimeType,omitempty"`
	}
	out := make([]listEntry, 0, len(s.resources))
	for _, r := range s.resources {
		out = append(out, listEntry{
			URI:         r.URI,
			Name:        r.Name,
			Description: r.Description,
			MimeType:    r.MimeType,
		})
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].URI > out[j].URI; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	s.reply(req, map[string]any{"resources": out})
}

// handleResourcesRead returns the content of a single resource by URI.
// Unknown URIs surface as JSON-RPC -32602 InvalidParams; read errors
// from the resource itself bubble up as -32603 Internal so MCP clients
// distinguish "you asked for X that doesn't exist" from "X failed to
// produce content".
func (s *Server) handleResourcesRead(req *jsonrpc.Message) {
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.replyError(req, errInvalidParams, fmt.Sprintf("bad resources/read params: %v", err))
		return
	}
	res, ok := s.resources[p.URI]
	if !ok {
		s.replyError(req, errInvalidParams, fmt.Sprintf("unknown resource: %s", p.URI))
		return
	}
	if err := s.waitReady(); err != nil {
		s.replyError(req, errInternal, s.indexFailure(err))
		return
	}
	text, err := res.Read(s)
	if err != nil {
		s.replyError(req, errInternal, err.Error())
		return
	}
	s.reply(req, map[string]any{
		"contents": []resourceContent{{
			URI:      res.URI,
			MimeType: res.MimeType,
			Text:     text,
		}},
	})
}

// handleToolsCall dispatches to the requested tool's handler. Tool
// errors come back as `{isError: true}` content rather than JSON-RPC
// errors — that's the MCP convention so the LLM agent sees the message
// as tool output, not transport failure.
func (s *Server) handleToolsCall(req *jsonrpc.Message) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.replyError(req, errInvalidParams, fmt.Sprintf("bad tools/call params: %v", err))
		return
	}
	tool, ok := s.tools[p.Name]
	if !ok {
		s.replyError(req, errInvalidParams, fmt.Sprintf("unknown tool: %s", p.Name))
		return
	}
	if err := checkToolArgs(&tool, p.Arguments); err != nil {
		s.reply(req, map[string]any{
			"content": []Content{{Type: "text", Text: err.Error()}},
			"isError": true,
		})
		return
	}
	// What the tool needs is resolved before its first use: wait for the
	// bring-up, and refuse with the reason if it failed.
	if err := s.waitReady(); err != nil {
		s.reply(req, map[string]any{
			"content": []Content{{Type: "text", Text: s.indexFailure(err)}},
			"isError": true,
		})
		return
	}
	s.noteToolCall(localSession)
	content, isError, err := tool.Handler(s, localSession, p.Arguments)
	if err != nil {
		content = []Content{{Type: "text", Text: err.Error()}}
		isError = true
	}
	s.reply(req, map[string]any{
		"content": content,
		"isError": isError,
	})
}

// setIgnores stores the workspace's gitignore set. The WATCHER consults
// it as well as the build walk: without that, `Build` would exclude an
// ignored file and the very next write to it would put it back, so a
// session that runs a build — or switches branches — drifts back toward
// indexing everything.
// SetExcludes drops these directories (relative to the root) from the
// index and from every walk, as though .gitignore listed them. Set before
// the first build.
func (s *Server) SetExcludes(dirs []string) { s.excludes = dirs }

// SetIncludes indexes what these gitignore-style patterns cover even when a
// heuristic would leave it out (over size, minified, LFS pointer, skipped
// dir, nested repo, symlink leaving the root). Set before the first build.
func (s *Server) SetIncludes(patterns []string) { s.includes = pathpat.New(patterns) }

// SetSymlinkDepth follows symlinks at most n links deep; 0 follows none.
// New servers use symbols.DefaultSymlinkDepth.
func (s *Server) SetSymlinkDepth(n int) { s.symlinkDep = n }

// SetIndexAnyway indexes the root even when it is not a project (the home
// directory, a directory of clones). See symbols.CheckProjectRoot.
func (s *Server) SetIndexAnyway(on bool) { s.indexAnyway = on }

// SetMaxFiles sets the per-root file-count cap for the index (--max-files).
// 0 = no cap. Independent of SetIndexAnyway. Scaffold: nothing reads it yet.
func (s *Server) SetMaxFiles(n int) { s.maxFiles = n }

// excludeSet is the client's excludes alone, without git's ignores; nil
// when there are none.
func (s *Server) excludeSet() *git.IgnoreSet {
	var none *git.IgnoreSet
	return none.WithExcludes(s.getRoot(), s.excludes)
}

// loadIgnores is git's ignore set for root plus the client's excludes.
func (s *Server) loadIgnores(root string) *git.IgnoreSet {
	defer s.act().start(opIgnoreResolve)()
	return s.withClientDirs(root, git.LoadIgnores(root))
}

// withClientDirs adds the client's excludes and the nested repositories
// the last build left out to an ignore set.
func (s *Server) withClientDirs(root string, ign *git.IgnoreSet) *git.IgnoreSet {
	return s.withNestedDirs(root, ign, func(git.Nested) bool { return true })
}

// withNestedDirs is withClientDirs keeping only the nested repositories
// keep selects, for callers that scope the dropped ones themselves.
func (s *Server) withNestedDirs(root string, ign *git.IgnoreSet, keep func(git.Nested) bool) *git.IgnoreSet {
	dirs := append([]string(nil), s.excludes...)
	for _, n := range s.nestedRepos() {
		if keep(n) {
			dirs = append(dirs, n.Dir)
		}
	}
	return ign.WithExcludes(root, dirs)
}

func (s *Server) setNested(n []git.Nested) {
	s.indexMu.Lock()
	s.nested = n
	s.indexMu.Unlock()
}

// nestedRepos are the nested repositories the last build left out.
func (s *Server) nestedRepos() []git.Nested {
	s.indexMu.RLock()
	defer s.indexMu.RUnlock()
	return s.nested
}

func (s *Server) setIgnores(ig *git.IgnoreSet) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	s.ignores = ig
}

func (s *Server) getIgnores() *git.IgnoreSet {
	s.indexMu.RLock()
	defer s.indexMu.RUnlock()
	return s.ignores
}

// includeRel renders path root-relative, slash-separated, for the
// include matcher; "" when path is outside the root.
func (s *Server) includeRel(path string) string {
	root := s.getRoot()
	if root == "" {
		return ""
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(rel)
}

// includeCovers reports whether the configured includes cover path.
func (s *Server) includeCovers(path string) bool {
	if rel := s.includeRel(path); rel != "" {
		return s.includes.Covers(rel)
	}
	return false
}

// includeOnWay reports whether path lies on the route to an included path.
func (s *Server) includeOnWay(path string) bool {
	if rel := s.includeRel(path); rel != "" {
		return s.includes.OnWay(rel)
	}
	return false
}

// pathIgnored reports whether a path is gitignored relative to the
// workspace root. Safe on a nil set (non-git workspace). A path the
// include covers is not ignored, even under a nested repo the ignore
// set still excludes.
func (s *Server) pathIgnored(path string) bool {
	root := s.getRoot()
	if root == "" {
		return false
	}
	if s.includeCovers(path) {
		return false
	}
	return s.getIgnores().FileIgnored(root, path)
}

func (s *Server) setIndexCost(c symbols.CostReport) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	s.indexCost = c
}

// IndexCost reports what the last index build cost, by directory; zero
// before the first build.
func (s *Server) IndexCost() symbols.CostReport {
	s.indexMu.RLock()
	defer s.indexMu.RUnlock()
	return s.indexCost
}

func (s *Server) setIndex(idx *symbols.Index) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	s.index = idx
}

func (s *Server) getIndex() *symbols.Index {
	s.indexMu.RLock()
	defer s.indexMu.RUnlock()
	return s.index
}

func (s *Server) setDerivRoots(roots []bindings.DerivRoot) {
	m := make(map[string][]bindings.DerivRoot, len(roots))
	for _, r := range roots {
		m[r.Name] = append(m[r.Name], r)
	}
	s.derivMu.Lock()
	s.derivRoots = m
	s.derivMu.Unlock()
}

// getDerivRoots returns the @derived sources registered for name (nil if name is
// not a derivation root). More than one root = fan-in (ambiguous source).
func (s *Server) getDerivRoots(name string) []bindings.DerivRoot {
	s.derivMu.RLock()
	defer s.derivMu.RUnlock()
	return s.derivRoots[name]
}

// getRoot returns the current workspace root.
func (s *Server) getRoot() string {
	s.rootMu.RLock()
	defer s.rootMu.RUnlock()
	return s.root
}

// Root is the exported workspace root, for the daemon host (logging,
// per-root bookkeeping).
func (s *Server) Root() string { return s.getRoot() }

func (s *Server) reply(req *jsonrpc.Message, result any) {
	raw, err := json.Marshal(result)
	if err != nil {
		s.replyError(req, errInternal, err.Error())
		return
	}
	s.send(&jsonrpc.Message{JSONRPC: "2.0", ID: req.ID, Result: raw})
}

func (s *Server) replyError(req *jsonrpc.Message, code int, msg string) {
	s.send(&jsonrpc.Message{JSONRPC: "2.0", ID: req.ID, Error: &jsonrpc.Error{Code: code, Message: msg}})
}

// sendNotification pushes an unsolicited JSON-RPC notification (no id, no
// reply expected) to the client. Safe from any goroutine — send takes
// writeMu, so a push cannot interleave with a tool response on stdout.
//
// Best effort by construction: a client that never registered a handler
// simply drops it, and nothing here waits on or retries.
func (s *Server) sendNotification(method string, params map[string]any) {
	if s.notifier != nil {
		s.notifier(method, params)
		return
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return
	}
	s.send(&jsonrpc.Message{JSONRPC: "2.0", Method: method, Params: raw})
}

func (s *Server) send(m *jsonrpc.Message) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.enc == nil {
		return // driven in-process (daemon, tests): no client stream
	}
	if err := s.enc.Encode(m); err != nil {
		log.Printf("write: %v", err)
	}
}

// LoadCache warms the parse cache from disk without starting a server.
//
// For the `query` CLI, which re-parses the whole workspace on every
// invocation because it never calls Serve — measured at a ~1.8s floor on this
// repo for even `:root > *`, which touches almost nothing. The cache is keyed
// by (language, content HASH), so sharing the MCP server's file is safe by
// construction: a stale entry can only be hit by byte-identical content.
//
// Load-only on purpose. A short-lived CLI that also SAVED would write its
// partial view over the richer cache a long-running server had built.
func (s *Server) LoadCache() { s.maybeLoadCache() }

// maybeLoadCache pulls a previously-saved cache off disk when
// persistence is configured. Missing files are silently OK (first
// run). Version mismatches and decode errors are logged then ignored
// — the in-memory cache stays empty and rebuilds from scratch, which
// is always correct.
func (s *Server) maybeLoadCache() {
	if s.cachePath == "" {
		return
	}
	f, err := os.Open(s.cachePath)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("mcp: open cache %s: %v", s.cachePath, err)
		}
		return
	}
	defer f.Close()
	if err := s.parseCache.Load(f); err != nil {
		log.Printf("mcp: load cache %s: %v (continuing with empty cache)", s.cachePath, err)
		return
	}
	// logf, not log.Printf: this is workspace bring-up commentary, and the
	// `query` CLI answers on stdout and must stay quiet on stderr (e4c4c63).
	// Loading the cache from the CLI re-introduced exactly the noise that
	// commit removed.
	s.logf("mcp: loaded %d entries from %s", s.parseCache.Len(), s.cachePath)
}

// maybeSaveCache writes the current cache back to disk when
// persistence is configured. Uses temp-file + Rename so a crashed
// process doesn't leave a half-written cache. Errors are logged but
// not surfaced — failing to save a cache is never a reason to fail
// the rest of the shutdown.
func (s *Server) maybeSaveCache() {
	if s.cachePath == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.cachePath), 0o755); err != nil {
		log.Printf("mcp: mkdir cache dir: %v", err)
		return
	}
	tmp := s.cachePath + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		log.Printf("mcp: create cache tmp: %v", err)
		return
	}
	if err := s.parseCache.Save(f); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		log.Printf("mcp: save cache: %v", err)
		return
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		log.Printf("mcp: close cache tmp: %v", err)
		return
	}
	if err := os.Rename(tmp, s.cachePath); err != nil {
		_ = os.Remove(tmp)
		log.Printf("mcp: rename cache: %v", err)
		return
	}
	log.Printf("mcp: saved %d entries to %s", s.parseCache.Len(), s.cachePath)
}

// bindingReport is what BuildIndex learned about the declared bindings.
//
// The three counts are DIFFERENT units and the report keeps them apart: a
// binding declares several sites, and a site resolves to any number of graph
// links. Collapsing them produces "5 of 1 applied", which is worse than
// saying nothing.
type bindingReport struct {
	Bindings int // declared bindings
	Sites    int // declared sites across them
	Links    int // graph links actually inserted
	Failures []string
}

// setBindingReport records the outcome and, when a site failed, TELLS the
// client rather than only the log.
//
// Bindings are hand-written config declaring cross-language identity, so the
// expected failure is a typo — a symbol that is not in that file, a jsonpath
// matching nothing, a regex that found only aliases. Every one of those looks
// exactly like "no binding was declared" from the query side, which is the
// worst way for configuration to fail.
func (s *Server) setBindingReport(r bindingReport) {
	s.bindingMu.Lock()
	s.bindingReport = r
	s.bindingMu.Unlock()
	if len(r.Failures) == 0 {
		return
	}
	s.sendNotification("notifications/message", map[string]any{
		"level":  "warning",
		"logger": "poly-lsp-mcp/bindings",
		"data": fmt.Sprintf(
			"%d of %d declared binding site(s) failed to resolve; their cross-language links DO NOT EXIST, so ::in/::out will not cross there: %s",
			len(r.Failures), r.Sites, strings.Join(r.Failures, "; ")),
	})
}

// bindingSummary is the initialize-time view of the same thing, for a client
// that connects after the index is built and never sees the notification.
func (s *Server) bindingHealth() map[string]any {
	s.bindingMu.Lock()
	r := s.bindingReport
	s.bindingMu.Unlock()
	if r.Bindings == 0 {
		return nil
	}
	out := map[string]any{
		"bindings": r.Bindings,
		"sites":    r.Sites,
		"links":    r.Links,
	}
	if len(r.Failures) > 0 {
		out["failed"] = r.Failures
	}
	return out
}

// checkToolArgs rejects an argument this tool does not have.
//
// Every handler decodes with encoding/json, which DROPS unknown fields, so a
// misspelled or wrong-surface argument was silently discarded and the tool
// answered a different question than the one asked. The results looked right,
// which is what makes it bad: structure(file:"svc.go") ignored `file` (the
// arg is `path`) and returned the whole workspace listing;
// search(pattern:…, file:"util.ts") returned hits from a different file;
// node_read(node:…, lineLimt:2) ignored the cap and returned everything.
//
// The schema already lists what each tool takes, so this needs no per-handler
// change: compare the keys actually sent against the declared properties, and
// suggest the nearest declared name.
func checkToolArgs(tool *Tool, args json.RawMessage) error {
	if len(args) == 0 {
		return nil
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(args, &got); err != nil {
		return nil // let the handler report a malformed payload in its own terms
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil || len(schema.Properties) == 0 {
		return nil
	}
	known := make([]string, 0, len(schema.Properties))
	for k := range schema.Properties {
		known = append(known, k)
	}
	sort.Strings(known)
	allowed := make(map[string]bool, len(schema.Properties)+len(tool.Undeclared))
	for k := range schema.Properties {
		allowed[k] = true
	}
	for _, k := range tool.Undeclared {
		allowed[k] = true
	}

	var unknown []string
	for k := range got {
		// "_meta" and friends are protocol-level, not tool arguments.
		if strings.HasPrefix(k, "_") {
			continue
		}
		if !allowed[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)

	msgs := make([]string, 0, len(unknown))
	for _, u := range unknown {
		if near := rankNames(u, known, 7); len(near) > 0 {
			msgs = append(msgs, fmt.Sprintf("%q (did you mean %q?)", u, near[0]))
		} else {
			msgs = append(msgs, fmt.Sprintf("%q", u))
		}
	}
	return fmt.Errorf("%s has no argument %s. It takes: %s. "+
		"Nothing was run — an ignored argument would have answered a different question than the one you asked",
		tool.Name, strings.Join(msgs, ", "), strings.Join(known, ", "))
}

// schemaReport is what BuildIndex learned about the declared Tier-3 schemas.
type schemaReport struct {
	Declared int // schema files declared
	Sites    int // schema-anchored sites inserted
	Failures []string
}

// setSchemaReport records the outcome and warns the client when a declared
// schema anchored nothing.
//
// Identical reasoning to setBindingReport, and the same failure shape: a
// schema whose path is wrong, whose dialect is misspelled, or which the
// dialect cannot read produces no anchors at all — and no anchors is exactly
// what "I declared no schemas" produces. The stderr diagnostic is excellent
// and the model never sees it.
func (s *Server) setSchemaReport(r schemaReport) {
	s.bindingMu.Lock()
	s.schemaReport = r
	s.bindingMu.Unlock()
	if len(r.Failures) == 0 {
		return
	}
	s.sendNotification("notifications/message", map[string]any{
		"level":  "warning",
		"logger": "poly-lsp-mcp/schemas",
		"data": fmt.Sprintf(
			"%d of %d declared schema(s) anchored NOTHING, so no cross-language identity was "+
				"established from them and ::in/::out will not cross there: %s",
			len(r.Failures), r.Declared, strings.Join(r.Failures, "; ")),
	})
}

// schemaHealth is the initialize-time view, for a client that connects after
// the index is built and never sees the notification.
func (s *Server) schemaHealth() map[string]any {
	s.bindingMu.Lock()
	r := s.schemaReport
	s.bindingMu.Unlock()
	if r.Declared == 0 {
		return nil
	}
	out := map[string]any{"declared": r.Declared, "sites": r.Sites}
	if len(r.Failures) > 0 {
		out["failed"] = r.Failures
	}
	return out
}

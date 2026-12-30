package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iodesystems/poly-lsp-mcp/config"
	"github.com/iodesystems/poly-lsp-mcp/internal/git"
	"github.com/iodesystems/poly-lsp-mcp/internal/pathpat"
	"github.com/iodesystems/poly-lsp-mcp/symbols"
)

// This file is the MODERN selector engine: a real-CSS-shaped grammar
// (.class / #id / pseudo-classes / combinators) evaluated over ONE
// unified node tree that crosses the dir → file → symbol → argument
// boundary. The LEGACY engine in node_query.go (bare `type[name=x]`
// grammar, per-file symbol lists only) is untouched and still backs the
// legacy 9-tool surface.
//
// The unified tree:
//
//	.project#<basename-of-root>     <- matched by :root
//	  .dir#<relpath>                (nested arbitrarily)
//	    .file#<relpath>
//	      <symbol classes, dotted-nested>
//	        .argument#<param-name>
//
// :root is a PSEUDO-CLASS, not a type selector — exactly as in CSS,
// where :root matches the document's root ELEMENT (html). Here the
// workspace's root element is the single synthesized .project node, so
// `:root` and `.project` select the same one node. That is what makes
// the canonical `:root > *` mean "top-level dirs + files".
//
// Exactly ONE .project node is always synthesized, even though this
// server only ever has one configured root (s.root is a single string).
// The level exists so the tree SHAPE is uniform regardless of how many
// roots exist today or later; no multi-root config is plumbed.

// ----------------------------------------------------------- node tree

// treeNode is one node in the unified tree. Every node carries two
// matchable ids so `#id` can name a node the way a caller naturally
// would (see nodeIDs):
//
//   - leaf — a symbol's last dotted segment, or a dir/file's basename.
//   - full — a symbol's dotted path, or a dir/file's workspace-relative
//     path.
type treeNode struct {
	class string // "project"|"dir"|"file"|<symbol class>|"argument"|"annotation"|"external"
	leaf  string
	full  string
	alias string // extra id (an annotation's own name, e.g. app.route)
	// domain gates ownership: "" = owned (workspace, rw). "external" = a
	// child-LSP resolved this far end OUTSIDE the git root (stdlib, a dep)
	// — a read-only STUB, nameable but [not indexed]. The North Star axis
	// that will later gate mutation/budget; today it just marks the boundary.
	domain    string
	commentAt [2]int // joined doc-comment span above this symbol (0 = none); ::comment reads it
	bodyAt    int    // line a callable's body begins (0 = none); splits ::signature | ::body
	nameAt    [2]int // [line, col] of the symbol's NAME — where an LSP is queried (.implements)
	genText   string // inline source of a generated ::signature/::body node (empty otherwise)

	file string // workspace-relative file path ("" for project/dir)
	sym  string // dotted sym path ("" for project/dir/file)
	at   [2]int // [startLine, endLine]; zero for project/dir (no span)

	parent   *treeNode
	children []*treeNode

	// depth from the project node (project itself = 0).
	depth int

	// Pre-order sort key. fileOrd is the creation sequence of the
	// project/dir/file walk (symbols inherit their file's); symOrd is the
	// symbol's source-order sequence within its file (0 for non-symbols).
	// Sorting by (fileOrd, symOrd) reproduces a full pre-order walk
	// WITHOUT forcing every file's symbols to load just to order results.
	fileOrd int
	symOrd  int

	// loaded guards lazy symbol parsing for file nodes: a file's
	// symbol children are only parsed when something actually walks
	// into the file (see engine.kids). This is what keeps the
	// canonical `:root > *` tour from parsing the whole workspace.
	loaded bool
	abs    string // absolute path, for lazy loading + source reads

	// Ref nodes (class == "ref") — a reified reference edge, generated
	// under its innermost enclosing symbol (.out: under the SOURCE;
	// .in: under the TARGET). `at` is the SITE line, `file`/`abs` the
	// site's file, and the far end(s) are this node's only children.
	// Generated: `*` never matches one and walks never enter one — only
	// naming ::in/::out does (the CSS pseudo-element contract).
	refDir string // "in" | "out"
	// refCol is the site's column. `at` holds only the line, which is not
	// enough to tell two edges apart: `foo(foo)` is a call and a plain read
	// on one line, and collapsing them would drop a real edge. Only the
	// dedupe in dedupGenerated reads it.
	refCol      int
	refKind     string      // "call" | "type" | "import" | ""  (the KIND axis)
	refPos      string      // "return" | "param" | "field" | "var" | ""  (the POSITION axis)
	refDataFlow string      // "read" | "write" | "ptr" | ""  (the DATA-FLOW axis)
	refConf     string      // refLexical (name-unique) | refLSP (child LSP settled it) | refUnsettled (ambiguous guess)
	refFar      []*treeNode // the far end(s) — >1 only under name collisions
	// conflict is set on a ::conflict node: the parsed region, so ::mine /
	// ::theirs / ::base are a lookup rather than a re-parse, and so the
	// result can report which ref each side came from.
	conflict *conflictRegion
	// conflictLabel is the ref a SIDE came from, as git wrote it on the
	// marker: "HEAD", a branch, or "e0cfa59 (subject)". It is the side's
	// real identity — under a rebase "ours" is the upstream being replayed
	// onto and "theirs" is your own commit, so position alone misleads
	// exactly when a caller is most confused.
	conflictLabel string

	// Side-symbol provenance: set only on symbols minted under a
	// ::mine/::theirs/::base node from that side's whole-file
	// reconstruction. sideTag is "mine"|"theirs"|"base"; reconAt is
	// the span in reconstructed coordinates, while at is the mapped
	// on-disk span (reconSpanToDisk) — the two differ inside conflict
	// regions, where the disk file still holds the markers.
	sideTag string
	reconAt [2]int

	// The node's generated ref children, materialized lazily and kept OUT
	// of children so containment walks and `*` never see them.
	//
	// The two directions are built and cached SEPARATELY because they
	// cost wildly different amounts and no caller wants both. Outgoing
	// reads this node's OWN file. Incoming asks the index for every
	// occurrence of the node's NAME workspace-wide, so its cost scales
	// with how common the name is — measured at ~20-45k work units per
	// occurrence, where the whole default budget is 200k.
	//
	// Building both halves regardless of the question made ::out pay the
	// ::in bill: #New::out cost 1.78M work and returned the same 49
	// matches that 140k buys now. Direction is therefore REQUIRED to ask
	// for refs; there is no "both".
	refsOut       []*treeNode
	refsIn        []*treeNode
	refsOutLoaded bool
	refsInLoaded  bool

	// Fragment nodes (class == "fragment") — a matched line of the
	// host's own source, minted by ::grep. frag carries the match text
	// plus any -A/-B/-C context, clipped to the host's span.
	frag *grepHit
}

// addr renders the node's address — the exact string node_read /
// node_edit accept. Dirs get their relpath (addressing one is a clear
// error at read/edit time, not here). A ref node addresses its SITE:
// "<file>@<line>" — reading it is the site line, editing it edits the
// call site.
func (n *treeNode) addr() string {
	switch n.class {
	case "project":
		return n.full
	case "dir", "file":
		return n.file
	case "ref", "fragment", "comment":
		return fmt.Sprintf("%s@%d", n.file, n.at[0])
	case "signature", "body", "conflict", "mine", "theirs", "base":
		// A RANGE address so node_read/node_edit hit the whole span (these
		// are multi-line, unlike a ref/grep line).
		return fmt.Sprintf("%s@%d-%d", n.file, n.at[0], n.at[1])
	case "external":
		return n.full // module@version#sym — the external identity, not a workspace path
	}
	if n.sideTag != "" {
		// A side symbol: the ::side tag is what keeps it from
		// resolving against the marker-laden disk bytes the way a
		// bare file#sym would. With a symbol path it addresses by
		// name; without one, by its (disk-mapped) range.
		if n.sym != "" {
			return fmt.Sprintf("%s::%s#%s", n.file, n.sideTag, n.sym)
		}
		return fmt.Sprintf("%s::%s@%d-%d", n.file, n.sideTag, n.at[0], n.at[1])
	}
	if n.sym == "" {
		return n.file
	}
	return n.file + "#" + n.sym
}

// nodeIDs returns every string `#id` may match for this node. A symbol
// answers to its leaf name, its dotted path, AND its full
// "<file>#<sym>" address (so `:references(#'app.go#Start')` works); a
// dir/file answers to its basename AND its workspace-relative path
// (both are legitimate ways to name it — basename matching can be
// ambiguous across dirs, which is fine: that ambiguity is resolved as
// an error at addressing time, not silently).
func (n *treeNode) nodeIDs() []string {
	switch n.class {
	case "project":
		return []string{n.full}
	case "dir", "file":
		return []string{n.leaf, n.full}
	case "ref":
		// A ref answers to its FAR END's ids — ::out.call#'Save'
		// names the edge by what it points at (or, for .in, points from).
		var ids []string
		for _, f := range n.refFar {
			ids = append(ids, f.nodeIDs()...)
		}
		return ids
	case "fragment", "comment", "signature", "body":
		return nil // generated source region: no name to match by #id
	case "external":
		// The bare symbol (#Writer) and the full external identity
		// (#'io@go1.21#Writer'); no workspace address.
		return []string{n.leaf, n.full}
	}
	ids := []string{n.leaf, n.full, n.file + "#" + n.sym}
	if n.sideTag != "" {
		ids = append(ids, fmt.Sprintf("%s::%s#%s", n.file, n.sideTag, n.sym))
	}
	// Also answer to file#leaf for a NESTED symbol, so the natural
	// `#'app.go#Start'` matches the method `app.go#Server.Start` — a model
	// rarely knows the receiver type, and the emitted address still carries
	// the full path. (dogfooding: file#method silently returned nothing.)
	if n.leaf != n.sym {
		ids = append(ids, n.file+"#"+n.leaf)
	}
	if n.alias != "" {
		ids = append(ids, n.alias) // an annotation's own name (app.route)
	}
	return ids
}

// nameIDs is the `[name]` axis: what the node is CALLED. It is nodeIDs
// minus every id that is really a LOCATION — a symbol's "<file>#<sym>"
// address and a dir/file's workspace-relative path. Those moved to
// [path].
//
// Keeping locations here made [name] quietly answer path questions:
// func[name*=test] matched every func in a _test.go file (508 of them,
// via the address id) instead of the ~6 funcs actually named *test*.
// A filter that says `name` and means `name or path` has no spelling
// left for "named test" — hence two axes.
//
// #id is unaffected: it keeps matching addresses through nodeIDs.
func (n *treeNode) nameIDs() []string {
	switch n.class {
	case "project":
		return []string{n.full}
	case "dir", "file":
		return []string{n.leaf} // .full is the PATH — [path] owns it
	case "ref":
		var ids []string
		for _, f := range n.refFar {
			ids = append(ids, f.nameIDs()...)
		}
		return ids
	case "fragment":
		return nil
	}
	return []string{n.leaf, n.full} // leaf + dotted path; NOT the address
}

// nodePath is the `[path]` axis: where the node LIVES, workspace-
// relative. A symbol, edge or fragment answers with its FILE's path —
// that is where it lives. The project IS the root, so it has no path
// inside the workspace and matches no [path] filter.
func nodePath(n *treeNode) string {
	if n.class == "project" {
		return ""
	}
	return n.file
}

// engine holds one query's tree and the server it reads through.
type engine struct {
	s       *Server
	project *treeNode
	// excl is the client's excludes, resolved once per walk.
	excl *git.IgnoreSet
	// named are the paths the selector names. Inside a skipped directory
	// (node_modules, vendor, dist…) or a nested repository the walk reaches
	// those and nothing else.
	//
	// A skipped directory is out of broad traversal because it is large,
	// trivial and collateral: a query for `func` must not walk every
	// dependency. But a selector that names a path inside one is asking for
	// exactly that, so the walk follows the named path and nothing beside it.
	named []string
	// inc is the caller's include patterns: any dead end one matches is
	// entered and walked fully, not just along a named path. See pathpat.Set.
	inc *pathpat.Set
	// nested are the nested repositories the index left out (worktrees,
	// other clones), by dir → reason: skipped like node_modules.
	nested map[string]string
	// pruned and deadEnds are the query's dead ends, rolled up by reason:
	// what the walk did not enter (dirs; files for shadowed), and edges a
	// child LSP resolved into left-out code. See leftOutRollup.
	pruned   map[string]int
	deadEnds map[string]int
	// shadow hides a file behind a stronger-typed sibling (foo.js beside
	// foo.ts) unless the selector names the file: namedFiles.
	shadow     *config.ShadowChecker
	namedFiles map[string]bool

	// ordSeq feeds treeNode.fileOrd during the workspace walk.
	ordSeq int

	// cap short-circuits the base walk once this many matches exist:
	// `--limit 5` should not pay for 24,590. Zero = uncapped.
	//
	// It is only ever SET for a selector whose evaluation is a single
	// document-ordered walk (see cappableList) — the composition and
	// union paths are set-based, so stopping them early could drop a
	// node that sorts ahead of one already collected.
	cap int
	// capHit records that the walk actually stopped early, which makes
	// every count downstream a FLOOR rather than a total.
	capHit bool

	// fileByRel indexes file nodes by workspace-relative path — how a
	// reference site (which is file+line) becomes a tree node again.
	fileByRel map[string]*treeNode

	// readFile is the content source for this query: a file's bytes by
	// absolute path. Defaults to os.ReadFile (the working tree); a --rev
	// query replaces it with a git-backed reader (git show ref:path) so
	// the tree and every read come from the ref, not a checkout.
	readFile func(abs string) ([]byte, error)
	// revFiles is the ref's file set (git ls-tree) — non-nil only for a
	// --rev query, whose tree is built from THIS list instead of an
	// os.ReadDir walk of the working tree.
	revFiles []string

	// Per-query memos. All are keyed for the life of ONE query: the tree
	// and the index don't change under a running evaluation.
	//
	// siteCache: classified non-declaration sites per file (ref-node
	// materialization).
	// declsByName: every declared node per name — the far ends of
	// outgoing edges.
	// lineCache: a file's split lines, read once per query. See fileLines.
	lineCache map[string][]string

	// symCache: parsed symbols per abs file, shared by decl-site checks
	// and enclosing-symbol lookups.
	siteCache   map[string][]refSite
	declsByName map[string][]*treeNode
	symCache    map[string][]symbols.Symbol

	// noPushdown disables the leading-ref cardinality pushdown. Only the
	// equivalence test sets it, to prove the fast path returns the same
	// nodes as the full scan.
	noPushdown bool

	// noPlan disables the descendant-chain reorder (planReorder). Only the
	// equivalence test sets it, to prove the reorder returns the same
	// nodes as the forward evaluation.
	noPlan bool

	// The child-LSP precision pass (see precision.go). lspLeft is the
	// per-query round-trip budget; asked/resolved report what the answer
	// is actually made of, so a partly-lexical graph says so instead of
	// passing itself off as resolved.
	lspLeft     int
	lspAsked    int
	lspResolved int
	// lspOff: the languages whose child this query's client does not use
	// (lsp_off; see lsp_off.go). Set by buildTreeFor for the stdio
	// client; a daemon session's query sets its own (forSession).
	lspOff map[string]bool

	// The LSP cap is set LAZILY on the first round-trip (ensureLSPCap): an
	// explicit server cap, else one TUNED from the workspace collision rate
	// (collAmbiguous of collTotal declared names). lspCapChosen records the
	// value for the legibility note; capTuned marks it as workspace-derived.
	lspCapReady   bool
	lspCapChosen  int
	collTotal     int
	collAmbiguous int
	capTuned      bool

	// Per-transitive-walk precision, for the hop-aware precisionNote: the
	// deepest hop any repeated ::in/::out reached, the shallowest hop that
	// carried an unsettled edge, and how many distinct unsettled edges the
	// walk crossed. hopCounted dedupes a ref node reached at more than one
	// hop (a bounded walk can revisit). Set only for genuinely repeated
	// edge elements ({m,}/{m>1}); a single hop leans on the aggregate line.
	maxHopReached    int
	unsettledFromHop int
	transUnsettled   int
	hopCounted       map[*treeNode]bool

	// breadthBlown is the tip count an edge element was asked to expand when
	// the breadth guard stopped it — the number that explains the result far
	// better than "the clock ran out" does.
	breadthBlown int

	// firstHop is the hop at which each node was FIRST reached by a
	// transitive edge walk. The walk is a level-synchronous BFS, so
	// first-reached is fewest-hops — no priority queue needed, the frontier
	// already arrives in distance order. Kept so a result can say how far
	// away it is instead of only THAT it is reachable: "reachable" without a
	// distance cannot distinguish a direct call from a four-hop chain, which
	// is most of what a caller wants to know from a {1,n} walk.
	firstHop map[*treeNode]int

	// pathChain is the CHAIN a {m,n}:path walk crossed to reach each end
	// ref node: the ordered ref nodes (edges) of the FIRST — fewest-hops —
	// simple path to it, recorded when the BFS frontier first reaches the
	// node, the same first-wins rule firstHop applies. Only pathCapture
	// elements write it. A `> *` far-end row reads it through reachedVia,
	// exactly the way `hop` is read in the row mapper.
	pathChain map[*treeNode]*walkPath

	// reachedVia is the ref node a crossed far end came through, so a result
	// produced by `::out.call > *` can still report the call site and the
	// edge's confidence. See kids().
	reachedVia map[*treeNode]*treeNode

	// recursiveUnconfirmed records that a :recursive test hit a self-edge
	// it could NOT confirm because no child LSP was reachable — so the
	// answer is under-resolved (a real recursion may be missed, since a
	// name-unique self-edge is trusted only once the LSP says it IS a
	// self-call). The result says so rather than reading as "none found".
	recursiveUnconfirmed bool

	// fragCache: minted ::grep fragments per host per pattern, so the
	// same host+pattern yields the SAME nodes across a query (set
	// semantics need identity).
	fragCache map[*treeNode]map[string][]*treeNode

	// countRollup: a ::grep('-c …') mints no line rows; the per-file
	// match counts ARE the answer, accumulated here as hosts are walked.
	countRollup map[string]int
	// countedFrag: the (file, line) sites already counted for one -c
	// compound — the bare ::grep('x') hosts NEST (file ⊃ type ⊃ method all
	// contain the same lines), and without this the same line would be
	// counted once per host.
	countedFrag map[string]map[string]bool

	// sideSymSeen: side-symbol paths already minted for this query,
	// keyed "side\x00sym". loadSideSymbols runs once per side node
	// (per conflict region), so a local seen set would mint the same
	// (side, sym) once per region; the engine-level set makes dedup
	// per (side, symbol path) across all regions, first occurrence wins.
	sideSymSeen map[string]bool

	// commentCache: the generated ::comment node per host (see commentOf).
	commentCache map[*treeNode]*treeNode

	// genPartCache: the generated ::signature/::body node per host per part.
	genPartCache map[*treeNode]map[string]*treeNode

	// implRefCache: `.implements` edges per host per direction, built on
	// demand from the child LSP (textDocument/implementation). Separate
	// from the site-based refsIn/refsOut because implements has no lexical
	// site — it is a semantic relation only an LSP knows.
	implRefCache map[*treeNode]map[string][]*treeNode
	// importRefCache: `::in.import` edges per host, built on demand from
	// the index's import DECLARATIONS. Separate from refsIn for the mirror
	// reason: in java/kotlin an import is a decl, so it is excluded from
	// reference sites and the class it names has no incoming edge without
	// this. See importRefs. `in` only, so no direction key.
	importRefCache map[*treeNode][]*treeNode
	// implementsUnavailable records that a `.implements` query could not
	// reach a child LSP, so the answer is "unavailable", never "none".
	implementsUnavailable bool

	// selfSetCache: full-workspace match sets for :not/:is chain inners,
	// keyed by the inner AST's backing array.
	selfSetCache map[string]map[*treeNode]bool

	// The query-wide WORK budget: every node visited, edge crossed, and
	// site/line scanned spends one unit. A hop bound would guard the
	// wrong axis (breadth, not depth, is the cost; capping hops silently
	// under-reports — the grep-looked-complete failure). The budget
	// guards the real risk (hot-name fan-out on a big workspace) and
	// trips LOUDLY: partial results, flagged, with the repair recipe.
	workLeft     int
	workExceeded bool

	// probing marks a zero-result HINT probe (query_hint.go), which reuses
	// this engine to re-run a relaxed selector. A probe may spend the ops
	// budget and read anything already computed, but it may NOT do new edge
	// work: no child-LSP round-trip, no ref set built that the caller's own
	// query did not already build. probeDegraded records that it tried —
	// the probe's result is then discarded, because a hint assembled from a
	// degraded edge set could name a node the caller's retry won't return.
	probing       bool
	probeDegraded bool

	// hintOpsLeft / hintDeadline are the allowance shared by ALL probes for
	// one zero result, set once by zeroResultHint. Two limits because
	// neither alone is enough: ops are deterministic but do not price a
	// tree-sitter parse (one spend, tens of ms), and the clock does not
	// bound a tight in-memory loop.
	hintOpsLeft  int
	hintDeadline time.Time

	// startedAt is when this query's tree was built — the baseline for
	// "a hint may not cost more than the answer it explains".
	startedAt time.Time

	// deadline is a wall-clock budget (ms mode): spend() trips when the
	// clock passes it. Zero = no time limit (ops mode only). timedOut
	// records that the TIME limit tripped, not the work budget — the
	// distinction matters because a time-truncated result is NON-
	// deterministic (it stops wherever the clock lands), where the ops
	// budget truncates deterministically.
	deadline  time.Time
	timedOut  bool
	spendTick int // spend counter, so the clock is read every Nth spend not every one

	// Cost trace (always-on, ~free): costStack is the element chain under
	// evaluation. spend() increments the top FRAME's counter (a slice
	// index, no map), and evalElems flushes each frame to elemCost on pop
	// — so the hot path pays a single add, not a map write. blownElem is
	// the element on top when the budget tripped. A budget blow renders
	// the selector annotated with these, pointing at what ate the budget.
	costStack []costFrame
	elemCost  map[*selElem]int
	blownElem *selElem
}

// spend charges n work units; false means the budget is gone and the
// caller should stop expanding (results become partial + flagged).
// costFrame bills one element's evaluation. Its spent counter is flushed
// to elemCost when the frame pops (evalElems), so spend() only touches a
// slice index.
type costFrame struct {
	el    *selElem
	spent int
}

func (e *engine) spend(n int) bool {
	if len(e.costStack) > 0 {
		e.costStack[len(e.costStack)-1].spent += n
	}
	if e.workExceeded {
		return false
	}
	// Wall-clock budget (ms mode): read the clock every 256th spend — a
	// time check per work unit would dominate a fast query, and ms
	// granularity does not need finer sampling.
	if !e.deadline.IsZero() {
		e.spendTick++
		// Check on the first spend (an already-expired budget trips at
		// once) then every 256th — finer sampling would tax a fast query.
		//
		// A hint PROBE samples every spend instead. Its whole budget is
		// ~10-50 ms, and one spend can hide a tree-sitter parse, so a
		// 256-spend stride overshoots by multiples of the allowance rather
		// than a fraction of it (measured: 75 ms against a 10 ms budget).
		// A time.Now() per work unit is ~30 ns and the probe is capped at
		// 50k of them; paying 1.5 ms to make the bound real is the trade.
		if (e.probing || e.spendTick == 1 || e.spendTick&0xff == 0) && time.Now().After(e.deadline) {
			e.workExceeded = true
			e.timedOut = true
			if len(e.costStack) > 0 {
				e.blownElem = e.costStack[len(e.costStack)-1].el
			}
			return false
		}
	}
	e.workLeft -= n
	if e.workLeft < 0 {
		e.workExceeded = true
		if len(e.costStack) > 0 {
			e.blownElem = e.costStack[len(e.costStack)-1].el
		}
		return false
	}
	return true
}

// defaultBudgetMs is the omitted-budget wall clock for a SMALL workspace,
// and the floor for every other one. See defaultBudget.
const defaultBudgetMs = 10_000

// budgetPerKSite is how much clock a workspace earns per 1,000 indexed
// names, on top of the floor.
//
// A fixed budget measures the wrong thing. The work a given selector implies
// scales with the corpus — the same `::in.call` crosses ten times the edges
// in a repo ten times the size — so a flat 10s is generous on a small tree
// and, on a large one, is spent before the walk is interesting. Worse, the
// tree BUILD comes out of it: on this repo that is already ~2.3s of the 10,
// and it grows with the corpus too, so the fixed budget shrinks in the only
// term that matters as the workspace grows.
//
// Deliberately gentle (1s per 1,000 names) and clamped to the SAME ceiling
// an explicit budget gets (maxBudgetMs): this is a timeout, and a timeout
// that scales without limit is not one. A caller who genuinely wants more
// passes an explicit budget — and hits the same wall.
const budgetPerKSite = 1_000 // ms per 1,000 indexed names

// breadthSample is how many tips an edge element expands before the breadth
// guard projects the rest. Big enough that one unusually cheap or expensive
// name does not set the rate, small enough that the sample itself is not the
// cost being avoided.
const breadthSample = 64

// defaultBudget returns the omitted-budget wall clock for this workspace.
func (s *Server) defaultBudget() time.Duration {
	ms := defaultBudgetMs
	if idx := s.getIndex(); idx != nil {
		ms += idx.Cardinality() * budgetPerKSite / 1000
	}
	return time.Duration(min(ms, maxBudgetMs)) * time.Millisecond
}

// kids returns n's children, parsing a file's symbols on first use.
// A ref node's children are its FAR END(s) — that is how a chain
// continues through a named gate ("::out.call > #'B'").
func (e *engine) kids(n *treeNode) []*treeNode {
	if n.class == "ref" {
		// Crossing a ref is where the EDGE stops being visible: what comes
		// back is a plain symbol, so `::out.call` (which reports the call
		// site, the far end and a conf of lsp|lexical|unsettled) and
		// `::out.call > *` (which reports none of it) answered the same
		// question at very different levels of honesty. Remember the edge so
		// the far end can still say how it was reached and how sure that is.
		//
		// FIRST edge wins, matching firstHop: under a repeated walk the
		// earliest crossing is the shortest route, and a later one would
		// relabel a near result with a distant edge.
		if e.reachedVia == nil {
			e.reachedVia = map[*treeNode]*treeNode{}
		}
		for _, f := range n.refFar {
			if _, seen := e.reachedVia[f]; !seen {
				e.reachedVia[f] = n
			}
		}
		return n.refFar
	}
	if n.class == "file" && !n.loaded {
		n.loaded = true
		e.loadFileSymbols(n)
	}
	if (n.class == "mine" || n.class == "theirs" || n.class == "base") && !n.loaded {
		n.loaded = true
		e.loadSideSymbols(n)
	}
	return n.children
}

// loadFileSymbols parses one file and hangs its symbol tree off the
// file node. Symbols arrive FLAT with dotted paths; nesting is rebuilt
// by attaching each symbol to the deepest already-created ancestor
// prefix (FileSymbols emits owners before their members, so the parent
// always exists by the time a child is attached).
func (e *engine) loadFileSymbols(f *treeNode) {
	lang := e.s.languageForFile(f.abs)
	if lang == "" {
		return
	}
	content, err := e.readFile(f.abs)
	if err != nil {
		return
	}
	// Through the server-level cache: buildTree makes a fresh engine per
	// query, so parsing here is repeat work from the second query onward.
	// Keyed by content hash, so an edited file simply misses.
	syms, ok := e.s.symCache.Get(lang, content)
	if !ok {
		var err error
		syms, err = symbols.FileSymbols(lang, content)
		if err != nil {
			return
		}
		e.s.symCache.Put(lang, content, syms)
	}
	if len(syms) == 0 {
		return
	}
	bySym := make(map[string]*treeNode, len(syms))
	for i, sym := range syms {
		parent := f
		if j := strings.LastIndex(sym.Sym, "."); j >= 0 {
			if p, ok := bySym[sym.Sym[:j]]; ok {
				parent = p
			}
		}
		n := &treeNode{
			class:     sym.Class,
			leaf:      lastSeg(sym.Sym),
			full:      sym.Sym,
			alias:     sym.Alias,
			commentAt: [2]int{sym.CommentStartLine, sym.CommentEndLine},
			bodyAt:    sym.BodyStartLine,
			nameAt:    [2]int{sym.NameStartLine, sym.NameStartCol},
			file:      f.file,
			sym:       sym.Sym,
			at:        [2]int{sym.DeclStartLine, sym.DeclEndLine},
			parent:    parent,
			depth:     parent.depth + 1,
			abs:       f.abs,
			fileOrd:   f.fileOrd,
			symOrd:    i + 1,
		}
		bySym[sym.Sym] = n
		parent.children = append(parent.children, n)
	}
}

// nodeByAddr resolves a workspace-relative file path plus dotted sym
// path back to its tree node (sym "" = the file node itself). This is
// how a reference SITE re-enters the tree during a :parents move.
// nodeByAddr resolves a (file, sym-path) to its tree node, disambiguating
// colliding sym paths by which node's span contains `line` (0 = don't
// care). module main and func main share the path "main"; the site's
// line picks the one it lives in. A name match is kept as a fallback so a
// zero or slightly-off span still resolves to something.
func (e *engine) nodeByAddr(rel, sym string, line int) *treeNode {
	f := e.fileByRel[rel]
	if f == nil || sym == "" {
		return f
	}
	var find func(n *treeNode) *treeNode
	find = func(n *treeNode) *treeNode {
		var fallback *treeNode
		for _, c := range e.kids(n) {
			if c.sym == sym {
				if line == 0 || (line >= c.at[0] && line <= c.at[1]) {
					return c
				}
				if fallback == nil {
					fallback = c
				}
				continue
			}
			if strings.HasPrefix(sym, c.sym+".") {
				if r := find(c); r != nil {
					return r
				}
			}
		}
		return fallback
	}
	return find(f)
}

// buildTree synthesizes the project node and walks the workspace into
// dir/file nodes. File symbols are NOT parsed here (see kids).
func (s *Server) buildTree() (*engine, error) { return s.buildTreeFor("") }

// buildTreeFor is buildTree for one selector: a path the selector names
// inside a skipped directory is walked, so it can match. include opens dead
// ends wholesale: see pathpat.Set.
func (s *Server) buildTreeFor(selector string, include ...string) (*engine, error) {
	root := s.getRoot()
	if root == "" {
		return nil, fmt.Errorf("no workspace root configured")
	}
	project := &treeNode{
		class: "project",
		leaf:  filepath.Base(root),
		full:  filepath.Base(root),
		abs:   root,
	}
	e := &engine{s: s, project: project, fileByRel: map[string]*treeNode{},
		elemCost: map[*selElem]int{}, startedAt: time.Now(), lspOff: s.lspOff(localSession)}
	e.readFile = os.ReadFile
	if s.queryWorkBudget > 0 {
		// An explicit server-level ops budget (tests, --legacy paths):
		// deterministic, no wall clock.
		e.workLeft = s.queryWorkBudget
	} else {
		// Omitted default: a corpus-scaled wall-clock budget with the ops
		// cap as a backstop. Most queries finish well under it (so stay
		// deterministic); only a genuinely huge one hits the clock. A
		// caller wanting reproducibility passes an Nops budget.
		e.deadline = time.Now().Add(s.defaultBudget())
		e.workLeft = maxBudgetOps
	}
	// lspLeft is set lazily on the first round-trip (ensureLSPCap), so a
	// non-edge query never pays to compute the workspace-tuned cap.
	e.excl = s.excludeSet()
	e.named = selectorPaths(selector)
	e.inc = pathpat.New(include)
	e.nested = map[string]string{}
	for _, n := range s.nestedRepos() {
		e.nested[n.Dir] = n.Reason
	}
	e.pruned, e.deadEnds = map[string]int{}, map[string]int{}
	e.shadow = s.registry.NewShadowChecker()
	e.namedFiles = map[string]bool{}
	for _, p := range selectorPaths(selector) {
		e.namedFiles[p] = true
	}
	// --rev: read the tree and every file from a git ref, not the working
	// tree. The file set is ls-tree of the ref; each read is git show
	// ref:path. No checkout is involved.
	if s.queryRev != "" {
		repo, err := git.FromCWD(root)
		if err != nil {
			return nil, fmt.Errorf("--rev: %w", err)
		}
		files, err := repo.ListFiles(s.queryRev)
		if err != nil {
			return nil, fmt.Errorf("--rev %q: %w", s.queryRev, err)
		}
		e.revFiles = files
		e.readFile = func(abs string) ([]byte, error) {
			rel, err := filepath.Rel(root, abs)
			if err != nil {
				return nil, err
			}
			return repo.FileAt(s.queryRev, filepath.ToSlash(rel))
		}
		e.buildRefTree(project, root)
		return e, nil
	}
	e.walkDir(root, project, false, false)
	return e, nil
}

// buildRefTree builds the project node's subtree from the REF's file list
// instead of walking the working tree: every path in e.revFiles becomes a
// dir/file node, and every read is a git show against the ref (e.readFile).
// The tree therefore matches the ref's file set — files added to the
// working tree after the commit, and files the working tree changed, are
// invisible; it requires no checkout at all.
func (e *engine) buildRefTree(project *treeNode, root string) {
	// dirByPath maps a ref-relative dir (slash form) to its node, so a
	// file's ancestor dirs are created once and shared.
	dirByPath := map[string]*treeNode{"": project}
	var dirNode func(dir string) *treeNode
	dirNode = func(dir string) *treeNode {
		if d, ok := dirByPath[dir]; ok {
			return d
		}
		var parent *treeNode
		pdir := ""
		if i := strings.LastIndexByte(dir, '/'); i >= 0 {
			pdir = dir[:i]
			parent = dirNode(pdir)
		} else {
			parent = project
		}
		leaf := dir
		if i := strings.LastIndexByte(dir, '/'); i >= 0 {
			leaf = dir[i+1:]
		}
		abs := filepath.Join(root, filepath.FromSlash(dir))
		d := &treeNode{
			class: "dir", leaf: leaf, full: dir, file: dir,
			parent: parent, depth: parent.depth + 1, abs: abs,
		}
		parent.children = append(parent.children, d)
		dirByPath[dir] = d
		return d
	}
	// Sort so the tree's ordinal order is deterministic regardless of
	// ls-tree's order.
	files := append([]string(nil), e.revFiles...)
	sort.Strings(files)
	for _, rel := range files {
		rel = filepath.ToSlash(rel)
		dir, leaf := "", filepath.Base(rel)
		if i := strings.LastIndexByte(rel, '/'); i >= 0 {
			dir = rel[:i]
		}
		parent := dirNode(dir)
		abs := filepath.Join(root, filepath.FromSlash(rel))
		f := &treeNode{
			class: "file", leaf: leaf, full: rel, file: rel,
			parent: parent, depth: parent.depth + 1, abs: abs,
		}
		// at comes from the REF's content, not the working tree: a file
		// whose working-tree copy is longer or shorter must not shift
		// symbol positions.
		if content, err := e.readFile(abs); err == nil {
			f.at = [2]int{1, len(splitNodeReadLines(content))}
		}
		parent.children = append(parent.children, f)
		e.fileByRel[rel] = f
	}
}

var namedPathToken = regexp.MustCompile(`[A-Za-z0-9_.@+\-/#]+`)

// reachesNamed reports whether rel is on the way to, or inside, a path the
// selector named.
func (e *engine) reachesNamed(rel string) bool {
	for _, n := range e.named {
		if n == rel || strings.HasPrefix(n, rel+"/") || strings.HasPrefix(rel, n+"/") {
			return true
		}
	}
	return false
}

// walkDir adds abs's children under parent. inSkip: abs is inside a skipped
// directory the walk entered for a named or included path, so only children
// on the way to, or inside, one are added. inFull: abs was opened by an
// include pattern, so nothing inside is left out.
func (e *engine) walkDir(abs string, parent *treeNode, inSkip, inFull bool) {
	des, err := os.ReadDir(abs)
	if err != nil {
		return
	}
	sort.Slice(des, func(i, j int) bool { return des[i].Name() < des[j].Name() })
	for _, de := range des {
		// Never entered, included or not: it is repository state.
		if de.Name() == ".git" {
			continue
		}
		childAbs := filepath.Join(abs, de.Name())
		childInSkip, childFull := inSkip, inFull
		childRel := relPath(childAbs, e.s.getRoot())
		isDir := de.IsDir()
		if !inFull {
			nestedReason := ""
			if isDir {
				nestedReason = e.nested[childRel]
			}
			switch {
			case skipScanDir(de.Name()) || nestedReason != "":
				switch {
				case e.inc.Matches(childRel, isDir):
					childFull = true
				case e.reachesNamed(childRel) || e.inc.OnWay(childRel):
					childInSkip = true
				default:
					if nestedReason != "" {
						e.pruned[nestedReason]++
					} else {
						e.pruned[de.Name()+"/"]++
					}
					continue
				}
			case inSkip:
				if e.inc.Matches(childRel, isDir) {
					childFull = true
				} else if !e.reachesNamed(childRel) && !e.inc.OnWay(childRel) {
					continue
				}
			}
		}
		// The client's excludes hold here too: a directory it dropped from
		// the index is not a node either.
		if isDir && !childFull && e.excl.DirIgnored(e.s.getRoot(), childAbs) {
			switch {
			case e.inc.Matches(childRel, true):
				childFull = true
			case e.inc.OnWay(childRel):
				childInSkip = true
			default:
				e.pruned[leftExcluded]++
				continue
			}
		}
		// A binary file (ELF, image, compiled test binary) is never a
		// useful node — no symbols, no readable source, and node_read of
		// it dumps megabytes of garbage. Skip it before it takes an
		// ordinal, becomes a file node, or gets its 13 MB read by
		// countFileLines. Same null-byte probe symbols.Search uses
		// (search.go). Directories are never probed.
		if !isDir && looksBinaryFile(childAbs) {
			continue
		}
		if !isDir && !childFull {
			if _, ok := e.shadow.Shadowed(childAbs); ok && !e.namedFiles[childRel] && !e.inc.Matches(childRel, false) {
				e.pruned[leftShadowed]++
				continue
			}
		}
		rel := childRel
		e.ordSeq++
		if isDir {
			d := &treeNode{
				class: "dir", leaf: de.Name(), full: rel, file: rel,
				parent: parent, depth: parent.depth + 1, abs: childAbs,
				fileOrd: e.ordSeq,
			}
			parent.children = append(parent.children, d)
			e.walkDir(childAbs, d, childInSkip, childFull)
			continue
		}
		f := &treeNode{
			class: "file", leaf: de.Name(), full: rel, file: rel,
			parent: parent, depth: parent.depth + 1, abs: childAbs,
			fileOrd: e.ordSeq,
		}
		f.at = [2]int{1, countFileLines(childAbs)}
		parent.children = append(parent.children, f)
		e.fileByRel[rel] = f
	}
}

// looksBinaryFile reports whether abs appears to be a binary file, using
// the same heuristic as symbols.Search (search.go): a null byte in the
// first 8 KB. Reads only the prefix — a 13 MB ELF is never slurped whole
// just to be rejected. A missing/unreadable file is treated as non-binary
// so the caller's own read reports the real error.
func looksBinaryFile(abs string) bool {
	f, err := os.Open(abs)
	if err != nil {
		return false
	}
	defer f.Close()
	var probe [8192]byte
	n, _ := io.ReadFull(f, probe[:])
	return bytes.IndexByte(probe[:n], 0) >= 0
}

func countFileLines(abs string) int {
	content, err := os.ReadFile(abs)
	if err != nil {
		return 0
	}
	return len(splitNodeReadLines(content))
}

// fileLines returns a file's lines, read and split ONCE per query.
//
// nodeSource used to os.ReadFile per CALL, and its callers are per-NODE: a
// bare `::grep` expands over every node in the workspace, so on a 51-file
// fixture it read 2,402 times — about 47 reads of each file. Profiling put
// 54% of that query in os.ReadFile, which made ::grep an order of magnitude
// more expensive than any other selector shape while being one of the most
// used in real sessions.
//
// Per-ENGINE, so it lives exactly as long as one query. That also buys
// consistency for free: a file rewritten mid-query cannot make one node's
// view disagree with another's.
func (e *engine) fileLines(abs string) ([]string, bool) {
	if v, ok := e.lineCache[abs]; ok {
		return v, v != nil
	}
	content, err := e.readFile(abs)
	if err != nil {
		if e.lineCache == nil {
			e.lineCache = map[string][]string{}
		}
		e.lineCache[abs] = nil
		return nil, false
	}
	lines := splitNodeReadLines(content)
	if e.lineCache == nil {
		e.lineCache = map[string][]string{}
	}
	e.lineCache[abs] = lines
	return lines, true
}

// nodeSource returns the node's OWN source text and the 1-based file
// line its first line sits on. Project/dir nodes have no source text.
func (e *engine) nodeSource(n *treeNode) (lines []string, startLine int, ok bool) {
	switch n.class {
	case "project", "dir":
		return nil, 0, false
	}
	all, ok := e.fileLines(n.abs)
	if !ok {
		return nil, 0, false
	}
	if n.class == "file" {
		return all, 1, true
	}
	s, en := n.at[0], n.at[1]
	if s < 1 || s > len(all) {
		return nil, 0, false
	}
	if en > len(all) {
		en = len(all)
	}
	return all[s-1 : en], s, true
}

// ----------------------------------------------------------- selector AST

type selOp int

const (
	selExact    selOp = iota // =
	selPrefix                // ^=
	selSuffix                // $=
	selContains              // *=
	// selRegex is `~=` — an unanchored RE2 match, which is how this
	// language spells OR: [path~=test|smoke]. CSS defines ~= as a
	// space-separated word-list match, which is worthless here (names
	// and paths are not word lists) — it used to be an error pointing
	// at ^= *= $=. Regex is what callers actually reach for, and it
	// subsumes all three with anchors.
	//
	// AND is NOT here on purpose: compound attrs already conjoin,
	// [path*=ma][path*=in], which is CSS-native and needs no operator.
	selRegex // ~=
)

// selAttrAxis picks WHICH strings an attr filter tests a node against.
// The axes are deliberately disjoint: a node is CALLED something and it
// LIVES somewhere, and conflating the two made [name] quietly answer
// path questions (see nameIDs).
type selAttrAxis uint8

const (
	// attrID is `#id` — every id the node answers to, INCLUDING a
	// symbol's "<file>#<sym>" address. This is the zero value because
	// `#id` is parsed straight into a selAttr, and the address must keep
	// matching: #'store.go#Save' is how a single symbol is pinned.
	attrID selAttrAxis = iota
	// attrName is `[name]` — what the node is CALLED, never where it lives.
	attrName
	// attrPath is `[path]` — where the node LIVES, never what it's called.
	attrPath
)

type selAttr struct {
	axis  selAttrAxis
	op    selOp
	value string
	// re is the compiled pattern for `~=`, compiled at PARSE time so a
	// bad regex is a selector error rather than a silent zero-match.
	re *regexp.Regexp
}

type selCompound struct {
	anyType bool   // `*`, or implied universal (only ids/attrs/pseudos)
	implied bool   // the universal was IMPLIED (nothing written)
	selfRef bool   // `&` — the node under test itself (relative lists only)
	class   string // type selector (func), if !anyType
	root    bool   // :root — matches the single .project node

	// isRef marks an `::in` / `::out` pseudo-element compound — a
	// reified reference edge, named by its DIRECTION. Ref nodes are
	// generated: `*` never matches them and walks never enter them —
	// only naming the element does (the CSS pseudo-element contract).
	// refClasses are the validated classes (.call/.type/.import on the
	// KIND axis, .return/.param/.field/.var on POSITION, .read/.write/.ptr
	// on DATA-FLOW); omitting the kind matches every kind, classified or not.
	isRef      bool
	refDir     string // "in" | "out"
	refClasses []string

	// rows is the `::rows` suffix on a ref element: the edge's own rows are
	// the answer (site, from:, to:), not its far nodes. A ref element that
	// ends a selector WITHOUT `::rows` lands on the far nodes by default
	// (lastIsBareEdge); `::rows` is the opt-out that returns the edge rows.
	rows bool

	// isFrag marks a `::grep('pattern')` pseudo-element — a generated
	// node per MATCHED LINE of the host's own source (URL text-fragment
	// prior, grep muscle memory). Same contract as edges: invisible to
	// `*`, address = the site (file@line), node_read/node_edit touch
	// the matched line. Replaces the grep tool-field outright;
	// :contains is its boolean form.
	isFrag   bool
	fragSpec *grepSpec
	fragRaw  string // the verbatim argument — the memo key

	// isComment marks a `::comment` pseudo-element — the joined doc block
	// above a symbol, generated from the symbol's stored span. Same
	// contract as ::grep: invisible to `*`, address = file@line, a
	// generated node — never a tree child.
	isComment bool

	// genPart marks a `::signature` / `::body` pseudo-element ("sig" |
	// "body"): a callable split into its declaration head and its body
	// block, generated from the stored body-start line. Same generated-
	// element contract as ::comment.
	genPart string
	// isConflict marks ::conflict / ::mine / ::theirs / ::base. conflictSide
	// is "" for the region itself and the side name for its children.
	isConflict   bool
	conflictSide string

	// langClass scopes a real-node compound to one language: file.go,
	// func.ts. Languages are a closed vocabulary (the registry), which
	// is what makes a class selector safe here.
	langClass string

	attrs []selAttr
	// attrExpr is the FULL attribute test when booleans are used; attrs
	// holds only the leaves that must unconditionally hold (see
	// requiredAttrs), so the planner's index shortcuts stay sound under OR.
	attrExpr *attrExpr

	// ordSel picks from the compound's matches PER ANCHOR in document
	// order — :first / :last (jQuery-level selection, scoped to the
	// position's local candidate set).
	ordSel int // 0 none, 1 first, 2 last

	// pseudos hold the compound's semantic pseudo-classes IN WRITTEN
	// ORDER. Order matters because :parents MOVES the tip: filters
	// before a move test the pre-move set, filters after it test the
	// upstream set.
	pseudos []selPseudo

	// positionClaims are BARE :any/:all/:empty with no open :parents
	// excursion: they judge the ARRIVAL SET at this chain position and
	// decide the enclosing :where/:any(...) subject. Terminal, and only
	// legal inside a relative list.
	positionClaims []selPseudoKind
}

// isGenerated reports whether the compound names a GENERATED pseudo-element
// (::grep line, ::comment block, ::signature/::body split) — nodes minted
// on demand, invisible to `*`, that the cardinality planner and containment
// walk must not treat as ordinary tree nodes.
func (c *selCompound) isGenerated() bool {
	return c.isFrag || c.isComment || c.genPart != "" || c.isConflict
}

// selElem is one chain element — a compound or a parenthesized group —
// with regex-style repetition. Instances repeat CHILD-joined
// (b{2} = b > b); a ref element repeats by edge HOPS (each hop crosses
// the ref to its far end and takes the far end's next matching ref),
// which is the (::out > *){k} > ::out expansion — the element always
// ends AT a ref, so a following '>' is the far end.
type selElem struct {
	comb     selComb // relation of the FIRST instance to the previous element
	comp     *selCompound
	group    *selComplex // parenthesized sub-chain; comp == nil
	min, max int         // {m,n}; max < 0 = unbounded; default {1,1}
	// pathCapture is the {m,n}:path suffix — the element carries the chain of
	// nodes and sites it walked. Only set on a ref element that names an
	// explicit range, so `{1,}:path` is a path query and a bare `::out.call`
	// is not. The evaluator threads the chain; the renderer prints it.
	pathCapture bool
}

// hasMove reports whether the compound re-roots (carries a move).
func (c *selCompound) hasMove() bool {
	for _, ps := range c.pseudos {
		if ps.kind.isMove() {
			return true
		}
	}
	return false
}

type selPseudoKind int

const (
	pseudoContains  selPseudoKind = iota // :contains('text') — filter on own source
	pseudoAnnotated                      // :annotated('text')— filter on the block ABOVE the decl
	pseudoParents                        // :parents[(sel)]   — MOVE upstream (the one inverse)
	pseudoWhere                          // :where(sel)       — filter: a path matches
	pseudoAny                            // :any[(sel)]       — ∃ claim
	pseudoAll                            // :all[(sel)]       — ∀ claim
	pseudoEmpty                          // :empty[(sel)]     — ∄ claim
	pseudoNot                            // :not(sel)         — the node ITSELF does not match (CSS-true)
	pseudoIs                             // :is(sel)          — the node ITSELF matches (CSS-true)
	pseudoArity                          // :arity(m,n)       — count of `argument` children in [m,n]
	pseudoRecursive                      // :recursive        — a callable with an LSP-confirmed self-call
)

func (k selPseudoKind) isMove() bool  { return k == pseudoParents }
func (k selPseudoKind) isClaim() bool { return k == pseudoAny || k == pseudoAll || k == pseudoEmpty }

type selPseudo struct {
	kind  selPseudoKind
	grep  *grepSpec    // pseudoContains only
	inner selectorList // nil on a bare :parents (= :parents(*)) or a bare claim

	// arityLo/arityHi bound pseudoArity's `argument`-child count. arityHi
	// < 0 means unbounded (:arity(m,) — m-or-more).
	arityLo, arityHi int
}

// A compound's pseudo chain is a PIPELINE over the node it positionally
// matched: :parents opens an excursion (tips = everything upstream — the
// containment ancestors plus, transitively, the sources of incoming
// reference edges — filtered to the roots of the inner selector),
// parenthesized pseudos filter the current tips, and a BARE claim closes
// the excursion — it validates the excursion set and collapses back to
// the subject. `*:parents:empty` therefore matches only the workspace
// root: everything else has SOMETHING upstream.

type selComb int

const (
	selDescendant selComb = iota // whitespace → [1,∞]
	selChild                     // '>'        → [1,1]
)

// selRel is how a complex's LEFTMOST compound anchors to the node it is
// evaluated from. Top-level selectors anchor to the project self-or-
// below. Inside :where/:any/:all/:empty the selector is RELATIVE (as in
// CSS :has): descendants by default, children after a leading '>', or
// the anchor node ITSELF when the complex starts with `&` — CSS
// nesting's self reference, spelled out rather than inferred
// (`:where(&:parents:empty)`).
type selRel int

const (
	relTop        selRel = iota // [0,∞] below the anchor (top level, :parents inner)
	relDescendant               // [1,∞]
	relChild                    // [1,1]
	relScope                    // [0,0] — the anchor itself
)

func (r selRel) rng() (min, max int) {
	switch r {
	case relDescendant:
		return 1, -1
	case relChild:
		return 1, 1
	case relScope:
		return 0, 0
	}
	return 0, -1
}

// selComplex is a chain of elements; the LAST element is the subject.
type selComplex struct {
	elems []selElem
	rel   selRel

	// fields is the declaration block `{ name; path; … }` — the per-match
	// field projection, in written order. hasFields is its presence flag: a
	// block that is present but empty (`{ }`) is distinct from no block at
	// all. The renderer projects each match to exactly these fields (TSV or
	// --json); a match missing a field leaves it empty.
	fields    []string
	hasFields bool

	// and is the right operand of a top-level `&` intersection:
	// `#'Store'::in.type & #run::out.call` evaluates each side to its
	// far-node set and returns the nodes in BOTH. Only one `&` is
	// allowed per top-level complex (chain: A & B & C is A & (B & C));
	// a nil value means no intersection.
	and *selComplex
}

// subjectComp returns the complex's subject compound (a group's subject
// is its own last element's, recursively), or nil for an empty complex.
func (cx *selComplex) subjectComp() *selCompound {
	if len(cx.elems) == 0 {
		return nil
	}
	e := &cx.elems[len(cx.elems)-1]
	if e.comp != nil {
		return e.comp
	}
	return e.group.subjectComp()
}

type selectorList []selComplex

// ----------------------------------------------------------- parser

// normalizeSelector repairs the colon mistakes models actually make,
// BEFORE parsing — the `.func` lesson generalized: accept what is
// unambiguous, error only on what is actually wrong. Outside quotes and
// [attr] brackets, and never after an id/class sigil:
//
//	has(x)  any(x)  not(x) …  → :any(x) :not(x) …   (missing ':';
//	        :has IS our :any, so it maps instead of lecturing)
//	out.call  in  :out  grep( → ::out.call ::in ::out ::grep(
//	        (edge/fragment names take TWO colons — one or zero repaired)
//	::any(x)                  → :any(x)             (one too many)
func normalizeSelector(s string) string {
	rs := []rune(s)
	b := make([]rune, 0, len(rs)+8)
	var quote rune
	brackets := 0
	for i := 0; i < len(rs); {
		c := rs[i]
		if quote != 0 {
			b = append(b, c)
			if c == quote {
				quote = 0
			}
			i++
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '[':
			brackets++
		case ']':
			if brackets > 0 {
				brackets--
			}
		}
		if brackets == 0 && isSelIdentStart(c) {
			j := i
			for j < len(rs) && isModIdentPart(rs[j]) {
				j++
			}
			word := string(rs[i:j])
			var next rune
			if j < len(rs) {
				next = rs[j]
			}
			colons := 0
			for k := len(b) - 1; k >= 0 && b[k] == ':'; k-- {
				colons++
			}
			var prev rune
			if k := len(b) - colons - 1; k >= 0 {
				prev = b[k]
			}
			fix := func(want int, name string) {
				b = b[:len(b)-colons]
				for range want {
					b = append(b, ':')
				}
				b = append(b, []rune(name)...)
			}
			switch {
			case prev == '#' || prev == '.':
				b = append(b, rs[i:j]...) // an id or class keeps its word
			case word == "has" && next == '(':
				fix(1, "any")
			case normalizeAliases[word] != "" && next == '(':
				fix(1, normalizeAliases[word])
			case selPseudoParenName(word) && next == '(':
				fix(1, word)
			case selPseudoElemName(word):
				fix(2, word)
			default:
				b = append(b, rs[i:j]...)
			}
			i = j
			continue
		}
		b = append(b, c)
		i++
	}
	return string(b)
}

func selPseudoParenName(w string) bool {
	switch w {
	case "not", "is", "where", "any", "all", "empty", "contains", "annotated",
		"parents", "depth", "has_parent", "references":
		return true
	}
	return false
}

// normalizeAliases maps near-miss pseudo spellings to the real one.
var normalizeAliases = map[string]string{"parent": "parents"}

func selPseudoElemName(w string) bool {
	switch w {
	case "in", "out", "grep", "ref", "comment", "rows":
		return true
	}
	return false
}

func parseModernSelector(input string) (selectorList, error) {
	p := &modSelParser{s: []rune(normalizeSelector(input))}
	list, err := p.parseList()
	if err != nil {
		return nil, err
	}
	p.skipWS()
	if !p.eof() {
		return nil, p.errf("a combinator, ',' or end of selector")
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("empty selector")
	}
	return list, nil
}

type modSelParser struct {
	s []rune
	i int
	// afterBoolOp marks that the cursor sits just past a `|` or `&`, so a
	// bad attribute name there can be diagnosed as the migration it almost
	// always is (regex alternation inside a value, now a boolean operator).
	afterBoolOp bool
}

func (p *modSelParser) eof() bool { return p.i >= len(p.s) }

func (p *modSelParser) peek() rune {
	if p.eof() {
		return 0
	}
	return p.s[p.i]
}

func (p *modSelParser) skipWS() bool {
	consumed := false
	for !p.eof() {
		switch p.s[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
			consumed = true
		default:
			return consumed
		}
	}
	return consumed
}

// errf renders a guided parse error: what was expected, where, plus the
// full grammar dump (the deep grammar is paid for only when a selector
// actually fails to parse — never on the every-turn tool description).
func (p *modSelParser) errf(expected string) error {
	rest := string(p.s[p.i:])
	if len(rest) > 24 {
		rest = rest[:24] + "…"
	}
	if rest == "" {
		rest = "end of input"
	} else {
		rest = "'" + rest + "'"
	}
	return fmt.Errorf("bad selector near %s: expected %s\n\n%s", rest, expected, selectorGrammarHelp)
}

func (p *modSelParser) parseList() (selectorList, error) {
	var list selectorList
	for {
		p.skipWS()
		cx, err := p.parseComplex()
		if err != nil {
			return nil, err
		}
		if err := validateGlobalComplex(&cx); err != nil {
			return nil, err
		}
		// & intersection: A & B [& C ...] chains right (A & B & C = A & (B & C)).
		// Only legal at top level — the right operand is a complete complex,
		// so a leading `&` (self-ref) is unambiguously NOT an intersection.
		for {
			p.skipWS()
			if p.peek() != '&' {
				break
			}
			p.i++
			p.skipWS()
			right, err := p.parseComplex()
			if err != nil {
				return nil, fmt.Errorf("after '&': %v", err)
			}
			if err := validateGlobalComplex(&right); err != nil {
				return nil, err
			}
			target := &cx
			for target.and != nil {
				target = target.and
			}
			target.and = &right
		}
		list = append(list, cx)
		p.skipWS()
		if p.peek() == ',' {
			p.i++
			continue
		}
		return list, nil
	}
}

// validateGlobalComplex rejects relative-only constructs ('&', position
// claims) in a GLOBAL selector — the top level and :parents inners.
func validateGlobalComplex(cx *selComplex) error {
	for i := range cx.elems {
		el := &cx.elems[i]
		if el.group != nil {
			if err := validateGlobalComplex(el.group); err != nil {
				return err
			}
			continue
		}
		if el.comp.selfRef {
			return fmt.Errorf("'&' names the node under test, so it only makes sense inside :where/:any/:all/:empty (e.g. :where(&:parents:empty))")
		}
		if len(el.comp.positionClaims) > 0 {
			return fmt.Errorf("a bare claim judges a position inside :where/:any/:all/:empty — write func:empty(::in), or open a :parents excursion first")
		}
	}
	return nil
}

// parseComplex parses a chain of ELEMENTS: compounds, parenthesized
// groups, and ::in/::out pseudo-elements, each with optional {m,n}
// repetition. `X::out` binds the ref to X (child-tight); a standalone
// `::out` gets an implied universal host, so `X ::out` is a
// descendant's ref — exactly CSS's `#a::before` vs `#a ::before`.
func (p *modSelParser) parseComplex() (selComplex, error) {
	var cx selComplex
	firstElem := true
	for {
		comb := selDescendant
		if firstElem {
			// The complex-level anchoring (rel) covers the first element.
		} else {
			sawWS := p.skipWS()
			c := p.peek()
			if p.eof() || c == ',' || c == ')' || c == '&' {
				return cx, nil
			}
			if c == '>' {
				p.i++
				p.skipWS()
				comb = selChild
			} else if !sawWS {
				return cx, p.errf("a combinator, ',' or end of selector")
			}
			// A bare attribute after a space used to ATTACH to the element
			// before it — `method name=X` was one node, not two. That made the
			// space mean two different things depending on what followed it,
			// with nothing in the result saying which you got, and it is gone:
			// a space is a node boundary, always. `method name=X` now reads as
			// the descendant it looks like, and the filter is spelled the way
			// every other filter is — `method[name=X]`.
			//
			// The old rule was documented only in the `?` grammar help, which
			// 2 of 426 real calls ever asked for, while the always-present tool
			// description said "space=descendant" and nothing else. Uniformity
			// is cheaper to teach than an exception nobody reads.
			//
			// No migration path: the sessions that used the old reading are
			// history, and the fix for the future is the schema telling agents
			// the truth rather than the engine guessing at intent.
		}

		// A claimed position is terminal: nothing may follow it.
		if n := len(cx.elems); n > 0 {
			if c := cx.elems[n-1].comp; c != nil && len(c.positionClaims) > 0 {
				return cx, fmt.Errorf("a bare claim closes its position — nothing can follow it in the chain")
			}
		}

		// A declaration block is terminal: it projects the fields of every
		// match and nothing may follow it in the complex. The combinator
		// (and its whitespace) is already consumed, so the '{' sits right
		// after the last element: `* { … }`, `> * { … }`.
		if p.peekDeclarationBlock() {
			fields, err := p.parseDeclarationBlock()
			if err != nil {
				return cx, err
			}
			cx.fields = fields
			cx.hasFields = true
			return cx, nil
		}

		switch {
		case p.peek() == '(':
			// Group: a parenthesized sub-chain, usually repeated.
			p.i++
			sub, err := p.parseComplex()
			if err != nil {
				return cx, err
			}
			p.skipWS()
			if p.peek() != ')' {
				return cx, p.errf("')' to close the group")
			}
			p.i++
			el := selElem{comb: comb, group: &sub, min: 1, max: 1}
			if p.peek() == '{' {
				if el.min, el.max, err = p.parseBraceRange(); err != nil {
					return cx, err
				}
			}
			cx.elems = append(cx.elems, el)
		case p.peekIsPseudoElement():
			// Standalone ::in/::out — implied universal host.
			host := selCompound{anyType: true, implied: true}
			cx.elems = append(cx.elems, selElem{comb: comb, comp: &host, min: 1, max: 1})
			for p.peekIsPseudoElement() {
				if err := p.appendRefElem(&cx); err != nil {
					if !errors.Is(err, errRowsCloses) {
						return cx, err
					}
					break
				}
			}
		default:
			comp, err := p.parseCompound()
			if err != nil {
				return cx, err
			}
			el := selElem{comb: comb, comp: &comp, min: 1, max: 1}
			if p.peek() == '{' {
				if el.min, el.max, err = p.parseBraceRange(); err != nil {
					return cx, err
				}
			}
			cx.elems = append(cx.elems, el)
			// Tight-bound pseudo-elements chain: X::out::grep('…').
			for p.peekIsPseudoElement() {
				if err := p.appendRefElem(&cx); err != nil {
					if !errors.Is(err, errRowsCloses) {
						return cx, err
					}
					break
				}
			}
		}

		firstElem = false
	}
}

func (p *modSelParser) peekIsPseudoElement() bool {
	return p.peek() == ':' && p.i+1 < len(p.s) && p.s[p.i+1] == ':'
}

// errRowsCloses is the internal signal that a `::rows` marker closed the
// current element: the parse loops must stop appending elements (the
// selector can still continue with a combinator, which the loop's own
// peek handles on the next pass).
var errRowsCloses = fmt.Errorf("::rows closes its element")

// appendRefElem parses one `::in`/`::out` pseudo-element (plus its optional
// {m,n} hop range) and appends it CHILD-joined to the last element —
// the host. Repetition of a ref element counts edges crossed.
func (p *modSelParser) appendRefElem(cx *selComplex) error {
	comp, err := p.parsePseudoElement()
	if err != nil {
		return err
	}
	// ::rows is a marker on the PRECEDING ref element, not an element: it
	// suppresses the far-node landing and returns the edge rows (site,
	// from:, to:) as the answer. Nothing may follow it — it is the last
	// thing written on that element.
	if comp.rows {
		if len(cx.elems) == 0 {
			return fmt.Errorf("::rows follows a ref element (e.g. #'Save'::in.call::rows) — it has no ref to mark")
		}
		prev := cx.elems[len(cx.elems)-1].comp
		if prev == nil || !prev.isRef {
			return fmt.Errorf("::rows marks a ref element (::in / ::out) — %q is not one", strings.Join([]string{prev.class, prev.refDir}, "."))
		}
		if p.peek() == '.' || p.peek() == '[' || p.peek() == '#' {
			return fmt.Errorf("::rows takes no kind, id or attr — it IS the edge-row opt-out")
		}
		if p.peekIsPseudoElement() {
			return fmt.Errorf("::rows closes its element — nothing follows it (write the far-node form without it)")
		}
		prev.rows = true
		return errRowsCloses
	}
	el := selElem{comb: selChild, comp: &comp, min: 1, max: 1}
	if p.peek() == '{' {
		if comp.isFrag {
			return fmt.Errorf("::grep doesn't repeat — a fragment is a matched line, not an edge to cross")
		}
		if el.min, el.max, err = p.parseBraceRange(); err != nil {
			return err
		}
		if el.min < 1 {
			return fmt.Errorf("::%s{%d,…}: edge hops start at 1 (0 edges crossed is the host itself — drop the element)", comp.refDir, el.min)
		}
		// {m,n}:path — the element carries the chain it walked, not just its
		// end. Only a ref element with an explicit range names a path: a bare
		// `::out.call` (default {1,1}) does not, so `:path` is unambiguous.
		if p.peek() == ':' {
			save := p.i
			p.i++
			w := p.readIdent()
			if w != "path" {
				p.i = save // not :path — leave the cursor for the caller
			} else {
				el.pathCapture = true
			}
		}
	}
	cx.elems = append(cx.elems, el)
	return nil
}

// parsePseudoElement parses "::in" / "::out" plus its kind classes and
// the usual ids/attrs/pseudos. Ref nodes are the reified reference
// edges — see selCompound.isRef.
func (p *modSelParser) parsePseudoElement() (selCompound, error) {
	var comp selCompound
	p.i += 2 // '::'
	name := p.readIdent()
	switch name {
	case "in", "out":
		comp.refDir = name
	case "grep":
		return p.parseFragmentElement()
	case "comment":
		return p.parseCommentElement()
	case "signature", "body":
		return p.parseGenPartElement(name)
	case "conflict", "mine", "theirs", "base":
		return p.parseConflictElement(name)
	case "ref":
		return comp, fmt.Errorf("the reference elements are named by DIRECTION: ::in (who points here) and ::out (what this points at) — e.g. ::out.call, ::in.type")
	case "rows":
		// The ::rows marker is not an element of its own: appendRefElem
		// attaches it to the ref element it follows. The class is never
		// read, so it carries none.
		comp.rows = true
		return comp, nil
	default:
		return comp, fmt.Errorf("unknown pseudo-element ::%s — ::in / ::out (edges), ::grep('pattern') (matched lines), ::comment (doc block), ::signature / ::body (a callable's decl head / body) exist", name)
	}
	comp.isRef = true
	comp.class = "ref"
	for {
		switch p.peek() {
		case '.':
			p.i++
			cls := p.readIdent()
			if cls == "in" || cls == "out" {
				return comp, fmt.Errorf("direction IS the element (::%s); the class is the KIND: ::%s.call, ::%s.type, ::%s.import", cls, comp.refDir, comp.refDir, comp.refDir)
			}
			if !validRefClass(cls) {
				return comp, fmt.Errorf("::%s.%s: reference kinds are .call/.type/.import/.implements/.read/.write/.ptr; omit the kind to match all (unclassified references match only the bare element)", comp.refDir, cls)
			}
			comp.refClasses = append(comp.refClasses, cls)
		case '#':
			p.i++
			id, err := p.readID()
			if err != nil {
				return comp, err
			}
			comp.addAttrExpr(&attrExpr{op: attrExprLeaf, leaf: selAttr{op: selExact, value: id}})
		case '[':
			x, err := p.parseBracketExpr()
			if err != nil {
				return comp, err
			}
			comp.addAttrExpr(x)
		case ':':
			if p.peekIsPseudoElement() {
				// The caller chains it: X::out::grep('…') greps the SITE.
				return comp, nil
			}
			if err := p.parsePseudo(&comp); err != nil {
				return comp, err
			}
		default:
			return comp, nil
		}
	}
}

// parseCommentElement parses ::comment — no argument (it IS the doc
// block), but it accepts trailing filter pseudos so ::comment:contains('TODO')
// works. It has no kind/id/attr: a doc block has no name.
func (p *modSelParser) parseCommentElement() (selCompound, error) {
	comp := selCompound{isComment: true, class: "comment"}
	for {
		switch p.peek() {
		case ':':
			if p.peekIsPseudoElement() {
				return comp, nil // chained: ::comment::grep would be a new element
			}
			if err := p.parsePseudo(&comp); err != nil {
				return comp, err
			}
		case '.', '#', '[':
			return comp, fmt.Errorf("::comment has no kind, id or attr — it IS the doc block; filter it with :contains('…')")
		default:
			return comp, nil
		}
	}
}

// parseGenPartElement parses ::signature / ::body — no argument (it IS the
// decl head / body block), but it accepts trailing filter pseudos so
// ::body:contains('TODO') works. Like ::comment it has no kind/id/attr.
func (p *modSelParser) parseGenPartElement(name string) (selCompound, error) {
	part := "sig"
	if name == "body" {
		part = "body"
	}
	comp := selCompound{genPart: part, class: name}
	for {
		switch p.peek() {
		case ':':
			if p.peekIsPseudoElement() {
				return comp, nil // chained: ::body::grep is a new element
			}
			if err := p.parsePseudo(&comp); err != nil {
				return comp, err
			}
		case '.', '#', '[':
			return comp, fmt.Errorf("::%s has no kind, id or attr — it IS the callable's %s; filter it with :contains('…')", name, name)
		default:
			return comp, nil
		}
	}
}

// parseFragmentElement parses ::grep('pattern') — leading grep flags
// (INCLUDING -A/-B/-C context, attached: -A2) then the pattern verbatim,
// exactly :contains's argument shape plus context.
func (p *modSelParser) parseFragmentElement() (selCompound, error) {
	var comp selCompound
	comp.isFrag = true
	comp.class = "fragment"
	if p.peek() != '(' {
		return comp, p.errf("'(' after ::grep, e.g. ::grep('-w TODO')")
	}
	p.i++
	text, terr := p.parseGrepArg()
	if terr != nil {
		return comp, terr
	}
	g, err := parseFragmentSpec(text)
	if err != nil {
		return comp, fmt.Errorf("bad ::grep(%q): %w", text, err)
	}
	comp.fragSpec = g
	comp.fragRaw = text
	for {
		if p.peekIsPseudoElement() {
			return comp, fmt.Errorf("a ::grep fragment has no pseudo-elements of its own — it IS the matched line")
		}
		switch p.peek() {
		case ':':
			if err := p.parsePseudo(&comp); err != nil {
				return comp, err
			}
		case '#', '[', '.':
			return comp, fmt.Errorf("a ::grep fragment has no ids or classes — it IS the matched line; narrow with the pattern")
		default:
			return comp, nil
		}
	}
}

// parseFragmentSpec is parseContainsSpec plus context: leading boolean
// flags AND attached -A<n>/-B<n>/-C<n>, then the rest VERBATIM as the
// pattern (spaces and all — substring by default, -E for a regex).
func parseFragmentSpec(text string) (*grepSpec, error) {
	g := &grepSpec{}
	rest := text
	for {
		trimmed := strings.TrimLeft(rest, " \t")
		if len(trimmed) < 2 || trimmed[0] != '-' {
			rest = trimmed
			break
		}
		tok := trimmed
		if i := strings.IndexAny(trimmed, " \t"); i >= 0 {
			tok, rest = trimmed[:i], trimmed[i:]
		} else {
			rest = ""
		}
		// `--` ends the flags, as in every grep. Without it a pattern that
		// BEGINS with a dash is unsearchable: `::grep('-E --docker')` reads
		// --docker as flags and dies on "unsupported flag -", which is exactly
		// what a caller looking for a CLI flag name hits first (observed
		// 2026-08-05). Everything after is pattern, dashes and all.
		if tok == "--" {
			rest = strings.TrimLeft(rest, " \t")
			break
		}
		bs := tok[1:]
		for bi := 0; bi < len(bs); bi++ {
			c := bs[bi]
			if applyBoolFlag(g, c) {
				continue
			}
			switch c {
			case 'c':
				// Counts only: the rollup IS the answer, so no line rows.
				g.countOnly = true
			case 'A', 'B', 'C':
				num := bs[bi+1:]
				bi = len(bs)
				v, err := strconv.Atoi(num)
				if err != nil || v < 0 {
					return nil, fmt.Errorf("::grep: -%c needs a number attached (as in -%c2)", c, c)
				}
				switch c {
				case 'A':
					g.after = v
				case 'B':
					g.before = v
				case 'C':
					g.before, g.after = v, v
				}
			default:
				return nil, unsupportedFlagErr(c)
			}
		}
		if rest == "" {
			break
		}
	}
	if stripped, ok := stripShellQuoting(rest); ok {
		rest = stripped
	}
	g.pattern = rest
	if err := g.finalize(); err != nil {
		return nil, err
	}
	return g, nil
}

// validRefClass reports whether c names a class on one of the three
// reference axes: KIND (.call/.type/.import/.implements), POSITION
// (.return/.param/.field/.var) or DATA-FLOW (.read/.write/.ptr).
func validRefClass(c string) bool {
	switch c {
	case "call", "type", "import", "implements": // the KIND axis
		return true
	}
	return refClassIsPosition(c) || refClassIsDataFlow(c)
}

// refClassIsDataFlow reports whether a ref class names the DATA-FLOW
// axis (how the site uses the value: read/write/ptr) rather than the
// kind or position axes.
func refClassIsDataFlow(c string) bool {
	switch c {
	case "read", "write", "ptr":
		return true
	}
	return false
}

// refClassIsPosition reports whether a ref class names the POSITION axis
// (where the occurrence sits) rather than the kind axis (what it is).
func refClassIsPosition(c string) bool {
	switch c {
	case "return", "param", "field", "var":
		return true
	}
	return false
}

// languageClassAliases maps class spellings to registry language names.
// Short forms are the ones people (and models) actually write.
var languageClassAliases = map[string]string{
	"go": "go", "typescript": "typescript", "ts": "typescript", "tsx": "typescript",
	"python": "python", "py": "python", "markdown": "markdown", "md": "markdown",
	"yaml": "yaml", "json": "json", "sql": "sql", "proto": "proto",
	"graphql": "graphql", "gql": "graphql",
	"java": "java", "xml": "xml", "kotlin": "kotlin", "kt": "kotlin", "groovy": "groovy", "gradle": "groovy",
	"swift": "swift",
	"c":     "c", "cpp": "cpp", "c++": "cpp", "cxx": "cpp", "cc": "cpp",
}

func knownLanguageClass(c string) bool { _, ok := languageClassAliases[c]; return ok }

func knownLanguageClasses() []string {
	out := make([]string, 0, len(languageClassAliases))
	for c := range languageClassAliases {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

func (p *modSelParser) parseCompound() (selCompound, error) {
	var comp selCompound
	sawType := false
	switch {
	case p.peek() == '&':
		// CSS nesting's self reference: the node under test itself.
		// Only meaningful inside a relative list (validated there).
		p.i++
		comp.anyType = true
		comp.selfRef = true
		sawType = true
	case p.peek() == '*':
		p.i++
		comp.anyType = true
		sawType = true
	case p.peek() == '.':
		// A leading dot is either the OLD `.func` spelling for a known
		// type (accepted: a CSS prior beats a schema line, measured) or
		// a language class on the implied universal (`.go` = any Go
		// node). Workspace NAMES are neither — the guided error routes
		// them to #ids.
		p.i++
		name := p.readIdent()
		switch {
		case knownSelectorClass(name):
			comp.class = name
		case knownLanguageClass(name):
			comp.anyType = true
			comp.langClass = name
		default:
			return comp, dotIsNotAClassErr(name)
		}
		sawType = true
	case p.peekIsBareAttr():
		// `path=cmd/dun/tui.go` — a bracket-free attribute.
		//
		// Brackets are not the problem; QUOTING is. A path is the commonest
		// thing anyone wants to name and the fiddliest to write — `#'a/b.go'`
		// asks for a sigil and a quote pair before the caller has said anything
		// — and the measured result is that they just write the path bare and
		// get an error. Unbracketed, the value runs to whitespace, so a path
		// needs no quoting at all: `path=cmd/dun/tui.go func`.
		//
		// Purely additive: a bare word followed by '=' is not a tag and never
		// parsed before, so no selector that worked yesterday changes meaning.
		x, err := p.parseBareAttrExpr()
		if err != nil {
			return comp, err
		}
		comp.addAttrExpr(x)
		comp.anyType = true
		comp.implied = true
		sawType = true
	case isSelIdentStart(p.peek()):
		// A bare word is the TAG — the node's intrinsic type, as `div` is an
		// element's type. Closed set: a model that knows CSS knows it cannot
		// invent one, which is the whole point of the move.
		comp.class = p.readIdent()
		if !knownSelectorClass(comp.class) {
			// A PATH is the overwhelmingly common case here — measured across
			// real agent sessions, 25 of 39 distinct bad selectors were a bare
			// file path in tag position. The parser stops at the first '/' or
			// '.', so an unknown-type error would name only the first segment
			// and send the caller to `#terminal-view`, which fails again on the
			// rest of the path. Read the whole path and take it as the id.
			if path, end := p.scanPathTail(comp.class); path != "" {
				// A bare path — "harness.go", "cmd/dun/tui.go" — or the
				// "<file>#<sym>" ADDRESS node_query itself prints in
				// matches[].node. Both mean `#'<path>'`, which the refusal
				// used to spell out for the caller to retype: the error
				// COMPUTED the corrected selector and then made them write it.
				// Accepting the address alone left the bare path erroring one
				// step short — measured live after that fix, 4 more refusals
				// in a minute, all of them a path followed by a combinator
				// (`harness.go > type[…]`, `cmd/dun/tui.go ::grep('…')`).
				// The parse is not in doubt and the `:explain` reading RENDERS
				// the id it became, so nothing is normalised silently.
				path, end = p.pathSymbolSuffix(path, end)
				p.i = end
				comp.class = ""
				comp.anyType = true
				comp.implied = true
				comp.addAttrExpr(&attrExpr{op: attrExprLeaf,
					leaf: selAttr{op: selExact, value: path}})
				break
			}
			// No tag contains '-', so a hyphenated word (`terminal-view`, a
			// dir) can only be a workspace NAME: take it as the id.
			// Not when it is a hyphenated misspelling of a tag (`type-alias`,
			// `func-decl`): there the "no node type" error is the better answer.
			if strings.Contains(comp.class, "-") && !hyphenatedTagLookalike(comp.class) {
				name := comp.class
				comp.class = ""
				comp.anyType = true
				comp.implied = true
				comp.addAttrExpr(&attrExpr{op: attrExprLeaf,
					leaf: selAttr{op: selExact, value: name}})
				break
			}
			return comp, unknownTypeErr(comp.class)
		}
		sawType = true
	case p.peek() == '"' && p.doubleQuotedPathEnd() > 0:
		// `"a/b.java"::grep('x')` — the id spelled with double quotes. The
		// meaning is not in doubt, so take it as `#'a/b.java'`.
		end := p.doubleQuotedPathEnd()
		path := string(p.s[p.i+1 : end-1])
		p.i = end
		comp.anyType = true
		comp.implied = true
		comp.addAttrExpr(&attrExpr{op: attrExprLeaf,
			leaf: selAttr{op: selExact, value: path}})
		sawType = true
	case p.peek() == '/' || p.peek() == '"':
		// An ABSOLUTE path ("/tmp/ws/cmd/tui.go") or one the caller quoted with
		// double quotes. Neither can start a compound, and both are the same
		// mistake as the bare relative path — say so instead of "expected a
		// type tag". Addresses are workspace-RELATIVE, which is the other half
		// of what an absolute path gets wrong.
		start := p.i
		for !p.eof() && !strings.ContainsRune(":,>()[] ", p.peek()) {
			p.i++
		}
		raw := strings.Trim(string(p.s[start:p.i]), `"`)
		if strings.ContainsAny(raw, "/.") {
			return comp, pathIsAnIDErr(raw)
		}
		p.i = start
		comp.anyType = true
		comp.implied = true
	default:
		comp.anyType = true // implied universal; needs an id/attr/pseudo
		comp.implied = true
	}

	for {
		if p.peekIsPseudoElement() {
			// `X::out` — the caller (parseComplex) owns the pseudo-element.
			return comp, nil
		}
		switch p.peek() {
		case '.':
			// After a tag: the LANGUAGE class — file.go, func.ts. A
			// closed vocabulary (the registry), unlike workspace names.
			p.i++
			cls := p.readIdent()
			if !knownLanguageClass(cls) {
				return comp, fmt.Errorf("no language %q: a class after a tag scopes it to a language (file.go, func.ts — one of %s). A workspace NAME is an id: #%s", cls, strings.Join(knownLanguageClasses(), " "), cls)
			}
			if comp.langClass != "" {
				return comp, fmt.Errorf("only one language class per compound")
			}
			comp.langClass = cls
		case '#':
			p.i++
			id, err := p.readID()
			if err != nil {
				return comp, err
			}
			// `#id` is exactly sugar for `[name=id]`.
			comp.addAttrExpr(&attrExpr{op: attrExprLeaf, leaf: selAttr{op: selExact, value: id}})
		case '[':
			x, err := p.parseBracketExpr()
			if err != nil {
				return comp, err
			}
			comp.addAttrExpr(x)
		case ':':
			if err := p.parsePseudo(&comp); err != nil {
				return comp, err
			}
		default:
			if !sawType && !comp.root && len(comp.attrs) == 0 &&
				len(comp.pseudos) == 0 && len(comp.positionClaims) == 0 {
				return comp, p.errf("a type tag ('func'), '*', '#id', '[name…]' or a pseudo-class")
			}
			return comp, nil
		}
	}
}

// pseudoOnly reports whether nothing positional was written (no tag, no
// '*', no '&', no id/attr) — only pseudo-classes. As the first compound
// of a RELATIVE selector this gets an implicit '&' (the CSS nesting
// rule: a nested selector starting with a pseudo attaches to &).
func (c *selCompound) pseudoOnly() bool {
	return c.implied && !c.root && len(c.attrs) == 0
}

// readID reads `#bare` or `#"quoted"`. Quote only when the id isn't a
// bare identifier — the CSS rule. There is deliberately NO backslash
// escaping: if it needs escaping, it needs quoting instead.
// readID reads a bare or quoted id. BOTH quote characters are accepted, as in
// real CSS — but ' is the one to document and use.
//
// A selector arrives inside a JSON string, so a double-quoted id needs escaping
// at the JSON layer too:
//
//	"selector": "file#\"store.go\" #Save"     ← two escaping layers
//	"selector": "file#'store.go' #Save"       ← one
//
// Quoting is not optional for the common case, either: every filename is
// tag.class to a CSS parser (`store.go` = tag `store`, class `go`), so ANY path
// must be quoted to survive. Making the required construct also the one that
// needs escaping was a self-inflicted wound — CSS allowed ' the whole time.
func (p *modSelParser) readID() (string, error) {
	if q := p.peek(); q == '"' || q == '\'' {
		p.i++
		start := p.i
		for !p.eof() && p.s[p.i] != q {
			p.i++
		}
		v := string(p.s[start:p.i])
		if p.eof() {
			// A quote left open at the very end of the selector
			// (`#'a/b.java#sym`) runs to the end: the intent is plain when
			// the text is path- or address-shaped. A bare word stays an
			// error (`file#'unterminated` is a typo, not an id).
			if !strings.ContainsAny(v, "/#.") || strings.ContainsAny(v, " \t\r\n") {
				return "", p.errf(fmt.Sprintf("a closing %c for the quoted id", q))
			}
			return v, nil
		}
		p.i++
		return v, nil
	}
	start := p.i
	for !p.eof() && isModIDPart(p.s[p.i]) {
		p.i++
	}
	if p.i == start {
		return "", p.errf("an id after '#' (bare, or quoted like #'a b')")
	}
	id := string(p.s[start:p.i])
	// `#some/path/File.java` — the bare-id charset stops at the first '/', and
	// the leftovers then fail as "expected a combinator". This is the SECOND
	// half of the commonest mistake: the caller was told a path is an id, wrote
	// #path, and hit a different wall. Quote it for them.
	if path, end := p.scanPathTail(id); path != "" {
		// `#cmd/dun/tui.go` or `#<file>#<sym>` unquoted — the caller wrote a
		// path (or the address they were handed) and reached for the id sigil,
		// which is the right sigil. It IS the id; take it rather than sending
		// them to `path=`, which cannot match an address at all.
		path, end = p.pathSymbolSuffix(path, end)
		p.i = end
		return path, nil
	}
	return id, nil
}

// hyphenatedTagLookalike reports whether a hyphenated word starts with a tag,
// or is within did-you-mean distance of one, in either its first segment or
// the whole word.
func hyphenatedTagLookalike(word string) bool {
	seg, _, _ := strings.Cut(word, "-")
	return knownSelectorClass(seg) || nearestType(seg) != "" || nearestType(word) != ""
}

// doubleQuotedPathEnd returns the index just past a double-quoted, relative
// path-like string at the cursor ("a/b.java", "SPEC.md"), or 0 when the cursor
// is not on one.
func (p *modSelParser) doubleQuotedPathEnd() int {
	for j := p.i + 1; j < len(p.s); j++ {
		switch p.s[j] {
		case '"':
			if v := string(p.s[p.i+1 : j]); v != "" && v[0] != '/' && strings.ContainsAny(v, "/.") {
				return j + 1
			}
			return 0
		case '\\', '\n':
			return 0
		}
	}
	return 0
}

// peekIsBareAttr reports whether the cursor is on an unbracketed attribute —
// an identifier followed directly by an operator and '='. Lookahead only.
func (p *modSelParser) peekIsBareAttr() bool {
	if !isSelIdentStart(p.peek()) {
		return false
	}
	j := p.i
	for j < len(p.s) && isModIdentPart(p.s[j]) {
		j++
	}
	if j == p.i || j >= len(p.s) {
		return false
	}
	if p.s[j] == '=' {
		return true
	}
	return strings.ContainsRune("^$*~", p.s[j]) && j+1 < len(p.s) && p.s[j+1] == '='
}

// parseBareAttr parses `path=a/b.go`, `name^=Test`, `path~=test|smoke` — the
// same attribute grammar as the bracketed form, with the value running to the
// next whitespace or combinator instead of to ']'.
// parseBareAttrExpr parses an UNBRACKETED attribute expression — the sugar
// that makes `name=a|name=b` mean `*[name=a|name=b]`. It runs to whitespace,
// which is what bounds it: a space is a node boundary, so the expression is
// exactly the run of non-space text.
//
// Reuses the bracketed parser by lending it brackets; a second copy of the
// name/op/regex/boolean handling would drift from it.
func (p *modSelParser) parseBareAttrExpr() (*attrExpr, error) {
	end := p.i
	depth := 0
	for end < len(p.s) && !strings.ContainsRune(" \t,>]", p.s[end]) {
		switch p.s[end] {
		case '(':
			depth++
		case ')':
			// A ')' at depth 0 closes something OUTSIDE this attribute —
			// :not(path=x) — so the expression ends before it.
			if depth == 0 {
				goto done
			}
			depth--
		case ':': // `path=x::grep(…)` — the value stops at the element
			if depth == 0 {
				goto done
			}
		}
		end++
	}
done:
	inner := string(p.s[p.i:end])
	sub := &modSelParser{s: []rune("[" + inner + "]")}
	x, err := sub.parseBracketExpr()
	if err != nil {
		return nil, err
	}
	p.i = end
	return x, nil
}

// readIdentAt reads an identifier at an arbitrary offset without moving the
// cursor.
func (p *modSelParser) readIdentAt(i int) string {
	j := i
	for j < len(p.s) && isModIdentPart(p.s[j]) {
		j++
	}
	return string(p.s[i:j])
}

// parseAttr parses a whole `[…]` holding exactly one test. Kept for the
// callers that build a bracketed attribute from a fragment of text; the
// selector grammar itself goes through parseBracketExpr, which allows
// booleans.
func (p *modSelParser) parseAttr() (selAttr, error) {
	p.i++ // '['
	a, err := p.parseAttrTerm()
	if err != nil {
		return a, err
	}
	if p.peek() != ']' {
		return a, p.errf("']'")
	}
	p.i++
	return a, nil
}

// parseAttrTerm parses ONE `name op value` test, brackets already handled.
func (p *modSelParser) parseAttrTerm() (selAttr, error) {
	var a selAttr
	p.skipWS()
	name := p.readIdent()
	if name == "" {
		return a, p.errf("an attribute name")
	}
	switch name {
	case "name":
		a.axis = attrName
	case "path":
		a.axis = attrPath
	default:
		// The migration case, and by far the likeliest way to land here:
		// `|` used to be regex alternation INSIDE a value and is now the
		// boolean OR between terms, so `[path~=app|util]` reaches this with
		// "util" as a would-be attribute name. Say that, rather than
		// enumerating the attribute list at someone who knows it.
		if p.afterBoolOp {
			return a, fmt.Errorf("%q is not an attribute: `|` and `&` are BOOLEAN operators between "+
				"attribute tests, so each side needs its own `name`/`path` test — write "+
				"[%s~=…|%s~=…]. For a `|` inside ONE pattern, quote the value: [%s~='a|b']",
				name, "path", "path", "path")
		}
		return a, fmt.Errorf("unknown attribute %q: [name] (what it's CALLED — leaf or dotted path) "+
			"and [path] (where it LIVES — workspace-relative file path) are the attributes "+
			"(ops: = ^= $= *=)\n\n%s", name, selectorGrammarHelp)
	}
	switch p.peek() {
	case '=':
		p.i++
		a.op = selExact
	case '^':
		p.i++
		if p.peek() != '=' {
			return a, p.errf("'=' (to complete '^=')")
		}
		p.i++
		a.op = selPrefix
	case '$':
		p.i++
		if p.peek() != '=' {
			return a, p.errf("'=' (to complete '$=')")
		}
		p.i++
		a.op = selSuffix
	case '*':
		p.i++
		if p.peek() != '=' {
			return a, p.errf("'=' (to complete '*=')")
		}
		p.i++
		a.op = selContains
	case '~':
		p.i++
		if p.peek() != '=' {
			return a, p.errf("'=' (to complete '~=')")
		}
		p.i++
		a.op = selRegex
	default:
		return a, p.errf("one of = ^= $= *=")
	}
	value, quoted := p.readAttrValue(a.op == selRegex)
	a.value = value
	if a.op == selRegex {
		re, err := regexp.Compile(a.value)
		if err != nil {
			return a, fmt.Errorf("[%s~=%s]: bad regex: %w", name, a.value, err)
		}
		a.re = re
	} else if !quoted && strings.Contains(a.value, "|") {
		// `|` under a LITERAL op is always an alternation attempt: it
		// matches the literal "a|b", finds nothing, and a wrapping :not()
		// then excludes nothing and hands back the unfiltered set.
		// Measured before ~= existed: func:not([path*=test|smoke])
		// returned all 820 funcs, looking exactly like a filter that
		// worked. A silent no-op is the one outcome a filter must never
		// have — so this stays an error even though ~= now answers it.
		return a, fmt.Errorf("[%s%s%s]: %s is a LITERAL match, so this looks for the literal %q "+
			"and silently no-ops (a wrapping :not() would then exclude nothing). "+
			"Alternation is regex: [%s~=%s]. To match a real '|', quote it: [%s%s'%s']",
			name, selOpSpelling(a.op), a.value, selOpSpelling(a.op), a.value,
			name, a.value, name, selOpSpelling(a.op), a.value)
	}
	return a, nil
}

// parsePseudo parses one ":name" / ":name(...)" and folds it into comp.
func (p *modSelParser) parsePseudo(comp *selCompound) error {
	p.i++ // ':'
	name := p.readIdent()
	switch name {
	case "root":
		comp.root = true
		return nil
	case "parents":
		// The one inverse move: everything upstream (containment
		// ancestors ∪ sources of incoming references, transitively),
		// filtered to the ROOTS of the inner selector. Bare = :parents(*).
		ps := selPseudo{kind: pseudoParents}
		if p.peek() == '(' {
			inner, err := p.parsePseudoArg(name, false)
			if err != nil {
				return err
			}
			ps.inner = inner
		}
		if p.peek() == '{' {
			return fmt.Errorf(":parents is always transitive (the whole upstream); bound reference hops on the edge instead: ::in.call{1,3}")
		}
		comp.pseudos = append(comp.pseudos, ps)
		return nil
	case "first", "last":
		if comp.ordSel != 0 {
			return fmt.Errorf("only one of :first/:last per compound")
		}
		if name == "first" {
			comp.ordSel = 1
		} else {
			comp.ordSel = 2
		}
		return nil
	case "where":
		inner, err := p.parsePseudoArg(name, true)
		if err != nil {
			return err
		}
		comp.pseudos = append(comp.pseudos, selPseudo{kind: pseudoWhere, inner: inner})
		return nil
	case "any", "all", "empty":
		kind := map[string]selPseudoKind{"any": pseudoAny, "all": pseudoAll, "empty": pseudoEmpty}[name]
		if p.peek() == '(' {
			inner, err := p.parsePseudoArg(name, true)
			if err != nil {
				return err
			}
			comp.pseudos = append(comp.pseudos, selPseudo{kind: kind, inner: inner})
			return nil
		}
		// BARE claim. With an open :parents excursion it closes it;
		// otherwise it is a POSITION claim — it judges the arrival set
		// at this chain position (validated relative-only in parseList).
		if hasOpenMove(comp.pseudos) {
			comp.pseudos = append(comp.pseudos, selPseudo{kind: kind})
			return nil
		}
		comp.positionClaims = append(comp.positionClaims, kind)
		return nil
	case "not", "is":
		// SELF-anchored, exactly CSS: :not(#main) = not named main.
		// (The relative inners belong to :where/:any/:all/:empty — the
		// :has family; :not/:is are the element-test family.)
		inner, err := p.parsePseudoArg(name, false)
		if err != nil {
			return err
		}
		kind := pseudoNot
		if name == "is" {
			kind = pseudoIs
		}
		comp.pseudos = append(comp.pseudos, selPseudo{kind: kind, inner: inner})
		return nil
	case "grep":
		return fmt.Errorf(":grep is the pseudo-ELEMENT ::grep('-w TODO') — it mints the matched LINES as nodes; the boolean filter is :contains('…')")
	case "decorated", "tagged", "annotation":
		return fmt.Errorf(":%s is spelled :annotated('pat') — it greps the decorator/annotation/doc block above the declaration", name)
	case "has", "has_parent", "references":
		return removedPseudoErr(name)
	case "contains":
		// Same grep-flag vocabulary, same matcher — :contains is just
		// the boolean any-match projection of ::grep, over the body.
		g, err := p.parseGrepPseudoSpec("contains")
		if err != nil {
			return err
		}
		comp.pseudos = append(comp.pseudos, selPseudo{kind: pseudoContains, grep: g})
		return nil
	case "annotated":
		// The same matcher, over the annotation/decorator/doc block
		// ABOVE the declaration (see nodeAnnotated).
		g, err := p.parseGrepPseudoSpec("annotated")
		if err != nil {
			return err
		}
		comp.pseudos = append(comp.pseudos, selPseudo{kind: pseudoAnnotated, grep: g})
		return nil
	case "arity":
		// Structural (not edge-guessed): the count of `argument` children.
		// :arity(2) exactly two, :arity(2,) two-or-more, :arity(0,3) up to
		// three, :arity(0,0) no-arg.
		lo, hi, err := p.parseParenRange("arity")
		if err != nil {
			return err
		}
		comp.pseudos = append(comp.pseudos, selPseudo{kind: pseudoArity, arityLo: lo, arityHi: hi})
		return nil
	case "recursive":
		// A callable with a DIRECT self-call. Edge-semantic, so it is only
		// sound once a child LSP resolves the self-call's target (a lexical
		// self-edge is a name collision: `func Write` calling `w.Write` is
		// io.Writer's, not itself). No argument — mutual/cyclic recursion is
		// a separate, harder predicate.
		if p.peek() == '(' {
			return fmt.Errorf(":recursive takes no argument (direct self-recursion only); mutual/cyclic recursion is not yet a predicate — walk it with ::out.call{1,} for now")
		}
		comp.pseudos = append(comp.pseudos, selPseudo{kind: pseudoRecursive})
		return nil
	case "depth":
		return fmt.Errorf(":depth is gone — {m,n} REPEATS (regex semantics): func{2} = func > func; 'within 1..3 levels' = \"> *{0,2} > func\". Pass selector \"?\" for the grammar.")
	default:
		return unknownPseudoErr(name)
	}
}

// parsePseudoArg parses "(<selector list>)". relative=true applies the
// relative-selector anchoring rules (see selRel); false leaves the list
// global (relTop) — that's :parents's inner, which describes the
// referrer in workspace terms.
func (p *modSelParser) parsePseudoArg(name string, relative bool) (selectorList, error) {
	if p.peek() != '(' {
		return nil, p.errf("'(' after :" + name)
	}
	p.i++
	var list selectorList
	var err error
	if relative {
		list, err = p.parseRelativeList()
	} else {
		list, err = p.parseList()
	}
	if err != nil {
		return nil, err
	}
	p.skipWS()
	if p.peek() != ')' {
		return nil, p.errf("')' to close :" + name)
	}
	p.i++
	return list, nil
}

// parseRelativeList parses a selector list whose complexes anchor
// RELATIVE to the node under test. The start is ASSUMED to be '&' — the
// CSS nesting rule, so a CSS prior is correct: a leading pseudo attaches
// to the node itself (:where(:parents:empty) ≡ :where(&:parents:empty)),
// a leading type/*/#id means a descendant (& func), a leading '>' a
// child. The one exception is :root, which re-anchors at the workspace
// root. An explicit '&' is always allowed and always means the node
// under test.
func (p *modSelParser) parseRelativeList() (selectorList, error) {
	var list selectorList
	for {
		p.skipWS()
		rel := relDescendant
		if p.peek() == '>' {
			p.i++
			p.skipWS()
			rel = relChild
		}
		cx, err := p.parseComplex()
		if err != nil {
			return nil, err
		}
		if len(cx.elems) == 0 {
			return nil, p.errf("a selector")
		}
		for i := 1; i < len(cx.elems); i++ {
			if c := cx.elems[i].comp; c != nil && c.selfRef {
				return nil, fmt.Errorf("'&' can only START a selector inside :where/:any/:all/:empty — it names the node under test")
			}
		}
		switch first := cx.elems[0].comp; {
		case first == nil: // a group leads — plain relative anchoring
		case first.selfRef:
			if rel == relChild {
				return nil, fmt.Errorf("'> &' contradicts itself: '&' IS the node under test; drop the '>'")
			}
			rel = relScope
		case first.root:
			rel = relTop // :root re-anchors at the workspace root
		case rel == relDescendant && first.pseudoOnly() && !first.isRef:
			rel = relScope // implicit &: a leading pseudo attaches to the node itself
		}
		cx.rel = rel
		list = append(list, cx)
		p.skipWS()
		if p.peek() == ',' {
			p.i++
			continue
		}
		return list, nil
	}
}

// parseBraceRange parses "{m}", "{m,}" or "{m,n}" — the ONE range
// syntax: REPETITION of the element it follows (regex semantics).
// Instances chain child-joined; on an ::in/::out element it counts edges
// crossed.
func (p *modSelParser) parseBraceRange() (lo, hi int, err error) {
	p.i++ // '{'
	p.skipWS()
	lo, ok := p.readNonNegInt()
	if !ok {
		return 0, 0, p.errf("a count, e.g. {1,} or {0,3}")
	}
	hi = lo
	p.skipWS()
	if p.peek() == ',' {
		p.i++
		p.skipWS()
		if p.peek() == '}' {
			hi = -1 // {m,} — unbounded
		} else {
			hi, ok = p.readNonNegInt()
			if !ok {
				return 0, 0, p.errf("a max count or '}' (as in {1,} = unbounded)")
			}
			if hi < lo {
				return 0, 0, fmt.Errorf("{%d,%d}: max must be >= min", lo, hi)
			}
			p.skipWS()
		}
	}
	if p.peek() != '}' {
		return 0, 0, p.errf("'}' to close the {m,n} range")
	}
	p.i++
	return lo, hi, nil
}

// peekDeclarationBlock reports whether the '{' at the cursor opens a
// declaration block ({ field; … }) rather than a {m,n} repetition range.
// The two are told apart by the first char after '{': a range starts with a
// DIGIT, a field list with an IDENTIFIER (or '}' for an empty `{ }`). A
// range is consumed immediately after its element, so a '{' reached at a
// chain boundary can only be a declaration block — this peek just confirms
// the shape.
func (p *modSelParser) peekDeclarationBlock() bool {
	if p.peek() != '{' {
		return false
	}
	save := p.i
	p.i++
	p.skipWS()
	ident := isSelIdentStart(p.peek()) || p.peek() == '}'
	p.i = save
	return ident
}

// parseDeclarationBlock parses the terminal "{ field; field; … }" that
// follows a selector — the per-match field projection. Fields are
// identifiers, separated by ';' (a trailing ';' before '}' is optional, as
// in CSS). Returns them in written order. The block is terminal: nothing
// may follow it in the complex.
func (p *modSelParser) parseDeclarationBlock() ([]string, error) {
	p.i++ // '{'
	var fields []string
	for {
		p.skipWS()
		if p.peek() == '}' {
			p.i++
			return fields, nil
		}
		name := p.readIdent()
		if name == "" {
			return nil, p.errf("a field name (e.g. { name; path; line })")
		}
		// Aggregates "max(length)" and "min(length)" are the one field
		// name that is not a bare identifier: the ident is followed by
		// "(length)". Consume the parenthesised argument.
		if (name == "max" || name == "min") && !p.eof() && p.s[p.i] == '(' {
			p.i++ // '('
			inner := p.readIdent()
			if inner != "length" || p.eof() || p.s[p.i] != ')' {
				return nil, p.errf("'(length)' after " + name)
			}
			p.i++ // ')'
			name = name + "(length)"
		}
		fields = append(fields, name)
		p.skipWS()
		switch p.peek() {
		case ';':
			p.i++ // separator; the loop re-enters and accepts '}'
		case '}':
			p.i++
			return fields, nil
		default:
			return nil, p.errf("';' between fields, or '}' to close the block")
		}
	}
}

// parseParenRange parses a pseudo's "(m)", "(m,)" or "(m,n)" argument —
// the same m,n shape as {m,n} but parenthesized, for count-valued
// pseudos like :arity. hi < 0 means unbounded ((m,) = m-or-more).
func (p *modSelParser) parseParenRange(name string) (lo, hi int, err error) {
	if p.peek() != '(' {
		return 0, 0, p.errf("'(' after :" + name)
	}
	p.i++ // '('
	p.skipWS()
	lo, ok := p.readNonNegInt()
	if !ok {
		return 0, 0, p.errf("a count, e.g. :" + name + "(2) or :" + name + "(0,3)")
	}
	hi = lo
	p.skipWS()
	if p.peek() == ',' {
		p.i++
		p.skipWS()
		if p.peek() == ')' {
			hi = -1 // (m,) — unbounded
		} else {
			hi, ok = p.readNonNegInt()
			if !ok {
				return 0, 0, p.errf("a max count or ')' (as in :" + name + "(2,) = two-or-more)")
			}
			if hi < lo {
				return 0, 0, fmt.Errorf(":%s(%d,%d): max must be >= min", name, lo, hi)
			}
			p.skipWS()
		}
	}
	if p.peek() != ')' {
		return 0, 0, p.errf("')' to close :" + name)
	}
	p.i++
	return lo, hi, nil
}

// removedPseudoErr answers the retired pseudos with their modern
// spelling — terse, naming the fix (see unknownTypeErr for why).
func removedPseudoErr(name string) error {
	switch name {
	case "has":
		return fmt.Errorf(":has is now :any — file:any(func#test) = files with such a descendant. :all/:empty quantify the same way. Pass selector \"?\" for the grammar.")
	case "references":
		return fmt.Errorf(":references is now a NODE — a reified edge: X's outgoing calls are \"#'X'::out.call\", its callers \"#'X'::in.call > *\". Pass selector \"?\" for the grammar.")
	}
	return fmt.Errorf(":has_parent is gone: write the ancestor BEFORE the node — func:has_parent(#'a.ts') is now \"#'a.ts' func\". Pass selector \"?\" for the grammar.")
}

// hasOpenMove reports whether the pseudo chain has a move that a bare
// claim has not yet consumed — i.e. an excursion is open at this point.
func hasOpenMove(pseudos []selPseudo) bool {
	open := false
	for i := range pseudos {
		switch {
		case pseudos[i].kind.isMove():
			open = true
		case pseudos[i].kind.isClaim() && pseudos[i].inner == nil:
			open = false
		}
	}
	return open
}

func (p *modSelParser) readNonNegInt() (int, bool) {
	start := p.i
	for !p.eof() && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
		p.i++
	}
	if p.i == start {
		return 0, false
	}
	n, err := strconv.Atoi(string(p.s[start:p.i]))
	return n, err == nil
}

func (p *modSelParser) readIdent() string {
	start := p.i
	for !p.eof() && isModIdentPart(p.s[p.i]) {
		p.i++
	}
	return string(p.s[start:p.i])
}

// selOpSpelling renders an op back as written, so an error can quote
// the caller's own selector instead of a normalized one.
func selOpSpelling(op selOp) string {
	switch op {
	case selPrefix:
		return "^="
	case selSuffix:
		return "$="
	case selContains:
		return "*="
	case selRegex:
		// Without this case ~= fell to the "=" default, so every rendering
		// of a regex attr — the cost trace, the zero-result hint, the
		// reading — echoed [name~=parse] back as [name=parse]: a REGEX
		// match quoted as a LITERAL one. That is the precise confusion the
		// alternation guard above exists to prevent, reproduced by the
		// tool's own output, on the selector the caller was already
		// debugging.
		return "~="
	}
	return "="
}

// readAttrValue returns the value and whether it was QUOTED. Quoting is
// the literal escape — [path*='a|b'] means the caller wants a real '|',
// so the alternation guard must not fire on it.
//
// regex makes the reader bracket-aware: `]` inside a char class
// ([name~=^[A-Z]]) is part of the pattern, not the attribute terminator,
// so a `]`-bearing regex needs no quoting. Depth-counting also passes
// POSIX classes ([[:alpha:]]); an escaped `\]` or `]` as a class's first
// member is the rare case that still wants quotes.
func (p *modSelParser) readAttrValue(regex bool) (string, bool) {
	if c := p.peek(); c == '"' || c == '\'' {
		quote := c
		p.i++
		start := p.i
		for !p.eof() && p.s[p.i] != quote {
			p.i++
		}
		v := string(p.s[start:p.i])
		if !p.eof() {
			p.i++
		}
		return v, true
	}
	start := p.i
	// Parentheses inside a regex value are PART of it, alternation included:
	// `[name~=^(New|Notify)$]`. Balanced ones only — if the value never
	// closes them, fall back to the old reading (the first ')' ends it).
	if regex {
		if v, open := p.readAttrValueRaw(start, true, true); open == 0 {
			return v, false
		}
		p.i = start
	}
	v, _ := p.readAttrValueRaw(start, regex, false)
	return v, false
}

// readAttrValueRaw reads an unquoted value; open counts parentheses left
// unclosed when parens tracking is on.
func (p *modSelParser) readAttrValueRaw(start int, regex, parens bool) (string, int) {
	depth := 0
	paren := 0
	for !p.eof() {
		c := p.s[p.i]
		if c == ']' && depth == 0 {
			break // the attribute's closing bracket
		}
		if parens && c == '\\' && p.i+1 < len(p.s) && (p.s[p.i+1] == '(' || p.s[p.i+1] == ')') {
			p.i += 2
			continue
		}
		if parens && c == '(' {
			paren++
		} else if parens && c == ')' && paren > 0 {
			paren--
			p.i++
			continue
		}
		if depth == 0 && c == ')' {
			break
		}
		// `|` and `&` end the value only when what FOLLOWS them is another
		// attribute test, or a parenthesized group. Otherwise they are part
		// of the pattern.
		//
		// Measured: 97 real selectors, ZERO boolean ORs, 19 regex
		// alternations inside one value — `[name~=pending|queued|lifted]`.
		// Treating every `|` as an operator taxed the only form anyone
		// writes, and one recovery silently narrowed to `[name~=pending]`,
		// dropping three alternatives without a word.
		//
		// USER's framing, and the reason this is worth the lookahead: it is
		// cheaper to parse more than it is to spend an LLM turn. The
		// ambiguity is only apparent — `queued` is not an attribute phrase
		// and `name=derp` is, so the two readings never actually collide.
		if depth == 0 && paren == 0 && (c == '|' || c == '&') && p.boolOpFollows(p.i+1) {
			break
		}
		if regex {
			if c == '[' {
				depth++
			} else if c == ']' {
				depth--
			}
		}
		p.i++
	}
	return strings.TrimSpace(string(p.s[start:p.i])), paren
}

func isModIdentPart(c rune) bool {
	return c == '_' || c == '-' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// isModIDPart matches the bare-id charset: [A-Za-z_][A-Za-z0-9_.-]*.
// Anything else (spaces, slashes, '#') must be quoted.
func isModIDPart(c rune) bool { return isModIdentPart(c) || c == '.' }

// selectorClasses is the class vocabulary a `.class` selector accepts:
// the EXISTING symbol classes this repo emits, plus the three
// node-model levels. Kept as the real strings (".func", not
// ".function") so a selector's class matches the `class` in output rows.
var selectorClasses = map[string]bool{
	"project": true, "dir": true, "file": true,
	"func": true, "method": true, "type": true, "struct": true,
	"interface": true, "class": true, "const": true, "var": true,
	"field": true, "enum": true, "ctor": true, "module": true,
	"import": true, "argument": true, "annotation": true, "return": true,
	// NB: no "text" — that class is the legacy structure tool's
	// whole-file fallback for grammar-less files, never emitted by
	// FileSymbols. In this tree such a file is simply a .file node with
	// no symbol children, so `.text` is genuinely an unknown class.
}

func knownSelectorClass(c string) bool { return selectorClasses[c] }

// isSelIdentStart reports whether c can begin a bare TAG name.
func isSelIdentStart(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
}

// selectorTypeList returns the fixed tag vocabulary, sorted, for errors.
func selectorTypeList() []string {
	out := make([]string, 0, len(selectorClasses))
	for c := range selectorClasses {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// Both selector errors answer THE mistake instead of reprinting the language.
//
// Measured on a live run: ~12 bad selectors, each returning the full grammar —
// 1764 chars, ~441 tokens — which then rode along in the conversation and was
// re-billed on every following turn: ≈5.3k tokens, compounding. And the model
// still didn't learn, because a grammar dump never mentions `cache`; it just
// guessed the other sigil next time. Name the fix, get out. The full grammar
// stays for malformed SYNTAX (caller lost about shape) and on demand via "?".

// peekPathTail reads the rest of a path that started with the already-consumed
// first segment, or "" if what follows is not a path.
//
// Called only after a bare word failed to be a tag. `src/main/Foo.java` parses
// as the tag `src` followed by junk; the caller meant one id. A path is
// recognised by a '/' or a '.' immediately following the word, and it runs to
// the first character that cannot be in one — so `Foo.java::grep('x')` yields
// `Foo.java` and stops at the pseudo-element.
func (p *modSelParser) peekPathTail(first string) string {
	path, _ := p.scanPathTail(first)
	return path
}

// scanPathTail also reports where the path ENDS, so a caller that decides to
// accept the path (rather than error on it) can consume exactly it.
func (p *modSelParser) scanPathTail(first string) (string, int) {
	if p.eof() {
		return "", 0
	}
	if c := p.peek(); c != '/' && c != '.' && c != '#' {
		return "", 0
	}
	j := p.i
	for j < len(p.s) {
		c := p.s[j]
		if c == ':' || c == ' ' || c == '>' || c == ',' || c == '[' || c == '(' || c == ')' {
			break
		}
		j++
	}
	tail := strings.TrimRight(string(p.s[p.i:j]), ".")
	if tail == "" || !strings.ContainsAny(tail, "/.#") {
		return "", 0
	}
	return first + tail, p.i + len(tail)
}

// pseudoWords are the names a ':' or '::' may introduce, beyond
// selectorPseudoNames: the pseudo-elements and the legacy ":in"/":out".
// pathSymbolSuffix must never read one of these as a symbol.
var pseudoWords = map[string]bool{
	"in": true, "out": true, "grep": true, "comment": true, "signature": true,
	"body": true, "conflict": true, "mine": true, "theirs": true, "base": true,
	"ref": true, "explain": true,
}

// removedPseudoWords are retired pseudo names that parsePseudo answers with a
// redirect message; they must reach it, not become symbols.
var removedPseudoWords = map[string]bool{
	"decorated": true, "tagged": true, "annotation": true,
	"has": true, "has_parent": true, "references": true, "depth": true,
}

// pathSymbolSuffix reads `<path>:<Ident>` as the address `<path>#<Ident>`.
// path is a scanned path tail ending at end. The suffix must be a single ':'
// (not '::', a pseudo-element) followed by an identifier — dotted for
// `Type.Method`, as `#'f#Type.Method'` is — whose first segment is not a
// pseudo-class or pseudo-element name, so `a.go:empty` and `a.go:in.call`
// stay pseudos. A path that already names a symbol ('#') is left alone.
func (p *modSelParser) pathSymbolSuffix(path string, end int) (string, int) {
	if strings.Contains(path, "#") || end+1 >= len(p.s) || p.s[end] != ':' ||
		!isSelIdentStart(p.s[end+1]) {
		return path, end
	}
	j := end + 1
	for j < len(p.s) && isModIDPart(p.s[j]) {
		j++
	}
	sym := strings.TrimRight(string(p.s[end+1:j]), ".")
	j = end + 1 + len(sym)
	first, _, _ := strings.Cut(sym, ".")
	if pseudoWords[first] || slices.Contains(selectorPseudoNames, first) || removedPseudoWords[first] {
		return path, end
	}
	// A near-miss of a pseudo name (`:emtpy`) keeps unknownPseudoErr's
	// did-you-mean. Only an all-lowercase word can be one: nearestName folds
	// case, and would otherwise refuse symbols like `Allow` or `NotFound`.
	if first == strings.ToLower(first) {
		names := append(append([]string{}, selectorPseudoNames...), "in", "out", "grep")
		if nearestName(first, names) != "" {
			return path, end
		}
	}
	return path + "#" + sym, j
}

// selectorPseudoNames is the pseudo-class vocabulary, for errors and
// did-you-mean. Kept beside parsePseudo's switch — a new pseudo belongs in
// both, and an error that omits one sends the caller to invent a synonym.
var selectorPseudoNames = []string{
	"all", "annotated", "any", "arity", "contains", "empty", "first", "is",
	"last", "not", "parents", "recursive", "root", "where",
}

// unknownPseudoErr answers a misremembered pseudo-class by NAME rather than by
// reprinting the grammar. A wrong name is not a caller who is lost about shape
// — it is one who is one word off, and 7k of grammar buries the word.
func unknownPseudoErr(name string) error {
	if near := nearestName(name, selectorPseudoNames); near != "" {
		return fmt.Errorf("unknown pseudo-class %q — did you mean :%s? The full set: :%s. Pass selector \"?\" for the grammar",
			":"+name, near, strings.Join(selectorPseudoNames, " :"))
	}
	return fmt.Errorf("unknown pseudo-class %q. The full set: :%s. Pass selector \"?\" for the grammar",
		":"+name, strings.Join(selectorPseudoNames, " :"))
}

// nearestName returns the candidate the caller most likely meant, or "" when
// nothing is close enough to be worth guessing at.
//
// Edit distance ALONE gets this wrong in exactly the case that matters: a
// half-remembered name is usually a correct PREFIX plus a wrong ending, and
// distance punishes the length difference. ":arg" is 2 edits from ":all" and 3
// from ":arity" — but it shares "ar" with the one that was meant. Weighting the
// shared prefix fixes it without a special case.
func nearestName(want string, candidates []string) string {
	// Score case-INSENSITIVELY. A pure case slip ("onlyina" for "OnlyInA") is
	// the case this is worst at otherwise: every differing letter costs an
	// edit AND the leading difference zeroes the prefix credit, so the closest
	// possible miss scores like the furthest. Only the comparison folds — the
	// candidate is returned as declared, which is what the caller must retype.
	wantLow := strings.ToLower(want)
	best, bestScore, bestPre := "", 1<<30, 0
	for _, c := range candidates {
		cLow := strings.ToLower(c)
		pre := commonPrefixLen(wantLow, cLow)
		score := editDistance(wantLow, cLow) - 2*pre
		if score < bestScore {
			best, bestScore, bestPre = c, score, pre
		}
	}
	// Close enough to name: either nearly spelled right, or a real shared start.
	if bestScore <= 1 || bestPre >= 2 {
		return best
	}
	return ""
}

func commonPrefixLen(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// editDistance is Levenshtein, two rows.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(min(cur[j-1]+1, prev[j]+1), prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// stripShellQuoting unwraps a pattern the caller quoted a SECOND time —
// ::grep('-E "a|b"') for ::grep('-E a|b') — and reports whether it did.
//
// Taken literally the inner quotes are part of the pattern, so the search
// matches nothing and the caller is handed `totalMatches: 0`. That reads as
// "the code isn't here" and sends them somewhere else entirely: measured
// across real agent sessions this is second only to bare paths, and it is the
// only class that fails SILENTLY. It used to be an error for exactly that
// reason. But the caller's intent is not in doubt — nobody greps for a string
// wrapped in its own quotes — so the useful answer is the search they meant,
// plus a note saying what was dropped. An error here costs a round-trip to
// reach the same place. Erroring was better than lying; answering is better
// than both. (The note is the load-bearing half: silent normalisation would
// reintroduce exactly the invisibility this guard exists to prevent.)
//
// A pattern that legitimately contains a quote will not be wrapped in the same
// quote at BOTH ends, so ::grep('printf("%d")') is left alone.
func stripShellQuoting(pattern string) (string, bool) {
	p := strings.TrimSpace(pattern)
	if len(p) < 2 {
		return pattern, false
	}
	q := p[0]
	if (q != '"' && q != '\'') || p[len(p)-1] != q {
		return pattern, false
	}
	inner := p[1 : len(p)-1]
	if inner == "" || strings.ContainsRune(inner, rune(q)) {
		return pattern, false // the quotes are part of the pattern, not around it
	}
	return inner, true
}

// pathIsAnIDErr: a bare file or directory PATH written where a tag belongs.
// The single most common selector mistake there is. It gets the corrected
// selector spelled out, because the generic "try #<word>" advice is actively
// wrong for a path — the caller follows it and fails on the next '/'.
func pathIsAnIDErr(path string) error {
	// An absolute path is doubly wrong: addresses are workspace-RELATIVE, so
	// quoting it as written would still find nothing. Say both things at once.
	if strings.HasPrefix(path, "/") {
		return fmt.Errorf(
			"%q is an absolute PATH, not a node type — and addresses here are workspace-RELATIVE. "+
				"Drop the workspace prefix and scope by the rest: path=path/inside/the/workspace.go func "+
				"(or the id form, #'path/inside/the/workspace.go'). Pass selector \"?\" for the grammar",
			path)
	}
	return fmt.Errorf(
		"%q is a PATH, not a node type. Scope by path with the bare attribute — no quoting needed:\n"+
			"  path=%s func            (everything of a type in it; use * for all, ::grep('…') to search it)\n"+
			"The id form also works and pins the file node itself: #'%s'. "+
			"Pass selector \"?\" for the grammar.",
		path, path, path)
}

// unknownTypeErr: a bare word that isn't one of our tags. Almost always a
// workspace NAME used where a type belongs — `cache` for the cache/ dir.
func unknownTypeErr(name string) error {
	// `mod` for `module` is a different mistake from `DockerExec` for a type:
	// the first is a misspelling of a tag, the second is a workspace NAME in a
	// tag position. Both land here, and the full tag list serves neither — the
	// right answer was already IN the list and just not pointed at (observed
	// 2026-08-05: `mod` twice, with `module` printed three words away).
	if near := nearestType(name); near != "" {
		return fmt.Errorf(
			"no node type %q — did you mean %q? Types are a fixed set (like CSS element names): %s. "+
				"If %q is a workspace NAME rather than a type, it is an id: try #%s.",
			name, near, strings.Join(selectorTypeList(), " "), name, name)
	}
	return fmt.Errorf(
		"no node type %q. Types are a fixed set (like CSS element names): %s. Anything NAMED in the workspace — a dir, file or symbol — is an id: try #%s (e.g. \"#%s > file\"). Pass selector \"?\" for the grammar.",
		name, strings.Join(selectorTypeList(), " "), name, name)
}

// nearestType returns the tag a misspelling most likely meant, or "" when the
// word is nothing like a tag — which is the common case, since a bare word in
// a tag position is usually a workspace name. The bar is deliberately tight: a
// wrong suggestion is worse than none, because it sends the caller to retry a
// tag when the id form was what they needed.
func nearestType(name string) string {
	lower := strings.ToLower(name)
	best, bestD := "", 1<<30
	for _, t := range selectorTypeList() {
		d := editDistance(lower, t)
		// A prefix of a tag ("mod" -> "module") is the shape a truncation
		// takes, and edit distance alone rates it poorly.
		if strings.HasPrefix(t, lower) && len(lower) >= 3 {
			d = 1
		}
		if d < bestD {
			best, bestD = t, d
		}
	}
	// Allow one edit for short words, two for longer ones, and never more
	// than a third of the word.
	limit := 1
	if len(lower) >= 6 {
		limit = 2
	}
	if bestD > limit || bestD*3 > len(lower)*2 {
		return ""
	}
	return best
}

// dotIsNotAClassErr: `.foo`. There are no classes — the node's kind is its
// tag. This exists because `.func` USED to be the spelling, so both a stale
// habit and a CSS-trained guess land here, and both want the same answer.
func dotIsNotAClassErr(name string) error {
	if name == "" {
		return fmt.Errorf("selectors have no classes: a node's type is a bare tag (%s), a name is an #id. Pass selector \"?\" for the grammar.",
			strings.Join(selectorTypeList(), " "))
	}
	if knownSelectorClass(name) {
		return fmt.Errorf("%q is a node TYPE, so write it bare: %q (types are tags, like CSS's div — there are no classes here).", "."+name, name)
	}
	return fmt.Errorf(
		"no classes in this grammar, and %q is not a node type. Types are tags, a fixed set: %s. A workspace name (dir/file/symbol) is an id: try #%s.",
		name, strings.Join(selectorTypeList(), " "), name)
}

const selectorGrammarHelp = `How to USE the selector (spec tables at the bottom).

WORK IN SMALL STEPS. Run a cheap query, take an ADDRESS from matches[].node, feed it to the
next query or to node_read/node_edit. Two simple queries beat one clever one — every nesting
level is a chance to lose a paren. If you are 3 parens deep, split the query.

:explain <selector>  a query MODE (prefix, not a pseudo) — returns a COST TREE, not matches:
each element's a-priori est (free) beside its measured work, with >x lower bounds on the element
that ate the budget. Use it when a query blows the budget to see WHICH element to narrow.

TASK → QUERY
  what is here?               :root > *            then descend:  #web > *
  find something by name      #Save                anywhere;  #'store.go#Save' pins one
  what is in a file           path=store.go func   (bare attr: no quotes, even with / in it)
  who calls X, only in a file #'X'::in.call > *[path=main.go]  (bracket to FILTER an element)
                              #'store.go' func     (the id form; pins the file node itself)
  who calls X                 #'store.go#Save'::in.call          lands on the callers (far nodes)
  the call-sites of X         #'store.go#Save'::in.call::rows    edge rows: site, from:, to:
  what does X call            #'store.go#Save'::out.call > *
  everything that reaches X   #'X'::in.call{1,} > *
  is X used at all            #'X'::in             (0 matches = unused)
  dead code                   func:not(#main):not(#init):not([name^=Test]):empty(::in)
  find TODOs / any text       func::grep('-w TODO')              each row IS the line, editable
  uses of a dependency        import#huma::in.call               externals resolve to the import node
  endpoints on a dependency   import#huma::in.call::grep('-E (Register|Get|Post)\(')
  where a type is USED        #'T'::in.type        imports: ::in.import.  There is NO .implements kind.
  only one language           file.go   func.ts

COMPOSING — one hop at a time, left to right:
  1. anchor on something NAMED:   #'store.go#Save'      names are #ids, never bare words
  2. cross ONE edge:              ::in.call             ::in = toward me, ::out = away from me
  3. land on the far node:        > *                   the far end is the edge's child
  4. filter what you landed on:   > func[name^=Test]
  A claim decides the ANCHOR, not the landing: func:empty(::in) returns funcs, judged
  by their edges. To go deeper, STOP — run the query, then start the next one from its rows.

SPEC
  TAGS   project dir file func method type struct interface class const var field enum ctor
         module import argument annotation return, * — fixed; can't invent one. Lang class: file.go.
         annotation = a decorator (@route, py/ts) or struct-tag key (json, go), a CHILD of the
         symbol it marks. func:any(annotation#route). #route = leaf, #'app.route' = as written.
         return = a callable's result TYPE, a CHILD of it. func:any(return#error); Go (T,error)
         splits into one return child per type. #error = leaf, #'io.Writer' = via the full alias.
  ID     #bare ([A-Za-z_][A-Za-z0-9_.-]*) or #'anything else' — quote, never escape. A symbol
         answers to leaf, dotted path, "<file>#<sym>"; an edge answers to its far end's ids.
  CONFLICT ::conflict = each <<<<<<< block as a node; ::mine / ::theirs / ::base its
         versions (base only under diff3). Sides carry the REF git wrote — under a
         rebase "ours" is the upstream and "theirs" is YOUR commit, so trust the ref,
         not the position. Resolve with node_edit accept:"mine"|"theirs".
  ATTR   Brackets optional when the value has no space: path=a/b.go ≡ *[path=a/b.go],
         name^=Test ≡ *[name^=Test]. A bare attribute is ALWAYS its own element —
         a space is a node boundary, never a filter. To FILTER an element, bracket
         it onto that element: "func[path=a.go]" = funcs in that file; "func path=a.go"
         = anything in that file that sits INSIDE a func. Several brackets AND:
         func[name^=T][path=a.go].
         [name…] = what it's CALLED (leaf, dotted path).  [path…] = where it LIVES
         (workspace-relative file path; a symbol answers with its FILE's).
         OPS  = ^= $= *= are LITERAL (exact/prefix/suffix/contains).  ~= is a regex.
         BOOL | is OR, & is AND, () groups — but ONLY when the next thing is another
              TEST or a group. [name=a|name=b] is boolean; [name~=a|b] is one regex,
              since b is not an attribute. The reading says which it took.
         AND  is just two attrs — [path*=ma][path*=in] — CSS conjoins a compound.
         Non-test funcs: func:not([path~=test|smoke]).
         #id spans both axes and adds the "<file>#<sym>" address; it is never a regex.
  CONF   edge conf: "lsp" = LSP-resolved; "lexical" = name UNIQUE (certain); "unsettled" =
         several same-named decls, no LSP — a GUESS whose to:/from: is a CANDIDATE LIST, not a fact.
         A far end the LSP resolves OUTSIDE the git root (stdlib, a dep) is an external STUB —
         to:["strings#Split"], domain:"external" — nameable, read-only, [not indexed], never a
         false local.
  EDGES  ::in / ::out, on THREE orthogonal class axes (bare = any): KIND .call/.type/.import
         (what it is), POSITION .return/.param/.field/.var (where it sits), and DATA-FLOW
         .read/.write/.ptr (how the site uses the value). Plus .implements
         (LSP-only): interface#Foo::in.implements > * = implementers, type#Bar::out.implements
         > * = interfaces Bar satisfies. They compose:
         #'S'::in.return.type = S used as a return type, .param.type = as a param type. The
         ref IS the occurrence (its address is the site); its far end (via >) is the SOURCE
         symbol — #'S'::in.return.type > * :parents(func). Attached to the INNERMOST enclosing
         symbol: X::out = X's own, X ::out = nested symbols' too. {m,n} = edges crossed, {1,} =
         transitive. * NEVER matches an edge. Address = site ("file@line").
         LANDING: a selector whose LAST step is a bare ref (no > * after it) lands on the
         FAR NODES by default — the answer is the symbols the edge points at. ::rows on that
         ref element is the opt-out: #'S'::in.type::rows returns the EDGE rows (site, from:,
         to:) and the text output says so in one line. ::rows takes nothing after it.
  INTERSECT  A & B — the CANONICAL form for "A AND B": two edge steps from the same node.
         Each side lands on its far nodes independently; the answer is the nodes in BOTH.
         #'Store'::in.type & #run::out.call = nodes the type-edges point at (use Store) AND
         the call-edges point at (called by run): a node that uses Store AND is called by
         run, once. A node with only one of the two edges is absent. Top level only, one
         & (A & B & C chains right = A & (B & C)); a leading & inside a clause is a
         self-ref, not an intersection.
  ::grep('flags pattern')  matched lines as nodes. -i -w -E -F -v -A<n> -B<n> -C<n>; literal
         unless -E. -c = counts only: no line rows, the per-file rollup IS the answer.
         :contains('…') is the boolean form over the node's BODY (no -c, no context).
  ::comment  the doc block above a decl, contiguous lines joined, a GENERATED node (invisible
         to *). func:any(::comment) = documented; func:not(:any(::comment)) = undocumented;
         ::comment:contains('TODO'). Address = file@line.
  ::signature / ::body  a callable split into its decl HEAD (no doc, no body) and its BODY
         (the statements between the braces) — GENERATED nodes carrying their source INLINE, so
         func::signature is a one-query signature overview. EDITABLE: node_edit #'F'::body
         newText:'…' rewrites just the body (address = file@start-end, a range).
  :annotated('…')  boolean grep over the decorator/annotation/doc block ON the decl —
         the symbol CARRYING the mark, not the line. func:annotated('@app.route'),
         class:annotated('@Component'), func:annotated('-w Deprecated'). Same flags as :contains.
  :parents(sel)  everything UPSTREAM of the tip (ancestors ∪ incoming refs, transitive) —
         broader than callers. *:parents:empty = only :root.
  CLAIMS bare :any/:all/:empty judge the set at their position (in :where, or after :parents)
         and decide the node under test. Parenthesized :where/:any/:all/:empty(sel) are
         RELATIVE (CSS-nesting): leading tag = descendant, leading ::/pseudo = the node, '>' =
         child, & = the node, :root re-anchors.
  SELF   :not(sel)/:is(sel) test the node ITSELF (CSS): func:not(#main), file > :is(func,method).
  ARITY  :arity(m,n) filters by argument-child count — :arity(2) exactly two, :arity(2,)
         two-or-more, :arity(0,0) no-arg. Structural (not edge-resolved). func:arity(4,).
  RECUR  :recursive — a callable that DIRECTLY calls itself, CONFIRMED by a child LSP (a lexical
         self-edge is a name collision: func Write calling w.Write is io.Writer's). func:recursive.
         Sound only with a language server; the MCP server has one, the query CLI does not.
  ORDER  :first/:last — this position's matches, per anchor, document order.
  REP    {m,n} repeats an element or (group), child-joined: func{2} = func>func; within 1..3
         levels = "> *{0,2} > x". {m,} unbounded (safe: cycle-guarded + work budget).
  COMB   space = descendant, '>' = child, ',' = union.

PROJECTION & AGGREGATES — a declaration block '{ ... }' at the END of a selector
  projects each match to the NAMED FIELDS only, as TSV (or --json). The block is
  terminal: nothing follows it in the chain. An aggregate collapses to ONE row.

  FIELDS  { node; type; @; name; path; line; signature; conf; kind; site; from; to; file; length }
          A match missing a field leaves it EMPTY (not an error). Examples:
            #Save::in.call > * { name; path; line; signature }
            #'S'::in.type { site; conf; kind }
            :root > * { node; type; @ }

  PATH CAPTURE  {m,n}:path on a ref element — the match carries path (the rendered chain:
          host → each site → each far end) and length (number of edges crossed).
          Only a ref with an EXPLICIT range captures: ::out.call{1,}:path > * { name; path; length }
          A bare ::out.call (default {1,1}) does NOT capture — :path is only legal after {m,n}.

  AGGREGATES  { count }            → one row: total match count
               { max(length) }     → one row: longest path (EMPTY if no match carries a length)
               { min(length) }     → one row: shortest path  (EMPTY if no match carries a length)
          Examples:
            #Save::in.call{1,}:path > * { count }
            #Save::in.call{1,}:path > * { max(length) }`

// ----------------------------------------------------------- evaluation
//
// Selectors are evaluated FORWARD, left to right, as the grammar reads:
// at every point in the chain there is a SET of nodes (the tips of the
// paths built so far). A combinator extends every path downward through
// containment — that half is a DAG and is literally CSS. A :parents
// move re-roots the tip at the referrers pointing at it — that is where
// the graph (cycles, fan-in) enters, and it may happen at ANY point in
// the chain; the next segment simply continues from the new tips.
//
// The old evaluator matched right-to-left, one candidate node at a
// time, which cannot express a mid-chain re-root at all.

// pushdownLeadingRef derives the small candidate host set for a GLOBAL
// leading ref that is filtered to one exact far-end name, so evalElems
// can skip expanding the implied universal host to the whole workspace.
//
// The reduction is exact by a symmetry: an out-edge H→X is the SAME
// underlying site as X's in-edge with far=H, so the hosts of `::out#X`
// are precisely the far ends of X's IN edges, and the hosts of `::in#X`
// the far ends of X's OUT edges. X has a handful of declarations with a
// handful of sites, so this is cheap where the universal expansion is
// O(workspace) (measured 6 hosts vs 4,206 for #Save).
//
// It returns a SUPERSET of the true hosts and refMatches re-filters
// exactly, so the only correctness obligation is completeness — never
// dropping a host that could match. That holds only when:
//   - the expansion would be global (tips is exactly the project node),
//     never a relative/nested `&`-anchored ref;
//   - elem 0 is the synthesized universal host (pseudoOnly);
//   - the far filter is ONE exact bare-leaf name, which declsOf resolves
//     completely (it keys on the leaf, so a dotted #a.b or an address
//     #'f#S' would resolve short — those keep the full scan).
func (e *engine) pushdownLeadingRef(elems []selElem, tips map[*treeNode]bool) (map[*treeNode]bool, bool) {
	if e.noPushdown || len(elems) < 2 || len(tips) != 1 || !tips[e.project] {
		return nil, false
	}
	host := elems[0].comp
	if host == nil || !host.pseudoOnly() {
		return nil, false // elem 0 must be the implied universal host
	}
	ref := elems[1].comp
	name, ok := refFarLeaf(ref)
	if !ok {
		return nil, false
	}
	opp := "out"
	if ref.refDir == "out" {
		opp = "in"
	}
	hosts := map[*treeNode]bool{}
	for _, decl := range e.declsOf(name) {
		for _, r := range e.refNodes(decl, opp) {
			for _, f := range r.refFar {
				hosts[f] = true
			}
		}
	}
	return hosts, true
}

// refFarLeaf returns the single bare-leaf name a ref's far end is pinned
// to, and true only when that is the ref's ONLY id/name constraint. Kind
// classes (.call), pseudos and combinators are left to refMatches — they
// only ever narrow the superset further.
func refFarLeaf(comp *selCompound) (string, bool) {
	if comp == nil || !comp.isRef || len(comp.attrs) != 1 {
		return "", false
	}
	a := comp.attrs[0]
	if a.op != selExact || a.axis == attrPath {
		return "", false // ^= *= ~= can't be index-resolved; path isn't a far name
	}
	if strings.ContainsAny(a.value, ".#") {
		return "", false // dotted/address form: declsOf keys on the leaf
	}
	return a.value, true
}

// combRange is the depth range a combinator implies on the compound to
// its right when that compound carries no :depth override.
func combRange(c selComb) (min, max int) {
	if c == selChild {
		return 1, 1
	}
	return 1, -1
}

// nodeLess is the document order: pre-order over (fileOrd, symOrd),
// with the site line + direction breaking ties among a host's ref nodes.
func nodeLess(a, b *treeNode) bool {
	if a.fileOrd != b.fileOrd {
		return a.fileOrd < b.fileOrd
	}
	if a.symOrd != b.symOrd {
		return a.symOrd < b.symOrd
	}
	if a.at[0] != b.at[0] {
		return a.at[0] < b.at[0]
	}
	if a.refDir != b.refDir {
		return a.refDir < b.refDir
	}
	return a.leaf < b.leaf
}

// ordered returns set's nodes in document order.
//
// Traversal order is load-bearing ONLY because the work budget can trip
// mid-walk. Ranging a Go map is randomized per run, so when the budget
// trips the cutoff lands on a different subset every time and the same
// selector answers differently run to run. Walking a fixed order makes
// a budget-truncated result reproducible: still partial, still flagged
// by workExceeded, but the SAME partial every time.
//
// Use this in any loop that can reach e.spend. Loops that only union
// sets together are order-independent — leave those ranging the map.
func ordered(set map[*treeNode]bool) []*treeNode {
	out := make([]*treeNode, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return nodeLess(out[i], out[j]) })
	return out
}

// evaluate runs a parsed selector over the tree and returns the
// matching nodes in deterministic pre-order.
//
// A selector whose last step is a bare edge (a ref element with no
// id/attr/pseudo, min=max=1, and no `> *` after it) lands on the edge's
// far nodes by default: the answer is the nodes the edge points AT, not
// the edge rows themselves. This is the same mapping an explicit `> *`
// performs — it just makes the bare form and the `> *` form agree. An
// explicit `> *` puts a non-ref compound last, so `lastIsBareEdge` is
// false and the far-node rows are already the answer.
func (e *engine) evaluate(list selectorList) []*treeNode {
	set := e.evalList(list, e.project, false)
	if lastIsBareEdge(list) {
		set = e.landBareEdge(set)
	}
	return dedupGenerated(ordered(set))
}

// lastIsBareEdge reports whether the list's last complex ends with a bare
// ref element: `::in` / `::out` with no id/attr/pseudo, min=max=1, no
// group. This is the shape that lands on far nodes by default — the
// answer is the nodes the edge points AT, not the edge rows. An explicit
// `> *` after the edge makes the non-ref compound the last element, so
// this is false and the far-node rows are already in the result. `::rows`
// on the element is the opt-out: the edge rows themselves (site, from:,
// to:) are the answer, so landing is suppressed.
func lastIsBareEdge(list selectorList) bool {
	if len(list) == 0 {
		return false
	}
	return lastIsBareEdgeComplex(&list[len(list)-1])
}

// lastIsBareEdgeComplex is lastIsBareEdge for one complex: it ends with a
// bare ref element (`::in` / `::out` with no id/attr/pseudo, min=max=1,
// no group) — the shape that lands on far nodes by default. An
// intersection complex (`&`) lands inside evalComplex, so it is not
// bare-edge at this level.
func lastIsBareEdgeComplex(cx *selComplex) bool {
	if cx.and != nil {
		return false
	}
	return bareEdgeLastElement(cx)
}

// bareEdgeLastElement is the element-shape half of lastIsBareEdgeComplex:
// the complex's LAST element is a bare ref (`::in`/`::out`, no id/attr/
// pseudo, min=max=1, no group). It deliberately ignores cx.and, so an
// intersection side can be tested for landing on its own — the left
// operand of `&` IS bare-edge when its last element is, even though the
// whole complex is not bare-edge at the top level.
func bareEdgeLastElement(cx *selComplex) bool {
	if len(cx.elems) == 0 {
		return false
	}
	el := &cx.elems[len(cx.elems)-1]
	if el.group != nil || el.comp == nil || el.min != 1 || el.max != 1 {
		return false
	}
	c := el.comp
	return c.isRef && !c.rows && len(c.attrs) == 0 && c.ordSel == 0 &&
		len(c.pseudos) == 0 && len(c.positionClaims) == 0
}

// landBareEdge replaces a tip set of ref nodes with their far ends, using
// the same first-wins rule reachedVia applies: the earliest ref in document
// order to reach a given far node claims it, so a far row carries the edge
// that first reached it (the `via` / `conf` fields queryRow reads). This
// is the top-level landing: a selector ending in a bare edge answers with
// the nodes the edge points at, not the edge rows themselves.
func (e *engine) landBareEdge(tips map[*treeNode]bool) map[*treeNode]bool {
	if e.reachedVia == nil {
		e.reachedVia = map[*treeNode]*treeNode{}
	}
	out := map[*treeNode]bool{}
	for _, n := range ordered(tips) {
		if n.class != "ref" {
			out[n] = true
			continue
		}
		for _, f := range n.refFar {
			if _, seen := e.reachedVia[f]; !seen {
				e.reachedVia[f] = n
			}
			out[f] = true
		}
	}
	return out
}

// dedupGenerated collapses generated rows that several hosts minted for the
// SAME place in the source. Two flavours, one cause.
//
// ::grep — fragmentsOf runs per host node, and the hosts a bare `::grep('x')`
// matches NEST: a line inside a method is also inside its type and its file, so
// one source line arrives as several distinct *treeNodes that a pointer-keyed
// set union cannot collapse. Measured on a live session against termux-app,
// `::grep('terminal_margin_adjustment')` reported 28 matches carrying 9
// distinct lines — the caller pays for every copy and the count is inflated by
// the shape of the code rather than by anything it asked for. Scoping with
// `path=…` hid this for a year: it leaves exactly one host.
//
// ::in / ::out — edges are name-keyed, so a name DECLARED more than once
// (an interface, its base class, its implementation) has one host per
// declaration, and each host independently finds the same call sites.
// Measured on termux-app 2026-08-04, `method[name=isTerminalViewSelected]::in`
// reported 8 matches over 2 distinct sites, each ×4, and
// `method[name=readControlKey]::in` reported 6 over 2. The rows are
// byte-identical because the host is not rendered — the reader sees "8
// callers" where there are 2.
//
// The ref key carries kind/pos/col and the far end, so edges that merely SHARE
// a line stay separate: `foo(foo)` is a call plus a plain read, and dropping
// either would lose a real edge.
//
// First in document order wins, which is also the copy worth keeping — hosts
// sort by (fileOrd, symOrd), the file-level host sorts first, and its
// -A/-B/-C context is clipped to the FILE rather than to some inner symbol.
func dedupGenerated(rows []*treeNode) []*treeNode {
	type genKey struct {
		class, file    string
		lo, hi, col    int
		leaf, dir      string
		kind, pos, far string
		dataFlow       string
	}
	var seen map[genKey]bool
	dropped := 0
	for i, n := range rows {
		var k genKey
		switch n.class {
		case "fragment":
			k = genKey{class: "fragment", file: n.file, lo: n.at[0], hi: n.at[1]}
		case "ref":
			far := make([]string, 0, len(n.refFar))
			for _, f := range n.refFar {
				far = append(far, f.file+"#"+f.sym)
			}
			sort.Strings(far)
			k = genKey{class: "ref", file: n.file, lo: n.at[0], hi: n.at[1], col: n.refCol,
				leaf: n.leaf, dir: n.refDir, kind: n.refKind, pos: n.refPos, dataFlow: n.refDataFlow,
				far: strings.Join(far, "\x00")}
		}
		if k.class != "" {
			if seen == nil {
				seen = make(map[genKey]bool, len(rows))
			}
			if seen[k] {
				dropped++
				continue
			}
			seen[k] = true
		}
		if dropped > 0 {
			rows[i-dropped] = n
		}
	}
	return rows[:len(rows)-dropped]
}

// evaluateCapped is evaluate with an early exit once `need` matches
// exist. The second return reports whether the walk stopped early, which
// makes the count a FLOOR: the caller must not present it as a total.
//
// The cap is applied ONLY to a selector shape whose evaluation is one
// document-ordered walk. Everything else — chains, unions, edges,
// pseudo-elements, moves — composes through sets, where "the first N
// found" is not "the first N in order", so stopping early could silently
// drop a node that belongs on the page.
func (e *engine) evaluateCapped(list selectorList, need int) ([]*treeNode, bool) {
	if need <= 0 || !cappableList(list) {
		return e.evaluate(list), false
	}
	e.cap = need
	defer func() { e.cap = 0 }()
	rows := dedupGenerated(ordered(e.evalList(list, e.project, false)))
	return rows, e.capHit
}

// cappableList reports whether a selector evaluates as a single
// top-level walk, which is the only shape an early exit is sound for.
func cappableList(list selectorList) bool {
	if len(list) != 1 {
		return false // a union merges two sets; order is not per-branch
	}
	cx := list[0]
	if cx.rel != relTop || len(cx.elems) != 1 {
		return false
	}
	if cx.and != nil {
		return false // an intersection composes two sets; no single walk
	}
	el := cx.elems[0]
	if el.group != nil || el.comp == nil {
		return false
	}
	if el.min != 1 || el.max != 1 {
		return false // {m,n} repetition re-walks
	}
	c := el.comp
	if c.isRef || c.isFrag || c.root || c.hasMove() {
		return false // generated nodes and moves are not the base walk
	}
	// A pseudo-class that consults OTHER nodes (:has, :parents, …) can
	// match out of document order relative to the walk.
	return len(c.pseudos) == 0
}

// classCounts returns symbols-per-class over the whole workspace, the
// a-priori bare-class figure for the query-cost estimator (:explain's est
// column, the descendant-chain planner). The class lives in the symbol
// TREE, not the index, so the first call after any index change walks
// every file's symbols once; it is then memoized against the index
// generation and O(1) until the index next changes. An estimate — it
// never spends the query budget (walks kids directly, not through spend).
func (s *Server) classCounts() map[string]int {
	var gen uint64
	if idx := s.getIndex(); idx != nil {
		gen = idx.Generation()
	}
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	if s.statsClass != nil && s.statsGen == gen {
		return s.statsClass
	}
	counts := map[string]int{}
	if e, err := s.buildTree(); err == nil {
		var walk func(n *treeNode)
		walk = func(n *treeNode) {
			if n.sym != "" { // symbols only — dirs/files/project have no class to tally
				counts[n.class]++
			}
			for _, c := range e.kids(n) {
				walk(c)
			}
		}
		walk(e.project)
	}
	s.statsClass = counts
	s.statsGen = gen
	return counts
}

// reorderFactor: only reorder a chain when the tip's a-priori
// cardinality is at least this many times smaller than the leading
// element's — a clear win, not a coin-flip, given both paths still walk
// the tree to seed.
const reorderFactor = 4

// planReorder evaluates a top-level pure-descendant chain from its RAREST
// end. The result of `C0 C1 … Cn` is the Cn matches whose ancestors match
// C0 ⊃ … ⊃ C(n-1) in order; the forward evaluator collects C0 and
// descends, which is expensive when C0 is broad. When the tip Cn is far
// rarer (by the commit-2 est), this collects Cn and checks the ancestor
// SUBSEQUENCE instead — the same set, seeded from the selective end. The
// pushdown is this idea for a leading ref; this is the containment form.
//
// Returns (result, true) only for an eligible, clearly-winning chain;
// otherwise the caller runs the forward evaluation unchanged.
func (e *engine) planReorder(cx selComplex) (map[*treeNode]bool, bool) {
	if e.noPlan || cx.rel != relTop || len(cx.elems) < 2 {
		return nil, false
	}
	for i := range cx.elems {
		if !plainDescendantElem(&cx.elems[i], i) {
			return nil, false
		}
	}
	last := cx.elems[len(cx.elems)-1].comp
	// The tip must be exact-name-anchored so it can be seeded from the
	// INDEX — that is the whole win: load only the files that contain the
	// name, never the whole workspace the forward collect would walk.
	tip, ok := exactBareName(last)
	if !ok {
		return nil, false
	}
	idx := e.s.getIndex()
	if idx == nil {
		return nil, false
	}
	// O(1) decision — deliberately NOT estCard/classCounts, which would
	// trigger the very full-symbol walk the seed is trying to avoid. A
	// rare tip against a broad leading element is the clear win.
	firstEst, fok := e.estCardCheap(cx.elems[0].comp)
	if !fok || idx.NameFreq(tip)*reorderFactor >= firstEst {
		return nil, false
	}

	leading := make([]*selCompound, len(cx.elems)-1)
	for i := range leading {
		leading[i] = cx.elems[i].comp
	}
	out := map[*treeNode]bool{}
	for _, n := range e.declsNamed(tip) {
		if e.positionalMatch(n, last) && e.ancestorSubseq(n, leading) {
			out[n] = true
		}
	}
	return out, true
}

// declsNamed returns every declaration whose leaf is `name`, seeded from
// the INDEX: only the files the index records an occurrence of `name` in
// are loaded and walked, never the whole workspace. Complete, because a
// declaration's own name is always an indexed occurrence, so its file is
// always in the set.
func (e *engine) declsNamed(name string) []*treeNode {
	idx := e.s.getIndex()
	if idx == nil {
		return nil
	}
	files := map[string]bool{}
	for _, s := range idx.LookupExisting(name) {
		files[relPath(s.File, e.s.getRoot())] = true
	}
	var out []*treeNode
	for rel := range files {
		f := e.fileByRel[rel]
		if f == nil {
			continue
		}
		var walk func(n *treeNode)
		walk = func(n *treeNode) {
			if n.sym != "" && n.leaf == name {
				out = append(out, n)
			}
			for _, c := range e.kids(n) {
				walk(c)
			}
		}
		walk(f)
	}
	return out
}

// estCardCheap is the O(1) planner estimate — NameFreq for an exact name,
// or the index's distinct-name count as a broad proxy for a bare class.
// Never classCounts: the planner runs on every query and must not force
// the full-symbol walk that the exact tally needs.
func (e *engine) estCardCheap(c *selCompound) (int, bool) {
	if c == nil || c.isRef || c.isGenerated() {
		return 0, false
	}
	idx := e.s.getIndex()
	if idx == nil {
		return 0, false
	}
	for _, a := range c.attrs {
		if a.op == selExact && a.axis != attrPath {
			return idx.NameFreq(a.value), true // name — checked before anyType
		}
	}
	if c.anyType {
		return 0, false // bare * — no cheap estimate
	}
	if c.class != "" {
		return idx.Cardinality(), true // broad: not selective, no walk
	}
	return 0, false
}

// exactBareName returns the single exact bare-leaf name a compound pins,
// if any — a plain identifier (no '.'/'#') declsNamed can resolve fully.
func exactBareName(c *selCompound) (string, bool) {
	if c == nil {
		return "", false
	}
	for _, a := range c.attrs {
		if a.op == selExact && a.axis != attrPath && !strings.ContainsAny(a.value, ".#") {
			return a.value, true
		}
	}
	return "", false
}

// plainDescendantElem reports whether an element is a plain positional
// compound joined by descendant containment — the only shape the reorder
// is sound for. It excludes anything the ancestor-subsequence check
// cannot faithfully replay: edges/fragments/comments, groups, `{m,n}`,
// child `>` (a direct-parent constraint, not a subsequence), `*`, :root,
// `&`, and any pseudo/claim/:first — those carry evaluation order or a
// re-root the forward path expresses and this rewrite would not.
func plainDescendantElem(el *selElem, i int) bool {
	if el.group != nil || el.comp == nil || el.min != 1 || el.max != 1 {
		return false
	}
	if i > 0 && el.comb != selDescendant {
		return false
	}
	c := el.comp
	if c.isRef || c.isGenerated() || c.root || c.selfRef {
		return false
	}
	if len(c.pseudos) > 0 || len(c.positionClaims) > 0 || c.ordSel != 0 {
		return false
	}
	// Needs something to match on. `#ctx` is anyType (no explicit tag) but
	// its name attr qualifies; a bare `*` (anyType, no attr) does not.
	return c.class != "" || len(c.attrs) > 0
}

// ancestorSubseq reports whether comps appear, in order, as a subsequence
// of n's ancestor chain — comps[last] matching the closest qualifying
// ancestor, comps[0] the highest. Greedy bottom-up, the standard
// subsequence match: correct whenever a valid chain exists.
func (e *engine) ancestorSubseq(n *treeNode, comps []*selCompound) bool {
	i := len(comps) - 1
	for p := n.parent; p != nil && i >= 0; p = p.parent {
		if e.positionalMatch(p, comps[i]) {
			i--
		}
	}
	return i < 0
}

const (
	maxBudgetOps = 5_000_000 // deterministic work-unit cap
	maxBudgetMs  = 30_000    // wall-clock cap (30s) — a runaway can't stall the server
)

// parseBudget reads a budget value with an optional `ms`/`ops` suffix. A
// bare number is MILLISECONDS (wall clock — the intuitive default); `ops`
// is deterministic work units. ok=false on empty or non-numeric input.
func parseBudget(s string) (value int, unit string, ok bool) {
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), `"`))
	if s == "" || s == "null" {
		return 0, "", false
	}
	unit = "ms"
	switch {
	case strings.HasSuffix(s, "ops"):
		unit, s = "ops", strings.TrimSuffix(s, "ops")
	case strings.HasSuffix(s, "ms"):
		unit, s = "ms", strings.TrimSuffix(s, "ms")
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return 0, "", false
	}
	return n, unit, true
}

// parseBudgetArg reads node_query's budget argument: absent, null or "" means
// the default (ok=false, no error); a non-empty value parseBudget rejects is an
// error naming the valid forms. Over-cap values are valid — setBudget clamps
// them to the cap.
func parseBudgetArg(raw json.RawMessage) (value int, unit string, ok bool, err error) {
	s := strings.TrimSpace(strings.Trim(strings.TrimSpace(string(raw)), `"`))
	if s == "" || s == "null" {
		return 0, "", false, nil
	}
	value, unit, ok = parseBudget(s)
	if !ok {
		return 0, "", false, fmt.Errorf("bad budget %q: use N or Nms (milliseconds, up to %d) or Nops (up to %d); N > 0", s, maxBudgetMs, maxBudgetOps)
	}
	return value, unit, true, nil
}

// setBudget applies a parsed budget: `ops` sets the deterministic work
// budget; `ms` sets a wall-clock deadline and leaves work effectively
// unbounded (capped) so the clock is the limit. Call after buildTree.
func (e *engine) setBudget(value int, unit string) {
	if unit == "ops" {
		if value > maxBudgetOps {
			value = maxBudgetOps
		}
		e.workLeft = value
		e.deadline = time.Time{} // explicit ops → deterministic, drop the default wall clock
		return
	}
	if value > maxBudgetMs {
		value = maxBudgetMs
	}
	e.deadline = time.Now().Add(time.Duration(value) * time.Millisecond)
	e.workLeft = maxBudgetOps // ms mode: the clock trips first; this only backstops a runaway
}

// splitExplain strips a leading ":explain" query MODE. It is a mode, not
// a pseudo — kept out of the grammar so it can never nest inside a
// selector. Returns the remaining selector and whether explain was asked.
func splitExplain(sel string) (rest string, explain bool) {
	s := strings.TrimSpace(sel)
	const p = ":explain"
	if s == p {
		return "", true
	}
	if strings.HasPrefix(s, p) {
		switch s[len(p)] {
		case ' ', '\t', '\n':
			return strings.TrimSpace(s[len(p):]), true
		}
	}
	return sel, false
}

// explainRow is one element on the :explain cost tree: its a-priori EST
// (free, from the commit-2 tallies) beside its MEASURED cost (the actual
// budget spent). Measured degrades to a ">x" LOWER BOUND on the element
// the budget tripped in, and "—" for elements the walk never reached —
// full while there's budget, a floor once there isn't.
type explainRow struct {
	Element  string `json:"element"`
	Est      string `json:"est"`
	Measured string `json:"measured"`
	Blown    bool   `json:"blown,omitempty"`
}

func (e *engine) explainRows(list selectorList) []explainRow {
	var rows []explainRow
	reached := true
	var walk func(elems []selElem, indent string)
	walk = func(elems []selElem, indent string) {
		for i := range elems {
			el := &elems[i]
			r := explainRow{Element: indent + renderElem(el), Est: e.estElem(el)}
			switch {
			case !reached:
				r.Measured = "—" // never ran — the budget was gone before it
			case e.workExceeded && el == e.blownElem:
				r.Measured = ">" + commaInt(e.elemCost[el])
				r.Blown = true
				reached = false
			default:
				r.Measured = commaInt(e.elemCost[el])
			}
			rows = append(rows, r)
			if el.group != nil {
				walk(el.group.elems, indent+"  ")
			}
		}
	}
	for ci := range list {
		if len(list) > 1 {
			rows = append(rows, explainRow{Element: fmt.Sprintf("branch %d:", ci+1)})
		}
		walk(list[ci].elems, "")
	}
	return rows
}

// estElem is one element's a-priori cardinality from the commit-2 tallies
// — free, no budget spent. An exact name filter reads NameFreq (O(1)); a
// bare class reads classCounts. Edges and `*` are "?" — the index has no
// fan-out, so their breadth only shows in the MEASURED column (the
// deferred fan-out the commit-2 note names).
func (e *engine) estElem(el *selElem) string {
	if el.comp == nil {
		return "?"
	}
	if n, ok := e.estCard(el.comp); ok {
		return commaInt(n)
	}
	return "?"
}

// estCard is a compound's a-priori cardinality from the commit-2 tallies
// — an exact name filter reads NameFreq (O(1)), a bare class reads
// classCounts. ok=false when there is no cheap estimate (an edge, `*`, a
// pseudo-only compound) — the caller must not reorder on an unknown.
func (e *engine) estCard(c *selCompound) (int, bool) {
	if c == nil || c.isRef || c.isGenerated() {
		return 0, false
	}
	if idx := e.s.getIndex(); idx != nil {
		for _, a := range c.attrs {
			if a.op == selExact && a.axis != attrPath {
				return idx.NameFreq(a.value), true // name — before anyType
			}
		}
	}
	if c.anyType {
		return 0, false // bare * — no cheap estimate
	}
	if c.class != "" {
		return e.s.classCounts()[c.class], true
	}
	return 0, false
}

// costTrace renders the selector as a per-element cost breakdown, marking
// the element the budget tripped on. Empty when nothing was billed (a
// query that never touched the budget), so a caller can skip it.
func (e *engine) costTrace(list selectorList) []string {
	var lines []string
	var walk func(elems []selElem, indent string)
	walk = func(elems []selElem, indent string) {
		for i := range elems {
			el := &elems[i]
			label := indent + renderElem(el)
			mark := ""
			if el == e.blownElem {
				mark = "   ← budget ran out here"
			}
			lines = append(lines, fmt.Sprintf("  %-30s %10s%s", label, commaInt(e.elemCost[el]), mark))
			if el.group != nil {
				walk(el.group.elems, indent+"  ")
			}
		}
	}
	for ci := range list {
		if len(list) > 1 {
			lines = append(lines, fmt.Sprintf("  branch %d:", ci+1))
		}
		walk(list[ci].elems, "")
	}
	return lines
}

// renderElem spells one selector element compactly enough to point at
// it in a cost trace — not a faithful round-trip, a recognizable label.
func renderElem(el *selElem) string {
	var b strings.Builder
	switch {
	case el.group != nil:
		b.WriteString("( … )")
	case el.comp == nil:
		b.WriteString("?")
	default:
		c := el.comp
		switch {
		case c.isRef:
			b.WriteString("::" + c.refDir)
			for _, rc := range c.refClasses {
				b.WriteString("." + rc)
			}
		case c.isFrag:
			b.WriteString("::grep")
		case c.isComment:
			b.WriteString("::comment")
		case c.genPart != "":
			b.WriteString("::" + c.class) // signature | body
		case c.root:
			b.WriteString(":root")
		case c.anyType:
			// An IMPLIED universal was never written — `#Nope` is not
			// `*#Nope`. Echo the caller's own spelling back, in the cost
			// trace and in a zero-result hint alike; a rendering that adds
			// syntax teaches syntax nobody used. Only skipped when the attrs
			// will render something, so the element is never blank.
			if !c.implied || len(c.attrs) == 0 {
				b.WriteString("*")
			}
		default:
			b.WriteString(c.class)
			if c.langClass != "" {
				b.WriteString("." + c.langClass)
			}
		}
		for _, a := range c.attrs {
			b.WriteString(renderAttr(a))
		}
		if len(c.pseudos) > 0 {
			b.WriteString(":…")
		}
	}
	if el.min != 1 || el.max != 1 {
		if el.max < 0 {
			b.WriteString(fmt.Sprintf("{%d,}", el.min))
		} else {
			b.WriteString(fmt.Sprintf("{%d,%d}", el.min, el.max))
		}
	}
	return b.String()
}

// commaInt formats with thousands separators — a cost of 158649 reads as
// 158,649, which is the number the reader is comparing to the budget.
func commaInt(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return s
	}
	var out []byte
	for i, d := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, d)
	}
	return string(out)
}

// evalList evaluates every complex in the union from `anchor` and
// returns the merged tip set.
//
// relaxSubject drives :all's ∀: evaluated once as written (the matched
// set) and once with the SUBJECT's own constraints dropped (the
// domain). ∀ holds iff the two sets are equal — every node the
// structure can reach also passes the subject's tests. When the subject
// re-roots, the relaxation applies to its last move's inner selector
// (recursively), because that inner is what names the reached nodes.
func (e *engine) evalList(list selectorList, anchor *treeNode, relaxSubject bool) map[*treeNode]bool {
	out := map[*treeNode]bool{}
	for _, cx := range list {
		for n := range e.evalComplex(cx, anchor, relaxSubject) {
			out[n] = true
		}
	}
	return out
}

func (e *engine) evalComplex(cx selComplex, anchor *treeNode, relaxSubject bool) map[*treeNode]bool {
	if len(cx.elems) == 0 {
		return nil
	}
	if cx.rel == relTop {
		// relTop complexes are GLOBAL: top-level selectors, :parents
		// inners, and :root-led complexes inside relative lists (":root
		// re-anchors" is the one exception to the assumed '&' start).
		anchor = e.project
	}
	// Cardinality-order a pure-descendant chain: seed from the rarer end
	// when the est says it clearly wins. Never in the relaxed (∀-domain)
	// pass — that one is compared against the strict pass and must walk
	// the same shape. Not for an intersection: planReorder returns only
	// the left side, which would drop the `&` operand.
	if !relaxSubject && cx.and == nil {
		if out, ok := e.planReorder(cx); ok {
			return out
		}
	}
	min0, max0 := cx.rel.rng()
	start := map[*treeNode]bool{anchor: true}
	tips := e.evalElems(cx.elems, start, min0, max0, relaxSubject)

	// Position claims on the subject: judge the arrival set, collapse to
	// the anchor (they decide the enclosing :where/:any subject).
	if sub := cx.subjectComp(); sub != nil && len(sub.positionClaims) > 0 {
		if relaxSubject {
			return tips // claims are the tested property, not the domain
		}
		for _, k := range sub.positionClaims {
			ok := false
			switch k {
			case pseudoAny:
				ok = len(tips) > 0
			case pseudoEmpty:
				ok = len(tips) == 0
			case pseudoAll:
				// ∀ at a position: everything the structure reaches also
				// matches as written — the relaxed-domain compare.
				domain := e.evalElems(cx.elems, start, min0, max0, true)
				ok = setsEqual(tips, domain)
			}
			if !ok {
				return nil
			}
		}
		return map[*treeNode]bool{anchor: true}
	}
	// & intersection: evaluate the left side (this complex's elems, already
	// in `tips`), land bare edges, evaluate the right side (cx.and), land
	// its bare edges, and return the set intersection. Each side lands on
	// far nodes independently — `#'Store'::in.type & #run::out.call` means
	// "nodes the type-edges point at" ∩ "nodes the call-edges point at".
	// The result is the far-node set, not edge rows.
	if cx.and != nil {
		left := tips
		// The left side lands on its far nodes on its own: the complex
		// carries `&` so lastIsBareEdgeComplex is false for it, but its
		// last ELEMENT is the bare edge.
		if bareEdgeLastElement(&cx) {
			left = e.landBareEdge(left)
		}
		right := e.evalComplex(*cx.and, anchor, relaxSubject)
		if right == nil {
			return nil
		}
		if lastIsBareEdgeComplex(cx.and) {
			right = e.landBareEdge(right)
		}
		out := map[*treeNode]bool{}
		for n := range left {
			if right[n] {
				out[n] = true
			}
		}
		return out
	}
	return tips
}

// evalElems runs an element chain from a tip set. min0/max0 anchor the
// FIRST element's first instance (the complex's rel, or child for group
// repetitions); every other instance joins as written (its combinator),
// with repeated instances child-joined. A {0,…} element simply vanishes
// on the skip path — its combinator vanishes with it.
func (e *engine) evalElems(elems []selElem, tips map[*treeNode]bool, min0, max0 int, relaxSubject bool) map[*treeNode]bool {
	// Cardinality pushdown for a global leading ref filtered to an exact
	// far-end name — `::in.call#'Save'`. Without it, the implied
	// universal host expands to EVERY symbol and refMatches builds every
	// edge before discarding all but the few whose far end is Save. The
	// index already knows the handful of hosts that can match; start from
	// them and the sweep never happens. See pushdownLeadingRef.
	start := 0
	if hosts, ok := e.pushdownLeadingRef(elems, tips); ok {
		tips = hosts // candidate hosts replace the universal expansion
		start = 1    // elem 0 (the implied universal host) is subsumed
	}
	last := len(elems) - 1
	for i := start; i < len(elems); i++ {
		el := &elems[i]
		relaxed := relaxSubject && i == last
		imin, imax := min0, max0
		if i > 0 {
			imin, imax = combRange(el.comb)
		}
		e.costStack = append(e.costStack, costFrame{el: el})
		next := e.evalRepeat(tips, el, imin, imax, relaxed)
		top := e.costStack[len(e.costStack)-1]
		e.costStack = e.costStack[:len(e.costStack)-1]
		e.elemCost[el] += top.spent
		if el.min == 0 {
			for t := range tips {
				next[t] = true // the skip path: the element vanishes
			}
		}
		tips = next
		if len(tips) == 0 {
			return tips
		}
	}
	return tips
}

// evalRepeat evaluates one element's {m,n} repetition. Instance 1 joins
// via [min1,max1]; instances 2..n join CHILD (each a direct child of
// the previous — the regex-over-child-steps reading), except an ::in/::out
// element, which repeats by edge HOPS: cross the ref to its far end and
// take the far end's next matching ref, so the element always ends AT a
// ref. Unbounded {m,} is a fixpoint — the visited set bounds cycles.
func (e *engine) evalRepeat(tips map[*treeNode]bool, el *selElem, min1, max1 int, relaxed bool) map[*treeNode]bool {
	out := map[*treeNode]bool{}
	if el.max == 0 {
		return out // {0}: only the skip path exists (the element vanishes)
	}
	// A repeated edge element is a transitive walk; record per-hop
	// precision so precisionNote can say where the unsettled edges begin
	// (the cap is spent shallowest-first). A single hop leans on the
	// aggregate line instead.
	trackHops := el.comp != nil && el.comp.isRef && (el.max < 0 || el.max > 1)
	frontier := e.evalInstance(tips, el, min1, max1, relaxed)
	if trackHops {
		e.noteHop(1, frontier)
	}
	// A :path element threads the CHAIN each hop's edges crossed, in
	// parallel with the set walk: the set walk dedupes (a node reached at
	// more than one hop is one entry), the chains do not — they are
	// simple, so a node appears in a chain at most once, which is what
	// makes an unbounded walk terminate on a cycle. First-wins per end
	// ref node, so a row's chain is its fewest-hops simple route, the
	// same rule `hop` follows.
	// The chain frontier holds ALL the chains ending at this hop's
	// frontier — hop 1's one-edge chains, then each hop every chain
	// extended through the frontier, seen or not. A chain extending
	// THROUGH an already-recorded node is the only way a longer route
	// past it gets recorded (B→C is recorded at hop 1; its extension
	// B→C→D is what D's route needs), so the frontier keeps everything
	// and only the RECORDS are first-wins: `seen` mirrors firstHop's
	// visited set, a node's chain is recorded the first (fewest-hops)
	// hop it is reached.
	var chainFrontier, chainSeen map[*treeNode]*walkPath
	if el.pathCapture {
		chainFrontier = map[*treeNode]*walkPath{}
		chainSeen = map[*treeNode]*walkPath{}
		for _, r := range ordered(frontier) {
			chainFrontier[r] = &walkPath{Host: r.parent, Refs: []*treeNode{r}}
			chainSeen[r] = chainFrontier[r]
		}
		e.notePathChain(1, chainFrontier)
	}
	if el.min <= 1 {
		for n := range frontier {
			out[n] = true
		}
	}
	// Pruning stays UNBOUNDED-ONLY on purpose. Deduping a bounded walk would
	// redefine {m,n}: `::out.call{2,2}` means two edges CROSSED (the walk
	// reading the tool documents), and a visited set turns it into "at
	// DISTANCE two", dropping any node also reachable in one hop. Same
	// syntax, quietly different answer — exactly the class of trap this pass
	// is meant to remove, so the re-expansion cost stays.
	var visited map[*treeNode]bool
	if el.max < 0 {
		visited = map[*treeNode]bool{}
		for n := range frontier {
			visited[n] = true
		}
	}
	if trackHops {
		e.noteFirstHop(1, frontier)
	}
	for count := 2; (el.max < 0 || count <= el.max) && len(frontier) > 0; count++ {
		var next map[*treeNode]bool
		if el.comp != nil && el.comp.isRef {
			next = e.refHop(frontier, el.comp, relaxed)
		} else {
			next = e.evalInstance(frontier, el, 1, 1, relaxed)
		}
		if visited != nil {
			pruned := map[*treeNode]bool{}
			for n := range next {
				if !visited[n] {
					visited[n] = true
					pruned[n] = true
				}
			}
			next = pruned
		}
		if trackHops {
			e.noteHop(count, next)
			e.noteFirstHop(count, next)
		}
		if chainFrontier != nil {
			chainFrontier = e.extendPathChains(chainFrontier, el.comp, relaxed, el.max)
			fresh := map[*treeNode]*walkPath{}
			for n, p := range chainFrontier {
				if _, seen := chainSeen[n]; !seen {
					chainSeen[n] = p
					fresh[n] = p
				}
			}
			e.notePathChain(count, fresh)
		}
		if count >= el.min {
			for n := range next {
				out[n] = true
			}
		}
		frontier = next
	}
	return out
}

// walkPath is the chain a {m,n}:path walk crossed to reach one end ref
// node: the ordered ref nodes (the EDGES, one per hop), so a row carrying
// it can render the full route — host, each site, each far end — and its
// length is len(Refs). Chains are SIMPLE: a path never repeats a node,
// which is also what makes an unbounded {1,} walk terminate on a cycle
// (extending a cycle's last hop to a node already in the chain is
// refused, so the frontier empties).
type walkPath struct {
	Refs []*treeNode
	Host *treeNode // the node the first edge was crossed FROM
}

// notePathChain records the first (fewest-hops) simple chain to each end
// ref node, the same first-wins rule noteFirstHop applies.
func (e *engine) notePathChain(hops int, chains map[*treeNode]*walkPath) {
	if e.pathChain == nil {
		e.pathChain = map[*treeNode]*walkPath{}
	}
	for r, p := range chains {
		if _, seen := e.pathChain[r]; !seen {
			e.pathChain[r] = p
		}
	}
}

// extendPathChains walks ONE hop of the chains of a pathCapture ref
// element: each chain's end ref crosses to its far end(s), and each far
// end's matching refs start the chain's extensions. An extension is
// refused when its far end is already IN the chain (simple), so a cycle
// A→B→A yields the chains [A→B] and [B→A] and then stops — the walk is
// cycle-safe with no visited set, because a simple path over a finite
// node set is finite. Bounded walks are bounded the same way the set
// walk is: the caller stops extending past el.max.
//
// Cost matches refHop: ONE refMatches call over all far ends (its cache
// does the same work the set walk's hop does), then the new refs are
// mapped back to the chain they extended by their SITE (file, line,
// col) — buildOutRefs mints one ref per site, so a site identifies the
// host's edge, and a collision on one site (foo(foo)) takes the
// shortest chain, which is also the one firstHop's first-wins would
// have reported.
func (e *engine) extendPathChains(chains map[*treeNode]*walkPath, comp *selCompound, relaxed bool, maxEdges int) map[*treeNode]*walkPath {
	fars := map[*treeNode]bool{}
	for _, p := range chains {
		if maxEdges > 0 && len(p.Refs) >= maxEdges {
			continue // at the bound — this chain extends no further
		}
		for _, f := range p.Refs[len(p.Refs)-1].refFar {
			fars[f] = true
		}
	}
	next := e.refMatches(fars, comp, relaxed)
	out := map[*treeNode]*walkPath{}
	for nr := range next {
		var best *walkPath
		for r, p := range chains {
			// nr is an edge AT r's far end: the far end is the edge's
			// host, so nr.parent is the anchor. A site match would be
			// wrong — nr's SITE sits at the far end, one hop ahead of
			// r's site.
			if len(r.refFar) != 1 || r.refFar[0] != nr.parent {
				continue
			}
			inChain := false
			for _, rr := range p.Refs {
				if rr.parent == nr.parent {
					inChain = true // extending would repeat a node
					break
				}
			}
			if inChain {
				continue
			}
			if best == nil || len(p.Refs) < len(best.Refs) {
				best = p
			}
		}
		if best == nil {
			continue
		}
		ext := &walkPath{Host: best.Host, Refs: make([]*treeNode, 0, len(best.Refs)+1)}
		ext.Refs = append(ext.Refs, best.Refs...)
		ext.Refs = append(ext.Refs, nr)
		if prev, ok := out[nr]; !ok || len(prev.Refs) > len(ext.Refs) {
			out[nr] = ext
		}
	}
	return out
}

// noteFirstHop records the hop each node was first reached at. Because the
// walk is a level-synchronous BFS with a visited set, the first record for a
// node is its shortest distance, so this never needs updating downward.
func (e *engine) noteFirstHop(hop int, nodes map[*treeNode]bool) {
	if e.firstHop == nil {
		e.firstHop = map[*treeNode]int{}
	}
	for n := range nodes {
		if _, seen := e.firstHop[n]; !seen {
			e.firstHop[n] = hop
		}
	}
}

// noteHop records one hop of a transitive edge walk: how deep it reached
// and, if any of this hop's edges are unsettled guesses, the shallowest
// hop at which that first happens (unsettled edges cluster at the deep
// hops, where the LSP cap is already spent). refs are the ref NODES the
// hop produced; a node reached at more than one hop is counted once.
func (e *engine) noteHop(hop int, refs map[*treeNode]bool) {
	if len(refs) == 0 {
		return // an empty hop crossed nothing; the walk terminated
	}
	e.maxHopReached = max(e.maxHopReached, hop)
	if e.hopCounted == nil {
		e.hopCounted = map[*treeNode]bool{}
	}
	for r := range refs {
		if r.refConf != refUnsettled || e.hopCounted[r] {
			continue
		}
		e.hopCounted[r] = true
		e.transUnsettled++
		if e.unsettledFromHop == 0 || hop < e.unsettledFromHop {
			e.unsettledFromHop = hop
		}
	}
}

// evalInstance evaluates ONE instance of an element from each tip.
func (e *engine) evalInstance(tips map[*treeNode]bool, el *selElem, min, max int, relaxed bool) map[*treeNode]bool {
	if el.group != nil {
		out := map[*treeNode]bool{}
		for _, t := range ordered(tips) {
			for n := range e.evalElems(el.group.elems, map[*treeNode]bool{t: true}, min, max, relaxed) {
				out[n] = true
			}
		}
		return out
	}
	comp := el.comp
	if comp.isRef {
		return e.refMatches(tips, comp, relaxed)
	}
	if comp.isFrag {
		return e.fragMatches(tips, comp, relaxed)
	}
	if comp.isComment {
		return e.commentMatches(tips, comp, relaxed)
	}
	if comp.isConflict {
		return e.conflictMatches(tips, comp, relaxed)
	}
	if comp.genPart != "" {
		return e.genPartMatches(tips, comp, relaxed)
	}
	out := map[*treeNode]bool{}
	for _, t := range ordered(tips) {
		// A subject with a :parents move keeps its positional part even
		// under relaxation — the relaxation moves into the move's inner.
		cand := e.collectMatches(t, min, max, comp, relaxed && !comp.hasMove())
		for n := range e.selectOrdered(cand, comp, relaxed) {
			out[n] = true
		}
	}
	return out
}

// selectOrdered applies the compound's pipeline pseudos and the
// :first/:last selection to one anchor's candidate set. Selection is
// per-anchor in document order — jQuery-level, scoped to the position.
func (e *engine) selectOrdered(cand map[*treeNode]bool, comp *selCompound, relaxed bool) map[*treeNode]bool {
	if comp.ordSel == 0 || relaxed {
		return e.applyPseudos(cand, comp, relaxed)
	}
	nodes := ordered(cand)
	if comp.ordSel == 2 {
		for i, j := 0, len(nodes)-1; i < j; i, j = i+1, j-1 {
			nodes[i], nodes[j] = nodes[j], nodes[i]
		}
	}
	for _, n := range nodes {
		if got := e.applyPseudos(map[*treeNode]bool{n: true}, comp, relaxed); len(got) > 0 {
			return got
		}
	}
	return nil
}

// refMatches returns the matching ref children of each host tip. Under
// ∀-relaxation the DIRECTION classes still apply — which edge set you
// asked about is structure; the kind and ids are the tested property.
func (e *engine) refMatches(hosts map[*treeNode]bool, comp *selCompound, relaxed bool) map[*treeNode]bool {
	out := map[*treeNode]bool{}
	tips := ordered(hosts)
	started, sampled := time.Now(), 0
	for _, h := range tips {
		// BREADTH GUARD. An edge element expands EVERY tip, so a broad one
		// (`::in.call` over a whole workspace: 8,991 tips here) grinds to the
		// deadline and returns a truncated floor. The information that it
		// could not finish is available long before the clock says so —
		// measure the rate over a sample, project it across the remaining
		// tips, and stop as soon as the projection cannot fit.
		//
		// Estimating INSTEAD of measuring is what this avoids: estCard has no
		// figure for an edge (it returns ok=false), and per-node cost varies
		// by orders of magnitude with name frequency. A sample of the actual
		// work is the only honest predictor.
		//
		// Conservative by construction: it trips only when the projection
		// EXCEEDS the budget, so a query that would have finished still does.
		// The stop reuses the existing truncation path, so the result is the
		// same honest floor — just seconds earlier, with a note that names
		// breadth as the cause.
		if sampled == breadthSample && !e.deadline.IsZero() {
			per := time.Since(started) / time.Duration(sampled)
			if projected := per * time.Duration(len(tips)); time.Now().Add(projected).After(e.deadline) {
				e.workExceeded, e.timedOut = true, true
				e.breadthBlown = len(tips)
				return out
			}
		}
		sampled++

		cand := map[*treeNode]bool{}
		// The compound names its direction (::in / ::out), so build only
		// that half — the other is pure waste for this query.
		for _, r := range e.refNodes(h, comp.refDir) {
			if !e.spend(1) {
				break
			}
			if relaxed {
				if refDirMatch(r, comp) {
					cand[r] = true
				}
			} else if e.positionalMatch(r, comp) {
				cand[r] = true
			}
		}
		// `.implements` is LSP-native and expensive, so it is built ONLY
		// when explicitly named (never for a bare ::in/::out), alongside
		// the site edges.
		if compHasClass(comp, "implements") {
			for _, r := range e.implementsRefs(h, comp.refDir) {
				if !e.spend(1) {
					break
				}
				if relaxed {
					if refDirMatch(r, comp) {
						cand[r] = true
					}
				} else if e.positionalMatch(r, comp) {
					cand[r] = true
				}
			}
		}
		// `.import` is the same shape for a language whose imports are
		// DECLARATIONS: the edge exists as a symbol elsewhere, not as a
		// reference site, so it is built only when named. See importRefs.
		if compHasClass(comp, "import") {
			for _, r := range e.importRefs(h, comp.refDir) {
				if !e.spend(1) {
					break
				}
				if relaxed {
					if refDirMatch(r, comp) {
						cand[r] = true
					}
				} else if e.positionalMatch(r, comp) {
					cand[r] = true
				}
			}
		}
		for n := range e.selectOrdered(cand, comp, relaxed) {
			out[n] = true
		}
	}
	return out
}

func refDirMatch(r *treeNode, comp *selCompound) bool {
	return r.refDir == comp.refDir
}

// selfMatches is :not/:is's test — does the node ITSELF match the
// selector, exactly CSS's reading (a leading tag/#id here is the node,
// never a descendant). Single-compound inners test in place; a full
// chain falls back to global-set membership, memoized per inner AST.
func (e *engine) selfMatches(n *treeNode, list selectorList) bool {
	for ci := range list {
		cx := &list[ci]
		if len(cx.elems) == 1 && cx.elems[0].comp != nil && cx.elems[0].group == nil {
			comp := cx.elems[0].comp
			if comp.root && n != e.project {
				continue
			}
			if e.positionalMatch(n, comp) &&
				len(e.applyPseudos(map[*treeNode]bool{n: true}, comp, false)) > 0 {
				return true
			}
			continue
		}
		if e.globalComplexSet(cx)[n] {
			return true
		}
	}
	return false
}

// globalComplexSet memoizes a complex's full workspace match set —
// :not/:is may test it once per candidate node.
func (e *engine) globalComplexSet(cx *selComplex) map[*treeNode]bool {
	key := fmt.Sprintf("%p", cx.elems)
	if e.selfSetCache == nil {
		e.selfSetCache = map[string]map[*treeNode]bool{}
	}
	if v, ok := e.selfSetCache[key]; ok {
		return v
	}
	v := e.evalComplex(*cx, e.project, false)
	e.selfSetCache[key] = v
	return v
}

// fragMatches mints (memoized) the matched-line fragments of each host.
// Under ∀-relaxation the pattern is the tested property, so the domain
// is EVERY line — :all(::grep(p)) = every line of the host matches p.
func (e *engine) fragMatches(hosts map[*treeNode]bool, comp *selCompound, relaxed bool) map[*treeNode]bool {
	out := map[*treeNode]bool{}
	for _, h := range ordered(hosts) {
		cand := map[*treeNode]bool{}
		for _, f := range e.fragmentsOf(h, comp, relaxed) {
			cand[f] = true
		}
		for n := range e.selectOrdered(cand, comp, relaxed) {
			out[n] = true
		}
	}
	return out
}

func (e *engine) fragmentsOf(h *treeNode, comp *selCompound, relaxed bool) []*treeNode {
	key := comp.fragRaw
	if relaxed {
		key = "\x00every-line"
	}
	if comp.fragSpec.countOnly {
		key = "\x00c" + key // counts-only mints nothing: don't share the row cache
	}
	if e.fragCache == nil {
		e.fragCache = map[*treeNode]map[string][]*treeNode{}
	}
	byPat := e.fragCache[h]
	if byPat == nil {
		byPat = map[string][]*treeNode{}
		e.fragCache[h] = byPat
	}
	if v, ok := byPat[key]; ok {
		return v
	}
	frags := []*treeNode{}
	defer func() { byPat[key] = frags }()
	lines, startLine, ok := e.nodeSource(h)
	if !ok {
		return frags // project/dir (and other sourceless) hosts have no lines
	}
	g := comp.fragSpec
	if g.countOnly {
		// -c: the per-file count is the answer, so mint NO line rows —
		// just count what would have matched and hand it to the rollup.
		// Each (file, line) is counted ONCE: the bare ::grep('x') hosts nest
		// (file ⊃ type ⊃ method all contain the same lines), and dedup
		// cannot collapse what was never minted.
		if e.countedFrag == nil {
			e.countedFrag = map[string]map[string]bool{}
		}
		seen := e.countedFrag[comp.fragRaw]
		if seen == nil {
			seen = map[string]bool{}
			e.countedFrag[comp.fragRaw] = seen
		}
		for i := range lines {
			if !e.spend(1) {
				break
			}
			if relaxed || !g.matchLine(lines[i]) {
				continue
			}
			site := fmt.Sprintf("%s@%d", h.file, startLine+i)
			if seen[site] {
				continue
			}
			seen[site] = true
			if e.countRollup == nil {
				e.countRollup = map[string]int{}
			}
			e.countRollup[h.file]++
		}
		return frags
	}
	for i, l := range lines {
		if !e.spend(1) {
			break
		}
		if !relaxed && !g.matchLine(l) {
			continue
		}
		// Elide a long matched line around the match so one generated
		// line can't blow the token budget (the same guard the `search`
		// tool applies). -v has no span to centre on; keep the head.
		ms, me := 0, 0
		if !g.invert {
			if loc := g.re.FindStringIndex(l); loc != nil {
				ms, me = loc[0], loc[1]
			}
		}
		capped := symbols.CapHitLine(l, ms, me)
		hit := &grepHit{Line: startLine + i, Text: capped}
		// Context is OFF unless -A/-B/-C asks for it: the matched line is
		// grep's signal and is paginated, so it is cheap; context multiplies
		// every hit and is the token sink, so it is opt-in. When requested,
		// the whole hit is still byte-bounded below (a ceiling, not a size).
		before, after := g.before, g.after
		// Context is clipped to the host's own span — a fragment never
		// leaks its neighbours' lines.
		if before > 0 {
			lo := i - before
			if lo < 0 {
				lo = 0
			}
			if lo < i {
				hit.Before = capGrepContext(lines[lo:i])
			}
		}
		if after > 0 {
			hi := i + 1 + after
			if hi > len(lines) {
				hi = len(lines)
			}
			if i+1 < hi {
				hit.After = capGrepContext(lines[i+1 : hi])
			}
		}
		// Bound the WHOLE hit to maxHitTotalBytes: context fills whatever
		// the matched line leaves. Grep-style min(bytes, lines).
		hit.Before, hit.After = symbols.BudgetHitContext(len(capped), hit.Before, hit.After)
		frags = append(frags, &treeNode{
			class: "fragment", leaf: strings.TrimSpace(capped), full: strings.TrimSpace(capped),
			file: h.file, abs: h.abs, at: [2]int{hit.Line, hit.Line},
			parent: h, depth: h.depth + 1, frag: hit,
			fileOrd: h.fileOrd, symOrd: h.symOrd,
		})
	}
	return frags
}

// capGrepContext copies context lines and trims each to the per-line
// budget (no match to centre on — keep the head), so a fragment's
// neighbours can't reintroduce the long-line hazard the matched line
// dodges.
func capGrepContext(src []string) []string {
	out := make([]string, len(src))
	for i, l := range src {
		out[i] = symbols.CapHitLine(l, 0, 0)
	}
	return out
}

// commentMatches returns each host's ::comment node — the joined doc
// block above it — filtered by the compound's pseudos. Mirrors
// fragMatches; the generated node is never a tree child, so `*` and the
// containment walk never see it.
func (e *engine) commentMatches(hosts map[*treeNode]bool, comp *selCompound, relaxed bool) map[*treeNode]bool {
	out := map[*treeNode]bool{}
	for _, h := range ordered(hosts) {
		c := e.commentOf(h)
		if c == nil {
			continue
		}
		for n := range e.selectOrdered(map[*treeNode]bool{c: true}, comp, relaxed) {
			out[n] = true
		}
	}
	return out
}

// commentOf materializes (once) the doc-comment node for a host from its
// stored span, or nil when the host has no attached doc. The node reads
// its own source via nodeSource (its span), so :contains greps the block
// and node_read returns it.
func (e *engine) commentOf(h *treeNode) *treeNode {
	if h.commentAt[0] == 0 {
		return nil // no doc block (or a sourceless host)
	}
	if e.commentCache == nil {
		e.commentCache = map[*treeNode]*treeNode{}
	}
	if c, ok := e.commentCache[h]; ok {
		return c
	}
	c := &treeNode{
		class: "comment",
		file:  h.file, abs: h.abs, at: h.commentAt,
		parent: h, depth: h.depth + 1,
		fileOrd: h.fileOrd, symOrd: h.symOrd,
	}
	e.commentCache[h] = c
	return c
}

// genPartMatches returns each host's ::signature or ::body node, filtered
// by the compound's pseudos. Mirrors commentMatches — the generated node
// is invisible to `*` and the containment walk.
func (e *engine) genPartMatches(hosts map[*treeNode]bool, comp *selCompound, relaxed bool) map[*treeNode]bool {
	out := map[*treeNode]bool{}
	for _, h := range ordered(hosts) {
		g := e.genPartOf(h, comp.genPart)
		if g == nil {
			continue
		}
		for n := range e.selectOrdered(map[*treeNode]bool{g: true}, comp, relaxed) {
			out[n] = true
		}
	}
	return out
}

// genPartOf materializes (once per host+part) a callable's ::signature
// ("sig") or ::body node from its stored body-start line, or nil when the
// host has no body (not a callable, or a bodyless decl). The node carries
// its source INLINE (genText) so a broad `func::signature` returns every
// signature in one query — the token-lean overview — and reads its own span
// so :contains greps it and node_read returns it.
func (e *engine) genPartOf(h *treeNode, part string) *treeNode {
	if h.bodyAt == 0 {
		return nil
	}
	lines, startLine, ok := e.nodeSource(h)
	if !ok {
		return nil
	}
	bodyIdx := h.bodyAt - startLine // 0-based index of the body-start line
	if bodyIdx < 0 || bodyIdx >= len(lines) {
		return nil
	}
	if e.genPartCache == nil {
		e.genPartCache = map[*treeNode]map[string]*treeNode{}
	}
	if e.genPartCache[h] == nil {
		e.genPartCache[h] = map[string]*treeNode{}
	}
	if g, ok := e.genPartCache[h][part]; ok {
		return g
	}
	// The signature starts at the DECLARATION head, not the doc block: the
	// symbol's span is doc-inclusive, but the doc has its own ::comment, so
	// skip past it (commentAt) to keep ::signature a lean overview.
	sigStart := h.at[0]
	if h.commentAt[0] > 0 && h.commentAt[1] >= h.at[0] {
		sigStart = h.commentAt[1] + 1
	}
	sigIdx := sigStart - startLine
	if sigIdx < 0 || sigIdx > bodyIdx {
		sigIdx = 0
	}
	class, span, text := "signature", [2]int{startLine + sigIdx, h.bodyAt}, lines[sigIdx:bodyIdx+1]
	if part == "body" {
		// The body is the STATEMENTS between the braces — the `{` line and
		// the `}` line are the signature's / the decl's, not the body's — so
		// a ::body REWRITE replaces just the implementation. Degenerate
		// bodies (single-line, empty) have no such span and yield no node.
		lastIdx := h.at[1] - startLine // index of the closing `}` line
		if bodyIdx+1 >= lastIdx || lastIdx > len(lines) {
			return nil
		}
		class, span, text = "body", [2]int{h.bodyAt + 1, h.at[1] - 1}, lines[bodyIdx+1:lastIdx]
	}
	g := &treeNode{
		class: class,
		file:  h.file, abs: h.abs, at: span,
		parent: h, depth: h.depth + 1,
		fileOrd: h.fileOrd, symOrd: h.symOrd,
		genText: strings.Join(text, "\n"),
	}
	e.genPartCache[h][part] = g
	return g
}

// refHop crosses each ref to its far end(s) and takes the far ends'
// next matching refs — one edge hop of a repeated ::in/::out element.
func (e *engine) refHop(refs map[*treeNode]bool, comp *selCompound, relaxed bool) map[*treeNode]bool {
	fars := map[*treeNode]bool{}
	for r := range refs {
		for _, f := range r.refFar {
			fars[f] = true
		}
	}
	return e.refMatches(fars, comp, relaxed)
}

// collectMatches walks anchor's subtree within [min,max] levels (0 =
// the anchor itself; max < 0 = unbounded) and returns the nodes whose
// POSITIONAL part (tag, :root, ids/attrs) matches comp. relaxed skips
// the positional tests — that's :all's domain pass.
//
// Two prunings keep the DAG half cheap: a depth bound stops the walk,
// and a compound that can only name project/dir/file nodes never loads
// a file's symbols at all (everything below a file is a symbol).
func (e *engine) collectMatches(anchor *treeNode, min, max int, comp *selCompound, relaxed bool) map[*treeNode]bool {
	out := map[*treeNode]bool{}
	if comp.root {
		// :root can only ever be the single project node, at depth 0.
		if anchor == e.project && min <= 0 {
			out[e.project] = true
		}
		return out
	}
	needSyms := relaxed || compNeedsSymbols(comp)
	var walk func(n *treeNode, d int)
	walk = func(n *treeNode, d int) {
		if !e.spend(1) {
			return
		}
		// Short-circuit: the walk is pre-order, so the first `cap`
		// matches ARE the first `cap` in document order.
		if e.cap > 0 && len(out) >= e.cap {
			e.capHit = true
			return
		}
		if d >= min && (relaxed || e.positionalMatch(n, comp)) {
			out[n] = true
		}
		if max >= 0 && d >= max {
			return
		}
		if n.class == "file" && !needSyms {
			return
		}
		for _, c := range e.kids(n) {
			walk(c, d+1)
		}
	}
	walk(anchor, 0)
	return out
}

// compNeedsSymbols reports whether the compound could match a node that
// lives INSIDE a file. Only then is parsing a file's symbols worth it.
func compNeedsSymbols(comp *selCompound) bool {
	if comp.anyType {
		return true
	}
	switch comp.class {
	case "project", "dir", "file":
		return false
	}
	return true
}

func (e *engine) positionalMatch(n *treeNode, comp *selCompound) bool {
	if comp.isRef {
		if n.class != "ref" || n.refDir != comp.refDir {
			return false
		}
		// Each class filters ITS axis: call/type/import test the kind,
		// return/param/field/var test the position, read/write/ptr test
		// the data flow. So .return.type ANDs across axes, while a bare
		// .type matches any position. A data-flow class is consulted
		// only when written, so selectors without one are unchanged.
		for _, c := range comp.refClasses {
			if refClassIsPosition(c) {
				if n.refPos != c {
					return false
				}
			} else if refClassIsDataFlow(c) {
				if n.refDataFlow != c {
					return false
				}
			} else if n.refKind != c {
				return false
			}
		}
	} else {
		// Generated nodes are pseudo-elements: `*` (and every real
		// tag) never matches one — only naming ::in/::out/::grep does.
		if n.class == "ref" || n.class == "fragment" {
			return false
		}
		if !comp.anyType && n.class != comp.class {
			return false
		}
		if comp.langClass != "" &&
			e.s.languageForFile(n.abs) != languageClassAliases[comp.langClass] {
			return false
		}
	}
	if comp.attrExpr != nil {
		return matchAttrExpr(n, comp.attrExpr)
	}
	for _, a := range comp.attrs {
		if !matchSelAttr(n, a) {
			return false
		}
	}
	return true
}

// applyPseudos runs each node through the compound's pseudo PIPELINE
// (see selPseudo). Per-subject, because a bare claim collapses back to
// the SUBJECT that opened the excursion — `func:parents:empty` keeps
// the func, not the (empty) referrer set.
func (e *engine) applyPseudos(set map[*treeNode]bool, comp *selCompound, relaxed bool) map[*treeNode]bool {
	if len(comp.pseudos) == 0 {
		return set
	}
	out := map[*treeNode]bool{}
	for _, n := range ordered(set) {
		for r := range e.runPipeline(n, comp.pseudos, relaxed) {
			out[r] = true
		}
	}
	return out
}

// runPipeline evaluates one compound's pseudo chain IN WRITTEN ORDER
// over one positionally-matched subject:
//
//   - :parents opens an excursion: the tips become everything UPSTREAM
//     (containment ancestors ∪ sources of incoming references,
//     transitively), narrowed to the ROOTS of its inner selector;
//   - a parenthesized pseudo filters the CURRENT tips (before the move
//     that's the subject, after it the upstream set);
//   - a BARE claim (:any/:all/:empty) closes the excursion — it decides
//     by the tip set and collapses back to the subject. Bare :all
//     compares against the DOMAIN: the same excursion with the inner
//     relaxed (∀ = nothing upstream fails the inner's tests).
//
// relaxed is the ∀-domain pass of an ENCLOSING parenthesized :all: the
// subject's filters and claims are the property under test, so they are
// dropped, and the last move's inner is relaxed (see evalList).
func (e *engine) runPipeline(subject *treeNode, pseudos []selPseudo, relaxed bool) map[*treeNode]bool {
	lastMove, needDomain := -1, false
	for i := range pseudos {
		if pseudos[i].kind.isMove() {
			lastMove = i
		}
		if pseudos[i].kind == pseudoAll && pseudos[i].inner == nil {
			needDomain = true
		}
	}
	tips := map[*treeNode]bool{subject: true}
	var domain map[*treeNode]bool
	for i := range pseudos {
		ps := &pseudos[i]
		switch {
		case ps.kind.isMove():
			if needDomain {
				if domain == nil {
					domain = map[*treeNode]bool{subject: true}
				}
				domain = e.parentsMove(domain, ps, true)
			}
			tips = e.parentsMove(tips, ps, relaxed && i == lastMove)
		case ps.kind.isClaim() && ps.inner == nil:
			if relaxed {
				continue
			}
			ok := false
			switch ps.kind {
			case pseudoAny:
				ok = len(tips) > 0
			case pseudoEmpty:
				ok = len(tips) == 0
			case pseudoAll:
				ok = setsEqual(tips, domain)
			}
			if !ok {
				return nil
			}
			tips = map[*treeNode]bool{subject: true}
			domain = nil
		default: // :contains and the parenthesized set pseudos — per-tip filters
			if relaxed {
				continue
			}
			next := map[*treeNode]bool{}
			for _, t := range ordered(tips) {
				if e.pseudoHolds(t, ps) {
					next[t] = true
				}
			}
			tips = next
		}
	}
	return tips
}

func setsEqual(a, b map[*treeNode]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for n := range a {
		if !b[n] {
			return false
		}
	}
	return true
}

// isRecursive reports whether a callable directly calls itself, confirmed
// by a child LSP. It is edge-semantic and therefore ONLY sound with the
// LSP: a lexical self-edge is a name collision (`func Write` calling
// `w.Write` is io.Writer's method, not itself). A self-edge already
// resolved to n by the precision pass (conf lsp) is trusted; a name-unique
// self-edge (conf lexical — never LSP-checked at build) is re-resolved
// here. When no LSP can confirm, the func is NOT flagged and the query
// records that :recursive was under-resolved (see confirmSelfEdge).
func (e *engine) isRecursive(n *treeNode) bool {
	switch n.class {
	case "func", "method", "ctor":
	default:
		return false // only callables call
	}
	// Only a call to the func's OWN name can be a self-edge, so scan just
	// those sites (a handful, usually zero) and resolve THEM — instead of
	// building and LSP-resolving every outgoing call. The old path made a
	// broad `func:recursive` exhaust the round-trip cap on calls it did not
	// care about (dogfooding: 700 round-trips, cap tripped, under-resolved).
	for _, site := range e.fileSites(n.file) {
		if site.kind != "call" || site.name != n.leaf {
			continue
		}
		if site.encl != n.sym || site.line < n.at[0] || site.line > n.at[1] {
			continue // the call must sit inside n's own body
		}
		if e.confirmSelfCall(n, site.line, site.col) {
			return true
		}
	}
	return false
}

// bareEdge returns the ref compound when `list` is exactly one bare edge
// element (::in / ::out with an optional KIND, no id/attr/pseudo filter, no
// far-end hop) — the shape an existence/emptiness test can SHORT-CIRCUIT.
// Anything richer (a far end, an id, a repeat) needs the full set.
func bareEdge(list selectorList) *selCompound {
	if len(list) != 1 {
		return nil
	}
	elems := list[0].elems
	// A relative inner (`:empty(::in)`) leads with the implied self-anchor
	// (`&`); the edge is the element after it. Strip a leading bare self.
	if len(elems) == 2 && elems[0].comp != nil && elems[0].group == nil &&
		(elems[0].comp.selfRef || elems[0].comp.implied) {
		elems = elems[1:]
	}
	if len(elems) != 1 {
		return nil
	}
	el := &elems[0]
	if el.group != nil || el.comp == nil || el.min != 1 || el.max != 1 {
		return nil
	}
	c := el.comp
	// A trailing BARE CLAIM (`::in:empty` / `::in.call:any`) is a
	// positionClaim, not a pseudo — it changes the meaning, so this shape is
	// NOT a plain edge existence test; leave it to the full claim path.
	if !c.isRef || len(c.attrs) > 0 || c.ordSel != 0 || len(c.pseudos) > 0 || len(c.positionClaims) > 0 {
		return nil
	}
	return c
}

// siteMatchesRefClasses tests a site's kind/position/data-flow against
// a ref compound's classes (mirrors positionalMatch's ref half). Empty
// classes match any kind.
func siteMatchesRefClasses(kind, pos, dataFlow string, comp *selCompound) bool {
	for _, c := range comp.refClasses {
		if refClassIsPosition(c) {
			if pos != c {
				return false
			}
		} else if refClassIsDataFlow(c) {
			if dataFlow != c {
				return false
			}
		} else if kind != c {
			return false
		}
	}
	return true
}

// anyEdge short-circuits an edge existence test: does n have ANY in/out edge
// matching comp's KIND that is a REAL edge? It stops at the first one instead
// of building and resolving the whole set — which is what made :empty / :any
// over a broad selector (the dead-code recipe) exhaust the LSP cap. Only a
// node with NO such edge pays the full scan.
func (e *engine) anyEdge(n *treeNode, comp *selCompound) bool {
	if comp.refDir == "out" {
		return e.anyOutEdge(n, comp)
	}
	return e.anyInEdge(n, comp)
}

// anyOutEdge: does n's body reference anything of the requested kind? An
// out-edge is LEXICAL by nature (the site is right there), so existence needs
// no LSP resolution — the first matching out-site with a far end wins.
func (e *engine) anyOutEdge(n *treeNode, comp *selCompound) bool {
	switch n.class {
	case "project", "dir", "file", "ref":
		return false
	}
	for _, site := range e.fileSites(n.file) {
		if !e.spend(1) {
			return false
		}
		if site.encl != n.sym || site.line < n.at[0] || site.line > n.at[1] {
			continue
		}
		if !siteMatchesRefClasses(site.kind, site.pos, site.dataFlow, comp) {
			continue
		}
		if len(e.scopeDecls(e.declsOf(site.name), n.file, site.encl)) > 0 {
			return true
		}
	}
	return false
}

// anyInEdge: does anything reference n? A name-unique target's lexical
// in-sites are already real (no LSP); an ambiguous one resolves each site
// only until the FIRST that is really n — so a live func stops at its first
// caller and only a truly-uncalled one pays the full scan.
func (e *engine) anyInEdge(n *treeNode, comp *selCompound) bool {
	if n.sym == "" {
		return false
	}
	idx := e.s.getIndex()
	if idx == nil {
		return false
	}
	// Charge for the PER-NODE setup before doing it. declsOf and
	// LookupExisting are the expensive part of an edge expansion, and both
	// used to be free: the budget was charged per matched SITE, so a wide
	// query over many nodes with few sites each burned real seconds while
	// barely spending — and the clock, sampled every 256th spend, was
	// almost never consulted. Measured before this: `::in.call` took 5.06s
	// under a 1ms budget and 23.3s under 1000ms, against a 2.3s tree build.
	//
	// spend()'s own comment predicted exactly this for hint probes ("one
	// spend can hide a tree-sitter parse") and fixed it there by sampling
	// every spend. The main path needed the other half of the fix: charge
	// where the work IS.
	if !e.spend(1) {
		return false
	}
	owner, isLocal := localOwner(n)
	ambiguous := len(e.declsOf(n.leaf)) > 1
	for _, site := range idx.LookupExisting(n.leaf) {
		if !e.spend(1) {
			return false
		}
		rel := relPath(site.File, e.s.getRoot())
		if n.class == "import" && rel != n.file {
			continue
		}
		if isLocal && rel != n.file {
			continue
		}
		sites := e.fileSites(rel)
		var hit *refSite
		for i := range sites {
			if sites[i].name == n.leaf && sites[i].line == site.Line && sites[i].col == site.Col {
				hit = &sites[i]
				break
			}
		}
		if hit == nil || (isLocal && !inScopeOf(hit.encl, owner)) {
			continue
		}
		if !siteMatchesRefClasses(hit.kind, hit.pos, hit.dataFlow, comp) {
			continue
		}
		fnode := e.fileByRel[rel]
		if fnode == nil {
			continue
		}
		if keep, _ := e.refineIn(n, fnode.abs, hit.line, hit.col, ambiguous); keep {
			return true
		}
	}
	return false
}

// argCount returns how many `argument` children a node declares — the
// structural signature size :arity filters on. A non-callable (no
// argument children) is zero, so :arity(0,0) is a valid "no-arg" test on
// anything.
func (e *engine) argCount(n *treeNode) int {
	c := 0
	for _, k := range e.kids(n) {
		if k.class == "argument" {
			c++
		}
	}
	return c
}

// pseudoHolds evaluates one filter pseudo against one node. The inner
// selector is RELATIVE to n (see selRel), so :any(func) asks about n's
// descendants and :any(:parents(S)) about n's own referrers.
func (e *engine) pseudoHolds(n *treeNode, ps *selPseudo) bool {
	switch ps.kind {
	case pseudoContains:
		return e.nodeContains(n, ps.grep)
	case pseudoArity:
		c := e.argCount(n)
		return c >= ps.arityLo && (ps.arityHi < 0 || c <= ps.arityHi)
	case pseudoRecursive:
		return e.isRecursive(n)
	case pseudoAnnotated:
		return e.nodeAnnotated(n, ps.grep)
	case pseudoWhere, pseudoAny:
		// :where and :any coincide while the set is tested tip-by-tip;
		// :where is documented as the filter (subset flows on), :any as
		// the ∃ claim. Kept distinct so path-level filtering can later
		// diverge without a grammar change.
		if c := bareEdge(ps.inner); c != nil {
			return e.anyEdge(n, c) // short-circuit: existence, not the full set
		}
		return len(e.evalList(ps.inner, n, false)) > 0
	case pseudoEmpty:
		if c := bareEdge(ps.inner); c != nil {
			return !e.anyEdge(n, c)
		}
		return len(e.evalList(ps.inner, n, false)) == 0
	case pseudoNot:
		return !e.selfMatches(n, ps.inner)
	case pseudoIs:
		return e.selfMatches(n, ps.inner)
	case pseudoAll:
		// ∀: everything the structure REACHES (domain: subject
		// constraints relaxed) must also MATCH as written. The domain is
		// a reachability set, never an enumeration of paths — cycles
		// cost nothing, and ∀ needs no bound (see docs/known-limits.md, "Query surface":
		// one non-matching node kills the ∀ even if a clean path exists
		// beside it; that is what never enumerating costs).
		matched := e.evalList(ps.inner, n, false)
		domain := e.evalList(ps.inner, n, true)
		if len(domain) != len(matched) {
			return false
		}
		for d := range domain {
			if !matched[d] {
				return false
			}
		}
		return true
	}
	return false
}

// moveEdges is THE move: tip := the nodes one reference edge away —
// backward for :parents (who points at the tip), forward for
// :references (what the tip points at) — filtered by the inner selector
// when one was written (bare = unfiltered). Repeated min..max hops;
// every hop must match the inner (that is what "through" means — the
// intermediates are named, hence constrained).
// parentsMove is the ONE inverse move. The upstream of the current tips
// — containment ancestors ∪ sources of incoming references, computed as
// a transitive fixpoint (the visited set bounds cycles) — is narrowed to
// the ROOTS of the inner selector: nodes matching the inner's first
// element whose chain-subject lies upstream. `*:parents:empty` is
// therefore only ever the workspace root.
func (e *engine) parentsMove(tips map[*treeNode]bool, ps *selPseudo, relaxInner bool) map[*treeNode]bool {
	up := e.upstream(tips)
	if ps.inner == nil {
		return up
	}
	out := map[*treeNode]bool{}
	for _, cx := range ps.inner {
		if len(cx.elems) == 0 {
			continue
		}
		min0, max0 := cx.rel.rng()
		start := map[*treeNode]bool{e.project: true}
		roots := e.evalRepeat(start, &cx.elems[0], min0, max0, relaxInner && len(cx.elems) == 1)
		for r := range roots {
			if len(cx.elems) == 1 {
				if up[r] {
					out[r] = true
				}
				continue
			}
			cm, cM := combRange(cx.elems[1].comb)
			subs := e.evalElems(cx.elems[1:], map[*treeNode]bool{r: true}, cm, cM, relaxInner)
			for s := range subs {
				if up[s] {
					out[r] = true
					break
				}
			}
		}
	}
	return out
}

// upstream is the transitive closure of "who is above / who points
// here": the containment parent plus every source of an incoming
// reference edge. Recursive nodes ARE their own upstream (Walk calls
// Walk); the visited set keeps cycles finite.
func (e *engine) upstream(tips map[*treeNode]bool) map[*treeNode]bool {
	out := map[*treeNode]bool{}
	frontier := tips
	for len(frontier) > 0 {
		next := map[*treeNode]bool{}
		add := func(n *treeNode) {
			if n != nil && !out[n] && e.spend(1) {
				out[n] = true
				next[n] = true
			}
		}
		for _, n := range ordered(frontier) {
			add(n.parent)
			// :parents is upstream — incoming edges only.
			for _, r := range e.refNodes(n, "in") {
				for _, src := range r.refFar {
					add(src)
				}
			}
		}
		frontier = next
	}
	return out
}

// --------------------------------------------------------- ref nodes
//
// A reference is a NODE: tag ref, direction + kind as its class set, id
// = the far end, span = the site. Each edge appears twice — ::out
// under the innermost symbol enclosing the site (the source), ::in
// under the target — and the far end is the node's only child. Edges
// ride the lexical index, so they are NAME-keyed (same-named symbols
// share edges) and carry refConf "lexical" (name-unique) or "unsettled"
// (ambiguous); a child-LSP precision pass can upgrade individual edges to
// "lsp" later without reshaping.

// refSite is one classified, non-declaration occurrence of a name.
type refSite struct {
	name      string
	line, col int
	kind      string // "call" | "type" | "import" | ""   (WHAT it is)
	pos       string // "return" | "param" | "field" | "var" | ""  (WHERE it sits)
	dataFlow  string // "read" | "write" | "ptr" | ""   (HOW it uses the value)
	encl      string // dotted sym path of the innermost enclosing symbol
}

// refNodes materializes (once per direction) and returns n's generated
// ref children for ONE direction — "in" or "out".
//
// Direction is required, not a filter applied afterwards: the incoming
// half is 12-16x the cost of the outgoing one, so building both and
// discarding half is what put a single ::out over the whole budget.
func (e *engine) refNodes(n *treeNode, dir string) []*treeNode {
	switch n.class {
	case "project", "dir", "ref":
		return nil
	case "return":
		// A `return` node is a type PROJECTION, not an edge participant.
		// Its leaf is the return TYPE's name, so it answers to #Error the
		// same as the type's declaration — but it has no edges of its own;
		// building them would double every `#Type::in.type` (the type decl
		// AND each return projection both scanning the same sites). The
		// type USAGE it marks is already an incoming edge on the type.
		return nil
	}
	if dir == "out" {
		if !n.refsOutLoaded {
			if e.probeBlocked() {
				return nil
			}
			n.refsOutLoaded = true
			e.buildOutRefs(n)
		}
		return n.refsOut
	}
	if !n.refsInLoaded {
		if e.probeBlocked() {
			return nil
		}
		n.refsInLoaded = true
		e.buildInRefs(n)
	}
	return n.refsIn
}

// probeBlocked reports whether the caller is a hint probe, and records
// that it just reached work a probe is not allowed to do.
//
// This is what makes lifting the edge-selector limit sound. A probe re-runs
// a relaxed selector to explain an empty result, and the edges it needs are
// almost always the ones the caller's own query just materialized (they are
// memoized on the tree for the life of the query) — so the common case is
// free and as LSP-resolved as the answer it explains. The moment a probe
// would build a NEW edge set, or ask a child LSP, it is over budget in a way
// ops cannot express: the answer would cost round-trips the caller never
// asked for, and under the degraded regime a probe runs in (lspLeft = 0) an
// ambiguous edge resolves to a GUESS. Both are refused, and the probe's
// result is thrown away rather than reported at lower confidence.
func (e *engine) probeBlocked() bool {
	if !e.probing {
		return false
	}
	e.probeDegraded = true
	return true
}

// implementsRefs builds `.implements` edges for a type-like host, on demand,
// from the child LSP's textDocument/implementation. There is no lexical site
// for this relation, so it lives apart from the site-based refsIn/refsOut and
// is only built when a query NAMES `.implements` (one round-trip per host).
// `::in.implements` on an interface = its implementers; `::out.implements` on
// a concrete type = the interfaces it satisfies (gopls answers the fitting
// counterpart either way). Every edge is conf `lsp`; a far end outside the
// root becomes an external stub, like any resolved-out-of-root reference.
func (e *engine) implementsRefs(h *treeNode, dir string) []*treeNode {
	switch h.class {
	case "type", "interface", "struct", "class", "enum":
	default:
		return nil // only type-like symbols implement / are implemented
	}
	if e.implRefCache == nil {
		e.implRefCache = map[*treeNode]map[string][]*treeNode{}
	}
	if e.implRefCache[h] == nil {
		e.implRefCache[h] = map[string][]*treeNode{}
	}
	if refs, ok := e.implRefCache[h][dir]; ok {
		return refs
	}
	if e.probeBlocked() {
		return nil
	}
	var refs []*treeNode
	defer func() { e.implRefCache[h][dir] = refs }()

	if h.nameAt[0] == 0 || !e.lspAvailable(h.abs) {
		e.implementsUnavailable = true
		return refs
	}
	e.ensureLSPCap()
	if e.lspLeft <= 0 {
		e.implementsUnavailable = true
		return refs
	}
	e.lspLeft--
	e.lspAsked++
	locs := e.s.resolveImplementations(h.abs, h.nameAt[0], h.nameAt[1])
	if len(locs) > 0 {
		e.lspResolved++
	}
	for _, loc := range locs {
		far := e.nodeForLoc(loc)
		if far == nil {
			continue
		}
		refs = append(refs, &treeNode{
			class: "ref", refDir: dir, refKind: "implements", refConf: refLSP,
			leaf: far.leaf, full: far.leaf,
			file: far.file, abs: far.abs, at: [2]int{loc.line, loc.line},
			parent: h, depth: h.depth + 1, refFar: []*treeNode{far},
			fileOrd: h.fileOrd, symOrd: h.symOrd,
		})
	}
	return refs
}

// importRefs builds `::in.import` edges for a symbol whose importers are
// spelled as import DECLARATIONS rather than as reference sites.
//
// In java/kotlin (and any language where `import a.b.C;` declares a node),
// the import line is the decl of an `import` symbol, so fileSites excludes
// it — correctly, it is a declaration — and the class it names therefore had
// NO incoming import edge. Measured on termux-app 2026-08-04:
// `class[name=ExtraKeysView]::in.import` answered "no matches" while three
// files import it, and the zero-result note then pointed at a javadoc
// {@link} reference, which reads as "nothing imports this". The data was
// always indexed — `import[name=ExtraKeysView]` lists all three — so this
// wires the relation the caller actually asked for to the spelling they
// actually wrote.
//
// Built ONLY when a query NAMES `.import`, like `.implements`: a bare ::in
// must not start scanning import tables for every host it walks. It is a
// name-keyed index lookup, so the edges are conf `lexical` — same caveat as
// every other site-based edge.
//
// Only the `in` direction exists. `::out.import` on a class would mean "what
// this class imports", which is a property of its FILE, not of the symbol;
// asking an import node itself is the existing `import#huma::in` path.
func (e *engine) importRefs(h *treeNode, dir string) []*treeNode {
	if dir != "in" || h.sym == "" || h.class == "import" {
		return nil
	}
	if e.importRefCache == nil {
		e.importRefCache = map[*treeNode][]*treeNode{}
	}
	if refs, ok := e.importRefCache[h]; ok {
		return refs
	}
	if e.probeBlocked() {
		return nil
	}
	var refs []*treeNode
	defer func() { e.importRefCache[h] = refs }()

	if !e.spend(1) {
		return refs
	}
	for _, decl := range e.declsOf(h.leaf) {
		if decl.class != "import" || decl == h {
			continue
		}
		refs = append(refs, &treeNode{
			class: "ref", refDir: "in", refKind: "import", refConf: refLexical,
			leaf: h.leaf, full: h.leaf,
			file: decl.file, abs: decl.abs, at: [2]int{decl.at[0], decl.at[0]},
			parent: h, depth: h.depth + 1, refFar: []*treeNode{decl},
			fileOrd: h.fileOrd, symOrd: h.symOrd,
		})
	}
	return refs
}

// nodeForLoc maps an implementation target location to a tree node — the
// declared type at that line, or an external stub when it resolves outside
// the git root (a workspace type satisfying io.Reader; a stdlib type).
func (e *engine) nodeForLoc(loc implLoc) *treeNode {
	rel := relPath(loc.abs, e.s.getRoot())
	if !filepath.IsLocal(rel) {
		return externalStub(loc.abs, loc.line, identAt(loc.abs, loc.line, loc.col))
	}
	n := e.declAt(rel, loc.line)
	if n == nil {
		e.noteDeadEnd(rel)
	}
	return n
}

const (
	leftExcluded = "excluded"
	leftShadowed = "shadowed"
)

// noteDeadEnd counts an edge whose far end a child LSP placed at rel, inside
// the root, where the tree holds no node — when the reason is that rel was
// left out.
func (e *engine) noteDeadEnd(rel string) {
	if r := e.leftOutReason(rel); r != "" && e.deadEnds != nil {
		e.deadEnds[r]++
	}
}

// leftOutReason names why a root-relative path is not in the tree, or "".
func (e *engine) leftOutReason(rel string) string {
	if e.inc.Covers(rel) {
		return "" // opened by include: the tree holds it
	}
	for d, reason := range e.nested {
		if rel == d || strings.HasPrefix(rel, d+"/") {
			return reason
		}
	}
	for _, seg := range strings.Split(path.Dir(rel), "/") {
		if seg != ".git" && skipScanDir(seg) {
			return seg + "/"
		}
	}
	abs := filepath.Join(e.s.getRoot(), filepath.FromSlash(rel))
	if e.excl.KnownIgnored(e.s.getRoot(), abs) {
		return leftExcluded
	}
	if _, ok := e.shadow.Shadowed(abs); ok {
		return leftShadowed
	}
	return ""
}

// includeExample is a JSON array of include patterns for the hint: the
// skipped dirs this walk pruned, which are named by their keys. A nested
// repo or excluded dir has no such key, so the example then stands for the
// commonest case.
func (e *engine) includeExample() string {
	var keys []string
	for k := range e.pruned {
		if strings.HasSuffix(k, "/") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		keys = []string{"node_modules/"}
	}
	if len(keys) > 3 {
		keys = keys[:3]
	}
	b, _ := json.Marshal(keys)
	return string(b)
}

// leftOutRollup is the query's dead ends for the result: what the walk did
// not enter and edges that ended in left-out code, by reason. nil when none.
func (e *engine) leftOutRollup() map[string]any {
	if len(e.pruned) == 0 && len(e.deadEnds) == 0 {
		return nil
	}
	out := map[string]any{
		"hint": "not searched; name a path in the selector, or pass include:" + e.includeExample() +
			" (gitignore-style) to search inside",
	}
	if len(e.pruned) > 0 {
		out["pruned"] = e.pruned // dirs; files for shadowed
	}
	if len(e.deadEnds) > 0 {
		out["deadEnds"] = e.deadEnds // edges a child LSP resolved into left-out code
	}
	return out
}

// declAt returns the innermost declared node in rel whose span contains
// line — how an implementation location resolves back to a workspace type.
func (e *engine) declAt(rel string, line int) *treeNode {
	f := e.fileByRel[rel]
	if f == nil {
		return nil
	}
	var best *treeNode
	var walk func(n *treeNode)
	walk = func(n *treeNode) {
		for _, c := range e.kids(n) {
			if c.sym == "" || c.at[0] > line || line > c.at[1] {
				continue
			}
			if best == nil || (c.at[1]-c.at[0]) < (best.at[1]-best.at[0]) {
				best = c
			}
			walk(c)
		}
	}
	walk(f)
	return best
}

// identAt reads the identifier at (line, col) — used to NAME an out-of-root
// implementation target for its external stub. Falls back to the file's base
// name (extension stripped) when the position doesn't sit on an identifier.
func identAt(abs string, line, col int) string {
	fallback := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
	content, err := os.ReadFile(abs)
	if err != nil {
		return fallback
	}
	lines := splitNodeReadLines(content)
	if line < 1 || line > len(lines) {
		return fallback
	}
	l := lines[line-1]
	i := col - 1
	if i < 0 || i >= len(l) {
		return fallback
	}
	j := i
	for j < len(l) && isIdentByte(l[j]) {
		j++
	}
	if j > i {
		return l[i:j]
	}
	return fallback
}

func isIdentByte(b byte) bool {
	return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

// compHasClass reports whether a ref compound explicitly names a KIND class.
func compHasClass(comp *selCompound, kind string) bool {
	for _, c := range comp.refClasses {
		if c == kind {
			return true
		}
	}
	return false
}

// buildOutRefs: sites in n's own file whose innermost enclosing symbol
// is n itself — nesting attribution is the TREE SHAPE, so a closure's
// calls belong to the closure, and `>` vs space picks inner vs outer.
// Reads ONE file, so its cost is flat regardless of how common the
// names it mentions are.
func (e *engine) buildOutRefs(n *treeNode) {
	for _, site := range e.fileSites(n.file) {
		// Attribution is by enclosing sym path AND span containment. The
		// path alone is not unique — a `module main` (the package clause)
		// and a `func main` share it — so a name-only check hands the
		// same call site to both, double-counting the edge. The site
		// physically sits in exactly one of them.
		if site.encl != n.sym || site.line < n.at[0] || site.line > n.at[1] {
			continue
		}
		far := e.scopeDecls(e.declsOf(site.name), n.file, site.encl)
		if len(far) == 0 {
			continue
		}
		// Lexical scope narrowed the name-keyed candidates; a child LSP
		// settles whatever is still ambiguous (see precision.go).
		far, conf := e.refineFar(far, n.abs, site.line, site.col)
		n.refsOut = append(n.refsOut, &treeNode{
			class: "ref", refDir: "out", refCol: site.col, refKind: site.kind, refPos: site.pos, refDataFlow: site.dataFlow, refConf: conf,
			leaf: site.name, full: site.name,
			file: n.file, abs: n.abs, at: [2]int{site.line, site.line},
			parent: n, depth: n.depth + 1, refFar: far,
			fileOrd: n.fileOrd, symOrd: n.symOrd,
		})
	}
}

// buildInRefs: every site of n's NAME elsewhere; the far end is the
// site's innermost enclosing symbol (the source).
//
// This is the expensive half, and unavoidably so while edges are
// name-keyed: it must visit every occurrence of the name in the
// workspace, so a common name costs more than a rare one for the same
// symbol (#New = 93 occurrences = 1.78M work; #nodePath = 2 = 74k).
// The child-LSP edge-precision pass is what makes this a lookup rather
// than a sweep.
func (e *engine) buildInRefs(n *treeNode) {
	if n.sym == "" {
		return // files/project have no indexed name to be targeted by
	}
	idx := e.s.getIndex()
	if idx == nil {
		return
	}
	// The mirror of scopeDecls: if n is itself a LOCAL, the only sites
	// that can reference it are inside its own function. Every other
	// occurrence of the name is a coincidence, not a caller.
	owner, isLocal := localOwner(n)

	// Charge for the per-node setup before doing it — see anyInEdge. declsOf
	// and LookupExisting are where an edge expansion's time actually goes,
	// and leaving them free is what let a wall-clock budget miss by 23x.
	if !e.spend(1) {
		return
	}

	// Sites are offered because the NAME matches. If n is the only thing
	// answering to that name there is nothing to settle; otherwise a
	// site may belong to one of the others, and only an LSP can say.
	ambiguous := len(e.declsOf(n.leaf)) > 1

	for _, site := range idx.LookupExisting(n.leaf) {
		rel := relPath(site.File, e.s.getRoot())
		// An import is file-scoped by language semantics: it is only
		// ever the far end of sites in ITS OWN file. This is what makes
		// `import#huma::in.call` a per-file dependency-usage query
		// instead of name-keyed noise.
		if n.class == "import" && rel != n.file {
			continue
		}
		if isLocal && rel != n.file {
			continue
		}
		sites := e.fileSites(rel)
		var hit *refSite
		for i := range sites {
			if sites[i].name == n.leaf && sites[i].line == site.Line && sites[i].col == site.Col {
				hit = &sites[i]
				break
			}
		}
		if hit == nil {
			continue // the declaration itself, or an unindexed file
		}
		if isLocal && !inScopeOf(hit.encl, owner) {
			continue // same file, but a different function's body
		}
		src := e.nodeByAddr(rel, hit.encl, hit.line)
		if src == nil {
			continue
		}
		fnode := e.fileByRel[rel]
		keep, conf := e.refineIn(n, fnode.abs, hit.line, hit.col, ambiguous)
		if !keep {
			continue // the LSP says this site refers to a different decl
		}
		n.refsIn = append(n.refsIn, &treeNode{
			class: "ref", refDir: "in", refCol: hit.col, refKind: hit.kind, refPos: hit.pos, refDataFlow: hit.dataFlow, refConf: conf,
			leaf: n.leaf, full: n.leaf,
			file: rel, abs: fnode.abs, at: [2]int{hit.line, hit.line},
			parent: n, depth: n.depth + 1, refFar: []*treeNode{src},
			fileOrd: n.fileOrd, symOrd: n.symOrd,
		})
	}
}

// sitesByFile returns the index's file → sites inversion, keyed by
// ABSOLUTE file path. The index owns and memoizes this on its generation
// (symbols.Index.SitesByFile), so the FIRST edge query in a session builds
// it and every later query against an unchanged index reuses it free.
//
// It used to be rebuilt per query here — a whole-workspace sweep that
// spent one budget unit per occurrence and measured as ~85% of an
// anchored edge query's work. Moving it to index-owned derived state
// (like the estimator tallies) drops that per-query floor to zero and
// stops charging query budget for work that is not the query's.
func (e *engine) sitesByFile() map[string][]symbols.InvSite {
	idx := e.s.getIndex()
	if idx == nil {
		return nil
	}
	return idx.SitesByFile()
}

// fileSites returns every classified non-declaration site in one file,
// memoized. Declarations are excluded here once, so neither direction
// ever counts a symbol's own name as an edge (LSP's includeDeclaration
// line: recursive Walk keeps its Walk(n-1) site, plain Save gets none).
func (e *engine) fileSites(rel string) []refSite {
	if e.siteCache == nil {
		e.siteCache = map[string][]refSite{}
	}
	if v, ok := e.siteCache[rel]; ok {
		return v
	}
	out := []refSite{}
	defer func() { e.siteCache[rel] = out }()
	idx := e.s.getIndex()
	fnode := e.fileByRel[rel]
	if idx == nil || fnode == nil {
		return out
	}
	if e.symCache == nil {
		e.symCache = map[string][]symbols.Symbol{}
	}
	// Only THIS file's occurrences, straight from the inversion (abs-keyed)
	// — the symbol-dependent work below stays scoped to one file.
	for _, raw := range e.sitesByFile()[fnode.abs] {
		if e.isDeclSite(fnode.abs, raw.Line, raw.Col, raw.Name, e.symCache) {
			continue
		}
		out = append(out, refSite{
			name: raw.Name, line: raw.Line, col: raw.Col,
			encl: e.s.enclosingSymPath(fnode.abs, raw.Line, e.symCache),
		})
	}
	// Classify all of the file's sites in ONE parse.
	if content, err := os.ReadFile(fnode.abs); err == nil {
		positions := make([][2]int, len(out))
		for i, s := range out {
			positions[i] = [2]int{s.line, s.col}
		}
		classes := symbols.SiteKinds(e.s.languageForFile(fnode.abs), content, positions)
		for i := range out {
			out[i].kind = classes[i].Kind
			out[i].pos = classes[i].Pos
			out[i].dataFlow = classes[i].DataFlow
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].line != out[j].line {
			return out[i].line < out[j].line
		}
		return out[i].col < out[j].col
	})
	return out
}

// localOwner reports the function-like symbol a decl is LOCAL to, if
// any. Parameters (and anything else a language nests inside a function
// body) hang off their function in the tree, so the tree already knows
// this — it is lexical scope, not a heuristic.
func localOwner(d *treeNode) (string, bool) {
	for p := d.parent; p != nil; p = p.parent {
		switch p.class {
		case "func", "method", "ctor":
			return p.sym, true
		case "file", "dir", "project":
			return "", false
		}
	}
	return "", false
}

// inScopeOf reports whether a site enclosed by `encl` can see a local
// declared in `owner`. Equal means the same body; the prefix covers a
// closure nested inside it, which CAN capture the local.
func inScopeOf(encl, owner string) bool {
	return encl == owner || strings.HasPrefix(encl, owner+".")
}

// scopeDecls drops decls that the site at (file, encl) cannot actually
// see, keeping the name-keyed candidates the index offers honest.
//
//   - An import is file-scoped, so `huma.Register(...)` resolves to THIS
//     file's `import#huma`, never a sibling's.
//   - A LOCAL (a parameter, a closure's binding) is visible only from
//     inside its own function. Name-keying without this made every
//     function's `t` an edge to every OTHER function's `t`: measured
//     across func::out, 1,250,227 of 1,263,196 far ends (99.0%) pointed
//     at a local of some other function, 96% of them parameters. One
//     edge claimed 492 far ends because 492 tests take a `t`.
//
// Everything else stays name-keyed across the workspace — that residue
// is what a child-LSP pass is for.
func (e *engine) scopeDecls(decls []*treeNode, file, encl string) []*treeNode {
	out := decls[:0:0]
	for _, d := range decls {
		if d.class == "import" && d.file != file {
			continue
		}
		if owner, ok := localOwner(d); ok {
			if d.file != file || !inScopeOf(encl, owner) {
				continue
			}
		}
		out = append(out, d)
	}
	return out
}

// declsOf returns every declared node answering to a name — the
// possible far ends of an outgoing edge. The full-tree walk parses
// every file once; graph queries are inherently whole-workspace.
func (e *engine) declsOf(name string) []*treeNode {
	if e.declsByName == nil {
		e.declsByName = map[string][]*treeNode{}
		var walk func(n *treeNode)
		walk = func(n *treeNode) {
			if !e.spend(1) {
				return
			}
			if n.sym != "" {
				e.declsByName[n.leaf] = append(e.declsByName[n.leaf], n)
			}
			for _, c := range e.kids(n) {
				walk(c)
			}
		}
		walk(e.project)
	}
	return e.declsByName[name]
}

// matchSelAttr tests a [name …] filter against every id the node
// answers to (see nodeIDs).
func matchSelAttr(n *treeNode, a selAttr) bool {
	for _, id := range attrAxisValues(n, a.axis) {
		if a.op == selRegex {
			if a.re != nil && a.re.MatchString(id) {
				return true
			}
			continue
		}
		if matchAttrOp(id, a.op, a.value) {
			return true
		}
	}
	return false
}

// attrAxisValues returns the strings one axis tests against.
func attrAxisValues(n *treeNode, axis selAttrAxis) []string {
	switch axis {
	case attrName:
		return n.nameIDs()
	case attrPath:
		if p := nodePath(n); p != "" {
			return []string{p}
		}
		return nil
	}
	return n.nodeIDs() // attrID — `#id`, addresses included
}

func matchAttrOp(id string, op selOp, want string) bool {
	switch op {
	case selExact:
		return id == want
	case selPrefix:
		return strings.HasPrefix(id, want)
	case selSuffix:
		return strings.HasSuffix(id, want)
	case selContains:
		return strings.Contains(id, want)
	}
	return false
}

// nodeContains is the :contains predicate — the boolean any-match
// projection of the SAME matcher grep uses.
func (e *engine) nodeContains(n *treeNode, g *grepSpec) bool {
	lines, _, ok := e.nodeSource(n)
	if !ok {
		return false // project/dir nodes have no source text of their own
	}
	for _, l := range lines {
		if g.matchLine(l) {
			return true
		}
	}
	return false
}

// annotatedScanLimit bounds how far above a declaration :annotated
// looks. A blank line ends the block first in almost every case; this
// only guards a pathological run of unbroken comment lines.
const annotatedScanLimit = 64

// nodeAnnotated is the :annotated predicate — it greps the contiguous
// non-blank block IMMEDIATELY ABOVE the declaration, where decorators
// (@app.route), annotations (@Deprecated), and attached doc comments
// live. That block is OUTSIDE the node's own span, so :contains (which
// greps the body) never sees it — hence a separate predicate. This is
// what answers "who is annotated with X": the SYMBOL carrying the
// annotation, not the comment line ::grep would return.
//
// The block is the leading trivia: walking up from the decl's first
// line until a blank line. Stacked decorators have no blank between
// them, and a doc comment attached to a decl has none either, so one
// contiguous run captures both.
func (e *engine) nodeAnnotated(n *treeNode, g *grepSpec) bool {
	switch n.class {
	case "project", "dir", "file":
		return false // no declaration line to sit beneath annotations
	}
	content, err := os.ReadFile(n.abs)
	if err != nil {
		return false
	}
	all := splitNodeReadLines(content)
	declIdx := n.at[0] - 1 // 0-based index of the decl's first line
	if declIdx < 0 || declIdx > len(all) {
		return false
	}
	// Above the span: decorators/annotations/doc a language leaves
	// OUTSIDE the declaration (Python, TS). A blank line ends the block.
	for i := declIdx - 1; i >= 0 && declIdx-i <= annotatedScanLimit; i-- {
		if strings.TrimSpace(all[i]) == "" {
			break
		}
		if g.matchLine(all[i]) {
			return true
		}
	}
	// Inside the span: some languages fold the doc comment INTO the
	// declaration (Go attributes `// Deprecated:` to the func, so at[0]
	// is the comment line). Scan the leading trivia until the real code.
	for i := declIdx; i < len(all) && i-declIdx <= annotatedScanLimit; i++ {
		if !isTriviaLine(all[i]) {
			break // reached the declaration keyword — trivia is over
		}
		if g.matchLine(all[i]) {
			return true
		}
	}
	return false
}

// isTriviaLine reports whether a line is leading trivia — a decorator,
// annotation, comment, or blank — rather than code. Prefix-based and
// language-agnostic: it only decides where a declaration's annotation
// block ends, not what the trivia means.
func isTriviaLine(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" {
		return true
	}
	switch t[0] {
	case '@', '#', '*': // decorator/annotation, hash comment, block-comment body
		return true
	}
	return strings.HasPrefix(t, "//") || strings.HasPrefix(t, "/*")
}

// isDeclSite reports whether a lexical site IS a declaration — the identifier
// occurrence at a symbol's own name position — rather than a use of it.
//
// The index can't tell them apart (it stores occurrences, not roles), but the
// symbol table can: Symbol.Name* is exactly the declaration's identifier span.
// Shares enclosingSymPath's cache — same files, same parse, keyed by abs path.
func (e *engine) isDeclSite(absFile string, line, col int, name string, cache map[string][]symbols.Symbol) bool {
	syms, ok := cache[absFile]
	if !ok {
		if content, err := os.ReadFile(absFile); err == nil {
			syms, _ = symbols.FileSymbols(e.s.languageForFile(absFile), content)
		}
		cache[absFile] = syms
	}
	for _, sym := range syms {
		// A `return` node is a PROJECTION of a type usage — its name span
		// sits on the return-type occurrence, which is a reference, not a
		// declaration. Counting it here would delete that ref (and misfile
		// the position axis). It declares nothing the name-keyed edge index
		// should treat as a decl.
		if sym.Class == "return" {
			continue
		}
		if lastSeg(sym.Sym) == name && sym.NameStartLine == line && sym.NameStartCol == col {
			return true
		}
	}
	return false
}

// ----------------------------------------------------------- grep

// grepSpec is the parsed form of the `grep` field's GNU-grep-style flag
// string — and, identically, of a :contains(...) argument. Everything
// compiles down to ONE regexp so the two callers cannot drift:
// literal patterns are quoted, -w wraps in word boundaries, -i prepends
// the inline flag.
//
// Deliberate deviation from GNU grep: the DEFAULT is a literal
// substring (as if -F), not a basic regex. -E opts into a regex (Go's
// RE2 ~ ERE). This keeps `grep`'s default identical to :contains's
// documented "substring by default", and BRE is not worth implementing.
type grepSpec struct {
	pattern       string
	regex         bool // -E
	fixed         bool // -F
	ignoreCase    bool // -i
	word          bool // -w
	invert        bool // -v
	before, after int  // -B / -A / -C (0 = no context, the default)
	countOnly     bool // -c: per-file match counts, no line rows

	re *regexp.Regexp
}

func (g *grepSpec) matchLine(line string) bool {
	return g.re.MatchString(line) != g.invert
}

func (g *grepSpec) compile() error {
	pat := g.pattern
	if !g.regex {
		pat = regexp.QuoteMeta(pat)
	}
	if g.word {
		pat = `\b(?:` + pat + `)\b`
	}
	if g.ignoreCase {
		pat = `(?i)` + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return fmt.Errorf("invalid pattern %q: %w", g.pattern, err)
	}
	g.re = re
	return nil
}

// applyBoolFlag applies one boolean short flag, reporting whether it
// was recognized. Shared by grep and :contains so the flag vocabulary
// can't drift between them.
func applyBoolFlag(g *grepSpec, c byte) bool {
	switch c {
	case 'i':
		g.ignoreCase = true
	case 'w':
		g.word = true
	case 'E':
		g.regex = true
	case 'F':
		g.fixed = true
	case 'v':
		g.invert = true
	case 'n':
		// Accepted and ignored: hits always carry line numbers.
	case 'r', 'R':
		// Accepted and ignored: the selector already scopes the search, so it
		// is recursive by construction. It used to be refused, and the refusal
		// said as much — "the selector scopes the search, so -r is never
		// accepted" — an error message arguing that a flag asks for what
		// already happens. `grep -riE` is one reflex typed whole; charging a
		// round trip for a redundant letter is the tax the `|` revert was
		// about.
	default:
		return false
	}
	return true
}

func unsupportedFlagErr(c byte) error {
	// A leading dash is far more often a PATTERN than a typo — searching for a
	// CLI flag name is the common case that lands here — so answer that
	// reading first rather than listing flags at someone who wanted none.
	if c == '-' {
		return fmt.Errorf("%s", "a pattern beginning with `-` is read as flags — end the flags with `--` first, "+
			"as in ::grep('-E -- --docker'). Supported flags: -i -w -E -F -v -n -r -c, and -A<n>/-B<n>/-C<n> in ::grep")
	}
	return fmt.Errorf("unsupported flag %q — supported: -i -w -E -F -v -n -r -c, and -A<n>/-B<n>/-C<n> in ::grep. "+
		"The selector scopes the search, so file arguments are never accepted. "+
		"To search for a pattern that BEGINS with a dash, end the flags with `--` first", "-"+string(c))
}

// finalize validates the mode combination and compiles the matcher.
func (g *grepSpec) finalize() error {
	if g.regex && g.fixed {
		return fmt.Errorf("grep: -E and -F are mutually exclusive")
	}
	if g.fixed {
		g.regex = false
	}
	if g.pattern == "" {
		return fmt.Errorf("grep: a pattern is required (e.g. \"-i derp\")")
	}
	return g.compile()
}

// parseContainsSpec parses a :contains("…") argument: optional LEADING
// boolean flags, then the rest of the string VERBATIM as the pattern.
//
// The pattern is deliberately not re-tokenized the way grep's is —
// :contains("_ = 2") must match the literal "_ = 2", spaces and all,
// because "substring by default" is the whole point of the predicate.
// The flags, matcher and literal-vs-regex duality are otherwise
// identical to grep's (same grepSpec, same compile).
//
// Context flags (-A/-B/-C) are rejected: :contains is a yes/no
// predicate, so there is nothing to give context to.
// parseGrepPseudoSpec reads `('<pattern>')` for a boolean grep pseudo
// (:contains, :annotated) and compiles it. Both quotes work, ' preferred
// — the selector rides inside a JSON string, so "x" costs an escaping
// layer 'x' does not.
func (p *modSelParser) parseGrepPseudoSpec(name string) (*grepSpec, error) {
	if p.peek() != '(' {
		return nil, p.errf("'(' after :" + name)
	}
	p.i++
	p.skipWS()
	q := p.peek()
	if q != '"' && q != '\'' {
		return nil, p.errf("a quoted string, e.g. :" + name + "('TODO')")
	}
	p.i++
	start := p.i
	for !p.eof() && p.s[p.i] != q {
		p.i++
	}
	if p.eof() {
		return nil, p.errf(fmt.Sprintf("a closing %c for :%s", q, name))
	}
	text := string(p.s[start:p.i])
	p.i++
	p.skipWS()
	if p.peek() != ')' {
		return nil, p.errf("')' to close :" + name)
	}
	p.i++
	g, err := parseContainsSpec(text)
	if err != nil {
		return nil, fmt.Errorf("bad :%s(%q): %w", name, text, err)
	}
	return g, nil
}

func parseContainsSpec(text string) (*grepSpec, error) {
	g := &grepSpec{}
	rest := text
	for {
		trimmed := strings.TrimLeft(rest, " \t")
		if len(trimmed) < 2 || trimmed[0] != '-' {
			rest = trimmed
			break
		}
		tok := trimmed
		if i := strings.IndexAny(trimmed, " \t"); i >= 0 {
			tok, rest = trimmed[:i], trimmed[i:]
		} else {
			rest = ""
		}
		// `--` ends the flags — same reason as parseFragmentSpec.
		if tok == "--" {
			rest = strings.TrimLeft(rest, " \t")
			break
		}
		for _, c := range []byte(tok[1:]) {
			if applyBoolFlag(g, c) {
				continue
			}
			switch c {
			case 'c':
				return nil, fmt.Errorf(":contains: -c doesn't apply — :contains is a yes/no predicate; use ::grep('-c …') for per-file match counts")
			case 'A', 'B', 'C':
				return nil, fmt.Errorf(":contains: -%c doesn't apply — :contains is a yes/no predicate. Use node_query's grep field for context lines", c)
			default:
				return nil, unsupportedFlagErr(c)
			}
		}
		if rest == "" {
			break
		}
	}
	if stripped, ok := stripShellQuoting(rest); ok {
		rest = stripped
	}
	g.pattern = rest
	if err := g.finalize(); err != nil {
		return nil, err
	}
	return g, nil
}

// grepHit is one matched line plus its context, in the before/after
// convention symbols.Search already uses.
type grepHit struct {
	Line   int      `json:"line"`
	Text   string   `json:"text"`
	Before []string `json:"before,omitempty"`
	After  []string `json:"after,omitempty"`
}

// literalRegexNote explains an empty ::grep result when the pattern was
// obviously a regex and was searched LITERALLY.
//
// ::grep is a substring match unless -E is passed, so `func.*refresh` looks for
// those characters and finds nothing. That is a correct answer to the question
// asked and a useless one to the question meant, and — unlike a syntax error —
// there is nothing to report: the caller gets `totalMatches: 0`, which reads as
// "it isn't there".
//
// Measured in one recorded session: 49 queries returned nothing and 44 of them
// were this. The same pattern was retried VERBATIM ten times, because zero
// results give nothing to correct, and the search was eventually abandoned for
// grepping one file at a time.
//
// Only fires on an empty result, so a literal search that genuinely matches is
// never second-guessed.
// shellQuotedNote reports the pattern stripShellQuoting unwrapped, so a
// normalised search never passes for a verbatim one. Unlike
// literalRegexNote this fires whether or not anything matched: the caller
// asked for one search and got another, and that is true at any match count
// — a HIT on the stripped pattern is exactly the case where silence would
// teach the wrong lesson about the syntax.
func shellQuotedNote(selector string) string {
	arg, ok := grepArg(selector)
	if !ok {
		return ""
	}
	flags, pattern := splitGrepFlags(arg)
	inner, stripped := stripShellQuoting(pattern)
	if !stripped {
		return ""
	}
	q := strings.TrimSpace(pattern)[0]
	return fmt.Sprintf(
		"the pattern was quoted twice; searched for %s, not %c%s%c. ::grep takes ONE quoted "+
			"argument and its contents are already literal — write ::grep('%s%s')",
		inner, q, inner, q, flags, inner)
}

// grepArg returns the raw text inside the first ::grep(…) of a selector.
// grepArg returns the pattern a ::grep selector actually searched.
//
// It runs the REAL argument parser rather than re-extracting from the raw
// text. The old version read only the first quoted segment, which was correct
// while ::grep took exactly one — and silently wrong the moment segments
// concatenated: `::grep('a'|'b')` searches "a|b" but reported "a", so the
// literal-vs-regex note stopped firing on the one shape that needs it most.
// Two parsers for one syntax is how a note comes to describe a query nobody
// ran.
func grepArg(selector string) (string, bool) {
	i := strings.Index(selector, "::grep(")
	if i < 0 {
		return "", false
	}
	p := &modSelParser{s: []rune(selector[i+len("::grep("):])}
	arg, err := p.parseGrepArg()
	if err != nil {
		return "", false
	}
	return arg, true
}

// splitGrepFlags splits a ::grep argument into its leading flag words and
// the pattern that follows (which may itself contain spaces).
func splitGrepFlags(arg string) (flags, pattern string) {
	rest := arg
	for {
		trimmed := strings.TrimLeft(rest, " \t")
		if len(trimmed) < 2 || trimmed[0] != '-' {
			rest = trimmed
			break
		}
		if i := strings.IndexAny(trimmed, " \t"); i >= 0 {
			rest = trimmed[i:]
		} else {
			rest = ""
			break
		}
	}
	return strings.TrimSuffix(arg, rest), rest
}

func literalRegexNote(selector string) string {
	arg, ok := grepArg(selector)
	if !ok {
		return ""
	}
	// Already a regex, or explicitly literal: nothing to say.
	for _, f := range strings.Fields(arg) {
		if !strings.HasPrefix(f, "-") {
			break
		}
		if strings.Contains(f, "E") || strings.Contains(f, "F") {
			return ""
		}
	}
	pattern := arg
	if j := strings.LastIndexFunc(arg, func(r rune) bool { return r == ' ' }); j >= 0 && strings.HasPrefix(strings.TrimSpace(arg), "-") {
		pattern = strings.TrimSpace(arg[j+1:])
	}
	if !looksLikeRegex(pattern) {
		return ""
	}
	return fmt.Sprintf(
		"no matches — and the pattern was searched LITERALLY. %q contains regex syntax; "+
			"::grep is a substring match unless you pass -E. Retry as ::grep('-E %s')",
		pattern, pattern)
}

// looksLikeRegex reports whether a pattern is one a caller plainly meant as a
// regex. Deliberately narrow: a lone '.' or '$' is ordinary in code, so it
// takes a construct that has no literal reading worth having.
func looksLikeRegex(p string) bool {
	if p == "" {
		return false
	}
	for _, sig := range []string{".*", ".+", "|", "\\(", "\\)", "\\[", "[a-", "[A-", "[0-", "(?"} {
		if strings.Contains(p, sig) {
			return true
		}
	}
	return false
}

// ------------------------------------------------ attribute expressions

// attrExprOp is a node in an attribute boolean expression.
type attrExprOp uint8

const (
	attrExprLeaf attrExprOp = iota
	attrExprAnd
	attrExprOr
)

// attrExpr is a boolean combination of attribute tests: `|` is OR, `&` is
// AND, and parentheses group — `[name~=a|(name=b&name=c)]`.
//
// Before this, attributes on a compound could only conjoin, and OR had to be
// smuggled through a regex value (`[path~=test|smoke]`). That worked for one
// axis and one operator and nothing else: there was no way to say "named X or
// living in Y", and the workaround silently changed meaning the moment the op
// was literal rather than regex.
//
// Disambiguation is by QUOTING, which the language already used for exactly
// this: an unquoted `|` is the boolean operator, a quoted value keeps its
// pipes (`[path~='test|smoke']`). That inverts the old default, and
// deliberately — `func name~=A|name~=B` was a real and common way to write a
// union that silently matched only the first alternative, because the value
// parsed as the regex `A|name~=B`.
type attrExpr struct {
	op   attrExprOp
	leaf selAttr     // attrExprLeaf
	kids []*attrExpr // attrExprAnd / attrExprOr
}

// matchAttrExpr evaluates the tree against a node.
func matchAttrExpr(n *treeNode, x *attrExpr) bool {
	switch x.op {
	case attrExprOr:
		for _, k := range x.kids {
			if matchAttrExpr(n, k) {
				return true
			}
		}
		return false
	case attrExprAnd:
		for _, k := range x.kids {
			if !matchAttrExpr(n, k) {
				return false
			}
		}
		return true
	default:
		return matchSelAttr(n, x.leaf)
	}
}

// requiredAttrs returns the leaves that must hold for the expression to hold
// — the top-level conjuncts. The planner uses attributes to pick a cheap
// starting set (an exact name reads the index instead of walking), and that
// is only sound for a test the result cannot avoid. A leaf under an OR can be
// false in a matching node, so it is deliberately NOT returned: the cost of
// forgetting that is a wrong answer, not a slow one.
func requiredAttrs(x *attrExpr) []selAttr {
	if x == nil {
		return nil
	}
	switch x.op {
	case attrExprLeaf:
		return []selAttr{x.leaf}
	case attrExprAnd:
		var out []selAttr
		for _, k := range x.kids {
			out = append(out, requiredAttrs(k)...)
		}
		return out
	default:
		return nil // an OR guarantees nothing
	}
}

// renderAttrExpr spells an expression back, for the reading and for errors.
func renderAttrExpr(x *attrExpr) string {
	switch x.op {
	case attrExprLeaf:
		return renderAttr(x.leaf)
	case attrExprAnd, attrExprOr:
		sep := "&"
		if x.op == attrExprOr {
			sep = "|"
		}
		parts := make([]string, 0, len(x.kids))
		for _, k := range x.kids {
			s := renderAttrExpr(k)
			if k.op != attrExprLeaf {
				s = "(" + s + ")"
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, sep)
	}
	return ""
}

// addAttrExpr folds one attribute expression into the compound. Several
// bracket groups on one compound conjoin, as they always did:
// `func[name^=T][path=a.go]` is both.
func (c *selCompound) addAttrExpr(x *attrExpr) {
	if x == nil {
		return
	}
	if c.attrExpr == nil {
		c.attrExpr = x
	} else {
		c.attrExpr = &attrExpr{op: attrExprAnd, kids: []*attrExpr{c.attrExpr, x}}
	}
	c.attrs = requiredAttrs(c.attrExpr)
}

// setAttrsAsAnd rebuilds the expression as a plain conjunction of attrs. The
// matcher reads attrExpr when it is set, so a probe that rewrites attrs has
// to rewrite the tree with it or it re-runs the query it meant to relax.
func (c *selCompound) setAttrsAsAnd(attrs []selAttr) {
	c.attrs = attrs
	switch len(attrs) {
	case 0:
		c.attrExpr = nil
	case 1:
		c.attrExpr = &attrExpr{op: attrExprLeaf, leaf: attrs[0]}
	default:
		kids := make([]*attrExpr, len(attrs))
		for i, a := range attrs {
			kids[i] = &attrExpr{op: attrExprLeaf, leaf: a}
		}
		c.attrExpr = &attrExpr{op: attrExprAnd, kids: kids}
	}
}

// parseBracketExpr parses `[ … ]` where the contents are a boolean
// expression over attributes.
func (p *modSelParser) parseBracketExpr() (*attrExpr, error) {
	p.i++ // '['
	x, err := p.parseAttrOr(false)
	if err != nil {
		return nil, err
	}
	p.skipWS()
	if p.peek() != ']' {
		return nil, p.errf("']'")
	}
	p.i++
	return x, nil
}

// parseAttrOr parses `a|b|c` — the loosest binding, so it reads the way it
// looks: `name=a&path=x|name=b` is (name=a AND path=x) OR name=b.
func (p *modSelParser) parseAttrOr(bare bool) (*attrExpr, error) {
	first, err := p.parseAttrAnd(bare)
	if err != nil {
		return nil, err
	}
	kids := []*attrExpr{first}
	for {
		if !bare {
			p.skipWS()
		}
		if p.peek() != '|' {
			break
		}
		p.i++
		p.afterBoolOp = true
		next, err := p.parseAttrAnd(bare)
		p.afterBoolOp = false
		if err != nil {
			return nil, err
		}
		kids = append(kids, next)
	}
	if len(kids) == 1 {
		return kids[0], nil
	}
	return &attrExpr{op: attrExprOr, kids: kids}, nil
}

// parseAttrAnd parses `a&b&c`.
func (p *modSelParser) parseAttrAnd(bare bool) (*attrExpr, error) {
	first, err := p.parseAttrPrimary(bare)
	if err != nil {
		return nil, err
	}
	kids := []*attrExpr{first}
	for {
		if !bare {
			p.skipWS()
		}
		if p.peek() != '&' {
			break
		}
		p.i++
		p.afterBoolOp = true
		next, err := p.parseAttrPrimary(bare)
		p.afterBoolOp = false
		if err != nil {
			return nil, err
		}
		kids = append(kids, next)
	}
	if len(kids) == 1 {
		return kids[0], nil
	}
	return &attrExpr{op: attrExprAnd, kids: kids}, nil
}

// parseAttrPrimary parses a parenthesized group or one attribute test.
func (p *modSelParser) parseAttrPrimary(bare bool) (*attrExpr, error) {
	if !bare {
		p.skipWS()
	}
	if p.peek() == '(' {
		p.i++
		x, err := p.parseAttrOr(bare)
		if err != nil {
			return nil, err
		}
		if !bare {
			p.skipWS()
		}
		if p.peek() != ')' {
			return nil, p.errf("')' to close the attribute group")
		}
		p.i++
		return x, nil
	}
	a, err := p.parseAttrTerm()
	if err != nil {
		return nil, err
	}
	return &attrExpr{op: attrExprLeaf, leaf: a}, nil
}

// parseGrepArg reads ::grep's argument as a shell-style CONCATENATION of
// segments, running to the closing ')'.
//
// It used to demand exactly one quoted string, and real sessions kept writing
// shell instead:
//
//	::grep('-E ''queued''')                     doubled quotes
//	::grep('-E 'queuedMsgs|queuedTexts')        unterminated
//	::grep('a\s*='|'\.b\s*=\s*c')               quoted | quoted
//	::grep('-E' 'pattern')                      separate argv words
//
// Every one of those means something unambiguous, and rejecting them bought
// nothing but a round-trip. Shell's own rule resolves all four: ADJACENT
// segments concatenate with nothing between them, and segments separated by
// WHITESPACE join with a single space — which is exactly the "flags pattern"
// shape parseFragmentSpec already expects.
//
// An unterminated quote runs to the final ')' rather than erroring. That is
// more forgiving than a shell, deliberately: the alternative is a parse error
// on input whose intent is plain, which is the trade this whole function
// exists to stop making.
func (p *modSelParser) parseGrepArg() (string, error) {
	var b strings.Builder
	for {
		gap := p.skipWS()
		if p.eof() {
			return "", p.errf("')' to close ::grep")
		}
		if p.peek() == ')' {
			p.i++
			if b.Len() == 0 {
				return "", p.errf("a pattern inside ::grep(…), e.g. ::grep('-i -A2 derp')")
			}
			return b.String(), nil
		}
		// Whitespace between segments was an argv boundary; the internal form
		// is one string, so it becomes the single space that separated them.
		if gap && b.Len() > 0 {
			b.WriteByte(' ')
		}
		if c := p.peek(); c == '"' || c == '\'' {
			p.i++
			start := p.i
			for !p.eof() && p.s[p.i] != c {
				p.i++
			}
			if p.eof() {
				// Unterminated: take everything up to the LAST ')' as content.
				if cut := strings.LastIndexByte(string(p.s[start:]), ')'); cut >= 0 {
					b.WriteString(string(p.s[start : start+cut]))
					p.i = start + cut + 1
					return b.String(), nil
				}
				return "", p.errf(fmt.Sprintf("a closing %c for ::grep", c))
			}
			b.WriteString(string(p.s[start:p.i]))
			p.i++
			continue
		}
		// A bare run: everything up to a quote, whitespace, or the close.
		start := p.i
		for !p.eof() && p.s[p.i] != '\'' && p.s[p.i] != '"' && p.s[p.i] != ')' &&
			p.s[p.i] != ' ' && p.s[p.i] != '\t' {
			p.i++
		}
		if p.i == start {
			return "", p.errf("')' to close ::grep")
		}
		b.WriteString(string(p.s[start:p.i]))
	}
}

// boolOpFollows reports whether the text at i begins another attribute test
// or a parenthesized group — i.e. whether the `|`/`&` just before it is a
// BOOLEAN operator rather than a character in the value.
//
// The test is deliberately narrow: an attribute axis (`name`/`path`) followed
// by one of the five operators, or an opening paren. Anything else — a bare
// word, a regex fragment, punctuation — leaves the pipe in the pattern where
// callers put it.
func (p *modSelParser) boolOpFollows(i int) bool {
	for i < len(p.s) && (p.s[i] == ' ' || p.s[i] == '\t') {
		i++
	}
	if i >= len(p.s) {
		return false
	}
	if p.s[i] == '(' {
		return true
	}
	name := p.readIdentAt(i)
	if name != "name" && name != "path" {
		return false
	}
	j := i + len(name)
	for j < len(p.s) && (p.s[j] == ' ' || p.s[j] == '\t') {
		j++
	}
	if j >= len(p.s) {
		return false
	}
	switch p.s[j] {
	case '=':
		return true
	case '^', '$', '*', '~':
		return j+1 < len(p.s) && p.s[j+1] == '='
	}
	return false
}

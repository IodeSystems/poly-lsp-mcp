package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/iodesystems/poly-lsp-mcp/multiplex"
)

// QueryText compiles a selector, evaluates it against the workspace
// tree, and renders the matches for a human reader — grouped by the
// file each match lives in.
//
// This is the CLI's view of exactly the path node_query serves to a
// model (parseModernSelector -> buildTree -> evaluate). Only the
// rendering differs: node_query emits compact JSON to save the model
// tokens, which is the wrong shape for a terminal. Keep the compile /
// evaluate / paginate contract here identical to
// handleModernNodeQuery — a selector that behaves one way for the CLI
// and another for the model makes this tool a liar.
//
// limit <= 0 means "no limit": a human at a terminal wants the whole
// answer, where the model's tight default window exists to push it
// toward a narrower selector.
// SelectorError marks a failure the CALLER can fix in the text they typed —
// an unknown pseudo-class, a bad regex, a missing bracket. These messages are
// the tool's most careful output: they name the fix, list the legal set, and
// quote a working alternative.
//
// They are separated from operational failures because the two want opposite
// framing. A selector error is an ANSWER, and printing it through the logger
// dressed it as a log event:
//
//	poly-lsp-mcp 17:39:39.411083 query: unknown pseudo-class ":arg" — did you…
//
// A timestamp and a program name push the useful clause rightward past where a
// narrow terminal wraps, and they tell the reader this line is diagnostics to
// scroll past. Measured: hunting for exactly this message, I filtered it out
// as log noise twice in a row and concluded the command printed nothing. An
// index or permission failure IS a tool failure and keeps the log framing.
type SelectorError struct{ Err error }

func (e *SelectorError) Error() string { return e.Err.Error() }
func (e *SelectorError) Unwrap() error { return e.Err }

// QueryText is the local (stdio / CLI) view: it answers for the implicit
// local session. For a daemon session — where the client's LSP switch
// lives under its X-Poly-Session id, not localSession — use QueryTextAs.
func (s *Server) QueryText(selector string, limit, offset int, budget string, w io.Writer, include ...string) error {
	return s.queryText(localSession, selector, limit, offset, budget, w, include...)
}

// QueryTextAs is QueryText for a daemon session: the answer is settled with
// the client's own child-LSP switch (lsp_off / lsp_on stored under the
// session id by SetSessionLSP), not the daemon's defaults. sess is the
// wire X-Poly-Session header; empty answers for localSession, exactly as
// QueryText does.
func (s *Server) QueryTextAs(sess, selector string, limit, offset int, budget string, w io.Writer, include ...string) error {
	return s.queryText(normSession(sess), selector, limit, offset, budget, w, include...)
}

func (s *Server) queryText(sess sessionID, selector string, limit, offset int, budget string, w io.Writer, include ...string) error {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return &SelectorError{errors.New("selector is required (e.g. \":root > *\" for the top-level tour)")}
	}
	// "?" answers with the grammar — same contract as the MCP tool.
	if selector == "?" {
		_, err := fmt.Fprintln(w, selectorGrammarHelp)
		return err
	}
	if offset < 0 {
		return &SelectorError{errors.New("offset must be >= 0")}
	}

	selector, explain := splitExplain(selector)
	list, err := parseModernSelector(selector)
	if err != nil {
		return &SelectorError{err}
	}
	// Reference edges resolve through the symbol index, which the MCP
	// server builds during `initialize`. A one-shot CLI run has no
	// initialize, so build it here or every ::in/::out selector would
	// quietly answer "no matches" instead of the truth.
	if s.getIndex() == nil {
		if err := s.BuildIndex(); err != nil {
			return err
		}
	}
	e, err := s.buildTreeFor(selector, include...)
	if err != nil {
		return err
	}
	e.forSession(sess)
	if v, unit, ok := parseBudget(budget); ok {
		e.setBudget(v, unit)
	}
	rows := e.evaluate(list)

	total := len(rows)
	if limit <= 0 {
		limit = total
	}
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	paged := rows[offset:end]

	if explain {
		return renderExplain(w, e.explainRows(list), e.workExceeded)
	}

	// The reading goes ABOVE the matches, on every query. A selector that
	// parses but means the wrong thing produces a result set that looks
	// entirely legitimate — wrong, but never empty enough to question. The
	// caller who most needs the reading is the one who does not yet know to
	// ask for it, so it is not behind a flag.
	if err := renderReading(w, list); err != nil {
		return err
	}

	var trace []string
	if e.workExceeded {
		trace = e.costTrace(list)
	}

	// A declaration block on the subject complex switches the renderer
	// from the grouped tree to a flat projection: one row per match,
	// carrying only the named fields, as TSV. Aggregates (count,
	// max/min length) collapse to a single row.
	if len(list) > 0 && list[0].hasFields {
		agg := aggregateKind(list[0].fields)
		if agg != "" {
			return renderAggregateRow(w, e, rows, agg)
		}
		return renderProjectionTSV(w, e, paged, total, offset, end, e.workExceeded, e.timedOut, trace, list[0].fields)
	}

	// No declaration block: the grouped tree, as before.
	showConf := s.manager != nil
	if err := renderQueryTree(w, paged, total, offset, end, e.workExceeded, e.timedOut, trace, showConf); err != nil {
		return err
	}
	// A ref element marked with ::rows answered with the EDGE rows (the
	// caller chose the opt-out), so name the default far-node form in one
	// line: the reader learns the idiom from the output itself, and a model
	// reading these rows as "the nodes matching" knows how to get the nodes.
	if h := edgeRowsHint(list); h != "" {
		if _, err := fmt.Fprintf(w, "\n%s\n", h); err != nil {
			return err
		}
	}
	// The same hint the MCP path attaches as `hint`, rendered for a human.
	//
	// It was JSON-only, so `poly-lsp-mcp query` answered a zero-result selector
	// with a bare "no matches" — the exact silence the hint exists to break,
	// preserved for the one caller who cannot see the payload. An agent got told
	// which clause emptied its selector and a person debugging the same selector
	// by hand did not.
	if total == 0 {
		if h := e.zeroResultHint(list); h != "" {
			if _, err := fmt.Fprintf(w, "\n%s\n", h); err != nil {
				return err
			}
		}
	}
	// A child LSP served this query (query --resolve): edges were resolved
	// where they were ambiguous and each row states its conf, so the three
	// no-LSP caveats below would be false. Say what the edges are made of
	// instead, the line node_query returns under edges.
	if s.childLSPServesFor(sess) {
		if note := e.precisionNote(); note != "" {
			_, err := fmt.Fprintf(w, "\nedges: %s\n", note)
			return err
		}
		return nil
	}
	// No child LSP served for this session (no --resolve, none could
	// start, or the client turned every hosted language off), so every
	// edge it crossed is name-keyed (lexical) — a far end may be a
	// same-named symbol, not the resolved one. Without this line a
	// lexical guess reads as a settled fact. Say so whenever an edge was
	// involved.
	if strings.Contains(selector, ".implements") {
		_, err := fmt.Fprint(w, implementsNote)
		return err
	}
	if strings.Contains(selector, ":recursive") {
		_, err := fmt.Fprint(w, recursiveNote)
		return err
	}
	if usesEdge(selector) {
		_, err := fmt.Fprint(w, lexicalEdgeNote)
		return err
	}
	return nil
}

// QueryJSON is QueryText for a program: the same compile / evaluate /
// paginate path, written as ONE JSON document instead of the grouped tree.
// Each match is the row node_query emits (queryRow, the shared builder:
// node, type, @, and for an edge its far end under from/to and its conf)
// plus the file it lives in. The document carries total, offset and the
// stop-early flags as fields; no reading, hint or caveat text is written
// outside it, so stdout always parses.
// QueryJSON is the local (stdio / CLI) view of QueryTextAs: it answers for
// the implicit local session.
func (s *Server) QueryJSON(selector string, limit, offset int, budget string, w io.Writer, include ...string) error {
	return s.queryJSON(localSession, selector, limit, offset, budget, w, include...)
}

// QueryJSONAs is QueryJSON for a daemon session: the JSON document is
// settled with the client's own child-LSP switch (see QueryTextAs). sess is
// the wire X-Poly-Session header; empty answers for localSession.
func (s *Server) QueryJSONAs(sess, selector string, limit, offset int, budget string, w io.Writer, include ...string) error {
	return s.queryJSON(normSession(sess), selector, limit, offset, budget, w, include...)
}

func (s *Server) queryJSON(sess sessionID, selector string, limit, offset int, budget string, w io.Writer, include ...string) error {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return &SelectorError{errors.New("selector is required (e.g. \":root > *\" for the top-level tour)")}
	}
	if selector == "?" {
		return writeJSONDoc(w, map[string]any{"grammar": selectorGrammarHelp})
	}
	if offset < 0 {
		return &SelectorError{errors.New("offset must be >= 0")}
	}

	selector, explain := splitExplain(selector)
	list, err := parseModernSelector(selector)
	if err != nil {
		return &SelectorError{err}
	}
	// Edges resolve through the symbol index; see QueryText.
	if s.getIndex() == nil {
		if err := s.BuildIndex(); err != nil {
			return err
		}
	}
	e, err := s.buildTreeFor(selector, include...)
	if err != nil {
		return err
	}
	e.forSession(sess)
	if v, unit, ok := parseBudget(budget); ok {
		e.setBudget(v, unit)
	}
	rows := e.evaluate(list)
	if explain {
		return writeJSONDoc(w, map[string]any{"explain": e.explainRows(list), "truncated": e.workExceeded})
	}

	total := len(rows)
	if limit <= 0 {
		limit = total
	}
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	// A declaration block projects each match to the named fields; an
	// aggregate collapses to one row. Without a block the rows are the
	// full node_query row builder output.
	var matches []map[string]any
	if len(list) > 0 && list[0].hasFields {
		agg := aggregateKind(list[0].fields)
		if agg != "" {
			matches = []map[string]any{aggregateRow(e, rows, agg)}
		} else {
			matches = make([]map[string]any, 0, end-offset)
			for _, n := range rows[offset:end] {
				matches = append(matches, projectedRow(e, n, list[0].fields))
			}
		}
	} else {
		matches = make([]map[string]any, 0, end-offset)
		for _, n := range rows[offset:end] {
			m := s.queryRow(e, n)
			if n.file != "" {
				m["file"] = n.file
			}
			matches = append(matches, m)
		}
	}
	// The partial-result contract: a budget-exhausted query emits
	// partial:true as the FIRST key, not a key among the rest, so a
	// reader cannot parse the document as a complete answer. `returned`
	// and `total` are omitted — on a partial result `total` is a floor,
	// not a count, and a bare number there reads as a claim of exactly
	// that many; totalMatchesAtLeast carries the floor instead.
	if e.workExceeded {
		doc, err := json.MarshalIndent(map[string]any{
			"matches":             matches,
			"offset":              offset,
			"truncated":           true,
			"budgetExceeded":      true,
			"timedOut":            e.timedOut,
			"totalMatchesAtLeast": ">" + commaInt(total),
		}, "", "  ")
		if err != nil {
			return err
		}
		// A map marshals with its keys sorted alphabetically, and
		// "partial" sorts after "matches" — the first-key position is the
		// point of the contract, so the document is assembled by hand:
		// partial, a comma, then the rest of the indented document.
		// MarshalIndent's output already carries the inner keys at two
		// spaces under the top brace; stripping the top brace leaves a
		// leading and a trailing empty line, which are dropped before
		// partial is spliced in at the same level.
		inner := strings.TrimSuffix(string(doc), "\n")
		body := strings.TrimSuffix(strings.TrimPrefix(inner, "{"), "}")
		lines := strings.Split(body, "\n")
		lines = lines[1:]
		if n := len(lines); n > 0 && lines[n-1] == "" {
			lines = lines[:n-1]
		}
		_, err = fmt.Fprint(w, `{"partial": true,`+"\n"+strings.Join(lines, "\n")+"\n}\n")
		return err
	}
	// total is a floor, not a count, when the budget stopped the walk:
	// budgetExceeded says which one a caller is holding.
	return writeJSONDoc(w, map[string]any{
		"matches":        matches,
		"returned":       len(matches),
		"total":          total,
		"offset":         offset,
		"truncated":      end < total || e.workExceeded,
		"budgetExceeded": e.workExceeded,
		"timedOut":       e.timedOut,
	})
}

// writeJSONDoc writes v as one JSON document. HTML escaping is off: a
// selector's > and an address's & are data, not markup.
func writeJSONDoc(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

const recursiveNote = "\nnote: :recursive needs a child LSP to tell a real self-call from a name\n" +
	"collision (func Write calling w.Write is io.Writer's, not itself). `query`\n" +
	"has none, so it can confirm nothing and matches nothing here — run the MCP\n" +
	"server, which resolves via child LSPs.\n"

const implementsNote = "\nnote: .implements is resolved ENTIRELY by a child LSP (structural typing\n" +
	"has no lexical clause to key on). `query` has none, so it matches nothing\n" +
	"here — run the MCP server, which resolves via child LSPs.\n"

// usesEdge reports whether a selector references a graph edge — the only
// case the lexical-edge caveat applies to. `::in`/`::out` are the sole
// edge pseudo-elements; ::comment / ::grep are not edges.
func usesEdge(selector string) bool {
	return strings.Contains(selector, "::in") || strings.Contains(selector, "::out")
}

const lexicalEdgeNote = "\nnote: ::in/::out edges are name-keyed (lexical) here — a far end may be a\n" +
	"same-named symbol, not the resolved one. The MCP server resolves via child\n" +
	"LSPs and labels each edge (conf: lsp|lexical|unsettled); `query` does not.\n"

// InitResolve brings up a one-shot query WITH child LSPs (query --resolve):
// it attaches mgr, builds the index and starts the children Init starts, so
// evaluate resolves ambiguous edges through them as node_query does. The
// long-running extras a one-shot run does not use are turned off: the
// proactive didOpen walk (resolution opens the files it asks about), the
// git prewarm and the file watcher. The cache path is cleared AFTER the
// caller's LoadCache, so Shutdown does not save: the CLI's cache use stays
// load-only (see LoadCache). Pair with Shutdown.
func (s *Server) InitResolve(mgr *multiplex.Manager) error {
	s.SetManager(mgr)
	s.SetProactiveOpen(false)
	s.SetGitPrewarm(false)
	s.SetFileWatch(false)
	s.SetCachePath("")
	return s.Init()
}

// childLSPServes reports whether a child LSP is running for this server,
// so a query's edges could be resolved and labelled rather than only
// name-keyed.
func (s *Server) childLSPServes() bool {
	return s.manager != nil && len(s.manager.Languages()) > 0
}

// childLSPServesFor is childLSPServes for a specific session: every
// language the manager holds is off for the session when the session's
// switch turns them all off (e.g. --lsp-off <name> for the only hosted
// language). The lexical caveat lines must then apply: an lsp-off
// client's edges are name-keyed, and precisionNote is not the story.
func (s *Server) childLSPServesFor(sess sessionID) bool {
	if !s.childLSPServes() {
		return false
	}
	off := s.lspOff(sess)
	for _, l := range s.manager.Languages() {
		if !off[l] {
			return true
		}
	}
	return false
}

// maxFarEnds caps how many far ends one ref row spells out before it
// starts counting them instead.
const maxFarEnds = 3

// queryGroup is one file's worth of matches. self is the group's own
// node when the container itself matched (a `file.go` selector matches
// the file node) — the header already states it, so it never also
// appears as a child row.
type queryGroup struct {
	key  string
	self *treeNode
	rows []*treeNode
}

// groupKey buckets a match by the file it lives in. Symbols, refs and
// fragments all carry their host file; a matched file or dir node is
// its own bucket; the project node has no file at all.
func groupKey(n *treeNode) string {
	if n.class == "project" {
		return n.full
	}
	return n.file
}

func renderQueryTree(w io.Writer, paged []*treeNode, total, offset, end int, workExceeded, timedOut bool, trace []string, showConf bool) error {
	if total == 0 {
		// A bare "no matches" would claim the selector's answer IS none.
		// When the budget killed the walk, that is not what happened and
		// not what we know — say which one this is.
		if workExceeded {
			fmt.Fprintf(w, "no matches — but evaluation stopped at %s FIRST,\n", budgetLabel(timedOut))
			fmt.Fprintln(w, "so this is NOT an answer: the walk never finished.")
			return writeBudgetBlow(w, timedOut, trace)
		}
		_, err := fmt.Fprintln(w, "no matches")
		return err
	}

	// Rows arrive in deterministic pre-order; first-seen group order
	// preserves it.
	var groups []*queryGroup
	byKey := map[string]*queryGroup{}
	for _, n := range paged {
		k := groupKey(n)
		g := byKey[k]
		if g == nil {
			g = &queryGroup{key: k}
			byKey[k] = g
			groups = append(groups, g)
		}
		if isContainerOf(n, k) {
			g.self = n
			continue
		}
		g.rows = append(g.rows, n)
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for i, g := range groups {
		// Blank-line separation earns its keep only around a group
		// that actually has children. A result that is all headers
		// (`:root > *`) is a list, and a list double-spaced is just
		// harder to read.
		if i > 0 && (len(g.rows) > 0 || len(groups[i-1].rows) > 0) {
			fmt.Fprintln(tw)
		}
		fmt.Fprintln(tw, groupHeader(g))
		for j, n := range g.rows {
			glyph := "├─"
			if j == len(g.rows)-1 {
				glyph = "└─"
			}
			fmt.Fprintf(tw, "%s %s\t%s\n", glyph, describeNode(n, showConf), nodeSpan(n))
		}
	}
	fmt.Fprintln(tw)
	fmt.Fprintln(tw, summarize(groups, total, offset, end))
	if err := tw.Flush(); err != nil {
		return err
	}
	if workExceeded {
		// Same contract as node_query: a budget-trimmed result says so
		// and names the fix. Never trim quietly.
		fmt.Fprintf(w, "warning: evaluation stopped at %s — results are INCOMPLETE.\n", budgetLabel(timedOut))
		return writeBudgetBlow(w, timedOut, trace)
	}
	return nil
}

// budgetLabel names which budget tripped — the time limit's result is
// nondeterministic, the work budget's is not, and the reader must know.
func budgetLabel(timedOut bool) string {
	if timedOut {
		return "the TIME limit (nondeterministic — vary run to run; use Nops for a reproducible cut)"
	}
	return "the work budget"
}

// renderExplain prints the :explain cost tree — each element's a-priori
// est beside the measured work it actually cost, with the ">x" floor on
// the element the budget tripped in.
func renderExplain(w io.Writer, rows []explainRow, workExceeded bool) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "element\test\tmeasured")
	for _, r := range rows {
		mark := ""
		if r.Blown {
			mark = "\t← budget ran out here"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s%s\n", r.Element, r.Est, r.Measured, mark)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "est = a-priori (free, from index tallies); measured = work actually spent.")
	if workExceeded {
		fmt.Fprintln(w, ">x = lower bound (budget tripped mid-element); — = never reached.")
	}
	return nil
}

// writeBudgetBlow renders the per-element cost trace (pointing at the
// element that ate the budget) then the narrow-it advice. The trace is
// what turns the generic warning into something legible.
func writeBudgetBlow(w io.Writer, timedOut bool, trace []string) error {
	if len(trace) > 0 {
		fmt.Fprintln(w, "cost by element (units spent):")
		for _, l := range trace {
			fmt.Fprintln(w, l)
		}
	}
	fmt.Fprintln(w, "  Narrow the traversal: a kind class (::in.call), a filtered inner\n"+
		"  (:parents(func)), bounded hops ({1,3}), or a tighter scope — or raise --budget.")
	if timedOut {
		_, err := fmt.Fprintln(w, "  (Stopped on the time limit; pass Nops for a reproducible cut.)")
		return err
	}
	return nil
}

// isContainerOf reports whether n is the node its own group is named
// after, rather than something living inside it.
func isContainerOf(n *treeNode, key string) bool {
	switch n.class {
	case "project", "dir", "file":
		return n.addr() == key || (n.class == "project" && n.full == key)
	}
	return false
}

func groupHeader(g *queryGroup) string {
	if g.key == "" {
		return "(project)"
	}
	if g.self != nil && g.self.class == "dir" {
		return g.key + "/"
	}
	return g.key
}

func describeNode(n *treeNode, showConf bool) string {
	switch n.class {
	case "ref":
		t := "::" + n.refDir
		if n.refPos != "" {
			t += "." + n.refPos
		}
		if n.refKind != "" {
			t += "." + n.refKind
		}
		if n.refDataFlow != "" {
			t += "." + n.refDataFlow
		}
		arrow := "←"
		if n.refDir == "out" {
			arrow = "→"
		}
		far := make([]string, 0, len(n.refFar))
		for _, f := range n.refFar {
			far = append(far, f.addr())
		}
		// Edges are name-keyed via the lexical index, so a common name
		// can carry dozens of far ends — enough to bury the rest of the
		// output. Show a few and SAY how many were held back; a silent
		// "…" would read as if that were the whole edge.
		if len(far) > maxFarEnds {
			held := len(far) - maxFarEnds
			far = append(far[:maxFarEnds:maxFarEnds], fmt.Sprintf("(+%d more)", held))
		}
		line := fmt.Sprintf("%s %s %s", t, arrow, strings.Join(far, ", "))
		// What settled the edge: lsp | lexical | unsettled, the conf
		// node_query reports for the same row.
		if showConf && n.refConf != "" {
			line += "  [conf: " + n.refConf + "]"
		}
		return line
	case "fragment":
		return fmt.Sprintf("::grep %q", n.frag.Text)
	case "project", "dir", "file":
		return n.class + " " + n.leaf
	}
	name := n.sym
	if name == "" {
		name = n.leaf
	}
	return n.class + " " + name
}

// nodeSpan renders the source line range. project/dir nodes have no
// span; a one-line node states the single line rather than "7-7".
func nodeSpan(n *treeNode) string {
	if n.class == "project" || n.class == "dir" {
		return ""
	}
	if n.at[0] == n.at[1] {
		return strconv.Itoa(n.at[0])
	}
	return fmt.Sprintf("%d-%d", n.at[0], n.at[1])
}

func summarize(groups []*queryGroup, total, offset, end int) string {
	// "files" is only honest when every group is one; a dir or the
	// project node in the results makes them locations.
	noun := "files"
	for _, g := range groups {
		if g.self != nil && g.self.class != "file" {
			noun = "locations"
			break
		}
	}
	unit := noun
	if len(groups) == 1 {
		unit = strings.TrimSuffix(noun, "s")
	}
	if end-offset < total {
		return fmt.Sprintf("%d %s · showing %d–%d of %d matches — raise --limit or use --offset",
			len(groups), unit, offset+1, end, total)
	}
	return fmt.Sprintf("%d %s · %d matches", len(groups), unit, total)
}

// ----------------------------------------------------------------
// F3: projection & aggregates
// ----------------------------------------------------------------

// aggregateKind recognises a single-field aggregate block: "count",
// "max(length)", or "min(length)". Returns a short tag, or "" if the
// fields are not an aggregate.
func aggregateKind(fields []string) string {
	if len(fields) != 1 {
		return ""
	}
	switch strings.TrimSpace(fields[0]) {
	case "count":
		return "count"
	case "max(length)":
		return "max_length"
	case "min(length)":
		return "min_length"
	}
	return ""
}

// pathChainFor returns the walkPath for a match node, reading through
// reachedVia for far-end rows (the chain is keyed on the end REF node,
// the same way `hop` is read in queryRow).
func pathChainFor(e *engine, n *treeNode) *walkPath {
	if e.pathChain == nil {
		return nil
	}
	if p, ok := e.pathChain[n]; ok {
		return p
	}
	if via, ok := e.reachedVia[n]; ok {
		return e.pathChain[via]
	}
	return nil
}

// renderPathChain renders a walkPath as a human-readable chain string:
// host, then for each ref edge its site and far end, arrow-separated.
func renderPathChain(p *walkPath) string {
	var parts []string
	if p.Host != nil {
		parts = append(parts, p.Host.addr())
	}
	for _, r := range p.Refs {
		parts = append(parts, r.addr()) // site (file@line)
		if len(r.refFar) > 0 {
			parts = append(parts, r.refFar[0].addr())
		}
	}
	return strings.Join(parts, " → ")
}

// fieldValue extracts one named field from a match row. Returns ""
// when the node lacks the field (project/dir has no @, a non-ref has
// no conf, etc.) — the spec says missing fields are empty, not errors.
func fieldValue(e *engine, n *treeNode, field string) string {
	switch field {
	case "node":
		return n.addr()
	case "type":
		if n.class == "ref" {
			return refTypeLabel(n)
		}
		return n.class
	case "@":
		if n.class == "project" || n.class == "dir" {
			return ""
		}
		if n.at[0] == n.at[1] {
			return strconv.Itoa(n.at[0])
		}
		return fmt.Sprintf("%d-%d", n.at[0], n.at[1])
	case "name":
		if n.sym != "" {
			return n.sym
		}
		return n.leaf
	case "path":
		// pathCapture chain takes priority; otherwise the file path.
		if p := pathChainFor(e, n); p != nil {
			return renderPathChain(p)
		}
		return n.file
	case "length":
		if p := pathChainFor(e, n); p != nil {
			return strconv.Itoa(len(p.Refs))
		}
		return ""
	case "line":
		if n.at[0] == 0 {
			return ""
		}
		return strconv.Itoa(n.at[0])
	case "signature":
		return n.genText
	case "conf":
		return n.refConf
	case "kind":
		return n.refKind
	case "site":
		if n.class == "ref" {
			return n.addr()
		}
		return ""
	case "from":
		if n.class == "ref" && n.refDir == "in" {
			far := make([]string, 0, len(n.refFar))
			for _, f := range n.refFar {
				far = append(far, f.addr())
			}
			return strings.Join(far, ", ")
		}
		return ""
	case "to":
		if n.class == "ref" && n.refDir == "out" {
			far := make([]string, 0, len(n.refFar))
			for _, f := range n.refFar {
				far = append(far, f.addr())
			}
			return strings.Join(far, ", ")
		}
		return ""
	case "file":
		return n.file
	default:
		return "" // unknown field: empty
	}
}

// projectedRow builds one JSON-serialisable projection row for a match,
// carrying only the named fields (each as a string; missing = "").
func projectedRow(e *engine, n *treeNode, fields []string) map[string]any {
	m := make(map[string]any, len(fields))
	for _, f := range fields {
		m[f] = fieldValue(e, n, f)
	}
	return m
}

// renderProjectionTSV writes the flat TSV projection: a header line
// with the field names, then one row per match (missing fields are
// empty cells). Replaces the grouped tree for a query with a block.
func renderProjectionTSV(w io.Writer, e *engine, paged []*treeNode, total, offset, end int, workExceeded, timedOut bool, trace []string, fields []string) error {
	// Header
	fmt.Fprintln(w, strings.Join(fields, "\t"))
	for _, n := range paged {
		vals := make([]string, len(fields))
		for i, f := range fields {
			vals[i] = fieldValue(e, n, f)
		}
		fmt.Fprintln(w, strings.Join(vals, "\t"))
	}
	if workExceeded {
		fmt.Fprintf(w, "\nwarning: evaluation stopped at %s — results are INCOMPLETE.\n", budgetLabel(timedOut))
		return writeBudgetBlow(w, timedOut, trace)
	}
	return nil
}

// aggregateRow computes one aggregate value over the full match set.
// Returns a map with a single key: the aggregate name → value string
// (empty when no match carries the relevant data).
func aggregateRow(e *engine, rows []*treeNode, kind string) map[string]any {
	switch kind {
	case "count":
		return map[string]any{"count": strconv.Itoa(len(rows))}
	case "max_length":
		max := 0
		found := false
		for _, n := range rows {
			if p := pathChainFor(e, n); p != nil {
				if !found || len(p.Refs) > max {
					max = len(p.Refs)
					found = true
				}
			}
		}
		if found {
			return map[string]any{"max(length)": strconv.Itoa(max)}
		}
		return map[string]any{"max(length)": ""}
	case "min_length":
		min := 0
		found := false
		for _, n := range rows {
			if p := pathChainFor(e, n); p != nil {
				if !found || len(p.Refs) < min {
					min = len(p.Refs)
					found = true
				}
			}
		}
		if found {
			return map[string]any{"min(length)": strconv.Itoa(min)}
		}
		return map[string]any{"min(length)": ""}
	}
	return map[string]any{}
}

// renderAggregateRow writes the single aggregate row as TSV: header +
// value. An empty value (no match carries length) is an empty cell.
func renderAggregateRow(w io.Writer, e *engine, rows []*treeNode, kind string) error {
	agg := aggregateRow(e, rows, kind)
	var key, val string
	for k, v := range agg {
		key, val = k, v.(string)
	}
	fmt.Fprintln(w, key)
	_, err := fmt.Fprintln(w, val)
	return err
}

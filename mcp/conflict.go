package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iodesystems/poly-lsp-mcp/internal/git"
	"os"
	"sort"
	"strings"

	"github.com/iodesystems/poly-lsp-mcp/symbols"
)

// Merge-conflict awareness.
//
// A conflicted file is the one input where the index is confidently wrong.
// tree-sitter's error recovery walks straight past the markers and produces a
// symbol table in which BOTH sides coexist as peers — measured on a two-line
// conflict, `func Ours` and `func Theirs` both indexed as ordinary top-level
// funcs, at adjacent lines, with nothing marking either. So node_query answers
// about a version of the file that exists in no commit and on no branch, and
// node_edit will happily rewrite a declaration that is half of an unresolved
// choice.
//
// The markers are therefore parsed BEFORE the tree, not derived from it: by
// the time tree-sitter is done the two sides have been flattened into one
// namespace and the information is gone.
const (
	conflictOursMarker  = "<<<<<<<"
	conflictBaseMarker  = "|||||||"
	conflictSplitMarker = "======="
	conflictEndMarker   = ">>>>>>>"
)

// conflictSide is one alternative in a conflict: its lines, the span they
// occupy in the FILE (1-based, inclusive), and the label git wrote on the
// marker — a ref name, a commit hash, or "HEAD".
type conflictSide struct {
	label string
	lines []string
	at    [2]int // 0,0 when the side is empty
}

func (s conflictSide) text() string { return strings.Join(s.lines, "\n") }

// conflictRegion is one `<<<<<<< … ======= … >>>>>>>` block, spanning from
// the opening marker line to the closing one so that replacing the span
// resolves the conflict markers and all.
//
// base is the common ancestor, present only under diff3-style output
// (merge.conflictStyle=diff3), which inserts `||||||| <base>` between the
// sides. It is kept because it is what makes a three-way choice possible;
// without it "accept theirs" is the only honest option a tool can offer
// beyond hand-editing.
type conflictRegion struct {
	at     [2]int
	ours   conflictSide
	theirs conflictSide
	base   *conflictSide
}

// parseConflicts finds every conflict block in a file.
//
// Deliberately textual and forgiving: it keys on the 7-character marker
// prefixes at line start, exactly as git writes them, and ignores anything it
// cannot pair. A stray `=======` in prose (a Markdown rule, an ASCII table) is
// not a conflict unless an opener preceded it, and an opener with no closer is
// dropped rather than swallowing the rest of the file — the failure mode to
// avoid is claiming a conflict that is not there, which would make a clean
// file unreadable.
func parseConflicts(content []byte) []conflictRegion {
	if !strings.Contains(string(content), conflictOursMarker) {
		return nil // the overwhelmingly common case, at one scan
	}
	lines := splitNodeReadLines(content)
	var out []conflictRegion

	for i := 0; i < len(lines); i++ {
		if !isConflictMarker(lines[i], conflictOursMarker) {
			continue
		}
		start := i
		ours := conflictSide{label: markerLabel(lines[i], conflictOursMarker)}
		var base *conflictSide
		var theirs conflictSide
		cur := &ours
		curStart := i + 1
		end := -1

		for j := i + 1; j < len(lines); j++ {
			switch {
			case isConflictMarker(lines[j], conflictOursMarker):
				// A nested opener means the block never closed; abandon this
				// one and let the outer loop restart at the new opener.
				j = len(lines)
			case isConflictMarker(lines[j], conflictBaseMarker):
				closeSide(cur, lines, curStart, j)
				b := conflictSide{label: markerLabel(lines[j], conflictBaseMarker)}
				base, cur, curStart = &b, &b, j+1
			case isConflictMarker(lines[j], conflictSplitMarker):
				closeSide(cur, lines, curStart, j)
				theirs.label = ""
				cur, curStart = &theirs, j+1
			case isConflictMarker(lines[j], conflictEndMarker):
				closeSide(cur, lines, curStart, j)
				theirs.label = markerLabel(lines[j], conflictEndMarker)
				end = j
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			continue // unterminated: not a conflict we can act on
		}
		out = append(out, conflictRegion{
			at:     [2]int{start + 1, end + 1},
			ours:   ours,
			theirs: theirs,
			base:   base,
		})
		i = end
	}
	return out
}

// closeSide records the lines a side occupied, from `from` up to (not
// including) the marker line at `to`. Both indices are 0-based.
func closeSide(s *conflictSide, lines []string, from, to int) {
	if to <= from {
		return // an empty side — one alternative deletes what the other adds
	}
	s.lines = lines[from:to]
	s.at = [2]int{from + 1, to}
}

// isConflictMarker reports whether a line opens/splits/closes a conflict.
// Git writes exactly seven marker characters followed by end-of-line or a
// space and a label; requiring that boundary keeps `========` (a prose rule)
// and `>>>>>>>>` from reading as markers.
func isConflictMarker(line, marker string) bool {
	if !strings.HasPrefix(line, marker) {
		return false
	}
	rest := line[len(marker):]
	return rest == "" || strings.HasPrefix(rest, " ")
}

// markerLabel is the ref/hash git wrote after the marker: "HEAD",
// "feature/x", or "e0cfa59 (feat(worktree): …)".
func markerLabel(line, marker string) string {
	return strings.TrimSpace(strings.TrimPrefix(line, marker))
}

// ---------------------------------------------------------- resolution

// applyConflictAccept resolves every conflict inside the addressed node by
// keeping one side and dropping the markers.
//
// The node can be the whole FILE ("resolve this file the same way
// throughout") or any narrower span, which is what makes a per-region
// decision possible: conflicts rarely all go the same way, and a tool that
// could only do the whole file would be used once and then abandoned for a
// text editor.
//
// Regions are rewritten LAST-FIRST so that each replacement cannot move the
// spans of the ones not yet applied.
func (s *Server) applyConflictAccept(rn *modernNode, side string, opts diagnosticOptions) ([]Content, bool, error) {
	want, err := normalizeConflictSide(side)
	if err != nil {
		return nil, true, err
	}
	abs, err := s.resolveFileArg(rn.file)
	if err != nil {
		return nil, true, err
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", rn.file, err)
	}
	all := parseConflicts(content)
	if len(all) == 0 {
		return nil, true, fmt.Errorf("%s has no merge conflict to accept — it holds no <<<<<<< markers", rn.file)
	}
	lo, hi := 1, len(splitNodeReadLines(content))
	if !rn.wholeFile() {
		lo, hi = rn.decl.StartLine, rn.decl.EndLine
	}
	var in []conflictRegion
	for _, c := range all {
		if c.at[0] >= lo && c.at[1] <= hi {
			in = append(in, c)
		}
	}
	if len(in) == 0 {
		return nil, true, fmt.Errorf(
			"no conflict lies inside %s (lines %d-%d); the file's conflicts are at %s — address one of those, or the file",
			rn.addr, lo, hi, conflictSpans(all))
	}

	lines := splitNodeReadLines(content)
	for i := len(in) - 1; i >= 0; i-- {
		c := in[i]
		keep := c.ours
		if want == "theirs" {
			keep = c.theirs
		}
		// c.at is 1-based inclusive over marker lines; replace the whole
		// block, which is what drops the markers with it.
		tail := append([]string{}, lines[c.at[1]:]...)
		lines = append(lines[:c.at[0]-1], append(append([]string{}, keep.lines...), tail...)...)
	}
	out := strings.Join(lines, "\n")
	if endsWithNewline(content) && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	c, isErr, err := s.applyWholeFileWrite(rn.file, out, opts)
	if isErr || err != nil {
		return c, isErr, err
	}
	// Resolving the TEXT does not resolve the MERGE: git still has the
	// conflict staged, so `git status` keeps calling the file unmerged and
	// the merge stays blocked. Staging is not this tool's call to make —
	// it is outward-facing git state — but finishing silently would leave a
	// caller believing the job is done. Say what is left.
	left := len(all) - len(in)
	return withNote(c, resolvedNote(rn.file, len(in), left)), false, nil
}

// resolvedNote states what was resolved and what the caller still owes git.
func resolvedNote(file string, done, left int) string {
	n := fmt.Sprintf("resolved %d conflict(s) in %s", done, file)
	if left > 0 {
		n += fmt.Sprintf("; %d still unresolved in this file", left)
		return n
	}
	return n + " — the FILE is clean but git still has it staged as unmerged; `git add " + file + "` to finish the merge"
}

// withNote folds a note into an already-rendered JSON tool result.
func withNote(c []Content, note string) []Content {
	if len(c) == 0 {
		return c
	}
	var m map[string]any
	if json.Unmarshal([]byte(c[0].Text), &m) != nil {
		return c
	}
	if prev, ok := m["note"].(string); ok && prev != "" {
		m["note"] = note + ". " + prev
	} else {
		m["note"] = note
	}
	return jsonContent(m)
}

// normalizeConflictSide maps the spellings a caller reaches for onto the two
// real answers. "mine"/"ours" are the same side; both are accepted because
// git says "ours" and humans say "mine".
func normalizeConflictSide(side string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(side)) {
	case "mine", "ours", "head":
		return "ours", nil
	case "theirs", "incoming":
		return "theirs", nil
	}
	return "", fmt.Errorf("accept must be \"mine\" (a.k.a. ours) or \"theirs\"; got %q", side)
}

// conflictSpans lists a file's conflicts as addresses, so the error that says
// "not in range" also says what IS in range.
func conflictSpans(cs []conflictRegion) string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, fmt.Sprintf("@%d-%d", c.at[0], c.at[1]))
	}
	return strings.Join(out, ", ")
}

// ------------------------------------------------- conflict as nodes

// parseConflictElement parses ::conflict / ::mine / ::theirs / ::base.
//
// Like ::comment and ::body these take no kind, id or attribute — they ARE
// the region and its sides — but they accept trailing filter pseudos, so
// `::theirs:contains('panic')` works.
func (p *modSelParser) parseConflictElement(name string) (selCompound, error) {
	comp := selCompound{isConflict: true, class: name}
	if name != "conflict" {
		comp.conflictSide = name
	}
	for {
		switch p.peek() {
		case ':':
			if p.peekIsPseudoElement() {
				return comp, nil // chained: ::mine::grep is a new element
			}
			if err := p.parsePseudo(&comp); err != nil {
				return comp, err
			}
		case '.', '#', '[':
			return comp, fmt.Errorf("::%s has no kind, id or attr — it IS the conflict %s; filter it with :contains('…')",
				name, map[bool]string{true: "region", false: "side"}[name == "conflict"])
		default:
			return comp, nil
		}
	}
}

// conflictMatches materializes conflict nodes.
//
// Two shapes, keyed by what was asked for:
//
//   - `::conflict` on a FILE yields ONE NODE PER REGION — a file can have
//     many, and collapsing them would make per-region resolution
//     unaddressable, which is the thing that matters most (conflicts rarely
//     all go the same way).
//   - `::mine` / `::theirs` / `::base` yield that side. Written against a
//     conflict node they read it directly; written against a FILE they imply
//     the region, so `path=f.go ::theirs` is every incoming side in the file
//     without naming each block first.
func (e *engine) conflictMatches(hosts map[*treeNode]bool, comp *selCompound, relaxed bool) map[*treeNode]bool {
	out := map[*treeNode]bool{}
	for _, h := range ordered(hosts) {
		for _, g := range e.conflictNodesOf(h, comp.conflictSide) {
			for n := range e.selectOrdered(map[*treeNode]bool{g: true}, comp, relaxed) {
				out[n] = true
			}
		}
	}
	return out
}

// conflictNodesOf returns the conflict nodes a host yields. side == "" asks
// for the regions themselves.
func (e *engine) conflictNodesOf(h *treeNode, side string) []*treeNode {
	if h.class == "conflict" {
		if side == "" || h.conflict == nil {
			return nil // a region has no nested regions
		}
		if s := sideOf(h.conflict, side); s != nil {
			return []*treeNode{e.conflictSideNode(h, side, *s)}
		}
		return nil
	}
	if h.class != "file" {
		return nil
	}
	content, err := os.ReadFile(h.abs)
	if err != nil {
		return nil
	}
	regions := parseConflicts(content)
	out := make([]*treeNode, 0, len(regions))
	for i := range regions {
		r := regions[i]
		region := &treeNode{
			class: "conflict",
			file:  h.file, abs: h.abs, at: r.at,
			parent: h, depth: h.depth + 1,
			fileOrd: h.fileOrd, symOrd: h.symOrd,
			genText:  conflictText(content, r),
			conflict: &r,
		}
		if side == "" {
			out = append(out, region)
			continue
		}
		if s := sideOf(&r, side); s != nil {
			out = append(out, e.conflictSideNode(region, side, *s))
		}
	}
	return out
}

// conflictSideNode builds the node for one side of a region.
//
// An EMPTY side (one alternative deletes what the other adds) still gets a
// node, spanning the marker it sits between. "this side is empty" is a real
// answer to "what does theirs say here", and returning nothing instead would
// read as "there is no conflict".
func (e *engine) conflictSideNode(region *treeNode, side string, s conflictSide) *treeNode {
	at := s.at
	if at[0] == 0 { // empty side: pin it inside the region so the span is valid
		at = [2]int{region.at[0], region.at[0]}
	}
	return &treeNode{
		class: side,
		file:  region.file, abs: region.abs, at: at,
		parent: region, depth: region.depth + 1,
		fileOrd: region.fileOrd, symOrd: region.symOrd,
		genText:       s.text(),
		conflictLabel: s.label,
	}
}

// loadSideSymbols hangs the symbols a side declares in its own
// conflict region off the side node, parsed from the side's
// whole-file reconstruction. A fragment alone often does not parse;
// the whole file with this side winning every conflict is exactly
// what git would write, and ParsesCleanly gates trust in it: an
// unparseable reconstruction yields no children, mirroring
// sideSymbols. Only symbols whose declaration starts inside THIS
// region's side (in reconstruction coordinates) are minted —
// common code outside the markers is in neither side, and a symbol
// starting in one region must not be re-minted under another.
// Nesting and outline-skip classes mirror loadFileSymbols; dedup is
// by (side, symbol path), first occurrence wins. Each child carries
// reconAt (reconstruction span) and at (its reconSpanToDisk span),
// so addr() can render the side-tagged address and a later read can
// tell the two coordinate systems apart.
func (e *engine) loadSideSymbols(n *treeNode) {
	side := n.class
	if side != "mine" && side != "theirs" && side != "base" {
		return
	}
	if n.parent == nil || n.parent.conflict == nil || n.abs == "" {
		return
	}
	region := n.parent.conflict
	read := e.readFile
	if read == nil {
		read = os.ReadFile
	}
	content, err := read(n.abs)
	if err != nil {
		return
	}
	regions := parseConflicts(content)
	layouts, ok := reconLayout(regions, side)
	if !ok {
		return
	}
	var layout *reconRegionLayout
	for i := range layouts {
		if layouts[i].disk == region.at {
			layout = &layouts[i]
			break
		}
	}
	if layout == nil || layout.recon[0] > layout.recon[1] {
		return // region not found, or this side is empty
	}
	lang := e.s.languageForFile(n.abs)
	if lang == "" {
		return
	}
	rebuilt := sideContent(content, side)
	if !symbols.ParsesCleanly(lang, rebuilt) {
		return
	}
	syms, ok := e.s.symCache.Get(lang, rebuilt)
	if !ok {
		var err error
		syms, err = symbols.FileSymbols(lang, rebuilt)
		if err != nil {
			return
		}
		e.s.symCache.Put(lang, rebuilt, syms)
	}
	if len(syms) == 0 {
		return
	}
	bySym := make(map[string]*treeNode, len(syms))
	if e.sideSymSeen == nil {
		e.sideSymSeen = make(map[string]bool)
	}
	for i, sym := range syms {
		if outlineSkipClasses[sym.Class] {
			continue
		}
		if sym.DeclStartLine < layout.recon[0] || sym.DeclStartLine > layout.recon[1] {
			continue
		}
		// Dedup is per (side, symbol path) across the whole file, not
		// per region: the same name declared in two regions of one
		// side mints exactly one child, at its first occurrence in
		// region (source) order. The parser disambiguates same-named
		// siblings in the reconstruction as Dup[1]/Dup[2], so the
		// dedup key (and the minted address) normalizes the [n]
		// suffix away: after dedup the name is unique on this side.
		normSym := normalizeSideSymPath(sym.Sym)
		seenKey := side + "\x00" + normSym
		if e.sideSymSeen[seenKey] {
			continue
		}
		e.sideSymSeen[seenKey] = true
		at := [2]int{sym.DeclStartLine, sym.DeclEndLine}
		if disk, ok := reconSpanToDisk(regions, side, sym.DeclStartLine, sym.DeclEndLine); ok {
			at = disk
		}
		parent := n
		if j := strings.LastIndex(normSym, "."); j >= 0 {
			if p, ok := bySym[normSym[:j]]; ok {
				parent = p
			}
		}
		child := &treeNode{
			class:     sym.Class,
			leaf:      lastSeg(normSym),
			full:      normSym,
			alias:     sym.Alias,
			commentAt: [2]int{sym.CommentStartLine, sym.CommentEndLine},
			bodyAt:    sym.BodyStartLine,
			nameAt:    [2]int{sym.NameStartLine, sym.NameStartCol},
			file:      n.file,
			sym:       normSym,
			at:        at,
			reconAt:   [2]int{sym.DeclStartLine, sym.DeclEndLine},
			sideTag:   side,
			parent:    parent,
			depth:     parent.depth + 1,
			abs:       n.abs,
			fileOrd:   n.fileOrd,
			symOrd:    i + 1,
		}
		bySym[normSym] = child
		parent.children = append(parent.children, child)
	}
}

// normalizeSideSymPath strips the parser's "[n]" disambiguation suffix
// from each dotted segment (Dup[1] -> Dup), keeping anonymous "[n]"
// segments as-is. Side symbols dedup on the normalized path.
func normalizeSideSymPath(sym string) string {
	segs := strings.Split(sym, ".")
	for i, seg := range segs {
		if name, _ := parseSeg(seg); name != "" {
			segs[i] = name
		}
	}
	return strings.Join(segs, ".")
}

// sideOf maps a selector name onto the region's side. "mine" is git's "ours".
func sideOf(r *conflictRegion, side string) *conflictSide {
	switch side {
	case "mine":
		return &r.ours
	case "theirs":
		return &r.theirs
	case "base":
		return r.base // nil unless diff3 wrote one
	}
	return nil
}

// conflictText is the region's source, markers included, so a ::conflict node
// reads back byte-for-byte what node_edit would replace.
func conflictText(content []byte, r conflictRegion) string {
	lines := splitNodeReadLines(content)
	if r.at[0] < 1 || r.at[1] > len(lines) {
		return ""
	}
	return strings.Join(lines[r.at[0]-1:r.at[1]], "\n")
}

// ------------------------------------------------- chimera protection

// conflictOverlap returns the conflict regions an arbitrary span straddles.
//
// This is the sharp edge of an unresolved merge. tree-sitter recovers past
// the markers, so it happily builds symbols out of BOTH sides at once:
// measured on a conflict opening in one function and closing in another, the
// index reported `func B[1]` spanning ours' header, a `=======` marker, and
// theirs' tail — a declaration from no commit and no branch, and not valid
// source in any of them.
//
// Reading one is merely misleading. EDITING one writes across a marker and
// corrupts the merge itself, which is why node_edit refuses rather than
// warns: there is no correct oldText for a span that is half of each side.
func conflictOverlap(content []byte, from, to int) []conflictRegion {
	var out []conflictRegion
	for _, c := range parseConflicts(content) {
		// Straddling, not containing: a node that WRAPS whole conflicts
		// (a function holding a conflicted statement, or the file) is a
		// legitimate target — accept: and a whole-node rewrite both work on
		// it. What cannot be edited is a span that starts or ends INSIDE a
		// region, because that span is part-ours-part-theirs.
		startsInside := from > c.at[0] && from <= c.at[1]
		endsInside := to >= c.at[0] && to < c.at[1]
		if startsInside || endsInside {
			out = append(out, c)
		}
	}
	return out
}

// conflictChimeraErr explains a refused edit and names every way forward.
func conflictChimeraErr(file, addr string, from, to int, cs []conflictRegion) error {
	return fmt.Errorf(
		"%s (lines %d-%d) straddles an unresolved merge conflict at %s, so its text is part MINE and part THEIRS — "+
			"a declaration that exists on neither side. Editing it would write across the markers and corrupt the merge. "+
			"Resolve first: node_edit(node:%q, accept:\"mine\"|\"theirs\"), or read the versions apart with ::mine / ::theirs",
		addr, from, to, conflictSpans(cs), conflictAddr(file, cs[0]))
}

// conflictAddr is a region's span address, file included so the suggestion
// is runnable as printed.
func conflictAddr(file string, c conflictRegion) string {
	return fmt.Sprintf("%s@%d-%d", file, c.at[0], c.at[1])
}

// ------------------------------------------------- two-version reconstruction

// sideContent rebuilds the WHOLE FILE as it would read if `side` won every
// conflict in it.
//
// Whole file, not the region's lines: a side taken alone is usually a
// syntactic fragment — a conflict that opens in one function and closes in
// another leaves each side holding half a declaration — while the file WITH
// that side is exactly what git would write on `--ours`/`--theirs`, and
// parses. That is the difference between a version and a snippet.
//
// Every region resolves the same way, because a partial reconstruction is
// not a version of anything: it is a fourth file, which is the problem being
// fixed rather than a new flavour of it.
func sideContent(content []byte, side string) []byte {
	regions := parseConflicts(content)
	if len(regions) == 0 {
		return content
	}
	lines := splitNodeReadLines(content)
	for i := len(regions) - 1; i >= 0; i-- {
		r := regions[i]
		keep := r.ours
		switch side {
		case "theirs":
			keep = r.theirs
		case "base":
			if r.base == nil {
				keep = conflictSide{} // no ancestor recorded: the side is empty
			} else {
				keep = *r.base
			}
		}
		tail := append([]string{}, lines[r.at[1]:]...)
		lines = append(lines[:r.at[0]-1], append(append([]string{}, keep.lines...), tail...)...)
	}
	out := strings.Join(lines, "\n")
	if endsWithNewline(content) && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return []byte(out)
}

// ------------------------------------------------- side-tagged addressing

// parseSideAddr splits "<file>::mine|theirs|base#<sym>" or
// "<file>::<side>@<start>[-<end>]" into its parts. ok is false for any
// other address, including a bare "::mine" selector (no #/@ tail).
func parseSideAddr(node string) (file, side, rest string, ok bool) {
	for i := 0; i+1 < len(node); i++ {
		if node[i] != ':' || node[i+1] != ':' {
			continue
		}
		tail := node[i+2:]
		for _, s := range []string{"mine", "theirs", "base"} {
			if strings.HasPrefix(tail, s) && len(tail) > len(s) && (tail[len(s)] == '#' || tail[len(s)] == '@') {
				return node[:i], s, tail[len(s):], true
			}
		}
	}
	return "", "", "", false
}

// resolveSideAddr resolves a side-tagged address against the side's
// whole-file reconstruction. "#<sym>" addresses by symbol path (first
// declaration inside a conflict region wins, mirroring the side tree);
// "@<start>-<end>" addresses by DISK span, mapped back to recon.
func (s *Server) resolveSideAddr(file, side, rest string) (*modernNode, error) {
	if strings.HasPrefix(rest, "#") {
		return s.resolveSideSymbolAddr(file, side, rest[1:])
	}
	if strings.HasPrefix(rest, "@") {
		parts := strings.Split(strings.TrimPrefix(rest, "@"), "-")
		if len(parts) == 1 {
			parts = append(parts, parts[0])
		}
		if len(parts) != 2 {
			return nil, fmt.Errorf("bad side range %q: want ::%s@<start>-<end>", rest, side)
		}
		return s.resolveSideRangeAddr(file, side, parts[0], parts[1])
	}
	return nil, fmt.Errorf("side address %s::%s%s needs #<symbol> or @<start>-<end>", file, side, rest)
}

func (s *Server) resolveSideSymbolAddr(file, side, symPath string) (*modernNode, error) {
	if symPath == "" {
		return nil, fmt.Errorf("%s::%s# needs a symbol name", file, side)
	}
	abs, err := s.resolveFileArg(file)
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	regions := parseConflicts(content)
	if len(regions) == 0 {
		return nil, fmt.Errorf("%s has no merge conflict, so %s::%s#%s names no side", file, file, side, symPath)
	}
	layouts, ok := reconLayout(regions, side)
	if !ok {
		return nil, fmt.Errorf("cannot map %s::%s#%s: malformed conflict regions", file, side, symPath)
	}
	rebuilt := sideContent(content, side)
	lang := s.languageForFile(abs)
	if lang == "" || !symbols.ParsesCleanly(lang, rebuilt) {
		return nil, fmt.Errorf("%s::%s#%s cannot be resolved: the %s reconstruction does not parse cleanly, so its symbols are not trusted", file, side, symPath, side)
	}
	syms, err := symbols.FileSymbols(lang, rebuilt)
	if err != nil {
		return nil, fmt.Errorf("no symbol tree for the %s reconstruction of %s: %w", side, file, err)
	}
	for _, sym := range syms {
		if !classicSymMatch(symPath, sym.Sym) {
			continue
		}
		inside := false
		for _, l := range layouts {
			if sym.DeclStartLine >= l.recon[0] && sym.DeclStartLine <= l.recon[1] {
				inside = true
				break
			}
		}
		if !inside {
			continue // common code outside the conflicts is in neither side
		}
		disk := [2]int{sym.DeclStartLine, sym.DeclEndLine}
		if d, ok := reconSpanToDisk(regions, side, sym.DeclStartLine, sym.DeclEndLine); ok {
			disk = d
		}
		return &modernNode{
			class: sym.Class, file: file, sym: sym.Sym,
			addr: fmt.Sprintf("%s::%s#%s", file, side, sym.Sym), exists: true,
			sideTag: side, diskAt: disk,
			decl: rangeArgs{File: file, StartLine: sym.DeclStartLine, StartCol: sym.DeclStartCol, EndLine: sym.DeclEndLine, EndCol: sym.DeclEndCol},
			name: rangeArgs{File: file, StartLine: sym.NameStartLine, StartCol: sym.NameStartCol, EndLine: sym.NameEndLine, EndCol: sym.NameEndCol},
		}, nil
	}
	return nil, fmt.Errorf("no symbol %q in the %s side of %s", symPath, side, file)
}

func (s *Server) resolveSideRangeAddr(file, side, startStr, endStr string) (*modernNode, error) {
	abs, err := s.resolveFileArg(file)
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	regions := parseConflicts(content)
	if len(regions) == 0 {
		return nil, fmt.Errorf("%s has no merge conflict, so %s::%s@%s-%s names no side", file, file, side, startStr, endStr)
	}
	var start, end int
	if _, err := fmt.Sscanf(startStr, "%d", &start); err != nil {
		return nil, fmt.Errorf("bad side range %s::%s@%s-%s", file, side, startStr, endStr)
	}
	if _, err := fmt.Sscanf(endStr, "%d", &end); err != nil {
		return nil, fmt.Errorf("bad side range %s::%s@%s-%s", file, side, startStr, endStr)
	}
	rs, ok1 := diskLineToRecon(regions, side, start)
	re, ok2 := diskLineToRecon(regions, side, end)
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("%s::%s@%d-%d does not lie on the %s side of %s (a marker or another side's line)", file, side, start, end, side, file)
	}
	addr := fmt.Sprintf("%s::%s@%d", file, side, start)
	if endStr != startStr {
		addr = fmt.Sprintf("%s::%s@%d-%d", file, side, start, end)
	}
	// EndCol from the reconstruction's last line of the span.
	rebuilt := sideContent(content, side)
	lines := splitNodeReadLines(rebuilt)
	endCol := 1
	if re >= 1 && re <= len(lines) {
		endCol = len(lines[re-1]) + 1
	}
	return &modernNode{
		class: "ref", file: file, addr: addr, exists: true,
		sideTag: side, diskAt: [2]int{start, end},
		decl: rangeArgs{File: file, StartLine: rs, StartCol: 1, EndLine: re, EndCol: endCol},
		name: rangeArgs{File: file, StartLine: rs, StartCol: 1, EndLine: re, EndCol: endCol},
	}, nil
}

// readSideNode serves a side-tagged node_read: text from the
// reconstruction (rn.decl is in recon coordinates), "@" the disk span.
func (s *Server) readSideNode(rn *modernNode) ([]Content, bool, error) {
	abs, err := s.resolveFileArg(rn.file)
	if err != nil {
		return nil, true, err
	}
	if cancel, note := s.fileAccessGuard("read", rn.file); cancel {
		return HookBlockedResult(note), false, nil
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", rn.file, err)
	}
	text, err := readRangeText(sideContent(content, rn.sideTag), rn.decl)
	if err != nil {
		return nil, true, err
	}
	if len(text) > maxNodeReadBytes {
		return nil, true, fmt.Errorf("declaration too large to return whole (%d bytes, limit %d)", len(text), maxNodeReadBytes)
	}
	at := rn.diskAt
	if at == [2]int{} {
		at = [2]int{rn.decl.StartLine, rn.decl.EndLine}
	}
	return jsonContent(map[string]any{
		"node": rn.addr, "file": rn.file, "type": rn.class,
		"@": []int{at[0], at[1]}, "text": text,
		"note": fmt.Sprintf("text is from the %s reconstruction of %s; @ is its on-disk span, which still holds the conflict markers", rn.sideTag, rn.file),
	}), false, nil
}

// sideAddrRefusal is the legacy-surface refusal: a side tag names
// reconstructed coordinates, never disk bytes.
func (s *Server) sideAddrRefusal(node, file, side string) error {
	msg := fmt.Sprintf("%s is a %s-side address: its coordinates are in the %s reconstruction, not in the file on disk, so it cannot be resolved against disk bytes. Read it with node_read; to edit, resolve the conflict first", node, side, side)
	if abs, err := s.resolveFileArg(file); err == nil {
		if content, err := os.ReadFile(abs); err == nil {
			if regions := parseConflicts(content); len(regions) > 0 {
				msg += fmt.Sprintf(" (conflicts at %s) with node_edit(node:%q, accept:\"mine\"|\"theirs\")", conflictSpans(regions), conflictAddr(file, regions[0]))
			}
		}
	}
	return errors.New(msg)
}

// sideTaggedEditErr refuses every node_edit op on a side-tagged address,
// before any write: editing recon coordinates onto disk bytes is the
// silent-wrong-address failure this address form exists to prevent.
func (s *Server) sideTaggedEditErr(rn *modernNode) error {
	return s.sideAddrRefusal(rn.addr, rn.file, rn.sideTag)
}

// ------------------------------------------------- recon <-> disk span map
//
// sideContent replaces each region's disk span [at[0], at[1]] with the
// chosen side's lines. Lines outside regions are identical in both files,
// so the recon<->disk map is piecewise: outside a region it is a shift by
// the cumulative (sideLen - diskLen) of all preceding regions; inside a
// region a recon line maps to the same side line on disk. Markers and the
// other sides have no recon counterpart, and an empty side has no recon
// lines inside its region at all.
//
// Regions must be ordered by disk position, as parseConflicts returns
// them (non-overlapping). All lines are 1-based and inclusive, matching
// conflictRegion.at / conflictSide.at. Callers must pass the same side
// name sideContent accepts: "mine", "theirs" or "base" (a "base" with no
// diff3 ancestor is an empty side, as in sideContent).

// reconRegionLayout is one region's coordinates in both files.
type reconRegionLayout struct {
	region    conflictRegion
	disk      [2]int // region.at, 1-based inclusive
	recon     [2]int // side's lines in the reconstruction; recon[0] > recon[1] when empty
	side      conflictSide
	diskDelta int // len(side.lines) - disk length, added after this region
}

// sideForLayout returns the side a reconstruction of `side` keeps for r.
// A missing diff3 base is the empty side, mirroring sideContent.
func sideForLayout(r *conflictRegion, side string) (conflictSide, bool) {
	switch side {
	case "mine":
		return r.ours, true
	case "theirs":
		return r.theirs, true
	case "base":
		if r.base == nil {
			return conflictSide{}, true
		}
		return *r.base, true
	}
	return conflictSide{}, false
}

// reconLayout lays regions out in recon coordinates, in disk order.
func reconLayout(regions []conflictRegion, side string) ([]reconRegionLayout, bool) {
	layouts := make([]reconRegionLayout, 0, len(regions))
	delta := 0 // reconLine - diskLine for lines before the next region
	for i := range regions {
		s, ok := sideForLayout(&regions[i], side)
		if !ok {
			return nil, false
		}
		diskLen := regions[i].at[1] - regions[i].at[0] + 1
		if diskLen < 1 {
			return nil, false // malformed region: no marker span to replace
		}
		r0 := regions[i].at[0] + delta
		recon := [2]int{r0, r0 + len(s.lines) - 1} // empty side: r0-1 < r0
		layouts = append(layouts, reconRegionLayout{
			region: regions[i], disk: regions[i].at, recon: recon, side: s,
			diskDelta: len(s.lines) - diskLen,
		})
		delta += len(s.lines) - diskLen
	}
	return layouts, true
}

// reconLineToDisk maps one 1-based recon line to its 1-based disk line.
// ok is false for a non-positive line, an unknown side, or a malformed
// region list. Every valid recon line maps: outside regions by the
// cumulative delta, inside a region onto the chosen side's disk line.
func reconLineToDisk(regions []conflictRegion, side string, reconLine int) (int, bool) {
	if reconLine < 1 {
		return 0, false
	}
	layouts, ok := reconLayout(regions, side)
	if !ok {
		return 0, false
	}
	delta := 0
	for _, l := range layouts {
		if reconLine >= l.recon[0] && reconLine <= l.recon[1] {
			return l.side.at[0] + (reconLine - l.recon[0]), true
		}
		if reconLine < l.recon[0] {
			// Before this region (recon[0] is where its side starts);
			// all preceding regions' deltas apply.
			return reconLine - delta, true
		}
		delta += l.diskDelta
	}
	return reconLine - delta, true
}

// diskLineToRecon is the inverse of reconLineToDisk: one 1-based disk
// line to its 1-based recon line. ok is false for a non-positive line,
// an unknown side, a malformed region list, or a disk line with no recon
// counterpart — a marker, or a line belonging to another side.
func diskLineToRecon(regions []conflictRegion, side string, diskLine int) (int, bool) {
	if diskLine < 1 {
		return 0, false
	}
	layouts, ok := reconLayout(regions, side)
	if !ok {
		return 0, false
	}
	delta := 0
	for _, l := range layouts {
		if diskLine >= l.disk[0] && diskLine <= l.disk[1] {
			if len(l.side.lines) == 0 || diskLine < l.side.at[0] || diskLine > l.side.at[1] {
				return 0, false
			}
			return l.recon[0] + (diskLine - l.side.at[0]), true
		}
		if diskLine < l.disk[0] {
			return diskLine + delta, true
		}
		delta += l.diskDelta
	}
	return diskLine + delta, true
}

// reconSpanToDisk maps a 1-based inclusive recon span to a 1-based
// inclusive disk span.
//
// A span wholly inside one region maps onto that side's disk lines (the
// whole side.at when it covers the whole side). A span touching more
// than one region returns the outer disk range covering all of them —
// the mapped endpoints expanded to the first touched region's opening
// marker and the last touched region's closing marker — because no
// single side span exists for it.
// A span touching one region but extending past it, or no region at
// all, maps its endpoints through reconLineToDisk, which already
// includes that region's disk span between the mapped endpoints. ok is
// false for an inverted span, a non-positive start, or an unmappable
// endpoint.
func reconSpanToDisk(regions []conflictRegion, side string, start, end int) ([2]int, bool) {
	if start < 1 || end < start {
		return [2]int{}, false
	}
	layouts, ok := reconLayout(regions, side)
	if !ok {
		return [2]int{}, false
	}
	var touched []reconRegionLayout
	for _, l := range layouts {
		if start <= l.recon[1] && end >= l.recon[0] && l.recon[0] <= l.recon[1] {
			touched = append(touched, l)
		}
	}
	d0, ok1 := reconLineToDisk(regions, side, start)
	d1, ok2 := reconLineToDisk(regions, side, end)
	if !ok1 || !ok2 {
		return [2]int{}, false
	}
	if len(touched) > 1 {
		// Outer range: the mapped endpoints plus every touched region's
		// full disk span, so a symbol extending past a region keeps its
		// ends while the markers between regions are covered too.
		if touched[0].disk[0] < d0 {
			d0 = touched[0].disk[0]
		}
		if touched[len(touched)-1].disk[1] > d1 {
			d1 = touched[len(touched)-1].disk[1]
		}
	}
	return [2]int{d0, d1}, true
}

// sideParse is one reconstructed version and whether it can be trusted as a
// parse tree.
type sideParse struct {
	content []byte
	clean   bool
}

// reconstructSides builds both versions and reports whether each parses.
// BEST EFFORT: a side that parses is usable even if the other does not, which
// is the common case when one branch is mid-edit.
func (s *Server) reconstructSides(file string, content []byte) (ours, theirs sideParse) {
	lang := s.languageForFile(file)
	ours.content = sideContent(content, "mine")
	theirs.content = sideContent(content, "theirs")
	ours.clean = symbols.ParsesCleanly(lang, ours.content)
	theirs.clean = symbols.ParsesCleanly(lang, theirs.content)
	return ours, theirs
}

// conflictView is what a caller is told about a region: the versions when
// they can be parsed, and a DIFF when they cannot.
type conflictView struct {
	MineParses   bool   `json:"mineParses"`
	TheirsParses bool   `json:"theirsParses"`
	Diff         string `json:"diff,omitempty"`
	Note         string `json:"note,omitempty"`
}

// viewOf decides how to present a conflict.
//
// When at least one side reconstructs into parseable source, the structural
// view is meaningful and the caller gets it. When NEITHER does — a conflict
// inside a string literal, a half-written branch, a language with no grammar
// — there is no honest tree to show, and a structural answer would be
// invented. Fall back to what is always true: the two texts, and their
// difference.
func (s *Server) viewOf(file string, content []byte, r conflictRegion) conflictView {
	ours, theirs := s.reconstructSides(file, content)
	v := conflictView{MineParses: ours.clean, TheirsParses: theirs.clean}
	if ours.clean || theirs.clean {
		if !ours.clean {
			v.Note = "mine does not parse — treat its symbols as unreliable"
		} else if !theirs.clean {
			v.Note = "theirs does not parse — treat its symbols as unreliable"
		}
		return v
	}
	v.Diff = lineDiff(r.ours.lines, r.theirs.lines)
	v.Note = "neither side reconstructs into parseable source, so this is shown as TEXT: no symbol view of this conflict would be real"
	return v
}

// lineDiff renders a minimal line diff of two blocks: "-" is mine, "+" is
// theirs, " " is common. Longest-common-subsequence, so unchanged lines stay
// unchanged instead of the whole block reading as replaced.
func lineDiff(mine, theirs []string) string {
	n, m := len(mine), len(theirs)
	// lcs[i][j] = length of the LCS of mine[i:] and theirs[j:]
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if mine[i] == theirs[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var b strings.Builder
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case mine[i] == theirs[j]:
			fmt.Fprintf(&b, "  %s\n", mine[i])
			i, j = i+1, j+1
		case lcs[i+1][j] >= lcs[i][j+1]:
			fmt.Fprintf(&b, "- %s\n", mine[i])
			i++
		default:
			fmt.Fprintf(&b, "+ %s\n", theirs[j])
			j++
		}
	}
	for ; i < n; i++ {
		fmt.Fprintf(&b, "- %s\n", mine[i])
	}
	for ; j < m; j++ {
		fmt.Fprintf(&b, "+ %s\n", theirs[j])
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// ------------------------------------------------- warning on read/query

// maxNamedConflictFiles bounds the names in a warning. A note that lists
// twenty files is a result set wearing a warning's clothes, and callers learn
// to skip it.
const maxNamedConflictFiles = 3

// conflictWarning reports that returned rows come from files with unresolved
// conflicts.
//
// It no longer names straddling rows: dropConflictChimeras removes them
// before this runs, and the withheld-count note explains that separately.
// What is left to warn about is subtler and still real — a declaration that
// merely CONTAINS a conflict is listed, is genuine, and has a different body
// depending on the side.
//
// Scoped to the files actually in the result rather than the workspace: it
// costs one read per distinct file in the page (bounded by limit), the scan
// short-circuits on a single Contains for the overwhelmingly common clean
// case, and — more importantly — a warning about a file nobody asked about is
// noise, while one about the symbols just handed back is the answer.
//
// This is the poll-shaped substitute for a server→client event. It arrives
// late (on the next query rather than when the conflict appears) but it needs
// no push channel, and it is right where the damage would otherwise be done:
// attached to the symbols a caller is about to act on.
func (s *Server) conflictWarning(rows []*treeNode) string {
	seen := map[string][]conflictRegion{}
	var files []string
	for _, n := range rows {
		if n.file == "" || n.abs == "" {
			continue
		}
		cs, ok := seen[n.file]
		if !ok {
			content, err := os.ReadFile(n.abs)
			if err != nil {
				seen[n.file] = nil
				continue
			}
			cs = parseConflicts(content)
			seen[n.file] = cs
			if len(cs) > 0 {
				files = append(files, n.file)
			}
		}
	}
	if len(files) == 0 {
		return ""
	}
	sort.Strings(files)
	named := files
	extra := ""
	if len(named) > maxNamedConflictFiles {
		named, extra = named[:maxNamedConflictFiles], fmt.Sprintf(" (+%d more)", len(files)-maxNamedConflictFiles)
	}
	msg := fmt.Sprintf(
		"UNRESOLVED merge conflict in %s%s — tree-sitter recovers past the markers, so symbols from these files can combine BOTH sides. "+
			"`#'%s'::conflict` shows the regions; node_edit accept:\"mine\"|\"theirs\" resolves them",
		strings.Join(named, ", "), extra, files[0])
	return msg
}

// straddlesAny reports whether a span starts or ends inside any region.
func straddlesAny(cs []conflictRegion, from, to int) bool {
	for _, c := range cs {
		if (from > c.at[0] && from <= c.at[1]) || (to >= c.at[0] && to < c.at[1]) {
			return true
		}
	}
	return false
}

// ------------------------------------------------- unsolicited notice

// noteConflictTransition tells the client when a watched file GAINS or LOSES
// conflict markers.
//
// On the transition only. A conflicted file is saved many times while it is
// being resolved, and re-announcing on every write would train a reader to
// ignore the one message that mattered — the first.
//
// Fired from the watcher goroutine; Server.send takes writeMu, so this cannot
// interleave with a tool response on the same stdout.
func (s *Server) noteConflictTransition(path string, content []byte) {
	s.rootMu.RLock()
	root := s.root
	s.rootMu.RUnlock()
	rel := relPath(path, root)
	now := len(parseConflicts(content)) > 0

	s.conflictMu.Lock()
	if s.conflicted == nil {
		s.conflicted = map[string]bool{}
	}
	before := s.conflicted[rel]
	if before == now {
		s.conflictMu.Unlock()
		return
	}
	if now {
		s.conflicted[rel] = true
	} else {
		delete(s.conflicted, rel)
	}
	s.conflictMu.Unlock()

	msg := fmt.Sprintf("merge conflict RESOLVED in %s", rel)
	level := "info"
	if now {
		level = "warning"
		msg = fmt.Sprintf(
			"UNRESOLVED merge conflict appeared in %s — symbols there may combine BOTH sides. "+
				"`#'%s'::conflict` to see the regions; node_edit accept:\"mine\"|\"theirs\" to resolve",
			rel, rel)
	}
	s.sendNotification("notifications/message", map[string]any{
		"level":  level,
		"logger": "poly-lsp-mcp/conflict",
		"data":   msg,
	})
}

// sideSymbols lists what a side DECLARES, from its whole-file
// reconstruction.
//
// Names and classes only, deliberately no addresses. A symbol found in the
// reconstruction has a span in RECONSTRUCTED coordinates, and the file on
// disk still has markers in it — so an address like "f.go#Greet" minted here
// would resolve against different bytes than the ones it was computed from.
// That is the silent-wrong-address failure this codebase has spent a lot of
// effort removing; a name is the most that can be said honestly.
//
// Returns nil when the reconstruction does not parse: symbols recovered from
// broken source are the chimeras all over again.
func (s *Server) sideSymbols(file string, content []byte, side string) []map[string]any {
	lang := s.languageForFile(file)
	rebuilt := sideContent(content, side)
	if !symbols.ParsesCleanly(lang, rebuilt) {
		return nil
	}
	syms, err := symbols.FileSymbols(lang, rebuilt)
	if err != nil {
		return nil
	}
	out := make([]map[string]any, 0, len(syms))
	for _, sym := range syms {
		if outlineSkipClasses[sym.Class] {
			continue // signature detail, not content — same rule as the outline
		}
		out = append(out, map[string]any{"sym": sym.Sym, "class": sym.Class})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// dropConflictChimeras removes rows whose span STRADDLES a conflict marker.
//
// Those declarations exist on neither side — tree-sitter stitched them out of
// both — so listing them is not a partial answer, it is a wrong one. A symbol
// wholly INSIDE a region is left alone: it is real on one side, and which one
// is what ::mine/::theirs answer.
//
// Removing them also repairs the names of the real symbols around them.
// Ordinal disambiguation counts what the index holds, so a phantom taking
// `B[1]` pushed the genuine function to `B[2]`; with the phantom gone the
// ordinals are recomputed over real declarations only.
func (s *Server) dropConflictChimeras(rows []*treeNode) ([]*treeNode, int, string) {
	byFile := map[string][]conflictRegion{}
	out := rows[:0:0]
	dropped := 0
	var where string
	for _, n := range rows {
		if n.abs == "" || n.class == "conflict" || n.class == "mine" ||
			n.class == "theirs" || n.class == "base" || n.sideTag != "" {
			// Side symbols live inside a region by construction;
			// their disk span starts inside it, which the straddle
			// test below would mistake for a chimera.
			out = append(out, n)
			continue
		}
		cs, ok := byFile[n.abs]
		if !ok {
			content, err := os.ReadFile(n.abs)
			if err == nil {
				cs = parseConflicts(content)
			}
			byFile[n.abs] = cs
		}
		if len(cs) > 0 && straddlesAny(cs, n.at[0], n.at[1]) {
			dropped++
			if where == "" {
				where = n.file
			}
			continue
		}
		out = append(out, n)
	}
	return out, dropped, where
}

// seedConflicted asks git which files are UNMERGED and records them.
//
// The set was previously filled only by the watcher, so it knew about a
// conflict that APPEARED while the server ran and nothing about one that was
// already there — which is the ordinary case, since the agent is started after
// the merge that needs untangling. Everything keyed off the set was therefore
// silent exactly when a human would most expect it to speak.
func (s *Server) seedConflicted(root string) {
	repo, err := git.FromCWD(root)
	if err != nil {
		return
	}
	paths := repo.UnmergedPaths()
	s.conflictMu.Lock()
	defer s.conflictMu.Unlock()
	if s.conflicted == nil {
		s.conflicted = map[string]bool{}
	}
	for _, p := range paths {
		s.conflicted[p] = true
	}
	if len(paths) > 0 {
		s.logf("index: %d file(s) hold unresolved merge conflicts: %s",
			len(paths), strings.Join(paths, ", "))
	}
}

// conflictedFiles returns the unmerged paths known right now.
func (s *Server) conflictedFiles() []string {
	s.conflictMu.Lock()
	defer s.conflictMu.Unlock()
	out := make([]string, 0, len(s.conflicted))
	for f, yes := range s.conflicted {
		if yes {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

// zeroResultConflictNote warns that "not found" is not trustworthy while a
// conflict is open.
//
// tree-sitter recovers past conflict markers by SWALLOWING what follows: in a
// file conflicted at one function, the declaration above the markers absorbed
// every declaration below it, so those symbols were not withheld — they were
// never parsed. A caller asking for one of them got totalMatches:0 and no
// note, and "0" reads as "that code does not exist" rather than "the file it
// lives in is mid-merge".
func (s *Server) zeroResultConflictNote() string {
	files := s.conflictedFiles()
	if len(files) == 0 {
		return ""
	}
	shown := files
	if len(shown) > 5 {
		shown = shown[:5]
	}
	more := ""
	if len(files) > len(shown) {
		more = fmt.Sprintf(" (and %d more)", len(files)-len(shown))
	}
	subject := fmt.Sprintf("%s holds an UNRESOLVED merge conflict", shown[0])
	if len(shown) > 1 {
		subject = fmt.Sprintf("%s hold UNRESOLVED merge conflicts", strings.Join(shown, ", "))
	}
	return fmt.Sprintf(
		"0 matches, but this is NOT a reliable \"not found\": %s%s, and a declaration below the "+
			"markers is often swallowed by the one above it rather than indexed. "+
			"`#'%s'::conflict` shows the regions and `::mine` / `::theirs` what each side declares; "+
			"node_edit accept:\"mine\"|\"theirs\" resolves them, after which this query is worth retrying",
		subject, more, shown[0])
}

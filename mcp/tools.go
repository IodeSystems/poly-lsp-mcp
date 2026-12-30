package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/iodesystems/poly-lsp-mcp/internal/bindings"
	"github.com/iodesystems/poly-lsp-mcp/symbols"
)

// Content is one block of tool output. MCP allows several block types
// (text, image, resource…); we only need text and emit JSON-formatted
// payloads inside it so the LLM agent can parse without extra
// round-trips.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Tool is the registry entry for one MCP tool. InputSchema is a raw
// JSON-Schema fragment so we don't have to plumb a schema-builder
// through the tools layer — they're constant per binary version.
type Tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	// Handler runs the tool. sess names the calling client session (for
	// per-session edit-batch isolation in the daemon); stdio passes
	// localSession. Non-mutating handlers ignore it.
	Handler func(s *Server, sess sessionID, args json.RawMessage) ([]Content, bool, error)

	// Undeclared names the arguments a handler accepts that InputSchema
	// deliberately omits, so checkToolArgs does not refuse them.
	//
	// Two reasons an argument is off the schema on purpose. It can be HIDDEN
	// — commit/rollback drive staged transactions and are revealed by the
	// rejection help only when a multi-stage edit is actually needed, so they
	// cost no schema budget on every other turn. Or it can be RETIRED —
	// node_query's `grep`, where the handler owns a tailored "use ::grep"
	// message that is better than a generic unknown-argument error.
	//
	// Anything NOT listed here and not in the schema is a typo, and refusing
	// it is the point: a dropped argument answers a different question.
	Undeclared []string
}

// registerTools returns the 9-tool surface poly-lsp-mcp exposes. Each tool
// does one job; there is no preview-vs-apply duplication and no
// substring-vs-exact ambiguity. The surface mirrors how an LLM
// actually thinks about code:
//
//   - structure(path, depth) walks dirs at the workspace and named
//     nodes inside files, uniformly.
//   - node_references(file, range) points at an identifier and asks
//     where it's used.
//   - node_read / node_edit / node_delete are the read/write/erase
//     primitives that operate on (file, range) addresses.
//   - node_refactor(file, range, kind, ...) is the multi-modal
//     refactor channel — kind="rename" today; change_signature etc.
//     land here as use cases surface.
//
// There is no `refresh` tool. structure() does an implicit content-
// hash sweep when called on a directory; node_edit / node_delete
// re-parse the file they just wrote. Together they keep the index
// honest without an explicit refresh step.
func registerLegacyTools() map[string]Tool {
	return map[string]Tool{
		"structure": {
			Name: "structure",
			Description: "Hierarchical tour of a workspace, directory, or file. Output is one of three JSON object shapes; the KEY is both the type discriminator AND the address, and \"/\" \"#\" ARE the path separators:\n" +
				"  directory: {\"dir\":\"src\", \"/\":[ …child dir/file objects… ]}\n" +
				"  file:      {\"file\":\"src/app.go\", \"lang\":\"go\", \"#\":[ …symbols… ]}\n" +
				"  symbol:    {\"sym\":\"Server.Start\", \"class\":\"method\", \"@\":[22,35]}\n" +
				"A symbol's FULL ADDRESS is the file's `file` value + \"#\" + the symbol's `sym` value, e.g. \"src/app.go#Server.Start\" — pass that as the `node` arg on node_read/edit/delete/references/refactor.\n" +
				"`sym` is the dotted path RELATIVE to the file; nesting is encoded in the dots (Server.Start = method Start of type Server), NOT in nested arrays — a file's `#` is a FLAT, source-ordered list of ALL symbols. Same-named same-class siblings and anonymous members get a 1-based `[n]` suffix (init[1], init[2], Server.[1]); a bare name is the first/only one.\n" +
				"`class` is a normalized kind: func, method, type, struct, interface, class, const, var, field, enum, ctor, module, import (files with no grammar get one whole-file `text` symbol with sym \"\").\n" +
				"`@` is [startLine, endLine] of the declaration (1-based).\n" +
				"`path` (default: workspace root) is workspace-relative or absolute; the root shape matches the path (dir→dir, file→file).\n" +
				"`depth` (default 1; 32 when `grep` is set) = directory levels for a dir, and max dot-count for a file's symbols (depth 1 = top-level only/no dots; depth 2 = one nesting level).\n" +
				"`grep` is an optional regex matched against `sym` (and dir/file basenames); subtrees without a match are pruned, and files expand to their symbols. Use it for symbol/file-name search; use `search` for full-text content search.\n" +
				"`nodeLimit` (default 250) caps how many entries return. When it fires the response adds `truncated:true` + `truncatedReason:\"auto\"|\"nodeLimit\"` + `totalNodes` + `hint`.\n" +
				"Tree-sitter grammars: go / typescript / tsx / python / sql.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path":      {"type": "string", "description": "Workspace-relative or absolute path. Default: workspace root."},
    "depth":     {"type": "integer", "minimum": 0, "description": "How many levels to expand. Default: 1, or 32 when grep is set."},
    "grep":      {"type": "string", "description": "Optional regex; only nodes whose name matches (or have a matching descendant) survive."},
    "nodeLimit": {"type": "integer", "minimum": 1, "description": "Cap total entries in the response. Default 250. Triggers truncatedReason / hint metadata when it fires."}
  },
  "required": []
}`),
			Handler: handleStructure,
		},
		"node_references": {
			Name: "node_references",
			Description: "Return every workspace position where an identifier is referenced. " +
				"Address it EITHER with `node`=\"<file>#<sym>\" (from structure; resolves to the identifier automatically) OR with an explicit {file, startLine, startCol, endLine, endCol} range covering just the identifier. The two forms are mutually exclusive. " +
				"Output is grouped by file, reusing the file shape: {\"matches\":[ {\"file\":\"src/app.go\",\"lang\":\"go\",\"#\":[ {\"sym\":\"Start\",\"class\":\"declared\",\"@\":[22,22]}, … ]}, … ]}. Each hit's `class` is its confidence (declared / lexical / comment / lsp) and `@` is [line, line]. " +
				"Output combines lexical hits, declared bindings, and schema-anchored sites — the same union node_refactor would touch on rename.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "node":      {"type": "string", "description": "Node address \"<file>#<sym>\" (alternative to file+range)."},
    "file":      {"type": "string"},
    "startLine": {"type": "integer", "minimum": 1},
    "startCol":  {"type": "integer", "minimum": 1},
    "endLine":   {"type": "integer", "minimum": 1},
    "endCol":    {"type": "integer", "minimum": 1}
  },
  "required": []
}`),
			Handler: handleNodeReferences,
		},
		"node_read": {
			Name: "node_read",
			Description: "Read a file. Only `file` (or `node`) is required; every other field is optional and dispatches the shape: " +
				"no args → whole file, auto-capped at ~2k chars (returns `truncated: true` plus `totalChars` / `totalLines` / `maxLineLength` when the cap kicks in so the agent knows the full size). " +
				"`node`=\"<file>#<sym>\" reads exactly that symbol's whole declaration (resolved from structure; alternative to file+range, mutually exclusive with an explicit range). " +
				"`startLine` (default 1) starts reading at that line; `lineLimit` (default: auto — enough lines to fit ~2k chars) caps how many lines come back; `lineLength` (default: unbounded) truncates each line at that many chars (handy for files with huge lines like minified JS). " +
				"`startLine, startCol, endLine, endCol` together engage byte-precise slicing. " +
				"When any cap fires, the response includes the full source's `totalChars`, `totalLines`, `maxLineLength` so the agent can decide whether to widen and re-call. " +
				"Replaces read_file / cat / sed -n.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file":       {"type": "string"},
    "node":       {"type": "string", "description": "Node address \"<file>#<sym>\": read that symbol's whole declaration."},
    "startLine":  {"type": "integer", "minimum": 1, "description": "Where to start reading. Default 1."},
    "lineLimit":  {"type": "integer", "minimum": 1, "description": "Max lines returned. Default: enough to fit ~2k chars."},
    "lineLength": {"type": "integer", "minimum": 1, "description": "Truncate each line at this many chars. Default: keep full lines."},
    "startCol":   {"type": "integer", "minimum": 1, "description": "Byte-precise form: required with startLine, endLine, endCol."},
    "endLine":    {"type": "integer", "minimum": 1},
    "endCol":     {"type": "integer", "minimum": 1}
  },
  "required": []
}`),
			Handler: handleNodeRead,
			// v0.2 aliases, still accepted but discouraged in the description.
			Undeclared: []string{"line", "limit", "offset"},
		},
		"node_edit": {
			Name: "node_edit",
			Description: "Atomically edit a file. Input shapes (pick one): " +
				"{node:\"<file>#<sym>\", newText} → replace that symbol's whole declaration with newText (address from structure). " +
				"{file, startLine, startCol, endLine, endCol, newText} → replace that range with newText. " +
				"{file, newText} → create or overwrite the whole file (replaces write_file; parent dirs auto-created); newText must be non-empty — this shape REJECTS an empty/absent newText rather than blanking the file (use node_delete to remove content or the whole file). " +
				"{file, diff} → apply a unified-diff patch (one tool call for non-contiguous multi-region edits; context lines are matched fuzzily — hunk header line numbers are a hint, not a hard requirement — but ambiguous or missing context still errors). " +
				"`node` is mutually exclusive with an explicit range and with diff. Writes are atomic and the response includes LSP diagnostics from any child language server.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file":      {"type": "string"},
    "node":      {"type": "string", "description": "Node address \"<file>#<sym>\": replace that symbol's whole declaration with newText."},
    "newText":   {"type": "string", "description": "New contents. With range/node: replaces that span. Without either: whole-file create-or-overwrite — must be non-empty, or the call is rejected."},
    "diff":      {"type": "string", "description": "Unified-diff patch. Mutually exclusive with newText/range/node. Context lines are located fuzzily; hunk header numbers are a hint."},
    "startLine": {"type": "integer", "minimum": 1},
    "startCol":  {"type": "integer", "minimum": 1},
    "endLine":   {"type": "integer", "minimum": 1},
    "endCol":    {"type": "integer", "minimum": 1}
  },
  "required": []
}`),
			Handler:    handleNodeEdit,
			Undeclared: []string{"commit", "rollback", "diagnosticLimit", "referenceLimit", "contextLines", "validate", "siblingDiagnostics"},
		},
		"node_delete": {
			Name: "node_delete",
			Description: "Delete text or a whole file. Input shapes (pick one): " +
				"{node:\"<file>#<sym>\"} → excise that symbol's whole declaration (file stays, just shorter; address from structure). " +
				"{file, startLine, startCol, endLine, endCol} → atomically remove the text in that range. Equivalent to node_edit{newText:''} but states intent. " +
				"{file} → delete the whole file from disk. Operator-grade destructive — the file is removed and its slice dropped from the symbol index, no temp + Rename undo. " +
				"Range/node deletion is exact: surrounding whitespace / blank lines are not adjusted; use a wider range or follow up with node_edit if you want them trimmed.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file":      {"type": "string"},
    "node":      {"type": "string", "description": "Node address \"<file>#<sym>\": excise that symbol's whole declaration."},
    "startLine": {"type": "integer", "minimum": 1},
    "startCol":  {"type": "integer", "minimum": 1},
    "endLine":   {"type": "integer", "minimum": 1},
    "endCol":    {"type": "integer", "minimum": 1}
  },
  "required": []
}`),
			Handler:    handleNodeDelete,
			Undeclared: []string{"commit", "rollback", "diagnosticLimit", "referenceLimit", "contextLines", "validate", "siblingDiagnostics"},
		},
		"node_refactor": {
			Name: "node_refactor",
			Description: "Composable cross-language refactor. " +
				"Address the target identifier EITHER with `node`=\"<file>#<sym>\" (from structure; resolves to the identifier automatically) OR with an explicit {file, startLine, startCol, endLine, endCol} range on the identifier — mutually exclusive. " +
				"`refactor` is an object selecting one or more ops to apply in a single call: " +
				"`rename` (workspace-wide rename across declared bindings, schema-anchored sites, and lexical hits — with per-site on-disk text verification so aliasing bindings can't substitute the wrong token); " +
				"`params` (rebuild the function's parameter list — go / typescript / python; callers across the workspace get their arg lists rewritten best-effort, padded with language-appropriate zero values on growth, truncated on shrink, spread/splat callers reported as skipped); " +
				"`return` (replace the return type, or insert one into a previously-void / unannotated signature). " +
				"Combine all three to change name + signature + return type in one tool call. " +
				"rename also rewrites comment/prose mentions by word-boundary scan (partial-word matches like `thisUserID` stay untouched) unless the old name is a plain lowercase word; `includeComments` true/false overrides. " +
				"Legacy shape `kind=\"rename\", newName=X` still accepted; internally normalized into `refactor:{rename: X}`.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "node":      {"type": "string", "description": "Node address \"<file>#<sym>\" (alternative to file+range)."},
    "file":      {"type": "string"},
    "startLine": {"type": "integer", "minimum": 1},
    "startCol":  {"type": "integer", "minimum": 1},
    "endLine":   {"type": "integer", "minimum": 1},
    "endCol":    {"type": "integer", "minimum": 1},
    "refactor": {
      "type": "object",
      "description": "Composable ops; supply at least one field.",
      "properties": {
        "rename": {"type": "string", "description": "New identifier name."},
        "params": {
          "type": "array",
          "description": "Replacement parameter list. Each entry: {name, type}.",
          "items": {
            "type": "object",
            "properties": {
              "name": {"type": "string"},
              "type": {"type": "string"}
            },
            "required": ["name", "type"]
          }
        },
        "return": {"type": "string", "description": "New return type (Go tuples: include parens, e.g., \"(string, error)\")."}
      }
    },
    "kind":            {"type": "string", "enum": ["rename"], "description": "Legacy shape. Prefer refactor:{rename: X}."},
    "newName":         {"type": "string", "description": "Required when kind='rename'."},
    "includeComments": {"type": "boolean", "description": "Rename word-boundary mentions in comments / prose / non-indexed file types. Default true, except when the old name is a plain lowercase word (save, data): then prose is left alone and the reply says how many were skipped."},
    "applyCandidates": {"type": "boolean", "description": "Also rename the lexical name-match sites that are cross-namespace GUESSES. Default false: those sites are returned under 'candidates' (recommendations) and NOT touched — review them, then re-run with applyCandidates:true. Authoritative sites (declared @derived/binding, child-LSP) are always renamed."}
  },
  "required": []
}`),
			Handler:    handleNodeRefactor,
			Undeclared: []string{"commit", "rollback", "diagnosticLimit", "referenceLimit", "contextLines", "validate", "siblingDiagnostics"},
		},
		"search": {
			Name: "search",
			Description: "Regex search over file contents across the workspace. " +
				"`pattern` is a Go regex (use `(?i)…` inline for case-insensitive). " +
				"`path` (default: workspace root) scopes the walk. " +
				"`glob` (filepath.Match pattern over file basenames, e.g. `*.go`) filters which files get scanned. " +
				"`limit` (default 100) caps hits; overflow surfaces as `droppedMatches`. " +
				"`contextLines` (default 0 = off; a hit is the matched line) returns up to N lines before AND after each match for previewing; the WHOLE hit (match + context) is then byte-bounded, so short lines show all N and long lines fewer. " +
				"Matches are grouped by file, reusing the structure file shape: {\"matches\":[ {\"file\":…,\"lang\":…,\"#\":[ {\"sym\":\"<enclosing symbol or empty>\",\"class\":\"match\",\"@\":[line,line],\"col\":N,\"text\":\"<matched line>\"}, … ]}, … ]}. `sym` names the enclosing symbol when one is resolvable (so you can node_read it via \"<file>#<sym>\"); `class` is always \"match\". " +
				"Use this for full-text search — comment hunting, finding stringly-typed magic values, etc. " +
				"For symbol/file-NAME search use structure(grep=…) instead — it's tree-sitter aware. " +
				"Binary files, the standard noise dirs (.git / node_modules / vendor / __pycache__ / dist / build), and files > 1 MiB are skipped silently.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern":      {"type": "string"},
    "path":         {"type": "string", "description": "Workspace-relative or absolute. Default: workspace root."},
    "glob":         {"type": "string", "description": "filepath.Match pattern over basenames. Default: every file."},
    "limit":        {"type": "integer", "minimum": 1, "description": "Max hits. Default 100."},
    "contextLines": {"type": "integer", "minimum": 0, "description": "Lines before/after each match for a preview window; whole hit byte-bounded. Default 0 (off): a hit is the matched line."}
  },
  "required": ["pattern"]
}`),
			Handler: handleSearch,
		},
		"node_rename_file": {
			Name: "node_rename_file",
			Description: "Move/rename a file AND rewrite the import specifiers that point at it across the " +
				"workspace (the workspace/willRenameFiles capability). Without this a file rename leaves every " +
				"importer with a dangling path. TS/JS today: relative specifiers (extensionless or extensioned), " +
				"`import`/`export … from`, dynamic `import()`, and `require()`. Go imports are package-based " +
				"(a same-package move needs no edit); Python dotted imports are not yet rewritten.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "from": {"type": "string", "description": "Existing file path (workspace-relative or absolute)."},
    "to":   {"type": "string", "description": "New file path. Parent dirs are created; must not already exist."}
  },
  "required": ["from", "to"]
}`),
			Handler:    handleNodeRenameFile,
			Undeclared: []string{"diagnosticLimit", "referenceLimit", "contextLines", "validate", "siblingDiagnostics"},
		},
		"node_query": {
			Name: "node_query",
			Description: "Find symbols with a CSS-like selector over the AST symbol model. A QUERY layer on top of \"<file>#<sym>\" addressing: it FINDS matching symbols; to ACT on one, concatenate a match's `file` + \"#\" + a symbol's `sym` (e.g. \"src/app.go#Server.Start\") and pass it as `node:` to node_read / node_edit / node_delete / node_references / node_refactor.\n" +
				"Output is the SAME grouped-by-file shape as search / node_references: {\"matches\":[ {\"file\":…,\"lang\":…,\"#\":[ {\"sym\":…,\"class\":…,\"@\":[start,end]}, … ]}, … ]} plus `totalMatches` (and `truncated`+`limit` if the limit fired).\n" +
				"Selector grammar (CSS → AST):\n" +
				"  • TYPE selector = a symbol `class`, matched EXACTLY: func, method, type, struct, interface, class, const, var, field, enum, ctor, module, import. `*` = any class. Note a struct's class is `struct` (not `type`), an interface's is `interface`, etc. — pick the class the symbol actually has (see structure output).\n" +
				"  • [name …] ATTRIBUTE matches the symbol's LEAF name (last dotted segment); a dotted value is also matched against the full `sym`. Operators: [name=Start] exact, [name^=Test] prefix, [name$=Handler] suffix, [name*=User] contains.\n" +
				"  • DESCENDANT (space): `struct method` = a method anywhere under a struct (dotted-path ancestor match).\n" +
				"  • CHILD (>): `struct[name=Server] > field` = a DIRECT field of Server (exactly one dot deeper; the field's parent path == Server's sym).\n" +
				"  • :has(<selector>) matches a symbol that CONTAINS a descendant SYMBOL matching the inner selector. NOTE: the symbol model is declaration-oriented — it indexes declared symbols (types, methods, fields, imports…), NOT call-sites or free identifiers. So :has ranges over descendant SYMBOLS only; e.g. `type:has(field[name=addr])` = a type that declares a field `addr`, and `class:has(method[name^=test])` = a class with a test-prefixed method. `func:has(call)` is NOT supported (no call class in the model).\n" +
				"  • COMMA = union: `func, method` = every func or method.\n" +
				"Examples: `method[name=Start]` · `struct[name=Server] > field` · `func[name^=Test]` · `import[name*=internal]` · `struct:has(field[name$=ID])` (a struct declaring a field whose name ends in ID).\n" +
				"`path` (default: workspace root) scopes the search to a dir or a single file. `limit` (default 200) caps matches. A malformed selector returns a guided error (no results).",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "select": {"type": "string", "description": "CSS-like selector, e.g. \"method[name=Start]\", \"type[name=Server] > field\", \"func[name^=Test]\"."},
    "path":   {"type": "string", "description": "Dir or file to search. Workspace-relative or absolute. Default: workspace root."},
    "limit":  {"type": "integer", "minimum": 1, "description": "Max matches returned. Default 200."}
  },
  "required": ["select"]
}`),
			Handler: handleLegacyNodeQuery,
		},
	}
}

// -------------------------------------------------------------- arg shapes

// rangeArgs is the shared (file, startLine, startCol, endLine, endCol)
// input shape used by node_read / node_edit / node_delete /
// node_references / node_refactor. 1-based, end-exclusive — same as
// structure's output.
type rangeArgs struct {
	File      string `json:"file"`
	StartLine int    `json:"startLine"`
	StartCol  int    `json:"startCol"`
	EndLine   int    `json:"endLine"`
	EndCol    int    `json:"endCol"`
}

func (a rangeArgs) validate() error {
	if a.File == "" {
		return errors.New("file is required")
	}
	if a.StartLine < 1 || a.StartCol < 1 || a.EndLine < 1 || a.EndCol < 1 {
		// The commonest way to land here is a `file` with no range at all,
		// which the %+v struct dump answered with "StartLine:0 StartCol:0
		// EndLine:0 EndCol:0" — the zero VALUES, never the missing ARGUMENTS.
		return fmt.Errorf(
			"%s needs a position: either node=\"%s#<sym>\" (addresses the symbol for you) "+
				"or all four of startLine/startCol/endLine/endCol covering the identifier "+
				"(got startLine=%d startCol=%d endLine=%d endCol=%d; all must be >= 1)",
			a.File, a.File, a.StartLine, a.StartCol, a.EndLine, a.EndCol)
	}
	if a.EndLine < a.StartLine || (a.EndLine == a.StartLine && a.EndCol < a.StartCol) {
		return fmt.Errorf("range end before start: %+v", a)
	}
	return nil
}

// -------------------------------------------------------------- structure

// -------------------------------------------------------------- search

func handleSearch(s *Server, sess sessionID, args json.RawMessage) ([]Content, bool, error) {
	var p struct {
		Pattern      string `json:"pattern"`
		Path         string `json:"path"`
		Glob         string `json:"glob"`
		Limit        *int   `json:"limit"`
		ContextLines *int   `json:"contextLines"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, true, fmt.Errorf("bad arguments: %w", err)
	}
	if p.Pattern == "" {
		return nil, true, errors.New("pattern is required")
	}
	re, err := regexp.Compile(p.Pattern)
	if err != nil {
		return nil, true, fmt.Errorf("invalid pattern: %w", err)
	}
	if p.Path == "" {
		p.Path = "."
	}
	root, err := s.resolveFileArg(p.Path)
	if err != nil {
		return nil, true, err
	}
	limit := 100
	if p.Limit != nil {
		if *p.Limit < 1 {
			return nil, true, errors.New("limit must be >= 1")
		}
		limit = *p.Limit
	}
	// Context is OFF by default: a hit is the matched line (grep's signal,
	// paginated so cheap). contextLines>0 opts into a preview window, and
	// the whole hit is then byte-bounded (symbols.BudgetHitContext) —
	// short lines show all N, long lines fewer, min(bytes, lines).
	ctxLines := 0
	if p.ContextLines != nil {
		if *p.ContextLines < 0 {
			return nil, true, errors.New("contextLines must be >= 0")
		}
		ctxLines = *p.ContextLines
	}

	hits, dropped, skippedGenerated, err := symbols.Search(root, re, symbols.SearchOptions{
		Glob:         p.Glob,
		Limit:        limit,
		ContextLines: ctxLines,
	})
	if err != nil {
		return nil, true, err
	}

	// Group hits by file into the shared file shape. Each text hit
	// becomes a sym entry with class "match": `sym` carries the
	// enclosing symbol path when resolvable (for navigation), `@` is
	// the hit's [line, line], and `text` is the matched line.
	var order []string
	byFile := map[string][]any{}
	fileLang := map[string]string{}
	symCache := map[string][]symbols.Symbol{}
	for _, h := range hits {
		rel := relPath(h.File, s.getRoot())
		if _, ok := byFile[rel]; !ok {
			order = append(order, rel)
			fileLang[rel] = s.languageForFile(h.File)
		}
		m := map[string]any{
			"sym":   s.enclosingSymPath(h.File, h.Line, symCache),
			"class": "match",
			"@":     []int{h.Line, h.Line},
			"col":   h.Col,
			"text":  h.Text,
		}
		if len(h.Before) > 0 {
			m["before"] = h.Before
		}
		if len(h.After) > 0 {
			m["after"] = h.After
		}
		byFile[rel] = append(byFile[rel], m)
	}
	matches := make([]any, 0, len(order))
	for _, f := range order {
		fm := map[string]any{"file": f}
		if fileLang[f] != "" {
			fm["lang"] = fileLang[f]
		}
		fm["#"] = byFile[f]
		matches = append(matches, fm)
	}
	payload := map[string]any{
		"totalMatches": len(hits),
		"matches":      matches,
	}
	if dropped > 0 {
		payload["droppedMatches"] = dropped
	}
	if skippedGenerated > 0 {
		payload["skippedGeneratedFiles"] = skippedGenerated
		payload["note"] = fmt.Sprintf("%d file(s) with a very long line (generated/minified) were skipped; their matches would blow the token budget. Narrow with glob= or path=, or grep the specific file node with node_query ::grep.", skippedGenerated)
	}
	return jsonContent(payload), false, nil
}

// defaultStructureNodeLimit caps how many entries a structure call
// returns when the agent doesn't specify nodeLimit. Picked to keep
// responses contained without forcing the agent to think about
// pagination on every call — most files and dirs are smaller.
const defaultStructureNodeLimit = 250

// contentEndPosition returns the 1-based (line, col) position one past
// the last byte of content. For "abc\n" the end is (2, 1); for "abc"
// it's (1, 4); for empty content it's (1, 1).
func contentEndPosition(content []byte) (int, int) {
	line, col := 1, 1
	for _, b := range content {
		if b == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

// -------------------------------------------------------------- node_references

func handleNodeReferences(s *Server, sess sessionID, args json.RawMessage) ([]Content, bool, error) {
	var a rangeArgs
	var wrap struct {
		Node string `json:"node"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, true, fmt.Errorf("bad arguments: %w", err)
	}
	_ = json.Unmarshal(args, &wrap)
	// node addressing resolves to the identifier (name) range.
	if wrap.Node != "" {
		if a.StartLine != 0 || a.StartCol != 0 || a.EndLine != 0 || a.EndCol != 0 {
			return nil, true, errors.New("pass either node or an explicit range, not both")
		}
		rn, err := s.resolveNodeAddr(wrap.Node)
		if err != nil {
			return nil, true, err
		}
		a = rn.nameRange
	}
	if err := a.validate(); err != nil {
		return nil, true, err
	}
	idx := s.getIndex()
	if idx == nil {
		return []Content{{Type: "text", Text: "index not built (no workspace root configured)"}}, true, nil
	}

	abs, err := s.resolveFileArg(a.File)
	if err != nil {
		return nil, true, err
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", a.File, err)
	}
	name, err := readRangeText(content, a)
	if err != nil {
		return nil, true, err
	}
	if name == "" {
		return nil, true, errors.New("range is empty; pass the identifier's name range (or a node address)")
	}

	var items []matchItem
	for _, site := range idx.LookupExisting(name) {
		rel := relPath(site.File, s.getRoot())
		items = append(items, matchItem{
			file:  rel,
			lang:  site.Language,
			sym:   name,
			class: confidenceLabel(site.Confidence),
			at:    [2]int{site.Line, site.Line},
		})
	}
	return jsonContent(groupedMatches(items)), false, nil
}

// siteJSON is the wire shape of one site in tool output. Files are
// reported workspace-relative.
type siteJSON struct {
	Name       string `json:"name"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	Col        int    `json:"col"`
	Language   string `json:"language,omitempty"`
	Confidence string `json:"confidence"`
}

// -------------------------------------------------------------- node_read

// nodeReadArgs accepts the three polymorphic input shapes for
// node_read. All fields except File are optional; the handler
// detects which shape the caller meant.
// nodeReadArgs is the polymorphic input for node_read. ALL fields are
// optional except file. The handler picks a shape from which fields
// were set; sensible defaults fill the rest.
type nodeReadArgs struct {
	File string `json:"file"`

	// Node address ("<file>#<sym>") — an alternative to file+range.
	// Resolves to the symbol's whole declaration range.
	Node string `json:"node,omitempty"`

	// Line-based reading. StartLine alone (or no args at all) is the
	// common case; LineLimit / LineLength tune the size budget.
	StartLine  *int `json:"startLine,omitempty"`
	LineLimit  *int `json:"lineLimit,omitempty"`  // max lines returned
	LineLength *int `json:"lineLength,omitempty"` // truncate each line at this many chars

	// Byte-precise range form. All four (with StartLine) must be set
	// together to engage. StartCol presence is the disambiguator vs
	// the line-based form.
	StartCol *int `json:"startCol,omitempty"`
	EndLine  *int `json:"endLine,omitempty"`
	EndCol   *int `json:"endCol,omitempty"`

	// Legacy aliases — the v0.2 names. Accepted but discouraged in
	// the description.
	Line   *int `json:"line,omitempty"`
	Limit  *int `json:"limit,omitempty"`
	Offset *int `json:"offset,omitempty"`
}

// defaultReadCharBudget is the implicit cap when the agent doesn't
// set lineLimit explicitly. Tuned to be "a reasonable preview" —
// usually 30-60 lines of code, well under typical context budgets.
//
// The cap is not free. Measured on an agent run against a ~1100-line Java
// file, 85% of node_read calls came back truncated and the agent re-read the
// same three files 45 times to reassemble them. Each re-read is a round-trip:
// a turn, plus the generated tokens to compose the next call. Against a flat
// whole-file read on the same task that was 2.2x the turns and 2x the
// generated tokens, while saving only input tokens — trading the expensive
// channel for the cheap one.
//
// So it is tunable, in precedence order:
//
//	--read-char-budget N        the CLI flag, alongside --root and the rest
//	POLY_LSP_READ_CHAR_BUDGET   fallback, for a client that can only set env
//	2048                        default, unchanged
//
// The right value depends on the model's context window and on how dearly its
// provider prices generation against input, so there is no good universal
// number — hence a knob rather than a new constant.
const defaultReadCharBudgetFallback = 2048

// defaultReadCharBudget is the resolved cap. Seeded from the environment at
// init and overridden by SetReadCharBudget when the flag is passed.
var defaultReadCharBudget = readCharBudgetFromEnv()

// SetReadCharBudget applies the --read-char-budget flag. Non-positive values
// are ignored so a caller passing 0 (the flag's "unset" value) keeps whatever
// the environment or the default already resolved to.
func SetReadCharBudget(n int) {
	if n > 0 {
		defaultReadCharBudget = n
	}
}

func readCharBudgetFromEnv() int {
	if v := os.Getenv("POLY_LSP_READ_CHAR_BUDGET"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return defaultReadCharBudgetFallback
}

// readGeneratedLineLen is the length past which a single line is treated
// as generated/minified (a JSON/data blob, a bundled JS line) rather than
// hand-written source. Mirrors symbols.maxSearchLineBytes (search.go),
// which skips such lines for the same reason. It sits FAR above any real
// source line (measured max in this repo: 742) so a normal read is NEVER
// clipped — only a genuine blob is. A line below this is returned WHOLE:
// feeding an LLM a mid-content clip of real prose is worse than the extra
// few hundred chars.
const readGeneratedLineLen = 5000

// readLongLinePreview is how much of a generated line we preview when
// clipping one — enough to identify what it is, not enough to blow the
// char budget. A caller that truly wants the whole blob passes an
// explicit lineLength.
const readLongLinePreview = 500

func handleNodeRead(s *Server, sess sessionID, args json.RawMessage) ([]Content, bool, error) {
	var a nodeReadArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, true, fmt.Errorf("bad arguments: %w", err)
	}
	// Node address → whole-declaration byte-precise range.
	if a.Node != "" {
		if a.StartLine != nil || a.StartCol != nil || a.EndLine != nil || a.EndCol != nil {
			return nil, true, errors.New("pass either node or an explicit range, not both")
		}
		rn, err := s.resolveNodeAddr(a.Node)
		if err != nil {
			return nil, true, err
		}
		d := rn.declRange
		a.File = d.File
		a.StartLine, a.StartCol, a.EndLine, a.EndCol = &d.StartLine, &d.StartCol, &d.EndLine, &d.EndCol
	}
	if a.File == "" {
		return nil, true, errors.New("file is required")
	}

	// Legacy alias mapping.
	if a.Line != nil && a.StartLine == nil {
		a.StartLine = a.Line
	}
	if a.Limit != nil && a.LineLimit == nil {
		a.LineLimit = a.Limit
	}
	if a.Offset != nil && a.StartLine != nil {
		// Legacy `offset` advanced past `line` to compute the real
		// start. Fold it in for back-compat.
		adjusted := *a.StartLine + *a.Offset
		a.StartLine = &adjusted
	}

	hasRange := a.StartCol != nil || a.EndLine != nil || a.EndCol != nil
	hasLineCaps := a.LineLimit != nil || a.LineLength != nil
	abs, err := s.resolveFileArg(a.File)
	if err != nil {
		return nil, true, err
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", a.File, err)
	}

	if hasRange {
		if a.StartLine == nil || a.StartCol == nil || a.EndLine == nil || a.EndCol == nil {
			return nil, true, errors.New("byte-precise range form needs startLine, startCol, endLine, and endCol all set")
		}
		if hasLineCaps {
			return nil, true, errors.New("cannot combine byte-precise range form with lineLimit / lineLength")
		}
		r := rangeArgs{
			File:      a.File,
			StartLine: *a.StartLine, StartCol: *a.StartCol,
			EndLine: *a.EndLine, EndCol: *a.EndCol,
		}
		if err := r.validate(); err != nil {
			return nil, true, err
		}
		text, err := readRangeText(content, r)
		if err != nil {
			return nil, true, err
		}
		return jsonContent(map[string]any{
			"file":      a.File,
			"startLine": r.StartLine, "startCol": r.StartCol,
			"endLine": r.EndLine, "endCol": r.EndCol,
			"text": text,
		}), false, nil
	}

	// Line-based read. Defaults:
	//   startLine = 1
	//   lineLength = unbounded
	//   lineLimit = auto (fit ~defaultReadCharBudget chars)
	startLine := 1
	if a.StartLine != nil {
		startLine = *a.StartLine
	}
	if startLine < 1 {
		return nil, true, errors.New("startLine must be >= 1")
	}
	lineLength := 0
	if a.LineLength != nil {
		if *a.LineLength < 1 {
			return nil, true, errors.New("lineLength must be >= 1")
		}
		lineLength = *a.LineLength
	}
	var lineLimit int // 0 means "auto"
	if a.LineLimit != nil {
		if *a.LineLimit < 1 {
			return nil, true, errors.New("lineLimit must be >= 1")
		}
		lineLimit = *a.LineLimit
	}

	out := buildReadPayload(content, a.File, startLine, lineLimit, lineLength,
		targetedSearchAdvice(a.File, false), fileOutline(s.languageForFile(abs), content))
	s.attachEnclosingSymbol(out, a.File, abs, startLine)
	return jsonContent(out), false, nil
}

// attachEnclosingSymbol adds `enclosingSymbol`, the ADDRESS of the innermost
// declaration containing the read's anchor line — the one thing a caller
// holding a `file@line` needs in order to stop holding a `file@line`.
//
// It is a field and not a sentence on purpose. The hint already said, in
// prose and in first position, "Avoid paging chunk-by-chunk: re-read with
// lineLimit=N to get the whole file in ONE call". Measured on the volcycle
// bench 2026-08-04, that was ignored 44 times out of 44 while the same model
// acted on `matches[].node` addresses constantly and corrected itself within
// one call of any note that said "you got zero results". Payload PROSE gets
// skimmed exactly like description prose; a ready-to-paste address does not.
// This is the same reason `outline` was promoted out of the hint into its own
// field — see the comment there.
//
// Why it matters more than the paging it replaces: an addressed symbol is
// never truncated and its span is byte-for-byte what node_edit's newText
// replaces. The same run made 52 reads and 17 edits without ever addressing a
// symbol, paged 85% of the time, and sent 489KB of newText to change 5.7KB —
// all three are the same missing step, from `file@line` to `file#sym`.
//
// Omitted rather than empty when the line is in no declaration (imports, a
// package clause, top-of-file comments), so presence is testable and an empty
// string never reads as "this file has no symbols".
func (s *Server) attachEnclosingSymbol(out map[string]any, file, abs string, line int) {
	if out == nil {
		return
	}
	sym := s.enclosingSymPathSkipping(abs, line, map[string][]symbols.Symbol{}, addressSkipClasses)
	if sym == "" {
		return
	}
	addr := file + "#" + sym
	if cur, _ := out["node"].(string); cur == addr {
		return // the caller already addressed it; repeating is not information
	}
	out["enclosingSymbol"] = addr
}

// targetedSearchAdvice is the "don't page, SEARCH" half of the read hint,
// written for whichever surface asked. Both forms are spelled as a
// ready-to-run call over the file in hand rather than a tool name, because
// the observed failure was not knowing a search existed but not knowing how
// to address one file with it.
func targetedSearchAdvice(file string, modern bool) string {
	if modern {
		return fmt.Sprintf("jump straight to the code you need with "+
			"node_query(selector: %q) — ::grep is literal unless you pass -E",
			fmt.Sprintf("path=%s ::grep('-E <regex>')", file))
	}
	return "use the search tool (pattern=<regex>) to jump straight to the code you need"
}

// outlineSkipClasses are the classes an outline must NOT count. arguments and
// returns are signature detail, not content — they outnumber real declarations
// in most files (8 and 6 against 4 funcs in embedded_graphql.go) and would make
// the counts read as noise. module is the package clause: exactly one per file,
// so it says nothing.
var outlineSkipClasses = map[string]bool{"argument": true, "return": true, "module": true}

// minOutlineSymbols is where an outline stops being worth its tokens. A long
// file with one or two symbols is a data blob or a table; naming its two
// declarations tells you nothing ::grep would not, so the advice falls back to
// search alone.
const minOutlineSymbols = 3

// fileOutline is the class histogram of a file: "12 method · 4 func · 3 var".
// Empty when the file has no useful structure.
//
// This is what a truncated read is usually FOR. The observed sequence was
// node_read(tui.go) → lines 1-56 of 2694 → node_query(path=… func) →
// node_query(path=… type): two calls to reconstruct what the first response
// could have carried.
//
// It also removes the need to GUESS a tag, which was its own recurring miss —
// `type[name=suggestion]` (it is a struct), `method[name=withCaret]` (it is a
// func), `type struct` (tags are a union, not a chain). A histogram does not
// advise; it states which tags this file actually has, so there is nothing left
// to guess.
//
// The counts are deliberately over ALL symbols, nested included, because that
// is what `path=<file> <tag>` returns — the selector the hint hands back. A
// child-only count (`#'<file>' > *`) would disagree with it: Go methods nest
// under their receiver type, so tui.go's would vanish from the tour while still
// being most of the file. A hint whose numbers do not match the call it
// suggests is the failure this whole line of work is about.
func fileOutline(lang string, content []byte) string {
	syms, err := symbols.FileSymbols(lang, content)
	if err != nil {
		return "" // no node model for this language — ::grep is the only door
	}
	counts := map[string]int{}
	total := 0
	for _, s := range syms {
		if outlineSkipClasses[s.Class] {
			continue
		}
		counts[s.Class]++
		total++
	}
	if total < minOutlineSymbols {
		return ""
	}
	classes := make([]string, 0, len(counts))
	for c := range counts {
		classes = append(classes, c)
	}
	// Biggest first — that is the shape of the file — and alphabetical within
	// a tie so the string is stable across reads of the same content.
	sort.Slice(classes, func(i, j int) bool {
		if counts[classes[i]] != counts[classes[j]] {
			return counts[classes[i]] > counts[classes[j]]
		}
		return classes[i] < classes[j]
	})
	parts := make([]string, 0, len(classes))
	for _, c := range classes {
		parts = append(parts, fmt.Sprintf("%d %s", counts[c], c))
	}
	return strings.Join(parts, " · ")
}

// outlineAdvice turns an outline into the "narrow by KIND" clause, naming the
// file's own biggest class so the example is runnable as printed rather than a
// template to fill in.
func outlineAdvice(file, outline string) string {
	if outline == "" {
		return ""
	}
	first := outline
	if i := strings.Index(first, " · "); i >= 0 {
		first = first[:i]
	}
	tag := first
	if i := strings.Index(tag, " "); i >= 0 {
		tag = tag[i+1:]
	}
	return fmt.Sprintf("this file is %s — narrow by kind with node_query(selector: %q)",
		outline, fmt.Sprintf("path=%s %s", file, tag))
}

// buildReadPayload builds the response map for the line-based read
// shape. Splits content, applies startLine, optional per-line
// truncation, then takes either the user's lineLimit lines or as
// many as fit in defaultReadCharBudget. Whenever the returned slice
// is shorter than the full source (or per-line truncation kicked
// in), the response includes the full source's totalChars /
// totalLines / maxLineLength so the agent can decide whether to
// widen and re-call.
//
// truncatedReason distinguishes WHY the slice was clipped:
//
//	"auto"       → no user-set lineLimit; the implicit ~2k char
//	               budget fired. The most surprising case for the
//	               agent — a `hint` is included pointing at how to
//	               widen.
//	"lineLimit"  → user asked for fewer lines than the source has.
//	"lineLength" → individual lines truncated by user's lineLength
//	               with no line-count truncation.
//
// When multiple causes apply at once, the priority is auto >
// lineLimit > lineLength and the hint mentions all of them.
//
// targeted is the surface's way to SEARCH the file instead of paging it
// (see targetedSearchAdvice). It is a parameter because the two surfaces
// have different answers and this payload is shared: the hint used to
// name the classic `search` tool unconditionally, which on the modern
// three-tool surface is advice for a tool that isn't there — so the only
// actionable half left was "call again with startLine=N", i.e. exactly
// the chunk-by-chunk paging the hint exists to prevent.
//
// outline is the file's class histogram (see fileOutline), empty when the file
// has no useful structure. It rides along as its own payload field as well as
// in the hint prose: the hint is advice, which gets skimmed, while `outline` is
// an ANSWER — usually the one the read was really after.
func buildReadPayload(content []byte, file string, startLine, lineLimit, lineLength int, targeted, outline string) map[string]any {
	lines := splitNodeReadLines(content)
	totalLines := len(lines)
	totalChars := len(content)

	// renderLine decides how a single line is emitted. Two regimes:
	//   - caller SET lineLength: clip every line to it (explicit request).
	//   - caller did NOT: return normal lines WHOLE (no strange mid-prose
	//     clips fed to the model); only a pathological generated line
	//     (> readGeneratedLineLen) is previewed, so the always-appended
	//     first line can't dump megabytes in one read.
	renderLine := func(ln string) (out string, clipped bool) {
		if lineLength > 0 {
			if len(ln) > lineLength {
				return ln[:lineLength] + "…", true
			}
			return ln, false
		}
		if len(ln) > readGeneratedLineLen {
			return ln[:readLongLinePreview] + "…", true
		}
		return ln, false
	}

	// Maximum line length in the SOURCE (pre-truncation). Useful
	// signal that the agent is asking about a file with very long
	// lines (minified JS, generated code).
	maxLineLen := 0
	for _, l := range lines {
		if len(l) > maxLineLen {
			maxLineLen = len(l)
		}
	}

	out := map[string]any{
		"file": file,
	}
	if startLine > totalLines {
		out["startLine"] = startLine
		out["endLine"] = startLine
		out["text"] = ""
		out["truncated"] = true
		out["truncatedReason"] = "past-eof"
		out["hint"] = fmt.Sprintf("startLine=%d is past the last line (file has %d lines).", startLine, totalLines)
		out["totalLines"] = totalLines
		out["totalChars"] = totalChars
		out["maxLineLength"] = maxLineLen
		return out
	}

	// Take the slice from startLine onward, truncating per-line if
	// requested. Char accounting tracks the projected size after
	// any truncation has applied.
	collected := make([]string, 0, totalLines-(startLine-1))
	charsCollected := 0
	autoLimit := lineLimit == 0
	budget := defaultReadCharBudget
	endLine := startLine - 1
	anyLineClipped := false
	for i := startLine - 1; i < totalLines; i++ {
		ln, clipped := renderLine(lines[i])
		if clipped {
			anyLineClipped = true
		}
		// Per-line "+1" accounts for the rejoining \n.
		cost := len(ln) + 1
		if autoLimit {
			if charsCollected+cost > budget && len(collected) > 0 {
				break
			}
		} else if len(collected) >= lineLimit {
			break
		}
		collected = append(collected, ln)
		charsCollected += cost
		endLine = i + 1
	}

	text := strings.Join(collected, "\n")
	// Preserve a trailing newline if the source had one AND we read
	// through to the last line. Mirrors the file's natural shape so
	// a whole-file read returns bytes exactly as on disk.
	if endLine == totalLines && len(content) > 0 && content[len(content)-1] == '\n' {
		text += "\n"
	}

	out["startLine"] = startLine
	out["endLine"] = endLine
	out["text"] = text

	// Classify the truncation: did the line count get clipped, and was
	// any RETURNED line itself clipped (an explicit lineLength, or a
	// generated line previewed)?
	clippedByCount := endLine < totalLines
	clippedByLength := anyLineClipped
	if !clippedByCount && !clippedByLength {
		return out
	}

	// lineNote describes an in-line clip for the hint — different wording
	// for an explicit lineLength vs an auto-previewed generated line.
	lineNote := ""
	if clippedByLength {
		if lineLength > 0 {
			lineNote = fmt.Sprintf("lines truncated to %d chars (max source line was %d). Pass a larger lineLength to keep full lines.", lineLength, maxLineLen)
		} else {
			lineNote = fmt.Sprintf("a generated/minified line (%d chars) was previewed to %d. Pass lineLength=N to read more of it, or search(pattern=) to target within it.", maxLineLen, readLongLinePreview)
		}
	}

	// Choose the dominant reason for the agent's primary signal.
	reason := ""
	switch {
	case clippedByCount && autoLimit:
		reason = "auto"
	case clippedByCount && !autoLimit:
		reason = "lineLimit"
	case clippedByLength:
		reason = "lineLength"
	}

	// Hint sentence — what the agent should do next. Spell out ALL the
	// alternatives, because the common failure is blind chunk-by-chunk
	// paging: an agent reads one ~2k-char slice, sees "continue", reads
	// the next, and burns a tool call (a whole turn) per slice to read
	// one file. Lead with the two ways to AVOID paging — widen in one
	// call, or target with search — and only then offer to keep paging.
	pageSize := endLine - startLine + 1
	if pageSize < 1 {
		pageSize = 1
	}
	morePages := (totalLines - endLine + pageSize - 1) / pageSize
	var hint strings.Builder
	switch reason {
	case "auto":
		fmt.Fprintf(&hint, "Returned lines %d-%d of %d (auto-capped at ~%d chars; ~%d more read(s) to page the rest). "+
			"Avoid paging chunk-by-chunk: re-read with lineLimit=%d to get the whole file in ONE call, "+
			"or %s. "+
			"To keep paging anyway, call again with startLine=%d.",
			startLine, endLine, totalLines, defaultReadCharBudget, morePages, totalLines, targeted, endLine+1)
		if a := outlineAdvice(file, outline); a != "" {
			fmt.Fprintf(&hint, " Or %s.", a)
		}
	case "lineLimit":
		fmt.Fprintf(&hint, "Returned lines %d-%d of %d (lineLimit=%d; ~%d more read(s) to finish). "+
			"Re-read with lineLimit=%d for the whole file in one call, or %s, "+
			"or call again with startLine=%d to continue.",
			startLine, endLine, totalLines, lineLimit, morePages, totalLines, targeted, endLine+1)
		if a := outlineAdvice(file, outline); a != "" {
			fmt.Fprintf(&hint, " Or %s.", a)
		}
	case "lineLength":
		// Capitalize the standalone lineNote sentence.
		fmt.Fprintf(&hint, "%s%s", strings.ToUpper(lineNote[:1]), lineNote[1:])
	}
	if clippedByLength && reason != "lineLength" {
		fmt.Fprintf(&hint, " Also: %s", lineNote)
	}

	out["truncated"] = true
	out["truncatedReason"] = reason
	out["hint"] = hint.String()
	// Its own field as well as the prose: the hint is ADVICE, which gets
	// skimmed, while this is an answer. Omitted rather than empty so a caller
	// can test presence — an empty string would read as "no structure found",
	// which is not the same as "not computed for this language".
	if outline != "" {
		out["outline"] = outline
	}
	out["totalLines"] = totalLines
	out["totalChars"] = totalChars
	out["maxLineLength"] = maxLineLen
	return out
}

// splitNodeReadLines splits content on \n, drops the trailing empty
// entry produced by a final newline so endLine math matches the
// editor's reckoning, and strips \r from CRLF inputs.
func splitNodeReadLines(content []byte) []string {
	lines := strings.Split(string(content), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}

// -------------------------------------------------------------- node_edit / node_delete

// nodeEditArgs accepts the three polymorphic input shapes for
// node_edit. Pointers distinguish "set" from zero so we can detect
// which shape the caller meant.
type nodeEditArgs struct {
	File    string `json:"file"`
	NewText string `json:"newText"`
	Diff    string `json:"diff"`

	// Node address ("<file>#<sym>") — selects the symbol's whole
	// declaration range as the span to replace with newText.
	Node string `json:"node,omitempty"`

	// Range form (existing).
	StartLine *int `json:"startLine,omitempty"`
	StartCol  *int `json:"startCol,omitempty"`
	EndLine   *int `json:"endLine,omitempty"`
	EndCol    *int `json:"endCol,omitempty"`

	diagnosticOptions
}

func handleNodeEdit(s *Server, sess sessionID, args json.RawMessage) ([]Content, bool, error) {
	var p nodeEditArgs
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, true, fmt.Errorf("bad arguments: %w", err)
	}

	hasRange := p.StartLine != nil || p.StartCol != nil || p.EndLine != nil || p.EndCol != nil
	hasDiff := p.Diff != ""

	// Node address → selects the declaration range for a newText
	// replace (diff mode is unaffected; a node is mutually exclusive
	// with an explicit range and with diff).
	if p.Node != "" {
		if hasRange {
			return nil, true, errors.New("pass either node or an explicit range, not both")
		}
		if hasDiff {
			return nil, true, errors.New("cannot combine node with diff")
		}
		rn, err := s.resolveNodeAddr(p.Node)
		if err != nil {
			return nil, true, err
		}
		return s.applyRangeRewrite(p.Node, rn.declRange, p.NewText, p.diagnosticOptions)
	}

	if p.File == "" {
		return nil, true, errors.New("file is required")
	}
	switch {
	case hasDiff && hasRange:
		return nil, true, errors.New("cannot combine diff with range form")
	case hasDiff && p.NewText != "":
		return nil, true, errors.New("cannot combine diff with newText")
	case hasDiff:
		return s.applyDiffRewrite(p.File, p.Diff, p.diagnosticOptions)
	case hasRange:
		if p.StartLine == nil || p.StartCol == nil || p.EndLine == nil || p.EndCol == nil {
			return nil, true, errors.New("range form requires all of startLine, startCol, endLine, endCol")
		}
		return s.applyRangeRewrite(p.File, rangeArgs{
			File:      p.File,
			StartLine: *p.StartLine, StartCol: *p.StartCol,
			EndLine: *p.EndLine, EndCol: *p.EndCol,
		}, p.NewText, p.diagnosticOptions)
	default:
		// {file, newText} no range → whole-file create-or-overwrite.
		// Empty/absent newText is REJECTED: there's no legitimate
		// agent reason to blank a file via node_edit (node_delete
		// exists for range removal, and node_delete{file} removes the
		// file outright). This guards the failure mode that destroyed
		// a file in practice: an unrecognized field name resolved to
		// an empty newText, which silently truncated the file to
		// zero bytes.
		if p.NewText == "" {
			return nil, true, fmt.Errorf(
				"node_edit whole-file overwrite with empty newText would erase %s; pass non-empty newText, or use node_delete for range removal",
				p.File)
		}
		return s.applyWholeFileWrite(p.File, p.NewText, p.diagnosticOptions)
	}
}

// nodeDeleteArgs accepts the two polymorphic input shapes for
// node_delete. Same pattern as node_edit / node_read.
type nodeDeleteArgs struct {
	File      string `json:"file"`
	Node      string `json:"node,omitempty"`
	StartLine *int   `json:"startLine,omitempty"`
	StartCol  *int   `json:"startCol,omitempty"`
	EndLine   *int   `json:"endLine,omitempty"`
	EndCol    *int   `json:"endCol,omitempty"`
	diagnosticOptions
}

func handleNodeDelete(s *Server, sess sessionID, args json.RawMessage) ([]Content, bool, error) {
	var p nodeDeleteArgs
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, true, fmt.Errorf("bad arguments: %w", err)
	}
	hasRange := p.StartLine != nil || p.StartCol != nil || p.EndLine != nil || p.EndCol != nil
	// Node address → remove the symbol's whole declaration range (the
	// file stays; the declaration is excised).
	if p.Node != "" {
		if hasRange {
			return nil, true, errors.New("pass either node or an explicit range, not both")
		}
		rn, err := s.resolveNodeAddr(p.Node)
		if err != nil {
			return nil, true, err
		}
		return s.applyRangeRewrite(p.Node, rn.declRange, "", p.diagnosticOptions)
	}
	if p.File == "" {
		return nil, true, errors.New("file is required")
	}
	if hasRange {
		if p.StartLine == nil || p.StartCol == nil || p.EndLine == nil || p.EndCol == nil {
			return nil, true, errors.New("range form requires all of startLine, startCol, endLine, endCol")
		}
		return s.applyRangeRewrite(p.File, rangeArgs{
			File:      p.File,
			StartLine: *p.StartLine, StartCol: *p.StartCol,
			EndLine: *p.EndLine, EndCol: *p.EndCol,
		}, "", p.diagnosticOptions)
	}
	// {file} no range → delete the whole file. Operator-grade
	// destructive: the file is removed from disk and its slice
	// dropped from the index.
	return s.applyWholeFileDelete(p.File, p.diagnosticOptions)
}

// applyWholeFileDelete removes the file from disk + drops its slice
// from the symbol index. Distinct from a range-delete (which leaves
// the file in place) because the action is irreversible from the
// agent's side — no temp + Rename safety net, just os.Remove.
//
// Returns an error when the file doesn't exist so the agent gets a
// clear "already gone" signal instead of silent success.
func (s *Server) applyWholeFileDelete(file string, opts diagnosticOptions) ([]Content, bool, error) {
	abs, err := s.resolveFileArg(file)
	if err != nil {
		return nil, true, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, true, fmt.Errorf("stat %s: %w", file, err)
	}
	if info.IsDir() {
		return nil, true, fmt.Errorf("%s is a directory; node_delete doesn't recurse", file)
	}
	bytesRemoved := info.Size()
	if err := os.Remove(abs); err != nil {
		return nil, true, fmt.Errorf("remove %s: %w", file, err)
	}
	// Drop the file's slice from the index. There's no
	// "refresh-to-empty" — we synthesize an empty extractor result.
	if idx := s.getIndex(); idx != nil {
		if lang := s.languageForFile(abs); lang != "" {
			idx.Refresh(abs, lang, nil)
		}
	}

	uri := pathToURI(abs)
	// No content for the diagnostic round-trip — the file is gone.
	// gopls reacts to file-on-disk disappearance via its own
	// watcher (or won't react at all in headless MCP); we just
	// pass an empty content map.
	diags := s.collectDiagnostics([]string{uri}, map[string][]byte{}, opts)
	payload := map[string]any{
		"note":                 editNote("deleted", file, int(bytesRemoved), 0),
		"node":                 file,
		"deleted":              true,
		"bytesRemoved":         bytesRemoved,
		"diagnosticsAvailable": diags.Available,
		"diagnosticsTimedOut":  diags.TimedOut,
		"diagnostics":          diags.Items,
	}
	if diags.DroppedDiagnostics > 0 {
		payload["droppedDiagnostics"] = diags.DroppedDiagnostics
	}
	return jsonContent(payload), false, nil
}

// applyRangeRewrite is the shared write path. Validates the range,
// reads + edits + atomic-renames the file, then reparses just this
// file's slice of the index so subsequent node_references sees the
// new state.
// node is the ADDRESS the caller aimed at ("main.go#Free"), which is what the
// result reports back. The range is how we do it; the node is what it means.
func (s *Server) applyRangeRewrite(node string, a rangeArgs, newText string, opts diagnosticOptions) ([]Content, bool, error) {
	if err := a.validate(); err != nil {
		return nil, true, err
	}
	abs, err := s.resolveFileArg(a.File)
	if err != nil {
		return nil, true, err
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", a.File, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, true, fmt.Errorf("stat %s: %w", a.File, err)
	}
	startOff, ok := lineColToByteOffset(content, a.StartLine, a.StartCol)
	if !ok {
		return nil, true, fmt.Errorf("start out of range: %d:%d", a.StartLine, a.StartCol)
	}
	endOff, ok := lineColToByteOffset(content, a.EndLine, a.EndCol)
	if !ok {
		return nil, true, fmt.Errorf("end out of range: %d:%d", a.EndLine, a.EndCol)
	}
	if endOff > len(content) {
		endOff = len(content)
	}
	if startOff > endOff {
		return nil, true, fmt.Errorf("start byte offset %d > end %d", startOff, endOff)
	}

	out := make([]byte, 0, len(content)-(endOff-startOff)+len(newText))
	out = append(out, content[:startOff]...)
	out = append(out, newText...)
	out = append(out, content[endOff:]...)

	oc, err := s.applyBytes(abs, content, out, info.Mode().Perm(), opts)
	if err != nil {
		return nil, true, err
	}
	if c, isErr, handled := batchResponse(oc); handled {
		return c, isErr, nil
	}
	// The lines are part of the target here: a range rewrite did NOT touch the
	// whole file, and a note that said "updated app.go" would overstate it.
	label := fmt.Sprintf("%s:%d-%d", a.File, a.StartLine, a.EndLine)
	if oc.Rejected {
		return jsonContent(oc.rejection(label)), true, nil
	}
	payload := map[string]any{
		"note":         editNote("updated", label, endOff-startOff, len(newText)),
		"node":         node,
		"replacedFrom": map[string]int{"line": a.StartLine, "col": a.StartCol},
		"replacedTo":   map[string]int{"line": a.EndLine, "col": a.EndCol},
		"bytesRemoved": endOff - startOff,
		"bytesAdded":   len(newText),
	}
	oc.attach(payload)
	return jsonContent(payload), false, nil
}

// applyWholeFileWrite is the {file, newText} no-range branch: create
// the file if missing, otherwise overwrite the whole contents. Same
// atomic temp + Rename path the range form uses; preserves the
// existing file's mode when overwriting, defaults to 0644 when
// creating.
func (s *Server) applyWholeFileWrite(file, newText string, opts diagnosticOptions) ([]Content, bool, error) {
	abs, err := s.resolveFileArg(file)
	if err != nil {
		return nil, true, err
	}
	created := false
	mode := os.FileMode(0o644)
	var orig []byte // pre-edit bytes for revert; nil on create
	if info, err := os.Stat(abs); err == nil {
		mode = info.Mode().Perm()
		if existing, err := os.ReadFile(abs); err == nil {
			orig = existing
		}
	} else if os.IsNotExist(err) {
		created = true
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, true, fmt.Errorf("mkdir parent: %w", err)
		}
	} else {
		return nil, true, fmt.Errorf("stat %s: %w", file, err)
	}

	out := []byte(newText)
	oc, err := s.applyBytes(abs, orig, out, mode, opts)
	if err != nil {
		return nil, true, err
	}
	if c, isErr, handled := batchResponse(oc); handled {
		return c, isErr, nil
	}
	if oc.Rejected {
		return jsonContent(oc.rejection(file)), true, nil
	}
	verb := "updated"
	if created {
		verb = "created"
	}
	payload := map[string]any{
		"note":         editNote(verb, file, len(orig), len(out)),
		"node":         file,
		"created":      created,
		"bytesRemoved": len(orig),
		"bytesAdded":   len(out),
	}
	if !created {
		s.attachEditAmplification(payload, file, abs, orig, oc.final(out))
	}
	oc.attach(payload)
	return jsonContent(payload), false, nil
}

// Thresholds for attachEditAmplification. The floor keeps small files quiet —
// rewriting a 2KB file to change 40 bytes is not worth a word. The ratio is
// set well above any honest whole-file edit (a reformat, a codegen refresh)
// and well below what was measured.
const (
	editAmplifyMinBytes = 8 << 10
	editAmplifyRatio    = 20
)

// addressSkipClasses are classes that must never be handed back AS AN ADDRESS.
// `module` is the package clause — one per file, named for the last path
// segment, and in some grammars spanning the whole file — so the innermost
// enclosing symbol of line 1 of TerminalToolbarViewPager.java is `io`, and
// `…/TerminalToolbarViewPager.java#io` is a legal address that answers
// nothing. Measured live on the volcycle bench 2026-08-04: 5 of the first 7
// enclosingSymbol values were package clauses.
var addressSkipClasses = map[string]bool{"module": true}

// attachEditAmplification adds `editedNode` — the ADDRESS of the declaration a
// whole-file rewrite actually changed — when the payload dwarfs the change.
//
// Measured on the volcycle bench 2026-08-04: 17 edits sent 489KB of newText to
// change 5.7KB, an 85x amplification, the worst being 68,079 bytes to change
// 45. Every one was the same shape — address the FILE, set newText to the
// whole file with one declaration altered — because the run never addressed a
// symbol (0 of 52 reads, 0 of 17 edits) and so never held a span it could
// replace directly.
//
// Like enclosingSymbol on reads, this is a FIELD and not a sentence: the same
// run ignored the read hint's prose 44 times out of 44 while acting on
// addresses constantly. It reports rather than refuses — a whole-file rewrite
// is legitimate (a reformat, regenerated code), and the caller has already
// succeeded by the time this runs. What it removes is the excuse of not
// knowing which node to address next time.
func (s *Server) attachEditAmplification(payload map[string]any, file, abs string, orig, out []byte) {
	if len(out) < editAmplifyMinBytes {
		return
	}
	// The changed REGION, not the length delta. `return 1` -> `return 2` moves
	// no bytes at all while rewriting the file around it, so a delta-based
	// measure reports zero on exactly the edit worth reporting.
	pre := 0
	for pre < len(orig) && pre < len(out) && orig[pre] == out[pre] {
		pre++
	}
	suf := 0
	for suf < len(orig)-pre && suf < len(out)-pre &&
		orig[len(orig)-1-suf] == out[len(out)-1-suf] {
		suf++
	}
	changed := max(len(orig)-pre-suf, len(out)-pre-suf)
	if changed == 0 || len(out) < changed*editAmplifyRatio {
		return
	}
	line := 1 + bytes.Count(out[:pre], []byte("\n"))
	sym := s.enclosingSymPathSkipping(abs, line, map[string][]symbols.Symbol{}, addressSkipClasses)
	if sym == "" {
		return
	}
	payload["editedNode"] = file + "#" + sym
	payload["editedNodeHint"] = fmt.Sprintf(
		"sent %d bytes to change %d. Address %s#%s directly — node_edit replaces that "+
			"declaration's span, so newText is just the declaration.", len(out), changed, file, sym)
}

// applyDiffRewrite is the {file, diff} branch: parse the unified
// diff, apply against the file's current content, atomic write
// back. Errors surface the hunk/line that caused the mismatch so the
// agent can regenerate the patch against fresh content. File must
// already exist — create-on-write goes through the no-range path.
func (s *Server) applyDiffRewrite(file, diff string, opts diagnosticOptions) ([]Content, bool, error) {
	abs, err := s.resolveFileArg(file)
	if err != nil {
		return nil, true, err
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", file, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, true, fmt.Errorf("stat %s: %w", file, err)
	}
	out, err := ApplyUnifiedDiff(content, diff)
	if err != nil {
		return nil, true, fmt.Errorf("apply diff: %w", err)
	}

	oc, err := s.applyBytes(abs, content, out, info.Mode().Perm(), opts)
	if err != nil {
		return nil, true, err
	}
	if c, isErr, handled := batchResponse(oc); handled {
		return c, isErr, nil
	}
	if oc.Rejected {
		return jsonContent(oc.rejection(file)), true, nil
	}
	payload := map[string]any{
		"file":         file,
		"bytesRemoved": len(content),
		"bytesAdded":   len(out),
	}
	oc.attach(payload)
	return jsonContent(payload), false, nil
}

// refreshFileInIndex re-extracts this file's slice into the index so
// node_references picks up the new state on the next call. Best
// effort: extractor lookup misses are silently ignored (the file just
// stays at its previous index entry, which is harmless).
func (s *Server) refreshFileInIndex(abs string, content []byte) {
	idx := s.getIndex()
	if idx == nil {
		return
	}
	lang := s.languageForFile(abs)
	if lang == "" {
		return
	}
	ex := symbols.DefaultExtractor(lang)
	if ex == nil {
		return
	}
	hits := ex.Extract(content)
	idx.Refresh(abs, lang, hits)
	s.parseCache.Put(lang, content, hits)

	// Comment markers (@see / @link / @ref / x-ref) get re-scanned
	// alongside the lexical pass. The Refresh call above only clears
	// lexical sites for this file; clear comment sites separately so
	// the new content's markers replace the prior snapshot.
	idx.RefreshCommentsForFile(abs)
	for _, ref := range symbols.ExtractCommentRefs(content) {
		switch ref.Confidence {
		case symbols.ConfidenceDeclared:
			idx.InsertDeclared(ref.Name, abs, lang, ref.Line, ref.Col)
		default:
			idx.InsertComment(ref.Name, abs, lang, ref.Line, ref.Col)
		}
	}
}

// -------------------------------------------------------------- node_refactor

// refactorOps is the nested shape node_refactor accepts: pass any
// non-empty subset of fields to apply that combination in one call.
// rename touches the identifier across the workspace; params rebuilds
// the function declaration's parameter list (and best-effort rewrites
// call sites); return rebuilds the result type.
type refactorOps struct {
	Rename string          `json:"rename,omitempty"`
	Params []refactorParam `json:"params,omitempty"`
	Return string          `json:"return,omitempty"`
}

type refactorParam struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// nonEmpty reports whether at least one refactor op is requested.
func (r refactorOps) nonEmpty() bool {
	return r.Rename != "" || r.Params != nil || r.Return != ""
}

func handleNodeRefactor(s *Server, sess sessionID, args json.RawMessage) ([]Content, bool, error) {
	var p struct {
		rangeArgs
		diagnosticOptions
		// New shape — preferred. Nested object so callers can bundle
		// multiple refactors in one tool call.
		Refactor refactorOps `json:"refactor"`
		// Legacy shape — kept for callers using the original
		// kind=rename, newName= surface. Equivalent to
		// refactor: {rename: <newName>}.
		Kind            string `json:"kind"`
		NewName         string `json:"newName"`
		IncludeComments *bool  `json:"includeComments"`
		// ApplyCandidates also renames the lexical name-match sites that are
		// guesses across namespaces (otherwise they're returned as candidates,
		// not touched). Explicit intent to act on a guess.
		ApplyCandidates bool `json:"applyCandidates"`
		// Node address ("<file>#<sym>") — resolves to the symbol's
		// identifier range (what a refactor pins on).
		Node string `json:"node"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return nil, true, fmt.Errorf("bad arguments: %w", err)
	}
	if p.Node != "" {
		if p.rangeArgs.StartLine != 0 || p.rangeArgs.StartCol != 0 || p.rangeArgs.EndLine != 0 || p.rangeArgs.EndCol != 0 {
			return nil, true, errors.New("pass either node or an explicit range, not both")
		}
		rn, err := s.resolveNodeAddr(p.Node)
		if err != nil {
			return nil, true, err
		}
		p.rangeArgs = rn.nameRange
	}
	if err := p.rangeArgs.validate(); err != nil {
		return nil, true, err
	}

	// Normalize legacy kind=rename into the nested shape so the rest
	// of the handler has one path.
	ops := p.Refactor
	if p.Kind != "" {
		switch p.Kind {
		case "rename":
			if p.NewName == "" {
				return nil, true, errors.New("newName is required when kind='rename'")
			}
			if ops.Rename != "" && ops.Rename != p.NewName {
				return nil, true, errors.New("conflicting rename: kind/newName and refactor.rename disagree")
			}
			ops.Rename = p.NewName
		default:
			return nil, true, fmt.Errorf("unsupported refactor kind: %q (use refactor:{...} instead)", p.Kind)
		}
	}
	if !ops.nonEmpty() {
		return nil, true, errors.New("refactor must specify at least one of {rename, params, return}")
	}
	signatureOps := ops.Params != nil || ops.Return != ""
	if !signatureOps {
		return s.refactorRename(p.rangeArgs, ops.Rename, p.IncludeComments, p.ApplyCandidates, p.diagnosticOptions, nil)
	}
	return s.refactorSignature(p.rangeArgs, ops, p.IncludeComments, p.diagnosticOptions)
}

// refactorSignature handles refactor ops that change a function's
// signature — params, return type, or both, optionally combined with
// a rename. Today this is Go-only; non-Go files at the range get a
// clear error.
//
// The signature rewrite is purely declaration-local: parameters /
// result are rebuilt; the body is left untouched. When rename is also
// set, the existing workspace-wide rename path runs in addition so
// callers get the new name. Best-effort call-site rewriting (drop
// removed args, insert zero values for added ones) lands in a follow-
// up; for now the diagnostic round-trip surfaces broken callers.
func (s *Server) refactorSignature(a rangeArgs, ops refactorOps, includeComments *bool, dopts diagnosticOptions) ([]Content, bool, error) {
	abs, err := s.resolveFileArg(a.File)
	if err != nil {
		return nil, true, err
	}
	lang := s.languageForFile(abs)
	if !signatureSupportedLanguage(lang) {
		return nil, true, fmt.Errorf("signature refactor not supported for language %q "+
			"(supported: go, typescript, python, java, kotlin, groovy, c, cpp, xml)", lang)
	}
	if lang == "xml" && ops.Return != "" {
		return nil, true, errors.New("xml has no return type; use params to rewrite an element's attributes")
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", a.File, err)
	}
	sig, err := symbols.FindFunctionSignature(lang, content, a.StartLine, a.StartCol)
	if err != nil {
		return nil, true, fmt.Errorf("parse %s: %w", a.File, err)
	}
	if sig == nil {
		return nil, true, fmt.Errorf("no function declaration at %s:%d:%d", a.File, a.StartLine, a.StartCol)
	}

	oldName := string(content[sig.Name.Start:sig.Name.End])

	// Apply signature-local edits via the language-dispatched
	// rewriter. We DON'T pass ops.Rename to the rewriter because the
	// workspace-wide rename path (refactorRename) needs to run across
	// every file, not just the declaration — it touches the name in
	// callers too. Local rename of just the declaration would leave
	// callers desynced. The rename is applied later, after the
	// signature edit lands.
	localOps := symbols.SignatureOps{
		Params: toSymbolsParams(ops.Params),
		Return: ops.Return,
	}
	out, n, err := symbols.RewriteSignature(content, sig, localOps)
	if err != nil {
		return nil, true, fmt.Errorf("rewrite signature: %w", err)
	}

	info, err := os.Stat(abs)
	if err != nil {
		return nil, true, fmt.Errorf("stat %s: %w", a.File, err)
	}
	// One validation txn spans the whole refactor — the declaration file, the
	// nested rename's files, and every caller — so a new error reverts them all.
	txn := s.beginValidationTxn(dopts)
	txn.record(pathToURI(abs), content)
	tmp := abs + ".poly-lsp-mcp.tmp"
	if err := os.WriteFile(tmp, out, info.Mode().Perm()); err != nil {
		return nil, true, fmt.Errorf("write temp: %w", err)
	}
	if err := os.Rename(tmp, abs); err != nil {
		_ = os.Remove(tmp)
		return nil, true, fmt.Errorf("rename: %w", err)
	}
	s.refreshFileInIndex(abs, out)

	results := []applyResult{{File: relPath(abs, s.getRoot()), Edits: n}}

	// Optional workspace-wide rename on top. Re-find the signature
	// in the post-edit content because byte offsets moved.
	postSig, err := symbols.FindFunctionSignature(lang, out, a.StartLine, a.StartCol)
	if err != nil || postSig == nil {
		return nil, true, fmt.Errorf("post-edit signature lookup failed: %v", err)
	}
	if ops.Rename != "" && ops.Rename != oldName {
		nameRangeArgs := nameRangeAfterSignature(a, postSig, out)
		renameContent, renameIsErr, renameErr := s.refactorRename(nameRangeArgs, ops.Rename, includeComments, false, diagnosticOptions{}, txn)
		if renameErr != nil {
			return renameContent, renameIsErr, renameErr
		}
		var renamePayload map[string]any
		if len(renameContent) > 0 {
			_ = json.Unmarshal([]byte(renameContent[0].Text), &renamePayload)
		}
		if extra, ok := renamePayload["results"].([]any); ok {
			for _, r := range extra {
				if m, ok := r.(map[string]any); ok {
					file, _ := m["file"].(string)
					if file == "" || file == results[0].File {
						continue
					}
					edits := 0
					if v, ok := m["edits"].(float64); ok {
						edits = int(v)
					}
					results = append(results, applyResult{File: file, Edits: edits})
				}
			}
		}
	}

	// Best-effort call-site rewriting: only meaningful when the
	// parameter count changes. Same-count signature edits leave
	// args alone — the type checker is the authority on whether
	// existing expressions still fit.
	currentName := oldName
	if ops.Rename != "" {
		currentName = ops.Rename
	}
	uris := []string{pathToURI(abs)}
	contentsByURI := map[string][]byte{uris[0]: out}
	if ops.Params != nil {
		callResults, callContents := s.rewriteCallSites(lang, currentName, ops.Params, txn)
		for _, cr := range callResults {
			if cr.File == results[0].File {
				results[0].Edits += cr.Edits
				continue
			}
			results = append(results, cr)
		}
		for u, c := range callContents {
			uris = append(uris, u)
			contentsByURI[u] = c
		}
	}

	diags := s.collectDiagnostics(uris, contentsByURI, dopts)

	oc := txn.verify(diags)
	if c, isErr, handled := batchResponse(oc); handled {
		return c, isErr, nil
	}
	if oc.Rejected {
		rej := oc.rejection(oldName + " signature")
		rej["kind"], rej["oldName"], rej["newName"], rej["results"] = "signature", oldName, ops.Rename, results
		return jsonContent(rej), true, nil
	}
	// oc.Diags: collected again when formatting changed a file.
	payload := map[string]any{
		"kind":                 "signature",
		"oldName":              oldName,
		"newName":              ops.Rename,
		"filesChanged":         len(results),
		"results":              results,
		"diagnosticsAvailable": oc.Diags.Available,
		"diagnosticsTimedOut":  oc.Diags.TimedOut,
		"diagnostics":          oc.Diags.Items,
	}
	if oc.Diags.DroppedDiagnostics > 0 {
		payload["droppedDiagnostics"] = oc.Diags.DroppedDiagnostics
	}
	oc.annotate(payload)
	return jsonContent(payload), false, nil
}

// signatureSupportedLanguage reports whether RewriteSignature has a
// per-language implementation.
//
// SQL, XML and Markdown are absent on purpose: a signature refactor
// rewrites a callable AND its call sites, and none of the three has a
// call expression to rewrite. Swift is absent for want of an
// implementation: its call sites carry argument LABELS (`f(name: x)`),
// so padding a call with zero values or rendering `name: Type` params
// would write code that does not compile.
func signatureSupportedLanguage(lang string) bool {
	switch lang {
	case "go", "typescript", "python",
		"java", "kotlin", "groovy", "c", "cpp",
		// XML's parameter list is an element's ATTRIBUTES; it has no
		// return type, which refactorSignature rejects explicitly.
		"xml":
		return true
	}
	return false
}

// rewriteCallSites walks every file in the index that mentions
// funcName (filtered to the supplied language) and rewrites its
// argument lists to match the new parameter count. Three cases per
// call site:
//
//   - count matches: skip (type-only changes left for diagnostics)
//   - new < old: drop trailing args
//   - new > old: append zero-value placeholders for the new positions
//
// Per-site outcomes return as applyResult entries (one per touched
// file); contents-by-URI for the diagnostic round-trip.
func (s *Server) rewriteCallSites(language, funcName string, params []refactorParam, txn *validationTxn) ([]applyResult, map[string][]byte) {
	idx := s.getIndex()
	if idx == nil {
		return nil, nil
	}
	files := map[string]bool{}
	for _, site := range idx.Lookup(funcName) {
		if site.Language == language {
			files[site.File] = true
		}
	}
	if len(files) == 0 {
		return nil, nil
	}

	symParams := toSymbolsParams(params)
	target := len(params)

	var results []applyResult
	updated := map[string][]byte{}
	root := s.getRoot()
	for file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		sites, err := symbols.FindCallSites(language, content, funcName)
		if err != nil || len(sites) == 0 {
			continue
		}
		type rewrite struct {
			start, end int
			newText    string
		}
		var edits []rewrite
		for _, cs := range sites {
			if cs.Skipped != "" {
				continue
			}
			if len(cs.CurrentArgs) == target {
				continue
			}
			newInner, err := symbols.RewriteCallSiteArgs(language, cs.CurrentArgs, symParams)
			if err != nil {
				continue
			}
			edits = append(edits, rewrite{
				start:   cs.ArgsInnerStart,
				end:     cs.ArgsInnerEnd,
				newText: newInner,
			})
		}
		if len(edits) == 0 {
			continue
		}
		sort.Slice(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
		out := append([]byte(nil), content...)
		for _, e := range edits {
			next := make([]byte, 0, len(out)-(e.end-e.start)+len(e.newText))
			next = append(next, out[:e.start]...)
			next = append(next, e.newText...)
			next = append(next, out[e.end:]...)
			out = next
		}
		info, err := os.Stat(file)
		if err != nil {
			continue
		}
		txn.record(pathToURI(file), content)
		tmp := file + ".poly-lsp-mcp.tmp"
		if err := os.WriteFile(tmp, out, info.Mode().Perm()); err != nil {
			continue
		}
		if err := os.Rename(tmp, file); err != nil {
			_ = os.Remove(tmp)
			continue
		}
		s.refreshFileInIndex(file, out)

		results = append(results, applyResult{
			File:  relPath(file, root),
			Edits: len(edits),
		})
		updated[pathToURI(file)] = out
	}
	return results, updated
}

// toSymbolsParams converts the MCP-side refactorParam shape into the
// symbols-package Param shape (same fields, different package).
func toSymbolsParams(params []refactorParam) []symbols.Param {
	if params == nil {
		return nil
	}
	out := make([]symbols.Param, len(params))
	for i, p := range params {
		out[i] = symbols.Param{Name: p.Name, Type: p.Type}
	}
	return out
}

// nameRangeAfterSignature returns a rangeArgs covering the name of a
// freshly-rewritten signature, so the workspace rename can pin on
// the right token. Line/col are 1-based; computed from byte offsets
// inside `content`.
func nameRangeAfterSignature(orig rangeArgs, sig *symbols.FunctionSignature, content []byte) rangeArgs {
	startLine, startCol := byteOffsetToLineColPos(content, sig.Name.Start)
	endLine, endCol := byteOffsetToLineColPos(content, sig.Name.End)
	return rangeArgs{
		File:      orig.File,
		StartLine: startLine, StartCol: startCol,
		EndLine: endLine, EndCol: endCol,
	}
}

// byteOffsetToLineColPos converts a 0-based byte offset to a 1-based
// (line, col) position. Mirrors lineColToByteOffset's inverse.
func byteOffsetToLineColPos(content []byte, offset int) (int, int) {
	if offset > len(content) {
		offset = len(content)
	}
	line, col := 1, 1
	for i := 0; i < offset; i++ {
		if content[i] == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

// txn threads a shared validation transaction from a caller (refactorSignature
// runs a nested rename inside its own txn). nil = standalone: this call owns a
// fresh txn and verifies/reverts at the end.
//
// includeComments is tri-state. nil = the default: comment and prose mentions
// are rewritten too, unless the old name is a plain word (see plainWordName).
// An explicit true or false overrides both the default and that guard.
func (s *Server) refactorRename(a rangeArgs, newName string, includeComments *bool, applyCandidates bool, opts diagnosticOptions, txn *validationTxn) ([]Content, bool, error) {
	ownTxn := txn == nil
	if ownTxn {
		txn = s.beginValidationTxn(opts)
	}
	idx := s.getIndex()
	if idx == nil {
		return []Content{{Type: "text", Text: "index not built (no workspace root configured)"}}, true, nil
	}
	abs, err := s.resolveFileArg(a.File)
	if err != nil {
		return nil, true, err
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", a.File, err)
	}
	name, err := readRangeText(content, a)
	if err != nil {
		return nil, true, err
	}
	if name == "" {
		return nil, true, errors.New("range is empty; pass the identifier's nameStart/nameEnd range")
	}

	// A @derived name (a derivation-graph node: gat operation, sqlc column,
	// Android resource) always cascades: rename every source it derives from,
	// the derived name and every reference, in this one transaction. The
	// rename never refuses; the reply says what cascaded and the way back.
	// A narrower change is a staged batch of plain edits (commit:false).
	cascade := s.getDerivRoots(name)
	if len(cascade) > 0 {
		applyCandidates = true // cascade: rename the sources + every reference
	}

	// Prefer a TYPE-SCOPED rename from the child language server: it resolves
	// the symbol by its declaring type, so renaming payments.Gateway.IsLive
	// touches only that method's decl/impls/usages, never the unrelated
	// llm.Rewriter.IsLive. Only a tree-sitter-only language (no child LSP)
	// falls through to the lexical path and its collision guard.
	// A cascade spans languages (schema column, resolver, client), so it
	// skips the single-language server and takes the name-keyed path.
	var lspEdits []resolvedEdit
	var triedLSP bool
	var lspErr error
	if len(cascade) == 0 {
		lspEdits, triedLSP, lspErr = s.goplsRenameEdits(a, newName)
	}
	if triedLSP && lspErr != nil {
		// A server serves this file but refused — surface it. Do NOT fall
		// back to lexical: that is the unsafe path this replaces.
		return jsonContent(map[string]any{
			"kind": "rename-error", "oldName": name, "newName": newName, "error": lspErr.Error(),
		}), true, nil
	}

	var resolved []resolvedEdit
	var candidates []symbols.Site
	resolvedBy := "lsp"
	if triedLSP {
		resolved = lspEdits
	} else {
		resolvedBy = "lexical"
		resolved, candidates = s.buildRenameEdits(name, newName, applyCandidates)
		// GUARDRAIL (lexical path only): a lexical rename rewrites every
		// occurrence of `name` workspace-wide. When the name is DECLARED in
		// more than one package with no authoritative site coupling them,
		// those declarations are almost certainly UNRELATED symbols that
		// merely share the name — renaming all corrupts the ones the caller
		// didn't mean (dogfood: ab_bench islive-rename). Refuse, show the
		// collision, rather than silently damage code.
		// A cascade declares the name in several places ON PURPOSE.
		if collisions := s.lexicalRenameCollision(name, resolved, idx.LookupExisting(name)); len(cascade) == 0 && len(collisions) > 0 {
			pkgs := map[string]struct{}{}
			for _, c := range collisions {
				pkgs[c.Package] = struct{}{}
			}
			return jsonContent(map[string]any{
				"kind":       "rename-blocked",
				"reason":     "lexical-collision",
				"oldName":    name,
				"newName":    newName,
				"packages":   len(pkgs),
				"collisions": collisions,
				"note": fmt.Sprintf(
					"BLOCKED: %q is declared in %d packages by symbols that share the name but are probably UNRELATED. This rename is lexical (name-keyed, not type-scoped, because no language server serves this file), so applying it would rewrite EVERY %q across the workspace — including the declarations you did NOT mean — and corrupt them. Inspect `collisions`. To rename only the one you intend, edit its declaration and usages with scoped node_edit oldText/newText (unique per node).",
					name, len(pkgs), name),
			}), true, nil
		}
	}

	cascadeSources, cascadeRefs := 0, 0
	for _, e := range resolved {
		if atDerivSource(cascade, e) {
			cascadeSources++
		} else {
			cascadeRefs++
		}
	}

	// Comment and prose mentions: the symbol index never sees them, so a
	// rename that stopped at identifiers left stale names in docs. Default ON.
	// A workspace-wide word-boundary scan finds them; \b anchors keep
	// partial-word matches (thisUserID) out.
	var commentMentions map[string]int // file → mentions rewritten
	skippedMentions := 0
	if includeComments == nil || *includeComments {
		more := s.findCommentMentions(name, newName, resolved, idx.LookupExisting(name))
		if includeComments == nil && plainWordName(name) {
			// "save", "data", "get" are English: rewriting every one in
			// prose would corrupt docs. Counted so the reply can say so.
			skippedMentions = len(more)
		} else {
			resolved = append(resolved, more...)
			commentMentions = map[string]int{}
			for _, e := range more {
				commentMentions[e.RelFile]++
			}
		}
	}
	byFile := map[string][]resolvedEdit{}
	order := []string{}
	for _, e := range resolved {
		if _, ok := byFile[e.AbsFile]; !ok {
			order = append(order, e.AbsFile)
		}
		byFile[e.AbsFile] = append(byFile[e.AbsFile], e)
	}

	results := make([]applyResult, 0, len(order))
	newContents := map[string][]byte{}
	for _, abs := range order {
		edits := byFile[abs]
		rel := edits[0].RelFile
		// Recorded without validation too: a kept rename is formatted
		// from the originals (format.go).
		if orig, rerr := os.ReadFile(abs); rerr == nil {
			txn.record(pathToURI(abs), orig)
		}
		n, err := applyFileEdits(abs, edits)
		if err != nil {
			results = append(results, applyResult{File: rel, Skipped: err.Error()})
			continue
		}
		// After write, reparse the file's slice.
		if newContent, err := os.ReadFile(abs); err == nil {
			s.refreshFileInIndex(abs, newContent)
			newContents[pathToURI(abs)] = newContent
		}
		lines, truncated := touchedLines(edits)
		results = append(results, applyResult{
			File: rel, Edits: n, Lines: lines, LinesTruncated: truncated,
		})
	}

	uris := make([]string, 0, len(newContents))
	for u := range newContents {
		uris = append(uris, u)
	}
	sort.Strings(uris)
	diags := s.collectDiagnostics(uris, newContents, opts)

	// Only the OWNER of the txn verifies — a nested rename (inside a signature
	// refactor) just records into the shared txn; the outer op reverts.
	var oc editOutcome
	if ownTxn {
		oc = txn.verify(diags)
		diags = oc.Diags // collected again when formatting changed a file
		mapFormattedLines(results, oc.FormatFiles)
		if c, isErr, handled := batchResponse(oc); handled {
			return c, isErr, nil
		}
		if oc.Rejected {
			rej := oc.rejection(name + " → " + newName)
			rej["kind"], rej["oldName"], rej["newName"], rej["results"] = "rename", name, newName, results
			return jsonContent(rej), true, nil
		}
	}

	payload := map[string]any{
		"kind":                 "rename",
		"oldName":              name,
		"newName":              newName,
		"filesChanged":         len(results),
		"results":              results,
		"resolvedBy":           resolvedBy,
		"diagnosticsAvailable": diags.Available,
		"diagnosticsTimedOut":  diags.TimedOut,
		"diagnostics":          diags.Items,
	}
	// State that the job is DONE and workspace-wide, in the RESULT — models
	// act on results, not tool descriptions. Dogfood: after ONE rename that
	// reported filesChanged:9, the model re-ran it per-file (hitting "no such
	// symbol" errors) and hand-patched comments, ~6 wasted calls after the
	// task was already complete. This note closes the loop.
	if len(results) > 0 {
		scope := "type-scoped by the language server (only this symbol's declaration, implementations, and usages)"
		if resolvedBy != "lsp" {
			scope = "name-matched (no language server for this file; collision-guarded)"
		}
		note := fmt.Sprintf(
			"DONE — rename %q → %q, %s, across %d file(s) in this ONE call. "+
				"Every touched site is listed in results[].lines — check those if you want to verify, "+
				"but do NOT re-run the rename per-file or search/replace to \"finish\".",
			name, newName, scope, len(results))
		if includeComments != nil && !*includeComments {
			note += " Any occurrences left are in comments/strings/prose (not identifiers) and were intentionally skipped — pass includeComments:true to rename those too."
		}
		payload["note"] = note
	}
	if len(cascade) > 0 {
		payload["cascade"] = s.cascadeReport(name, newName, cascade, cascadeSources, cascadeRefs)
	}
	if len(commentMentions) > 0 {
		files := make([]string, 0, len(commentMentions))
		for f := range commentMentions {
			files = append(files, f)
		}
		sort.Strings(files)
		changed := make([]map[string]any, 0, len(files))
		total := 0
		for _, f := range files {
			changed = append(changed, map[string]any{"file": f, "mentions": commentMentions[f]})
			total += commentMentions[f]
		}
		payload["commentsChanged"] = changed
		if includeComments == nil {
			payload["commentsNote"] = fmt.Sprintf(
				"Also rewrote %d comment/prose mention(s) of %q in %d file(s) (commentsChanged). "+
					"For a code-only rename, revert this rename and repeat it with includeComments:false.",
				total, name, len(files))
		}
	}
	if skippedMentions > 0 {
		payload["commentMentionsSkipped"] = skippedMentions
		payload["commentsNote"] = fmt.Sprintf(
			"%q is a plain word, so %d comment/prose mention(s) were NOT rewritten (they may be ordinary English). "+
				"To rewrite them too, revert this rename and repeat it with includeComments:true.",
			name, skippedMentions)
	}
	if diags.DroppedDiagnostics > 0 {
		payload["droppedDiagnostics"] = diags.DroppedDiagnostics
	}
	oc.annotate(payload)
	// Guessed (lexical, cross-namespace) sites are RECOMMENDED, not actioned —
	// surface them so the caller can review and opt in with applyCandidates:true.
	if len(candidates) > 0 {
		root := s.getRoot()
		recs := make([]map[string]any, 0, len(candidates))
		for _, c := range candidates {
			recs = append(recs, map[string]any{
				"file": relPath(c.File, root), "line": c.Line, "col": c.Col,
				"language": c.Language, "confidence": confidenceLabel(c.Confidence),
			})
		}
		payload["candidates"] = recs
		payload["candidatesNote"] = "lexical name-match sites NOT renamed (a guess across namespaces). " +
			"Review and re-run with applyCandidates:true to include them."
	}
	return jsonContent(payload), false, nil
}

// plainWordName reports whether name is all lowercase ASCII letters: no
// digits, underscores or internal capitals. Such a name (save, data, get) is
// also an ordinary English word, so its prose mentions are not renamed by
// default; a name like fetchUser or user_id is unambiguous.
func plainWordName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return true
}

// findCommentMentions runs a workspace-wide word-boundary scan for
// name and returns a resolvedEdit per match whose position isn't
// already covered by `existing`. Used by node_refactor with
// kind=rename + includeComments=true to pick up comments / prose /
// non-indexed file types the symbol index intentionally skips.
//
// codeSites are the index's identifier sites for name; they are skipped so
// this scan only adds comments, prose and non-indexed files.
//
// Word-boundary anchoring keeps partial-word matches out (`thisUserID`
// won't match `\bUserID\b`). Aliasing safety is implicit: the
// rewriter still replaces the matched bytes verbatim, and we only
// match the exact name.
func (s *Server) findCommentMentions(name, newName string, existing []resolvedEdit, codeSites []symbols.Site) []resolvedEdit {
	root := s.getRoot()
	if root == "" {
		return nil
	}
	type loc struct {
		abs  string
		line int
		col  int
	}
	seen := map[loc]bool{}
	for _, e := range existing {
		seen[loc{e.AbsFile, e.Line, e.Col}] = true
	}
	// An indexed identifier site is CODE. A same-named symbol the rename did
	// not target (another package's Ping, when gopls scoped the rename to one
	// type) must stay untouched; only what the index never sees is fair game.
	for _, c := range codeSites {
		if c.Confidence != symbols.ConfidenceComment {
			seen[loc{c.File, c.Line, c.Col}] = true
		}
	}
	re, err := regexp.Compile(`\b` + regexp.QuoteMeta(name) + `\b`)
	if err != nil {
		return nil
	}
	var out []resolvedEdit
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skipScanDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Size() > maxScanSize {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		newlines := scanNewlineOffsets(data)
		for _, m := range re.FindAllIndex(data, -1) {
			line, col := byteOffsetToLineCol(m[0], newlines)
			key := loc{path, line, col}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, resolvedEdit{
				AbsFile: path,
				RelFile: relPath(path, root),
				Line:    line,
				Col:     col,
				OldText: name,
				NewText: newName,
			})
		}
		return nil
	})
	return out
}

const maxScanSize = 1 << 20 // 1 MiB per file; mirrors the lexical pass

// skipScanDir names directories that are never source: build output, vendored
// copies, and TOOL STATE.
//
// That last class is the one that bites. A tool whose state lives inside the
// workspace will index itself, and if that state contains a COPY of the
// workspace the index becomes mostly copies. Measured in a real repo: dun keeps
// its per-session git worktrees in .dun/worktrees, 16 of them had accumulated,
// and every workspace-wide query came back 100% stale duplicates — the live
// files did not fit under the limit at all. The agent driving it responded
// rationally by giving up on workspace-wide search and grepping file by file.
//
// `_fixture` is the same class arriving from the other direction: a benchmark
// probe's SEED workspace, copied into a scratch dir to run, never compiled in
// place. The `_` prefix is why — the go tool skips `_`-prefixed directories for
// package discovery, which is exactly how a fixture holding deliberately broken
// code coexists with `go build ./...`. This index should honour the same marker
// the toolchain does.
//
// Demonstrated on this repo the day bench/probes landed: its
// find-render-entrypoints fixture is a pinned snapshot of our own mcp package,
// so `func name=handleModernNodeQuery` returned TWO matches — the live one and a
// stale copy — and a grep for `func skipScanDir` turned up this function twice.
// Only `_fixture`, not every `_` name: Jekyll's `_posts` is real content a
// markdown query should still reach.
func skipScanDir(name string) bool {
	if symbols.IsSkipDir(name) {
		return true
	}
	switch name {
	case ".poly-lsp-mcp", // this tool's own index
		".dun",     // dun's state: sessions AND per-session worktrees
		"_fixture": // a bench probe's seed workspace, not source of this repo
		return true
	}
	return false
}

// scanNewlineOffsets returns the byte offset of every '\n' in data,
// sorted. Used by byteOffsetToLineCol to convert a byte offset into
// (line, col) in O(log n) per match.
func scanNewlineOffsets(data []byte) []int {
	var out []int
	for i, b := range data {
		if b == '\n' {
			out = append(out, i)
		}
	}
	return out
}

// byteOffsetToLineCol converts a byte offset into 1-based (line, col).
// Mirrors offsetToLineCol in internal/bindings — duplicated here so
// internal/mcp doesn't import that package's internals.
func byteOffsetToLineCol(offset int, newlines []int) (int, int) {
	lo, hi := 0, len(newlines)
	for lo < hi {
		mid := (lo + hi) / 2
		if newlines[mid] < offset {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	line := lo + 1
	lineStart := 0
	if lo > 0 {
		lineStart = newlines[lo-1] + 1
	}
	return line, offset - lineStart + 1
}

// -------------------------------------------------------------- rename helpers

// resolvedEdit carries the absolute path alongside the wire-shape
// file path so refactorRename can read/write without re-joining root.
type resolvedEdit struct {
	AbsFile string
	RelFile string
	Line    int
	Col     int
	OldText string
	NewText string
}

// applyResult is the wire shape returned per file the refactor touched
// (or skipped with a reason).
type applyResult struct {
	File    string `json:"file"`
	Edits   int    `json:"edits,omitempty"`
	Skipped string `json:"skipped,omitempty"`
	// Lines are the 1-based lines this op actually touched in File.
	// Reporting them is what lets a caller VERIFY a rename instead of
	// re-deriving it: dogfooding showed models spending ~30 calls
	// grep-auditing a correct filesChanged:9 because the result gave
	// them a count and nothing to check it against.
	Lines          []int `json:"lines,omitempty"`
	LinesTruncated int   `json:"linesTruncated,omitempty"`
}

// mapFormattedLines moves each result's touched lines to where they are
// after formatting changed its file (format.go).
func mapFormattedLines(results []applyResult, formats map[string]formatOutcome) {
	for i := range results {
		fo, ok := formats[results[i].File]
		if !ok || !fo.Changed {
			continue
		}
		for j, line := range results[i].Lines {
			results[i].Lines[j] = mapLine(fo.before, fo.edits, line)
		}
	}
}

// maxReportedLines caps the per-file line list. A rename across a huge
// file should not blow the caller's budget echoing hundreds of numbers —
// but the overflow is REPORTED, never silently dropped.
const maxReportedLines = 20

// touchedLines renders the sorted, de-duplicated lines a set of edits
// covers, plus how many were withheld by the cap.
func touchedLines(edits []resolvedEdit) ([]int, int) {
	seen := map[int]bool{}
	out := make([]int, 0, len(edits))
	for _, e := range edits {
		if seen[e.Line] {
			continue
		}
		seen[e.Line] = true
		out = append(out, e.Line)
	}
	sort.Ints(out)
	if len(out) > maxReportedLines {
		return out[:maxReportedLines], len(out) - maxReportedLines
	}
	return out, 0
}

// buildRenameEdits plans the rewrites for renaming `name` to `newName`. Returns the
// edits to apply plus the lexical CANDIDATES that were NOT actioned (guessed sites
// held back unless applyCandidates is set — see chooseRenameSites). Aliasing safety:
// per-site on-disk text must equal name; mismatches are skipped so aliasing bindings
// don't substitute the wrong token.
// renameDecl is one declaration of a name found by the lexical-collision
// guard: which package it lives in, the owning symbol path, and where.
type renameDecl struct {
	Package string `json:"package"`
	Owner   string `json:"owner"`
	File    string `json:"file"`
	Line    int    `json:"line"`
}

// lexicalRenameCollision reports the colliding declarations when a LEXICAL
// rename of `name` would be unsafe: the name is declared in MORE THAN ONE
// package and no authoritative (declared-binding / child-LSP) site couples
// those declarations. That is the signature of a coincidental name clash
// (e.g. IsLive on three unrelated interfaces) rather than one symbol's
// declaration plus its implementations — which stay within a package and so
// don't trip this. Returns nil when the rename is safe to apply lexically.
// Removed once semantic rename scopes edits by declaring type. Cheap: only
// runs on the purely-lexical path, and only parses the touched files.
func (s *Server) lexicalRenameCollision(name string, resolved []resolvedEdit, sites []symbols.Site) []renameDecl {
	for _, st := range sites {
		if st.Confidence >= symbols.ConfidenceDeclared {
			return nil // a declared binding / LSP result couples these — intentional
		}
	}
	byPkg := map[string][]renameDecl{}
	seen := map[string]bool{}
	for _, e := range resolved {
		if seen[e.AbsFile] {
			continue
		}
		seen[e.AbsFile] = true
		lang := s.languageForFile(e.AbsFile)
		if lang == "" {
			continue
		}
		content, err := os.ReadFile(e.AbsFile)
		if err != nil {
			continue
		}
		syms, err := symbols.FileSymbols(lang, content)
		if err != nil {
			continue
		}
		pkg := filepath.Dir(e.RelFile)
		for _, sym := range syms {
			if lastSeg(sym.Sym) != name {
				continue
			}
			byPkg[pkg] = append(byPkg[pkg], renameDecl{
				Package: pkg, Owner: sym.Sym, File: e.RelFile, Line: sym.NameStartLine,
			})
		}
	}
	if len(byPkg) <= 1 {
		return nil
	}
	var out []renameDecl
	for _, ds := range byPkg {
		out = append(out, ds...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		return out[i].Line < out[j].Line
	})
	return out
}

func (s *Server) buildRenameEdits(name, newName string, applyCandidates bool) ([]resolvedEdit, []symbols.Site) {
	idx := s.getIndex()
	if idx == nil {
		return nil, nil
	}
	action, cands := chooseRenameSites(idx.LookupExisting(name))
	sites := action
	if applyCandidates {
		sites = append(append([]symbols.Site(nil), action...), cands...)
		cands = nil // actioned, so not reported as outstanding candidates
	}
	fileCache := map[string][]byte{}
	out := make([]resolvedEdit, 0, len(sites))
	root := s.getRoot()
	for _, site := range sites {
		if !siteTextMatches(site, name, fileCache) {
			continue
		}
		out = append(out, resolvedEdit{
			AbsFile: site.File,
			RelFile: relPath(site.File, root),
			Line:    site.Line,
			Col:     site.Col,
			OldText: name,
			NewText: newName,
		})
	}
	return out, cands
}

// chooseRenameSites partitions Lookup results into the sites a rename should ACTION
// by default vs the lexical guesses it should only RECOMMEND. When any authoritative
// site exists (declared @derived/binding or a child-LSP result), those are actioned
// and the lexical name-matches are returned as candidates — a guess that needs
// explicit intent (applyCandidates) before it's touched. With no authoritative site
// (e.g. a single-language lexical rename), the lexical sites ARE the rename.
func chooseRenameSites(all []symbols.Site) (action, candidates []symbols.Site) {
	var declared, lexical []symbols.Site
	for _, s := range all {
		if s.Confidence >= symbols.ConfidenceDeclared {
			declared = append(declared, s)
		} else {
			lexical = append(lexical, s)
		}
	}
	if len(declared) > 0 {
		return declared, lexical
	}
	return lexical, nil
}

func siteTextMatches(site symbols.Site, name string, cache map[string][]byte) bool {
	data, ok := cache[site.File]
	if !ok {
		var err error
		data, err = os.ReadFile(site.File)
		if err != nil {
			return false
		}
		cache[site.File] = data
	}
	lineStart := 0
	current := 1
	for current < site.Line && lineStart < len(data) {
		nl := bytesIndexNewline(data[lineStart:])
		if nl < 0 {
			return false
		}
		lineStart += nl + 1
		current++
	}
	if current != site.Line {
		return false
	}
	nl := bytesIndexNewline(data[lineStart:])
	lineEnd := len(data)
	if nl >= 0 {
		lineEnd = lineStart + nl
	}
	line := data[lineStart:lineEnd]
	start := site.Col - 1
	end := start + len(name)
	if start < 0 || end > len(line) {
		return false
	}
	return string(line[start:end]) == name
}

func applyFileEdits(absFile string, edits []resolvedEdit) (int, error) {
	data, err := os.ReadFile(absFile)
	if err != nil {
		return 0, err
	}
	info, err := os.Stat(absFile)
	if err != nil {
		return 0, err
	}
	sorted := make([]resolvedEdit, len(edits))
	copy(sorted, edits)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Line != sorted[j].Line {
			return sorted[i].Line > sorted[j].Line
		}
		return sorted[i].Col > sorted[j].Col
	})
	out := data
	applied := 0
	for _, e := range sorted {
		offset, ok := lineColToByteOffset(out, e.Line, e.Col)
		if !ok {
			continue
		}
		end := offset + len(e.OldText)
		if end > len(out) {
			continue
		}
		if string(out[offset:end]) != e.OldText {
			continue
		}
		out = append(append(append([]byte{}, out[:offset]...), []byte(e.NewText)...), out[end:]...)
		applied++
	}
	if applied == 0 {
		return 0, nil
	}
	tmp := absFile + ".poly-lsp-mcp.tmp"
	if err := os.WriteFile(tmp, out, info.Mode().Perm()); err != nil {
		return applied, err
	}
	if err := os.Rename(tmp, absFile); err != nil {
		_ = os.Remove(tmp)
		return applied, err
	}
	return applied, nil
}

// -------------------------------------------------------------- shared helpers

func lineColToByteOffset(data []byte, line, col int) (int, bool) {
	pos := 0
	cur := 1
	for cur < line && pos < len(data) {
		nl := bytesIndexNewline(data[pos:])
		if nl < 0 {
			return 0, false
		}
		pos += nl + 1
		cur++
	}
	if cur != line {
		return 0, false
	}
	return pos + col - 1, true
}

func bytesIndexNewline(b []byte) int {
	for i, c := range b {
		if c == '\n' {
			return i
		}
	}
	return -1
}

func readRangeText(content []byte, a rangeArgs) (string, error) {
	startOff, ok := lineColToByteOffset(content, a.StartLine, a.StartCol)
	if !ok {
		return "", fmt.Errorf("start out of range: %d:%d", a.StartLine, a.StartCol)
	}
	endOff, ok := lineColToByteOffset(content, a.EndLine, a.EndCol)
	if !ok {
		return "", fmt.Errorf("end out of range: %d:%d", a.EndLine, a.EndCol)
	}
	if endOff > len(content) {
		endOff = len(content)
	}
	if startOff > endOff {
		return "", fmt.Errorf("start byte offset %d > end %d", startOff, endOff)
	}
	return string(content[startOff:endOff]), nil
}

// bindingSummary is the catalog entry shape shared between
// poly-lsp-mcp://bindings (resource) and any future tool that wants the
// catalog. Lives here so resources.go can import it without a circular
// reference.
type bindingSummary struct {
	Name      string     `json:"name"`
	SiteCount int        `json:"siteCount"`
	Languages []string   `json:"languages"`
	Sites     []siteJSON `json:"sites"`
}

func jsonContent(value any) []Content {
	// Compact (not indented): this output is consumed by an LLM, which parses
	// compact JSON fine — indentation is pure token waste, and the terse
	// structure/search shapes exist precisely to minimize tokens.
	raw, err := json.Marshal(value)
	if err != nil {
		return []Content{{Type: "text", Text: fmt.Sprintf("internal: %v", err)}}
	}
	return []Content{{Type: "text", Text: string(raw)}}
}

// atDerivSource reports whether edit e is the declaration of one of roots.
func atDerivSource(roots []bindings.DerivRoot, e resolvedEdit) bool {
	for _, r := range roots {
		if r.Source.File == e.AbsFile && r.Source.Line == e.Line {
			return true
		}
	}
	return false
}

// cascadeReport says what a derived rename cascaded over, which sources are
// outside contracts that now need a follow-up, and the way back.
func (s *Server) cascadeReport(name, newName string, cascade []bindings.DerivRoot, sources, refs int) map[string]any {
	wsRoot := s.getRoot()
	srcs := make([]map[string]any, 0, len(cascade))
	var contracts []string
	for _, r := range cascade {
		at := fmt.Sprintf("%s:%d", relPath(r.Source.File, wsRoot), r.Source.Line)
		srcs = append(srcs, map[string]any{"kind": r.Kind, "source": at})
		switch r.Kind {
		case "sqlc-column":
			oldCol, newCol := name, newName
			if r.Table != "" {
				oldCol, newCol = r.Table+"."+name, r.Table+"."+newName
			}
			contracts = append(contracts, fmt.Sprintf("renamed DB column %s → %s (%s): the database needs a migration (the code now expects the new name)", oldCol, newCol, at))
		case "gat-operation":
			contracts = append(contracts, fmt.Sprintf("renamed GraphQL operation %s → %s (%s): external clients calling it by name break", name, newName, at))
		}
	}
	rep := map[string]any{
		"mode":       "underlying",
		"sources":    srcs,
		"references": refs,
		"note": fmt.Sprintf("%q is @derived, so the rename cascaded: %d source declaration(s) and %d reference(s) renamed in one transaction. "+
			"For a narrower change (one source, a local alias), stage edits with commit:false and commit when right; to undo this one, rename %q back to %q.",
			name, sources, refs, newName, name),
	}
	if len(contracts) > 0 {
		rep["contracts"] = contracts
	}
	return rep
}

func relPath(abs, root string) string {
	if root == "" {
		return abs
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return abs
	}
	return rel
}

func confidenceLabel(c symbols.Confidence) string {
	switch c {
	case symbols.ConfidenceComment:
		return "comment"
	case symbols.ConfidenceLexical:
		return "lexical"
	case symbols.ConfidenceDeclared:
		return "declared"
	case symbols.ConfidenceLSP:
		return "lsp"
	}
	return "unknown"
}

// editNote states in one plain line what an edit ACTUALLY did — the target it
// landed on and the size of the change:
//
//	created plan.md (+4392)
//	updated app.go#Server.Start, -120 +145
//	deleted app.go#Old (-83)
//
// The structured fields carry the same facts, but a model skims them. A model
// asked for "plan.md" that wrote "plan" had `"file":"plan","created":true` in
// front of it and sailed straight past; the point of the note is that "created
// plan" is a sentence you have to actively misread. Cheap self-check: the
// result restates the request back, so a wrong target is visible at the moment
// it happens rather than at grading time.
//
// target is the addressed node (a "<file>#<sym>" address where one applies,
// else the file) so the note names what the caller aimed at, not just its file.
func editNote(verb, target string, removed, added int) string {
	switch {
	case removed == 0:
		return fmt.Sprintf("%s %s (+%d)", verb, target, added)
	case added == 0:
		return fmt.Sprintf("%s %s (-%d)", verb, target, removed)
	default:
		return fmt.Sprintf("%s %s, -%d +%d", verb, target, removed, added)
	}
}

// resolveFileArg turns a workspace-relative or absolute path from a tool
// argument into an absolute path CONFINED TO THE ROOT.
//
// An absolute path is allowed only when it lands inside the root: clients
// legitimately echo back absolute paths this server itself handed them, so
// rejecting every absolute path (the way a pure-relative jail would) breaks
// ordinary use. What is rejected is any path that ends up OUTSIDE the root,
// however it got there — absolute ("/etc/passwd") or climbing
// ("../../etc/passwd").
//
// Both holes were live: absolute paths returned verbatim, and filepath.Join
// CLEANS but does not CONFINE, so "../.." walked straight out. node_edit would
// then create the file, i.e. arbitrary writes anywhere the process could reach
// — from a server whose entire contract is --root.
//
// No root configured = explicitly unjailed; pass through.
func (s *Server) resolveFileArg(file string) (string, error) {
	root := s.getRoot()
	if root == "" {
		return file, nil
	}
	abs := file
	if !filepath.IsAbs(abs) {
		if missingLeadingSlash(root, file) {
			return "", fmt.Errorf("path %q looks like an absolute path missing its leading /: it repeats the root %s; pass %q or a path relative to the root",
				file, root, string(filepath.Separator)+filepath.Clean(file))
		}
		abs = filepath.Join(root, abs)
	}
	abs = filepath.Clean(abs)
	if relInside(root, abs) {
		return abs, nil
	}
	// The root and the path may spell one tree through different symlinks:
	// the daemon serves a root by its resolved path (/private/var/... on
	// macOS) while the client sends the path it sees (/var/...). Compare
	// the resolved forms, and answer in the root's spelling, the one the
	// index keys files by.
	if rr, err := filepath.EvalSymlinks(root); err == nil {
		if ra, ok := resolveExisting(abs); ok && relInside(rr, ra) {
			rel, _ := filepath.Rel(rr, ra)
			return filepath.Join(root, rel), nil
		}
	}
	return "", fmt.Errorf("path escapes the workspace root: %q (paths must resolve inside %s)", file, root)
}

// missingLeadingSlash reports whether the relative path rel starts with
// the root's own absolute path, minus the leading separator:
// "Users/x/work/repo/plan.md" under root /Users/x/work/repo. Joined onto
// the root it would create <root>/Users/x/work/repo/..., which a tool
// call once did. The root's symlink-resolved spelling counts too.
func missingLeadingSlash(root, rel string) bool {
	r := filepath.ToSlash(filepath.Clean(rel))
	repeats := func(rt string) bool {
		p := strings.TrimLeft(filepath.ToSlash(filepath.Clean(rt)), "/")
		return p != "" && (r == p || strings.HasPrefix(r, p+"/"))
	}
	if repeats(root) {
		return true
	}
	rr, err := filepath.EvalSymlinks(root)
	return err == nil && rr != root && repeats(rr)
}

// rootSpelling maps an absolute path a child LSP returned onto the root's
// spelling. A child may answer with the resolved path of a file it was
// given by another spelling: sourcekit-lsp reports /private/var/... for a
// root opened as /var/... on macOS. Without this mapping the file reads as
// outside the root (an external stub, a "../../private/..." relative
// path). A path outside the root by every spelling is returned unchanged.
func (s *Server) rootSpelling(abs string) string {
	root := s.getRoot()
	if abs == "" || root == "" {
		return abs
	}
	abs = filepath.Clean(abs)
	if relInside(root, abs) {
		return abs
	}
	rr, err := filepath.EvalSymlinks(root)
	if err != nil {
		return abs
	}
	ra := abs
	if !relInside(rr, ra) {
		r, ok := resolveExisting(abs)
		if !ok || !relInside(rr, r) {
			return abs
		}
		ra = r
	}
	rel, _ := filepath.Rel(rr, ra)
	return filepath.Join(root, rel)
}

// relInside reports whether the cleaned absolute path abs is root or under
// it, lexically.
func relInside(root, abs string) bool {
	rel, err := filepath.Rel(root, abs)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveExisting resolves the symlinks of the cleaned absolute path abs
// that may not exist yet (a file node_edit creates): its deepest existing
// ancestor is resolved and the rest appended.
func resolveExisting(abs string) (string, bool) {
	rest := ""
	for p := abs; ; p = filepath.Dir(p) {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(r, rest), true
		}
		if filepath.Dir(p) == p {
			return "", false
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

// languageForFile dispatches by extension via the registry. Returns ""
// if the file's extension isn't registered.
func (s *Server) languageForFile(path string) string {
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	if ext == "" {
		return ""
	}
	lang := s.registry.LookupByExt(ext)
	if lang == nil {
		return ""
	}
	return lang.Name
}

// _ ensures the fs import isn't dead even if walking helpers move
// around in future refactors.
var _ fs.DirEntry

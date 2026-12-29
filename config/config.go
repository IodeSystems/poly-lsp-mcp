// Package config holds the language registry: how to recognize a file by
// extension and which child LSP / tree-sitter grammar handles it.
//
// The on-disk format is YAML. A single config file (default poly-lsp-mcp.yaml at
// the workspace root) declares languages; built-in defaults cover go/ts/py
// when no file is present.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/iodesystems/poly-lsp-mcp/segment"
)

// LSP describes how to launch a child language server. A nil *LSP means
// the language has no LSP backend and is served by tree-sitter only.
type LSP struct {
	Cmd  string   `yaml:"cmd"`
	Args []string `yaml:"args,omitempty"`
	Env  []string `yaml:"env,omitempty"`
	// TrustCleanDiagnostics: a clean diagnostics result from this server
	// (no new errors), versioned or not, may validate an edit. Off, a
	// result can only revert an edit; a clean one keeps it with
	// validationSkipped: lsp-unconfirmed. Unset, it is on for the servers
	// in trustedCleanByDefault (by the command's base name) and off for
	// any other. See TrustsCleanDiagnostics.
	TrustCleanDiagnostics *bool `yaml:"trust_clean_diagnostics,omitempty"`
}

// trustedCleanByDefault are the servers whose clean result validates an
// edit unless their lsp block sets trust_clean_diagnostics. Each versions
// its publishes, and a publish for a version is its analysis of that text
// (measured: gopls 0.24, clangd, pylsp 1.15). Not here:
//   - sourcekit-lsp: Xcode's on macos-14 published [] and the same
//     version's error 20 ms apart while its package loaded, and a stale
//     error stamped with a later version (CI, 9b7385f, 2026-10-27); a
//     version from it does not prove the text was analysed. Unversioned,
//     it publishes [] for a broken file before its build settings load.
//   - typescript-language-server 5.1.3: see docs/known-limits.md.
var trustedCleanByDefault = map[string]bool{"gopls": true, "clangd": true, "pylsp": true}

// TrustsCleanDiagnostics reports whether a clean result from this server
// may validate an edit: trust_clean_diagnostics when set, else whether
// the command's base name is in trustedCleanByDefault.
func (l *LSP) TrustsCleanDiagnostics() bool {
	if l.TrustCleanDiagnostics != nil {
		return *l.TrustCleanDiagnostics
	}
	name := strings.TrimSuffix(filepath.Base(l.Cmd), ".exe")
	return trustedCleanByDefault[name]
}

// Language is one entry in the registry.
type Language struct {
	Name       string   `yaml:"name"`
	Extensions []string `yaml:"extensions"`
	LSP        *LSP     `yaml:"lsp,omitempty"`
	TreeSitter string   `yaml:"treesitter,omitempty"`
	// OffByDefault: no client gets this language's child LSP unless it
	// turns it on (mcp --lsp-on, open option lspOn). See LSPOff.
	OffByDefault bool `yaml:"off_by_default,omitempty"`
	// RootMarkers are file names that mark a project root for this
	// language: `lsp add --root-marker`. symbols.DetectProjectRoots honours
	// them — every dir the walk finds holding one is a root for the
	// language — in addition to the built-in marker table in
	// symbols/roots.go.
	RootMarkers []string `yaml:"root_markers,omitempty"`
	// FormatOnEdit: an edit to this language's files that is kept is
	// formatted by its child LSP (range formatting over the changed
	// lines, else the whole file). Off unless set; a client overrides it
	// (mcp --format-on-edit / --no-format-on-edit). See FormatOnEdit and
	// mcp/format.go.
	FormatOnEdit bool `yaml:"format_on_edit,omitempty"`
}

// Binding declares that several physical sites (in files of any language)
// are part of the same cross-language entity. The Name is the canonical
// label workspace/symbol and references queries can use to find the
// whole set. Bindings are intentionally a separate concept from the
// lexical index: they encode *intent* the lexical extractor cannot
// recover (e.g., that a TS export and a Python class are the same
// concept, or that a YAML string value is "the same" as a Go type).
type Binding struct {
	Name  string        `yaml:"name"`
	Sites []BindingSite `yaml:"sites"`
}

// BindingSite addresses a position inside a file. Exactly one of Symbol /
// JSONPath / Regex must be set; the resolver dispatches on which is
// populated.
//
// Regex is a list — a single site may carry multiple patterns and the
// resolver applies each independently, unioning matches. This keeps the
// binding declaration compact when one concept spells itself several
// ways in the same file (e.g., backtick prose plus a code example).
type BindingSite struct {
	File     string   `yaml:"file"`
	Symbol   string   `yaml:"symbol,omitempty"`
	JSONPath string   `yaml:"jsonpath,omitempty"`
	Regex    []string `yaml:"regex,omitempty"`
}

// Schema declares a schema file the user wants poly-lsp-mcp to read for
// Tier-3 auto-bindings. Each named entity in the schema (proto message,
// openapi schema, jsonschema definition) becomes a declared binding
// whose sites cover (a) the declaration in the schema file and (b)
// every workspace occurrence of that name in any language.
type Schema struct {
	File    string `yaml:"file"`
	Dialect string `yaml:"dialect"` // proto | openapi | jsonschema
}

// Config is the on-disk shape.
type Config struct {
	Languages   []Language `yaml:"languages"`
	Bindings    []Binding  `yaml:"bindings,omitempty"`
	Schemas     []Schema   `yaml:"schemas,omitempty"`
	AutoSchemas bool       `yaml:"auto_schemas,omitempty"`
	// Shadows: nil (key absent) = DefaultShadows; [] = none. See shadow.go.
	Shadows []ShadowRule `yaml:"shadows,omitempty"`
	// Include: gitignore-style patterns the index covers even where a
	// heuristic leaves them out (over size, minified, LFS pointer, skipped
	// dir, nested repo, symlink leaving the root). Joined with --include.
	Include []string `yaml:"include,omitempty"`
	// AllowPaths / ExcludePaths: directories OUTSIDE the root that
	// node_read / node_edit reach, added to / removed from the defaults
	// (os.TempDir(), /tmp). Joined with --allow-path / --exclude-path.
	AllowPaths   []string `yaml:"allow_paths,omitempty"`
	ExcludePaths []string `yaml:"exclude_paths,omitempty"`

	// ProjectLanguages: the file declared languages:, which replace the
	// registry; the user's servers.yaml is then not merged. Not YAML.
	ProjectLanguages bool `yaml:"-"`
}

// Registry is the in-memory lookup view: extension → language. Built from a
// Config via Build. Extensions are normalized to lowercase, leading dot
// stripped, so callers may pass ".go", "go", or "GO" interchangeably.
type Registry struct {
	byExt   map[string]*Language
	byName  map[string]*Language
	order   []*Language
	shadows []ShadowRule
}

// Default returns the baked-in registry for go/ts/py plus tree-sitter-only
// entries for markdown/yaml/json. Used when no config file is found.
func Default() *Config {
	return &Config{
		Languages: []Language{
			{
				Name:       "go",
				Extensions: segment.Extensions("go"),
				LSP:        &LSP{Cmd: "gopls"},
				TreeSitter: "go",
			},
			{
				Name:       "typescript",
				Extensions: segment.Extensions("typescript"),
				LSP:        &LSP{Cmd: "typescript-language-server", Args: []string{"--stdio"}},
				TreeSitter: "typescript",
			},
			{
				Name:       "python",
				Extensions: segment.Extensions("python"),
				LSP:        &LSP{Cmd: "pylsp"},
				TreeSitter: "python",
			},
			{
				Name:       "markdown",
				Extensions: segment.Extensions("markdown"),
				TreeSitter: "markdown",
			},
			{
				Name:       "yaml",
				Extensions: []string{"yaml", "yml"},
				TreeSitter: "yaml",
			},
			{
				Name:       "json",
				Extensions: []string{"json"},
				TreeSitter: "json",
			},
			{
				// PostgreSQL: parsed by tree-sitter-sql (covers standard
				// SQL well enough for identifier extraction; pg-specific
				// constructs degrade gracefully). No default LSP — user
				// can wire postgrestools / sqls / sql-language-server via
				// poly-lsp-mcp.yaml if they want one.
				Name:       "sql",
				Extensions: segment.Extensions("sql"),
				TreeSitter: "sql",
			},
			{
				// Protobuf: registered so Build's walker visits .proto
				// files (otherwise extension-less means the universal
				// comment-marker scanner never runs over them, and
				// generator-emitted @ref markers in .proto would be
				// silently missed). Lexical pass; the bindings-side
				// proto schema parser is a separate path.
				Name:       "proto",
				Extensions: []string{"proto"},
				TreeSitter: "proto",
			},
			{
				// GraphQL SDL: same rationale as proto. Tools like gat
				// emit .graphql / .gql with embedded `@ref` markers in
				// """..."""-quoted descriptions; we need to walk them
				// to surface those markers.
				Name:       "graphql",
				Extensions: []string{"graphql", "gql"},
				TreeSitter: "graphql",
			},
			{
				// Java: tree-sitter only by default. jdtls is a heavy
				// child LSP (workspace build, hundreds of MB) — users who
				// want LSP-resolved edges wire it via poly-lsp-mcp.yaml;
				// the lexical + tree-sitter tiers work without it.
				Name:       "java",
				Extensions: segment.Extensions("java"),
				TreeSitter: "java",
			},
			{
				// Kotlin: tree-sitter only, same rationale as java —
				// kotlin-language-server wants a Gradle build and a JVM,
				// which is too heavy to spawn by default. `.kts` (Gradle
				// build scripts) parses with the same grammar, and on an
				// Android repo those scripts are where module names and
				// dependency coordinates live.
				Name:       "kotlin",
				Extensions: segment.Extensions("kotlin"),
				TreeSitter: "kotlin",
			},
			{
				// Groovy: tree-sitter only, same rationale as java/kotlin.
				// `.gradle` (the Groovy build DSL) is registered here;
				// `.gradle.kts` has extension `.kts` and belongs to kotlin,
				// so the two never collide. A Jenkinsfile is Groovy too but
				// has NO extension, and the registry keys on extension
				// alone — claiming "" would claim every LICENSE and
				// Makefile in the tree, so Jenkinsfiles stay unrouted.
				Name:       "groovy",
				Extensions: segment.Extensions("groovy"),
				TreeSitter: "groovy",
			},
			{
				// C. clangd is the default child LSP: it works degraded
				// without a compile_commands.json and simply fails to
				// spawn when absent, exactly like gopls.
				Name:       "c",
				Extensions: segment.Extensions("c"),
				LSP:        &LSP{Cmd: "clangd"},
				TreeSitter: "c",
			},
			{
				// C++. `.h` belongs HERE, not to c: the C++ grammar is a
				// superset, so a C header still parses correctly under it,
				// while a C++ header named .h (the ecosystem norm — LLVM,
				// Chromium, most of Google) would degrade to ERROR nodes
				// under the C grammar and lose every class in the file.
				// The cost is cosmetic: a pure-C repo labels its headers
				// "cpp".
				Name:       "cpp",
				Extensions: segment.Extensions("cpp"),
				LSP:        &LSP{Cmd: "clangd"},
				TreeSitter: "cpp",
			},
			{
				// Swift. sourcekit-lsp ships with every Swift toolchain:
				// Xcode puts an xcrun shim at /usr/bin/sourcekit-lsp, a
				// swift.org toolchain on Linux puts it beside `swift`.
				// Absent, it fails to spawn like clangd. It resolves a
				// SwiftPM package (Package.swift) on its own; an Xcode
				// project needs a buildServer.json (xcode-build-server),
				// which doctor and the setup notification point at.
				Name:       "swift",
				Extensions: segment.Extensions("swift"),
				LSP:        &LSP{Cmd: "sourcekit-lsp"},
				TreeSitter: "swift",
			},
			{
				// XML: lexical, same rationale as yaml/json — the value
				// is the string-literal site, not an AST. On Android the
				// whole cross-language graph is string-keyed: a resource
				// `@+id/foo` answers to Java's `R.id.foo`, and a
				// preference `app:key="x"` answers to a Java constant
				// holding "x". Neither is compiler-checked, so the index
				// is the only thing that can see the pair.
				Name:       "xml",
				Extensions: []string{"xml"},
				TreeSitter: "xml",
			},
			{
				// Storyboard / XIB: Interface Builder XML, but NOT the
				// xml language. A storyboard puts key= on almost every
				// element (key="view", key="frame", …), so XMLExtractor
				// would add hundreds of junk nodes; symbols'
				// StoryboardExtractor indexes only the Swift-facing
				// names (customClass, outlet property, action
				// selector). TreeSitter: "xml" is required to pass
				// Build's LSP-or-TreeSitter validation, mirroring the
				// xml entry. The lexical index dispatches on the
				// language name via symbols.DefaultExtractor, so
				// "storyboard" reaches StoryboardExtractor; FileSymbols
				// dispatches "storyboard" to StoryboardFileSymbols,
				// which walks only the Swift-facing names
				// (customClass, outlet property, action selector).
				// No .xml extension
				// is claimed here, so the xml language keeps .xml.
				Name:       "storyboard",
				Extensions: []string{"storyboard", "xib"},
				TreeSitter: "xml",
			},
		},
	}
}

// Load reads a YAML config file from path. Returns the parsed Config.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// LoadOrDefault loads from path if it exists; otherwise returns
// Default(). The bool return is true when the on-disk file was used.
//
// When the on-disk file omits a `languages:` section, the defaults are
// merged in. This is the usual case: most users only override
// bindings or schemas, and an empty registry would invisibly break
// the lexical index (no files would walk, no symbols would surface).
func LoadOrDefault(path string) (*Config, bool, error) {
	c, err := Load(path)
	if err == nil {
		c.ProjectLanguages = len(c.Languages) > 0
		if !c.ProjectLanguages {
			c.Languages = Default().Languages
		}
		return c, true, nil
	}
	if os.IsNotExist(err) {
		return Default(), false, nil
	}
	return nil, false, err
}

// Build validates the config and produces a Registry. Returns an error if
// two languages claim the same extension or any required field is missing.
func (c *Config) Build() (*Registry, error) {
	r := &Registry{
		byExt:  make(map[string]*Language, len(c.Languages)*2),
		byName: make(map[string]*Language, len(c.Languages)),
	}
	for i := range c.Languages {
		lang := &c.Languages[i]
		if lang.Name == "" {
			return nil, fmt.Errorf("language %d: name is required", i)
		}
		if _, dup := r.byName[lang.Name]; dup {
			return nil, fmt.Errorf("duplicate language name: %s", lang.Name)
		}
		r.byName[lang.Name] = lang
		r.order = append(r.order, lang)
		if len(lang.Extensions) == 0 {
			return nil, fmt.Errorf("language %s: at least one extension required", lang.Name)
		}
		for _, ext := range lang.Extensions {
			ext = normalizeExt(ext)
			if other, dup := r.byExt[ext]; dup {
				return nil, fmt.Errorf("extension %q claimed by both %s and %s", ext, other.Name, lang.Name)
			}
			r.byExt[ext] = lang
		}
		if lang.LSP == nil && lang.TreeSitter == "" {
			return nil, fmt.Errorf("language %s: must declare at least one of lsp / treesitter", lang.Name)
		}
	}
	r.shadows = c.Shadows
	if r.shadows == nil {
		r.shadows = DefaultShadows()
	}
	for i, s := range r.shadows {
		if s.Name == "" || len(s.Over) == 0 || len(s.Hides) == 0 {
			return nil, fmt.Errorf("shadow rule %d: name, over and hides are required", i)
		}
		for j := range s.Over {
			s.Over[j] = normalizeExt(s.Over[j])
		}
		for j := range s.Hides {
			s.Hides[j] = normalizeExt(s.Hides[j])
		}
	}
	return r, nil
}

// LookupByExt returns the language for the given file extension, or nil if
// no language is registered. Accepts ".go", "go", "GO" — all equivalent.
func (r *Registry) LookupByExt(ext string) *Language {
	return r.byExt[normalizeExt(ext)]
}

// LookupByName returns the language by its declared name.
func (r *Registry) LookupByName(name string) *Language {
	return r.byName[name]
}

// Languages returns all registered languages in registration order.
func (r *Registry) Languages() []*Language {
	out := make([]*Language, len(r.order))
	copy(out, r.order)
	return out
}

func normalizeExt(s string) string {
	s = strings.TrimPrefix(s, ".")
	return strings.ToLower(s)
}

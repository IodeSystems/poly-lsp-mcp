# Design: why poly-lsp-mcp is the way it is

This file records decisions and the reasons for them. Work items are aw4
issues in project `poly-lsp-mcp`, not entries here. The MCP tool schemas
(`mcp/modern.go`) are the source of truth for the tool surface; this file
does not repeat them.

## Position

The target: a **live, no-build, multi-language, reference-aware,
edit-capable code querier with a predictable, explainable cost model**,
driven by an LLM agent in the middle of a task.

- **The consumer is a model, not a security engineer.** A grammar the model
  already knows (CSS selectors). Partial answers say so (`conf` labels, a
  budget blow that says it stopped, `:explain`, `>N` floors). This prevents
  hallucination; a person supplies their own doubt, a model does not.
  Token-lean, composable output over rich reports.
- **The unoccupied intersection:** {live + no-build} x {cross-file
  reference edges with a precision ladder} x {mutation} x {predictable
  cost}. CodeQL / Glean / Kythe / Sourcegraph buy the reference graph with a
  build or batch extractor per language and cannot rewrite.
  ast-grep / Comby / Semgrep rewrite live but have no cross-file graph.
- **The precision ladder:** lexical -> tree-sitter-scoped -> LSP-resolved,
  each row labelled (`conf: lsp | lexical | unsettled`). `lexical` means the
  name is unique in the workspace (certain without an LSP); `unsettled`
  means two or more same-named declarations and no LSP settled it (a guess,
  with candidates).

### Non-goals

- Dataflow / taint / points-to. That needs the build and batch we refuse.
- Out-scaling Sourcegraph / Glean on multi-repo. A single owned root is home.
  The daemon serving many roots is process sharing, not a scope change.
- Indexing the whole host filesystem; we index inside the git root.
- Replacing any child LSP. We multiplex.
- Sandboxing child LSPs. They run as the user.
- Windows, until someone asks.

### Ownership domains

The precision pass crosses out of the workspace by definition (gopls into
the stdlib, tsserver into `node_modules`, pylsp into `site-packages`). A far
end outside the root is an **external stub** (`module@version#sym`,
`domain: external`, read-only, `[not indexed]`), never a false local match.

- **Decided (Carl):** crossing into libraries is opt-in; the default stays
  workspace-bounded. Revisit only if adoption data shows agents want the
  cross-lib answer unprompted.
- **Rule:** nothing new may hard-code the single-root assumption deeper.
  `treeNode.domain` (`""` = owned, `"external"`) is the axis that will gate
  mutation and budget.

## Design rule: fields, not prose

Measured on the volcycle bench (2026-08-04/05; a real agent, a real Android
app): a read hint that said, in first position, "re-read with lineLimit=N"
was ignored **44 of 44** times. Adding `enclosingSymbol` as a **field** (no
prose) took paging hints 44 -> 0 and `lineLimit` use 0 -> 23. Four attempts
to teach through description prose failed (the space rule, an llm-bench
A/B, `:root > *`, the read hint).

So: hand back an address the caller can paste, not a sentence telling it
what to do. The same applies inside a payload: Go serializes map keys in
order, so an `action` field that sorts before `diagnostics` is read, while
the same text after 1,500 characters of diagnostics is not
(`incompleteEditAction`, `mcp/validate.go`).

Corollary: **do not rewrite `modern.go`'s description to improve
adoption.** Across two bench sets x three description variants, the
spec-first description already saturates reach and graph-first on neutral
ground; the most verbose variant did worse (more grep scaffolding).

## Selector language

- **A space is always a node boundary** (2026-08-03, breaking, `656114e`).
  `func[path=a.go]` filters; `func path=a.go` descends; a bare attribute is
  its own `*[...]`. The earlier "bare attribute attaches" exception lived
  only in the `?` help, which 2 of 426 measured calls asked for. Zero real
  selectors used the old form after the change.
- **`|` is an operator only before another test** (2026-08-04, Carl).
  Measured: 0 real boolean ORs against 19 regex alternations.
- References are edge pseudo-elements (`::in` / `::out`) with two orthogonal
  class axes, kind (`.call .type .import .implements`) x position
  (`.return .param .field .var`). `.implements` is LSP-native (Go structural
  typing has no lexical clause), so without a child LSP it is reported
  UNAVAILABLE, not empty.
- A workspace path is an id, so `node_query` accepts every address it
  prints. Absolute paths are refused: addresses are workspace-relative.
- `:recursive` is direct self-recursion confirmed by a child LSP. The
  lexical rung was tried and reverted (2026-08-04): a workspace-unique name
  says nothing about external declarations, and the first false positive was
  `func Write` calling `w.Write` (io.Writer's).
- Go keeps pointer/slice decoration on return segments (`*Config`,
  `[]Schema`) while java/kotlin/typescript/c strip it (Carl, 2026-07-27;
  documented on `goTypeSegment`).
- **Swift extensions have no node of their own; their members join the
  type** (2026-10-27, `symbols/swiftsymbols.go` `swiftExtensions`). An
  extension of a type declared in the same file is merged into it:
  `Greeter.wave` is one path whether `wave` is in the class body or an
  extension, and an overload split across the two reads `greet[1]`,
  `greet[2]` instead of two colliding `Greeter.greet`. An extension of a type
  declared elsewhere (`extension String`, `Greeter+Networking.swift`) files
  its members under the extended type, as a Go method is filed under its
  receiver; several such extensions in one file share one level, so their
  overloads disambiguate the same way. Cost: an extension block (with its
  conformance list and `where` clause) cannot be read or deleted as one
  node; its members can.
- Swift `init`, `deinit` and `subscript` are named by their keyword
  (`Greeter.init[2]`), the way Swift code spells them; their name range is
  the declaration, so rename does not pin on a keyword. `deinit` is class
  `ctor` (C++ files its destructors the same way).

### Query-wide scope: the `:with(...)` prelude (design pass)

Carl's sketch (2026-07-17), prior art CSS `@scope`, SQL `WITH`: a prelude
installing query-wide scope state, e.g. `:with(project.go)` or `:with(libs)`.
There is no query-wide scope in the language today — language classes
(`file.go`) cover the per-compound case, and `:with` is a different shape
that needs its own design. This section records the design decisions; the
public syntax is Carl's to fix (open questions at the end).

- **Subtree-as-root semantics (settled).** `:with(libs)` filters the project
  node's children to what lies under `libs/`; `:root` still matches
  `e.project`. The scope changes what the root's children are, not the root's
  identity. Implementation axis: `buildTreeFor` (`mcp/query.go:727`) already
  synthesizes the project node and walks the workspace into file nodes, so
  the scope is a prune at walk time, before evaluation. The address space is
  untouched — nodes under the scope keep their workspace-relative paths, so
  the "a workspace path is an id" rule and paste-back hold inside scope.

- **What does not change (the CSS `@scope` shape).** `@scope` changes what
  the scoping root's children are, not what the scoping root is; `:with` is
  the same move. So `:root` matching (the `collectMatches` comparison against
  the project node, `mcp/query.go:5115`) is untouched, `:root > *` then
  enumerates the filtered children — that is the feature, not a break — and
  relTop re-anchoring keeps anchoring at the unchanged root. No new code path
  for any of these; the filter flows through the existing walk.

- **Composition with language classes.** Language classes
  (`languageClassAliases`, `mcp/query.go:1991`) are a per-compound predicate
  on nodes; `:with(project.go)` is the same predicate applied at tree build.
  One alias table, two call sites: scope narrows the tree, classes test the
  nodes in it, and a compound class inside scope stays consistent with it.

- **Ownership domains: the driving use case.** This file's Ownership domains
  section decides (Carl) that "crossing into libraries is opt-in; the default
  stays workspace-bounded", and that `treeNode.domain` (`""` = owned,
  `"external"`) is the axis that gates mutation and budget. `:with(libs)` is
  that opt-in expressed as query state: the scope filter applies over owned
  nodes only and must not relabel an external stub (`domain: external`,
  `[not indexed]`) as in-scope.

- **Cost model.** Scope prunes the walk before evaluation, so a scoped query
  is cheaper than the same query with a per-compound path filter — budget
  accounting (`Nops` / `Nms`) sees the pruned tree. This keeps the promise
  that scope is the cheapest way to say "only here", preserving the
  predictable-cost position rather than taxing every query.

- **Syntax placement.** `:with(...)` is consumed once before the selector
  parse, riding the existing `splitExplain` split (`mcp/query.go:4053`,
  called at the three entry points `mcp/modern.go:293`,
  `mcp/query_text.go:81` and `:240`) — the same place `:explain` is split
  off. It is not part of the compound grammar, so no selector element changes
  meaning.

Open questions for Carl (public syntax is his to fix):

1. Token shape: `:with(...)` vs a bare `with(...)` vs a path-prefix sugar;
   and whether the argument is one scope or a list.
2. What a scope accepts: subtree path, language class, or ownership domain —
   all three, and how they combine inside one `:with`.
3. Behavior on an unknown or empty scope: refuse the query with a hint, or
   fall back to the whole workspace.
4. Whether `:explain` / `:root` output reports the installed scope, given
   the "fields, not prose" rule.

## Budgets

- Query `budget` carries a unit: `Nops` (deterministic work units) or `Nms`
  / bare number (wall clock). The omitted default is **10000ms** (Carl). A
  time-tripped result labels itself non-deterministic; `Nops` gives a
  reproducible cut. Both are capped (5M ops / 30 s).
- Index `--index-budget` defaults to `30000ms`. Over budget the build fails
  with a trace by directory and two remedies: get under it (`--exclude`,
  `.gitignore`) or raise it (a scaled suggestion). Tools refuse with the
  same text.
- Zero-result hints scale their probe allowance on the corpus
  (`50ms + 0.45ms/file`, cap 400 ms, `hintProbeBudget`): a flat 10 ms
  silenced every symbol probe on a cold corpus, a flat 50 ms fired on 1 run
  in 6. A hint that appears at random cannot be relied on.

## Indexing

- **git decides the file set.** Tracked files plus untracked-but-not-ignored
  ones (an agent's new file still indexes). Ignored, never untracked, is the
  filter: on `zdx-go` honouring `.gitignore` took 2,128,213 sites to
  471,029 (-78%).
- **Decided (Carl, 2026-10-24): `node_query` does not apply `.gitignore`.**
  Usage decides; skip dirs (`symbols/symbols.go` `skipDirs`) are reachable
  when a selector names them, and `include` patterns open any dead end.
- Edge cases are decided by heuristics and each is reported with how to
  refine or revert (Carl): not-a-project roots (home, `/`, a dir of clones)
  are refused before any build (`--index-anyway`); over 1 MiB, `*.min.*`,
  LFS pointers and skipped dirs are left out per file; symlinks inside the
  root are followed after plain files (dedupe by real path), bounded by
  `--symlink-depth` (4).
- **Per-root file cap, `--max-files` (default 50000)** (v0.5.1). A client
  machine went down when the daemon indexed a multi-repo root. A count pass
  runs the build's own selection before any read; over the cap `Build`
  returns `TooManyFilesError` (remedy: open one repo, `exclude`, or raise
  the cap). Independent of `--index-anyway`: that flag lifts the
  not-a-project refusal only, and a root can pass it and still be too big.
  `0` lifts the cap. `include` cannot narrow a root, so the remedy names
  `exclude` / `--exclude` and up to three nested repo paths.
- **The index thread is niced.** The build locks its goroutine to an OS
  thread and lowers that thread's priority (Linux nice 10; macOS
  `PRIO_DARWIN_THREAD` background). `--index-concurrency` (default 1)
  bounds parallel builds, so one multi-repo open cannot take every core.
- iOS trees: `Pods`, `Carthage`, `.build`, `.swiftpm`, `DerivedData`,
  `xcuserdata` and `*.xcassets` are skip dirs (vendored, generated, per-user,
  or one `Contents.json` per image). `.xcodeproj` contents and
  `.storyboard` / `.xib` have no registered extension and are not indexed;
  linking a storyboard's `customClass` / outlets to Swift is an aw4 issue
  (the XML extractor would read every `key=` attribute as a name).
- Python tool trees: `.venv`, `venv`, `.tox`, `site-packages` and `.eggs`
  are skip dirs (a virtualenv is vendored third-party, often 15x the
  first-party lines; `site-packages` and `.eggs` are listed because
  `pip install --target` and tox put them outside any `.venv` parent). A
  first-party dir literally named `venv` is the accepted risk: naming it or
  an `include` pattern opens it, like every skip dir.
- Shadowing: a lesser-typed file beside a stronger one (foo.js/foo.ts,
  foo.py/foo.pyi) is out of the index and broad queries, reachable by path.
- Markdown is structural: `section` nodes own their body; only headings,
  fenced code and inline code spans enter the index (prose out: 34,093 ->
  4,979 sites). Inline backtick spans stay in the index (dropping them breaks
  prose rename).
- The parse cache is content-keyed and shared, so identical bytes across
  worktrees parse once. A worktree index COW overlay was measured and not
  built (warm worktree build 93 ms vs 355 ms of gopls warmth that cannot be
  shared).

## Editing

- Rename tries the child LSP first (`textDocument/rename`, type-scoped).
  A server that serves the file but refuses returns an error and does not
  fall back to the lexical path. Lexical rename is blocked when the name is
  declared in more than one package with no authoritative coupling
  (`lexicalRenameCollision`): it once returned `filesChanged:15` and renamed
  an unrelated package.
- Rename rewrites comment and prose mentions by default; plain lowercase-word
  names are exempt. A derived rename (sqlc column, gat operation) always
  cascades and names the contracts it breaks (a DB column needs a migration,
  a GraphQL operation breaks clients). Narrower edits are a `commit:false`
  transaction.
- `lostWrites`: an edit that removes the last assignment to a name that is
  still read comes back with an `alert`. It reports, never refuses (removing
  a write is legitimate). Built after four bench runs deleted
  `mVirtualControlKeyDown = down` and killed Ctrl while every build passed.
- A trailing comment belongs to the line it sits on; a declaration owns its
  doc comment above and its trailing comment. `TestSiblingSpansDoNotOverlap`
  sweeps the repo (widen with `SWEEP_ROOT`).
- A ref-site address (`file@N`, `file@a-b`) is never the whole file
  (`modernNode.wholeFile`): the old predicate made `delete:true` on `@N`
  delete the file.
- **An edit waits for diagnostics of the edited text** (Carl, 2026-10-27;
  `waitForEditedText`). A publish that merely arrives after the didChange
  can describe the text before it: sourcekit-lsp publishes a just-opened
  file ~1 s later computed without build settings (a call to an undeclared
  function reads clean), and a broken edit made at bring-up was validated
  and kept. A publish carrying a document version counts when the version
  is the edit's or later; an unversioned one counts unless it is the first
  since the file's didOpen, and then the last of a burst (150 ms quiet) is
  taken. An unversioned publish that arrives while the child has a
  work-done progress open (the client advertises `window.workDoneProgress`)
  is not trusted when it has no errors: sourcekit-lsp 6.4.1, while
  "SourceKit-LSP: Reloading Package" is open, publishes [] for the open and
  for every change, and an edit made after the first of those was
  validated broken (v0.3.0 release, macos-15-intel; reproduced on Linux
  under a 5-20% CPU quota). One with errors is taken but can only revert:
  with no new errors the edit is not validated. When the child's last
  progress ends with no publish after the untrusted one, the text is sent
  again (didChange, same text, next version) and the answer to that is
  taken: sourcekit-lsp ends "Indexing" right after publishing a change and
  publishes nothing more (traced; without the resend 2 of 5 Linux e2e
  runs waited out the cap). The cost: a clean edit made while an
  unversioned server indexes is reported `lsp-timeout` when indexing
  outlasts `--validate-wait`. Versioned publishes (gopls) ignore progress. Capped by `--validate-wait` (2 s; per connection in daemon mode,
  `X-Poly-Validate-Wait`): past it the edit is kept with
  `validationSkipped: lsp-timeout` and a `validationNote`, and the stale
  diagnostics are not reported. **A clean result validates only from a
  trusted server** (Carl, 2026-10-27; `trust_clean_diagnostics` in a
  language's `lsp` block, `config.LSP.TrustsCleanDiagnostics`,
  `Child.TrustsCleanDiagnostics`). Unset, gopls, clangd and pylsp are
  trusted (by the command's base name) and every other server is not,
  sourcekit-lsp and typescript-language-server included. An untrusted
  server's result can revert an edit, but a clean one keeps it with
  `validated:false`, `validationSkipped: lsp-unconfirmed`, versioned or
  not; a trusted server's result, picked by the same rules, validates. A
  version does not prove the text was analysed: Xcode's sourcekit-lsp on
  macos-14 published [] for a broken edit's version while its package
  loaded and the error for the same version 20 ms later, and for the next
  (valid) edit a stale error stamped with that edit's version, then []
  for it (CI trace of 9b7385f; the trace cut the version off, the fake
  replay `xcode14` reproduces the failure with it). The edit's response
  and its new-error check read an edited file through the publish the
  wait took (`editedResult`), replaced by a later publish for the edited
  version or a later one, never by an unversioned or older publish the
  wait did not take: the stale error had been listed in a response
  reported validated. Measuring typescript-language-server 5.1.3 kept it
  untrusted (known-limits.md). Xcode's
  sourcekit-lsp on macos-15-intel answered a broken edit with [] under
  "Reloading Package", sent nothing when it ended, and answered the resent
  text with [] again 2 s later (CI, 87d9429): nothing in a publish says it
  lacks semantic errors (sourcekit-lsp computes syntactic ones only while a
  file has no build settings). A batch commit follows the same rule for
  its staged files. Pull diagnostics (`textDocument/diagnostic`) were
  measured and rejected: sourcekit-lsp 6.4.1 registers it when the client
  advertises it, then stops publishing, and answers a pull made before its
  build settings load at once with a full empty report for a broken file;
  only after its `workspace/diagnostic/refresh` does a pull carry the
  error. No better evidence than a publish. typescript-language-server
  5.1.3, clangd and pylsp 1.15 reject the request. The client declares
  `textDocument.publishDiagnostics` (no `versionSupport`):
  typescript-language-server 5.1.3 publishes nothing to a client that
  does not, so until 2026-10-27 every TS edit waited out the cap. gopls edit latency unchanged (median 452 ms over 10 warm edits,
  before and after each change). `POLY_LSP_CHILD_TRACE=1` logs what each
  child sends and the notifications sent to it; the Swift edit e2e sets
  it, so a CI failure shows the sequence.
- **A revert waits for diagnostics of the reverted text** (Carl,
  2026-10-27; `awaitRevert`). An edit's error baseline is read from the
  diagnostics store; a revert that returned at once left the reverted
  error there (gopls and typescript-language-server 5.1.3 coalesce the
  revert's change with the next one), and the same broken edit sent again
  was kept and reported `validated:true` (gopls 0.24: 5 of 5 retries). A
  revert (single edit, refactor, batch commit, `rollback:true`, a dropped
  session's rollback) sends the original text and waits for its result by
  an edit's rules (`collectDiagnostics`: its version or later, the
  unversioned rules, the sibling settle), capped by `--validate-wait`. When
  that wait ends without a result (or a create was undone by deleting the
  file, or the revert write failed), the next edit's baseline is unknown:
  it is the per-error minimum of the store's fingerprint and the one the
  reverted edit was judged against (`markBaselineUnknown`,
  `editBaseline`). An error the reverted edit added then counts as new
  again; an error there before it does not. The minimum, not "every error
  in the file is new": that would revert every edit to a file with a
  pre-existing error. Its cost is a false revert, when an error present
  before the reverted edit is fixed outside poly-lsp-mcp before the next
  edit and that edit brings it back. A false revert is reported and can
  be retried; a false `validated:true` is reported as proof. gopls, median of 10 warm edits: a rejected
  edit 454 ms before, 606 ms after (the revert's result and the 150 ms
  sibling settle); an accepted edit 453 ms both.

- **Files outside the root** (Carl, 2026-10-27; `mcp/outside.go`):
  `node_read` / `node_edit` take an absolute path under an allowed
  directory (`--allow-path`, default `os.TempDir()` and `/tmp`, minus
  `--exclude-path`), not indexed, not watched, parsed on demand; the
  address is the absolute path as given, cleaned. Validation is a
  tree-sitter parse (`validation: "parse-only"`): there is no project for a
  child LSP. `/tmp` is shared, so: no symlink component below the allowed
  directory (Lstat each; every open goes through `os.Root` with
  `O_NOFOLLOW`, which also refuses a symlink swapped in later), regular
  files of our uid only, a create only with `O_EXCL` in a directory of our
  uid, a rewrite via an `O_EXCL` temp file renamed over the target. The
  lists are per connection in daemon mode (`X-Poly-Allow-Paths`,
  `X-Poly-Exclude-Paths`), resolved by the proxy with its own `$TMPDIR`;
  a connection that sends none reaches nothing outside. The modern surface
  only (the legacy tools stay inside the root); the tool schemas do not
  mention it, the refusal names the allowed directories.

## Merge conflicts

Conflicts are nodes (`::conflict`, `::mine`, `::theirs`, `::base`, sides
carrying git's ref, since in a rebase "theirs" is your own commit).
Writes that straddle a marker are refused; straddling declarations are
withheld from results (they also skew ordinals). Each side is reconstructed
whole-file; side declarations are names + classes, never addresses, because
a reconstructed span does not address the bytes on disk. A conflict that
appears while running is announced (`logging` + `notifications/message`).

A descendant selector under a side node (`#'f.go'::mine func`) walks
symbol children hung off that side node, minted lazily from the same
whole-file reconstruction (gated on `ParsesCleanly`, so an unparseable
side yields none) and restricted to declarations starting inside that
region's side. Each child keeps both spans — reconstructed (`reconAt`)
and the disk span `reconSpanToDisk` maps it to — and addresses as
`f.go::mine#Name` (range form `f.go::mine@start-end` without a symbol
path). The `::side` tag is what keeps such an address from resolving
against the marker-laden disk bytes a bare `f.go#Name` would. Side rows
carry the same `node`/`type`/`@` keys as merged-file rows.

## Daemon

`mcp` proxies to one per-user daemon over a unix socket (the default since
`1be97d0`; `--no-daemon` or `POLY_LSP_NO_DAEMON=1` serves in-process): one
warm index, one child-LSP fleet, one parse cache for every client. README
"Daemon mode" covers use. Decisions:

- **Transport and trust** (Carl, 2026-07-23): gat/huma on a unix socket;
  peer credentials (same uid) plus declared root prefixes.
- **The allow list grows with opens** (Carl, 2026-10-24). The uid can run
  poly-lsp in-process on any root, so the list is no boundary against it;
  `/open` admits an existing directory outside every prefix and logs it.
- **Per-connection policy** is tighten-only: a client may add read-only or
  validate on top of the daemon baseline, never remove it.
- **One open batch per client session**, with commit-time change detection
  (Carl, 2026-07-23).
- **Root lifetime follows its clients** (Carl, 2026-10-24): last client gone
  -> child LSPs stop after `--root-lsp-grace` (1m); the index stays in an LRU
  of client-less roots capped by `--idle-roots-mb` (1024). Estimate =
  `CostReport.Bytes x 8` (measured live heap 5.8x cold / 3.6x index-only,
  ~9x after a resolved query; one repository).
- **One index per root, last open wins** on differing index options; holders
  get a `rebuilding` notice.
- **Blue/green upgrade:** green is `<exe> daemon --takeover-from <pid>`
  (not a `daemon serve` subcommand); the flock is passed on fd 3 so it is
  never free during the swap; green renames its socket over the main path
  (the path always names a listener). Upgrades are refused when not newer by
  `vcs.time`; two dirty builds of one commit are refused outright (their
  `vcs.time` ties, so the older-commit guard cannot keep them apart and
  they would hand the daemon back and forth — clean-to-dirty and
  dirty-to-clean upgrades of the same commit are unaffected); a build that
  fails twice is refused (`upgrade-failures.json`);
  `exe.prev` keeps the last good binary. A refused upgrade is notified to
  connected clients in-band (`notifications/message`, state `refused`)
  on the same channel as the `upgrading`/`failed` notices.
- **Defaults hold in daemon mode with no client flags** (v0.5.1). The daemon
  ignores a client's lifecycle flags (`--lsp-*`, `--proactive-open`,
  `--max-files`), so the safe values are the defaults of the daemon's own
  flags, not something a client must pass. The runaway-daemon crash
  happened with none passed.
- **`--memory-limit-mb`** sets the daemon's Go soft memory limit. `0` (the
  default) means auto: `min(2 GiB, 10% of RAM)`, unless `$GOMEMLIMIT` is
  set, which wins.
- **Saved lifetime settings in `<daemon home>/daemon.yaml`.** An
  auto-started daemon runs with no flags, so a hand-set lifetime value
  was lost at the next idle exit. Like `servers.yaml`, the file is
  user-owned in the daemon home (never a repository file, so it cannot
  set child commands for every client). It may hold only daemon-level
  lifetime settings: `idle_roots_mb`, `idle_exit`, `root_lsp_grace`,
  `index_concurrency`, `memory_limit_mb`, `lsp_idle_stop`,
  `lsp_max_rss_mb`, `lsp_psi_threshold`, `lsp_max_children`,
  `lsp_rss_budget_pct`, `lsp_mac_pressure_level` — all optional, missing
  means the built-in default. Security boundaries and per-connection
  policy (`socket`, `allow`, `read-only`, `validate`), per-client index
  options and child-LSP commands are rejected by name and not applied,
  while known fields still apply; a file that does not parse, or whose
  known field has the wrong type or a bad duration, is malformed as a
  whole, logged, and the daemon starts with defaults. Precedence is CLI
  flag > `daemon.yaml` > built-in default, applied only to flags not
  set on the command line and without marking them changed, so
  `replayFlags` does not bake file values into `daemon.json` Args;
  `--restart` and takeovers re-read the file on every start.
  `EffectiveDaemonSettings` reports the same precedence as
  key/flag/value/source rows for `doctor`/`status`.
- **Child LSPs die with the daemon.** Linux: each child starts in its own
  process group with Pdeathsig SIGKILL, from one spawner goroutine locked
  to an OS thread that never exits (Pdeathsig fires when the forking
  thread exits, golang/go#27505). Kill signals the group. macOS has no
  Pdeathsig. Every platform also records children (pid, start time, boot
  id, executable) in `<StatusDir>/<pid>.children`. Reaping runs when the
  daemon sets its status dir and every 30s: for a record whose owner is
  gone, SIGKILL each recorded process only if pid, start time, boot id and
  executable still match (a recycled pid is not killed). A record whose
  owner is alive (blue during a takeover) is left alone.
- Build identity is `<rev12>[+dirty]/<sha256(exe)[:8]>` from build info and
  the executable; nothing is stamped at link time.

## User child LSPs and the per-client switch

Carl approved, 2026-10-28. Users add child language servers; dun drives it
in daemon mode.

- **A user-level file, not a project file.** `<daemon home>/servers.yaml`.
  The shared daemon runs the commands the registry names; a file inside a
  repository must not make it run one, so a project `poly-lsp-mcp.yaml`
  still implies in-process, and its `languages:` replace the registry
  (servers.yaml is then not merged, in-process or in the daemon).
- **The daemon reads no file from its start directory.** An auto-started
  daemon inherited the client's working directory, and the default
  `--config` is the relative `poly-lsp-mcp.yaml`: an explicit `mcp
  --daemon` run in a repository made the shared daemon load that
  repository's file, so the file set child LSP commands for every client.
  Now the auto-started daemon (and an upgrade's new one) runs in the daemon
  home, and `daemon` loads a config file only from an explicit absolute
  `--config`; a relative one is refused. Both, because a person can also
  run `daemon` by hand from a repository.
- **The CLI owns the format.** `lsp add` / `lsp remove` write it (temp
  file + rename) after `config.MergeServers` validates the result; every
  reader runs the same merge, so a hand edit is held to the same rules
  (the daemon logs a bad file and keeps the registry it has).
- **Merge by language name.** A new name adds a language; an existing name
  overrides the fields given and keeps the rest; removing the entry
  restores the built-in. Turning a built-in off globally is an override
  with `off_by_default`, not a second mechanism (`off: true`): one field
  covers "off for everyone unless a client asks", and a client can still
  turn it on.
- **Reload on open, through the rebuild path.** The daemon re-reads the
  file (mtime and size, then hash) on each `/open`. A change bumps a
  registry generation; a root built under an older one is rebuilt by the
  same path an open with other index options takes (`rebuilding` notice,
  reason `servers`). It rebuilds the whole root, so every child of that
  root restarts, not only the changed language's; the parse cache keeps
  the re-index cheap. Roots no client opens keep the old registry until
  one does.
- **Per-client filtering on a shared child.** A child stays one per
  (root, language[, project root]); `lsp_off` / `lsp_on` are per session,
  carried on `/open` like excludes but kept out of the build options, so
  they never rebuild a root. The server filters per call: precision
  round-trips, edit diagnostics, the error fingerprint, sibling rollup and
  the rename round-trip skip an off language; an off edit is checked by a
  tree-sitter parse (`validationSkipped: lsp-off`). A child starts only
  when some session wants its language (`Manager.Defer` leaves it stopped,
  to wake on first use); it stops under the existing lifecycle, not when
  the session that wanted it leaves. A language with a child and no
  grammar has no sites in the index, so its child also starts on first
  use.

## Format on edit

Carl decided, 2026-10-28: off by default; on per language
(`format_on_edit` in servers.yaml, `lsp add <name> --format-on-edit`) and
per client (`mcp --format-on-edit` / `--no-format-on-edit`, carried on
`/open` like `lsp_off`, never rebuilding a root). Code: `mcp/format.go`.

- **What the servers declare** (measured 2026-10-28 on the dev box, an
  `initialize` probe; static capabilities, no dynamic registration within
  3 s of `initialized`):

  | server | documentRangeFormattingProvider | documentFormattingProvider |
  |---|---|---|
  | gopls 0.24.0 | no | yes |
  | typescript-language-server 5.1.3 | yes | yes |
  | clangd, pylsp, sourcekit-lsp | not installed here; not measured | |

  So Go is always formatted whole-file. The request is sent without the
  client declaring `formatting` / `rangeFormatting`: both servers above
  answer either way.
- **Range first, whole file second.** rangeFormatting over the whole lines
  the edit changed (common prefix / suffix of the text before and after),
  when declared; else formatting of the file. Whole-file formatting can
  change lines the edit did not touch; that is the server's choice of
  capability, reported as `formatted: "file"`.
- **Only a kept edit.** The format runs after validation keeps the edit
  (validated, or kept unvalidated: validation off, `lsp-timeout`,
  `lsp-unconfirmed`), never after a revert, and never on a staged
  (`commit:false`) edit: a batch formats each touched file once, after its
  commit. A refactor (rename, params/return) formats each file it changed
  once, after its own validation.
- **Never fails the edit.** An error, unreadable edits, or no answer
  within `--validate-wait` keep the unformatted edit and report
  `formatSkipped` (`error`, `timeout`) with `formatNote`. Other skips:
  `lsp-off` (the client has the child off), `no-lsp`, `no-capability`,
  `changed-on-disk` (the file is no longer the kept text). Off for the
  language and client: no field at all, so the default costs no tokens.
- **Post-format diagnostics: re-collected, not judged.** The format's
  TextEdits are not a new edit for validation: they are not compared with
  the error baseline and cannot revert anything. The language's own
  formatter is trusted not to add errors. But a single edit's result
  carries diagnostics with positions, and those must be the formatted
  file's, so when the format changed the text the diagnostics are
  collected again (`collectDiagnostics`, which is also the didChange to
  the child) and reported in place of the pre-format ones. If that wait
  times out the result says `diagnosticsTimedOut: true` while `validated`
  keeps the verdict on the edit itself. A batch commit's result carries no
  diagnostics: the child is sent didChange without a wait. A refactor's
  result collects again over its files.
- **The result describes the formatted file.** When the format changed the
  text, `formattedText` / `formattedLines` are the lines the edit changed
  as the file now holds them, so the next `oldText` is not stale;
  `editedNode` is computed from the formatted text; a rename's
  `results[].lines` are mapped through the format's edits. `replacedFrom` /
  `replacedTo` stay the span replaced in the file before the edit. Multi-
  file results report `formattedFiles` / `formatSkippedFiles` by file and
  say to re-read changed files.
- **FormattingOptions** are guessed from the file: tabs when a line is
  tab-indented, else spaces at the smallest indent found (4 when none).

## Child LSP CPU limits

A user added clangd as a child LSP; it used every core and the machine
crashed. clangd's worker count (`-j`) defaults to every hardware thread,
and it indexes in the background. The built-in `c` and `cpp` languages are
separate children that both run clangd, and the daemon serves several roots.

- Every child LSP runs at nice +10 (`syscall.Setpriority` after `Start`;
  Linux and macOS, a no-op elsewhere). A failure is logged, not fatal. On
  Linux this sets the main thread; threads created later inherit it, and
  `Start` returns before the child creates workers.
- A child whose resolved command is `clangd`, `clangd-<N>` or `clangd.exe`
  gets `-j=<j>` appended, `j = min(max(ceil(NumCPU/2), 1), 8)`. This is in
  `Spawn`, so a user `lsp add ... --cmd clangd` override is covered. An
  argument that already sets `-j` (`-j=N`, `-jN`, `-j N`, `--j...`) wins.
- The cap 8 is an assumption, not a measurement. Change `maxClangdJobs`
  (`multiplex/limits.go`) to move it.
- Not changed: the `c`/`cpp` children stay separate.
- `--proactive-open` is off by default (v0.5.1): opening every file at
  initialize started a child on every root and fed the diagnostics store
  before any tool asked. Diagnostics now cover files a tool has touched.

## Child LSP fleet caps

Per-root limits do not bound the daemon: N roots each stopped one child per
pressure interval, and nothing capped the child count across roots. One
`multiplex.Fleet` per daemon (the registry makes it; a stdio server's
Manager makes its own) is shared by every root's Manager.

- Defaults (v0.5.1): `--lsp-max-rss-mb` is `min(3 GiB, 15% of RAM)` when
  unset (an explicit value, `0` included, wins); `--lsp-idle-stop` is 10m.
  Both come from the daemon's own flags.
- `--lsp-max-children` (default 4): checked before a child starts (Start,
  wake). Over the cap, the least recently used child of any root and any
  language is stopped (reason `cap`). `--lsp-roots-max` still applies per
  language, first.
- `--lsp-rss-budget-pct` (default 25): every interval, while the summed
  child RSS is above that share of RAM, the largest child is stopped
  (reason `budget`).
- Memory pressure (PSI on Linux; on macOS `kern.memorystatus_vm_pressure_level`
  at or above `--lsp-mac-pressure-level`, default 2) stops at most one child per interval for the whole daemon.
- Stops are LRU (cap) or largest-first (budget); one pressure stop per
  interval for the whole daemon, because per-root stops multiplied by the
  number of roots.
- A child with a request in flight is never chosen. If every child is
  busy, the new child starts over the cap and the daemon logs it: a
  refused start would fail the request instead of degrading it.
- Crash restarts are not admission-checked: the crashed child already held
  its place.
- `status --json` has a `fleet` object per status file (cap, running
  count, summed RSS at the last check, budget bytes).

## Segmenter package

- `segment` exists so other modules (raglit, dun) can cut source files into
  declaration spans and Markdown sections without linking the rest of this
  module. `symbols` imports `config`, `internal/git` and `yaml.v3`; a
  consumer that only wants spans would pay for all of them.
- The symbol walk lives in `segment`. `symbols.FileSymbols` calls it, so the
  span list and the symbol list cannot drift. The tree-sitter walk was moved,
  not copied.
- Import rule: `segment` imports only `internal/ts` (the tree-sitter adapter)
  and the stdlib. No `config`, `internal/git`, yaml, LSP or MCP package.
  `TestDepsExcludeHeavyPackages` fails on a violation. Keep new shared walk
  helpers in `segment`, never import `symbols` back.
- `segment.Symbols` omits `argument`, `return` and `annotation` entries: they
  are slices of a declaration, not declarations a chunker cuts at.
- `segment/languages.go` owns the default extension -> language table for
  the languages with a grammar. `config.Default` builds those entries from
  `segment.Extensions`; config may import segment, never the reverse.
  Languages without a grammar (yaml, json, proto, graphql, xml) stay in
  config.

## Build, install, self-update

- `go install` needs only Go and builds the pure-Go runtime: gotreesitter
  with smacker's grammars converted by ts2go
  (`internal/ts/grammars/generate.sh`), about 10x slower to parse. The C
  runtime (smacker) is opt-in: `-tags treesitter_cgo` with `CGO_ENABLED=1`;
  the tag without cgo falls back to pure Go. Release builds, `make dist`,
  `make build`, `make install`, the self-rebuild and CI set the tag; only a
  bare `go install` gets pure Go. gotreesitter's
  bundled sql is a different grammar and its go/kotlin are newer revisions,
  hence the conversion.
- **No `-X` stamp** (diverges from the canon CLI-12). Self-rebuild reads
  `LSP_REBUILD_PATH` at runtime: a stamp travels with a copied binary, and
  whoever controls that path controls the binary. The path is vetted
  (absolute, owned by this uid, not world-writable, `go.mod` declares this
  module). `TestNoBuildTargetStampsTheBinary` guards it. Rebuild is temp +
  atomic rename (several clients start at once).
- Install commands printed by `doctor` pin a version, never a bare
  `@latest` (a proxy can cache an old `@latest`).
- OS calls live in per-OS files (`multiplex/proc_*`, `daemon/zombie_*`,
  `daemon/peercred_*`). macOS RSS and zombie checks use `ps`; PSI is Linux
  only, macOS reads the pressure level by sysctl; other OSes refuse peer creds. darwin is type-checked with
  `GOOS=darwin gopls check` (cgo blocks `go vet` cross-OS).
- CLI: cobra, one file per command; the bare binary is the LSP server
  (editors start it with no args); an unknown first word is an error, not
  the LSP server waiting on stdin. `tools/graphq` stays on stdlib flag.

## Tests as rules

- `TestLanguageBugMatrix` (+ `symbols/langmatrix_classes_test.go`) states a
  property once and runs it against every registered language. Each language
  lands in `ok`, `n/a`+reason, `KNOWN`+reason, or unmeasured (which fails); a
  `KNOWN` entry that starts passing also fails. Add a class whenever a bug
  turns out to be language-shaped.
- `TestModernToolSurfaceTokenBudget` (`mcp/tokcount_test.go`) bounds the
  tool-surface tokens. Each raise is justified in that file's comment.
- `TestFileAccessMatchesTheGuard` keeps the daemon proxy's file-access hook
  in step with the guard sites in `modern.go`.

## inotify watch budget and the shared skip list

A tsserver once held 30k of the 65,536 inotify watches (the limit is per
user, shared by every process), most of them under
`.claude/worktrees/*/node_modules` in a DUN worktree.

- One skip list: `internal/skipdirs` (leaf package, because `symbols`
  imports `config`). `symbols.IsSkipDir` and `config` schema detection use
  it. `skipdirs.IsWatchSkip` adds `.claude` and is used by the watcher,
  proactive open and schema detection. `.claude` is NOT in `IsSkipDir`: the
  index walk and queries must reach it to report a nested worktree as
  "worktree of this repo" and to let `--include` walk one
  (`TestQueryRollsUpWorktree`, `TestIncludeWalksNestedWorktree`).
  `selfupdate.go`'s prune list stays separate on purpose: it decides what
  can change the Go build, so it must stay short.
- `mcp/file_watch.go` reads `/proc/sys/fs/inotify/max_user_watches` (8192
  if unreadable, logged) and takes at most 10% of it. At the budget it stops
  adding watches and logs one warning listing the unwatched top-level dirs.
  A top-level dir using more than 5% of max gets its own warning. An
  `fsnotify.Add` ENOSPC is treated as the limit: one warning, then stop.
- The budget counts watched dirs, so the dir-create rewatch respects it;
  a removed or renamed dir frees its slot. A `.gitignore` change reloads
  the ignore filter but adds no watches.

### macOS and BSD: kqueue

On macOS a shared daemon (v0.5.2) ran at about 200% CPU for 12 hours with
every child LSP stopped. Not reproduced: Linux has no kqueue. Code review
found three causes that feed each other.

- **One fd per file.** fsnotify 1.10.1's kqueue backend opens an fd for
  every entry of each watched dir (`backend_kqueue.go`
  `watchDirectoryFiles`, `internalWatch`) and asks for every note,
  `NOTE_ATTRIB` included. The cost is the process's `RLIMIT_NOFILE`, which
  every root of a shared daemon draws on. Go raises the soft limit at
  start-up to the hard limit, capped on darwin at `kern.maxfilesperproc`
  (`syscall/rlimit_darwin.go`), so `Getrlimit` already reflects both. On
  kqueue the budget is 10% of that limit and a dir costs 1 + its entry
  count (`file_watch_kqueue.go`, `kqueueDirCost`); `EMFILE` stops the walk
  like `ENOSPC`. Linux keeps one unit per dir.
- **Chmod events are dropped.** kqueue reports an attribute change on any
  watched file as `Chmod`. A Chmod on `.gitignore` re-ran
  `git ls-files --others --ignored --directory` and replaced the ignore
  set, emptying its `git check-ignore` memo, so the next events each ran
  `git check-ignore` again; a Chmod on an indexed file re-read and
  re-parsed it. If macOS raises attribute events on read (atime, xattrs),
  the daemon's own reads fed this loop. Only Create, Write, Remove and
  Rename now count, in the watcher and in forwarding to children
  (`contentOp`). Measured with a PATH wrapper that logs git calls
  (`TestWatchChmodOnlyCostsNoGit`): before, one Chmod on `a.go` and one on
  `.gitignore` ran git 3 times; after, 0.
- **`.gitignore` re-resolves are debounced and content-checked**
  (`mcp/gitignore_reload.go`). Events coalesce for 500 ms into one flush.
  The flush hashes each queued `.gitignore` and runs `git ls-files` only
  when one changed. A `.gitignore` seen for the first time counts as
  unchanged when its mtime is more than 2 s older than the set's load time
  (`IgnoreSet.LoadedAt`; 2 s covers coarse mtime resolution). An unchanged
  flush keeps the set and its memo. A changed one replaces both: a new
  pattern can change a `check-ignore` answer even when the `ls-files`
  listing is the same, so the memo is not kept across a content change.

## poly-lsp-mcp watches files for its child LSPs

The server's own fsnotify watcher (above) also feeds the children. Every
child is told the client supports `workspace.didChangeWatchedFiles` with
`dynamicRegistration` and `relativePatternSupport` (`multiplex/child.go`
Initialize). A child that registers watchers (`client/registerCapability`)
gets the events they match as one `didChangeWatchedFiles` per 200 ms batch
(`mcp/child_watch.go`, `multiplex/watched_files.go`), and needs no inotify
watches of its own.

- **Advertised to every child** (2026-11-14). Measured with a probe client,
  capability off vs on: gopls 0.24 holds 0 inotify watches either way; with
  it on it registers two watchers (`**/*.{mod,work}` and
  `<root>/**/*.{go,mod,sum,work}`) and otherwise behaves the same; the
  existing gopls e2e tests pass. pylsp 1.15 and clangd 21 (Android NDK 29) register
  nothing and hold 0 watches either way. sourcekit-lsp is not measured.
- **typescript-language-server ≥ 6.1.0** also gets
  `initializationOptions: {tsserver: {useClientFileWatcher: true}}`
  (`multiplex/init_options.go`; version from `--version`, cached per
  binary). On the DUN mobile root, tsserver (TS 6.0.2) held 18,196 inotify
  watches without it and 0 with it; it registered 28 watchers in 6
  requests, nearly all `**/*` under the root and under ancestor and global
  `node_modules` dirs. In `TestTSServerUsesThisWatcher` (a 20-dir project)
  the tree holds 0 with the option and 46 without. An older version gets
  no option and one log warning.
- **Events are filtered, not patterns.** `<root>/**/*` covers
  `node_modules`, so matching a watcher says nothing about cost. A child
  hears only what the server's watcher sees: nothing inside a skipped dir
  (`skipdirs.IsWatchSkip`) or a gitignored dir, nothing outside the root.
  A skipped dir's own create and delete are forwarded.
- **Bases outside the root are not watched.** tsserver registers ancestor
  and global `node_modules` dirs; they get no events. Same rule as
  `node_read` outside the root (Editing, above).
- **Package installs.** The writes inside `node_modules` reach no child. A
  change to `package.json`, `package-lock.json`, `yarn.lock` or
  `pnpm-lock.yaml` adds a Changed event for the `node_modules` beside it,
  if that exists. Measured with tsls 6.1.0 + TS 6.0.2 on a scratch project
  importing a missing package, then "installing" it: manifest events alone
  cleared TS2307 only when `node_modules` did not exist before the install;
  with `node_modules` already present they did not. A single Changed (or
  Created) event for `<root>/node_modules` cleared it in both cases, as did
  a Created event for the package dir. The Changed event for
  `node_modules` is the one used; `TestTSServerUsesThisWatcher` fails
  without it.
- **Echoes dropped.** A Changed event for an open document whose bytes the
  child already has is the watcher seeing the tool's own write, and is not
  sent (the same hash guard as `notifyChildOfExternalChange`). An external
  change to an open document still goes as `didChange` too: for an open
  document the client's text wins.
- `workspace/didChangeConfiguration` registration is accepted as a no-op
  (TypeScript 7 registers it; see below). Registration of any other
  method is still refused, as before.

## Per-root activity and the runaway guard

On a MacBook the shared daemon ran at about 200% CPU for 12h, and nothing
showed which root cost it. Process CPU cannot be split by root, so
`mcp/activity.go` times each piece of work per root instead: wall time,
not CPU time. Per-thread CPU time is not portable (no `RUSAGE_THREAD` on
macOS) and the work moves between threads. Git subprocesses are the
exception: `os.ProcessState` gives their user + system CPU at no cost
(`internal/git` `SpawnHook`).

`status --json` gives each status file an `activity` object (absent in
files from older versions; old readers ignore it):

- `state`: `idle`, `indexing` (the first index walk), `rebuilding` (a later
  walk or an ignore re-resolve), `handling-events` (an event in the last
  5s), or `backed-off`.
- `backedOffUntil` (RFC 3339, only while backed off); `backoffs`: count
  since start.
- `eventsLastMin`, `gitSpawnsLastMin`: the last 60s, from 10s buckets.
- `lastEventAt`, `lastEventPath`: the last watch event.
- `ops`: `{count, wallMs}` cumulative for `indexWalk`, `parse` (a watched
  file re-read and re-extracted), `ignoreResolve`, `gitSpawn` (also
  `cpuMs`) and `watchEvent` (routing one fsnotify event).

The plain table adds two columns: `ACTIVITY` (the state; `backed-off until
HH:MM`) and `EV/MIN`.

**Runaway guard.** A minute is hot when the root receives 300 or more
watch events, or spends 15s or more on event-driven work (watch events,
parses, ignore re-resolves). Five hot minutes in a row back the root off
for 1m. While backed off its events are dropped, kept by path (at most
4096) for the resync. When the backoff ends: one index rebuild, a re-walk
of the watch dirs, and one event per kept path to the child LSPs. After a
backoff one hot minute backs off again with the time doubled (2m, 4m, ...
30m), until the root has stayed calm for 30m. Each start and end of a
backoff is one log line, with the rates and the top paths.

- Why these numbers: a save is 1-4 events; a 500-file checkout is about
  1,500 events in seconds, which makes one or two hot minutes, not five
  (`TestGuardCheckoutBurstDoesNotBackOff`, `TestActivityGitCheckout500`).
  Five minutes without a break is a loop. 15s/min is a quarter of a core,
  for a slow loop of few, costly events. The one-minute re-trip keeps a
  permanent storm at 1 minute of work in 31 at the cap, not 5 in 6.
- Limit: a child LSP hears of at most 4096 paths changed during one
  backoff; the index has no such limit, since it is rebuilt.

## TypeScript 7: the native LSP

Decision (user, 2026-11-14): TypeScript 7 is the target. A typescript
child whose LSP root resolves typescript >= 7 runs TS 7's native LSP; a
root on TS <= 6 runs `typescript-language-server --stdio` as before. TS 7
ships no `tsserver.js`, so typescript-language-server cannot run it.

- **Resolution** (`multiplex/tsresolve.go`, in `Spawn`, per start):
  `node_modules/typescript` in the root or an ancestor (Node's lookup);
  else the shallowest one below the root, at most 3 dirs down, skipped and
  dot dirs not entered, lexical order breaking a tie (single
  `--lsp-roots`: a workspace root with no package.json whose TS project is
  a subdir, e.g. DUN `mobile/`; with `--lsp-roots=auto` each tsconfig root
  resolves its own); else the global npm root (`npm prefix -g`). For 7 or
  later the exe is found as `lib/getExePath.js` (7.0.2) finds it: the
  platform package `@typescript/typescript-<platform>-<arch>` resolved
  from the package's real path (pnpm), then its `lib/tsc`, run with
  `--lsp --stdio`. node is not run. A 7 without its exe keeps tsls, logged.
- **Override.** Only the built-in command (`typescript-language-server`
  with args exactly `--stdio`) is replaced. Any other command or args,
  including tsls by absolute path, runs as given.
- **No version probe.** The tsls `--version` probe and its tsserver
  options key on the binary name `typescript-language-server`; TS 7's
  exe is `tsc` and gets neither.
- **Watching, measured** (TS 7.0.2, DUN `mobile/`, open
  `src/providers/AuthProvider.tsx`, probe client, 15 s settle). A: no
  `didChangeWatchedFiles` capability: 0 inotify watches, and its log says
  "file watching: disabled (client lacks dynamic watch registration and
  builtin watcher backend is not fast-recursive)": on Linux it does not
  watch at all. B: `dynamicRegistration` + `relativePatternSupport`,
  registrations answered: 0 inotify watches, "using LSP client-side
  watching"; 2 watchers in 2 requests, absolute string globs
  `<root>/**/*` and `<root>/node_modules/**/*`, kind 7. The choice is
  typescript-go `internal/lsp/server.go` handleInitialized: client
  watching when the client has dynamic registration, else its own watcher
  only where the backend is fast-recursive (Windows, FSEvents), else none.
  No initializationOption controls it. So the existing forwarding serves
  it: `TestTS7NativeUsesThisWatcher` holds 0 watches with 3 watchers
  registered.
- **Package installs.** In the same e2e (node_modules present before the
  install), TS 7 resolved the new package from the manifest events alone;
  the synthesized `node_modules` Changed event is sent too (the root
  `**/*` matches it) and does no harm.
- **Diagnostics are pulled.** TS 7 pushes only tsconfig (program)
  diagnostics; document diagnostics are served by `textDocument/diagnostic`
  only (typescript-go `internal/project/session.go`
  publishProgramDiagnostics; measured: no publish for any `.ts` file). For
  a child run as `tsc`/`tsgo` with `--lsp`, `multiplex/pull_diagnostics.go`
  pulls after didOpen (that document), after didChange/didSave (that
  document first and alone, never stopped by a later sweep; then the other
  open ones, most recently touched first, at most 256) and on
  `workspace/diagnostic/refresh` (every open one, most recently touched
  first; the child is told it has refreshSupport and sends it after
  relevant file events), and hands each report to the store as a publish
  carrying the version it was asked for. All pulls but the edited
  document's go through one limiter of 4 per child (a didOpen replay
  after a restart included); a newer sweep stops the older one's
  unstarted pulls. A report is dropped when its document changed, closed
  or was reopened since (an open is a new epoch), or when a pull of it
  started later has been published.
- **Unchanged reports.** tsgo sends no `resultId` (typescript-go
  `internal/ls/diagnostics.go` ProvideDiagnostics: always a full report),
  so a report is compared with the last one published for that document:
  equal items at the same version are not published (a publish bumps the
  URI's generation, and the sibling rollup would report old errors as the
  edit's fallout). It is handed on as `$/poly-lsp/pulledUnchanged`, which
  the store counts toward the settle only. Measured (TS 7.0.2, copy of DUN
  `mobile/`, 79 documents open, an edit renaming `useColors`, which 25
  siblings import): without that count the settle went quiet while the
  unchanged siblings, pulled first, were answered, and the edit reported
  1 to 16 of the 25 errors; with it, 25 of 25 in 0.43-0.56 s, not timed
  out, and an edit with no fallout reports none.
- **Sibling cap.** 256: with 79 open an edit's sweep took ~0.3 s at 4 in
  flight (4-35 ms a pull). A cap of 64 missed 9 of the 25 broken siblings
  (the least recently touched), so the cap is set well above the open
  documents a session without `--proactive-open` has; the rest are pulled
  on the next refresh.
- **didChangeConfiguration.** TS 7 registers it in `initialized`; refused,
  it returns from that handler early (skipping the rest of its setup), so
  the registration is accepted and nothing is ever sent for it.

## node_edit lands incomplete edits

The validation gate used to reject any edit that added an error, including
the "incomplete" class (`incompleteEditErrorCodes`: UndeclaredName,
UnusedVar, UnusedImport, MissingFieldOrMethod): a declaration with no use
yet, or a use whose declaration comes in the next edit. Real logs: 22
rejections of this class; the rejection said "retry with commit:false",
but `commit` was not in the schema, so 19 retries later the model fell
back to sed.

Decision (modern `node_edit` only; the legacy surface still rejects):

- `commit` is now declared in the schema, so the recovery is usable.
- When every new error is the incomplete class, the edit LANDS (applied,
  kept) instead of being reverted. The result is `validated:false`,
  `incomplete:true`, with `newErrors` as `file:line: code: message` and an
  `action` saying to fix the counterpart next. Any other new error still
  rejects and reverts.
- The result carries a one-line staging tip (`commit:false` stages edits,
  the final call without it validates them together). It shows once per MCP
  session, and again only after 50 further tool calls in that session, so a
  context compacted away in a long session sees it again. The call counter
  is per session and counts every tool call (stdio and daemon dispatch);
  state lives in `Server.sessionHints` (session.go) and is dropped on
  disconnect.
- A staged batch (`commit:false`, then a final call) is unchanged: the
  union is validated at commit and rejected as before.

Trade-off: a landed edit leaves the tree in an error state between calls.
That is the same state a staged batch leaves, and the errors are listed in
the reply instead of hidden behind a rejection.

## Dev-rung attestation (main@bf17c8b28)

Measured against the declarations on current main. "HOLDS" means the
declared behaviour is in place; "NOT HOLDING" names the gap and the
subtask that closes it.

### D1 — It builds

**HOLDS.** The declared build is `go build -tags treesitter_cgo` (`make
build`). The full test suite ran to completion (1201 tests, 1194 passed,
7 skipped, 0 failed) in 2m24s, which requires a successful build of every
package.

### D2 — The test library

**HOLDS.** The declared suite is `go test -short -count=1` (Makefile
`test` target). 1201 tests, 0 failures. The race suite (`test-race`) and
the full suite (`test-all`) are also declared.

### D3 — Every promise names what proves it

**HOLDS.** Every feature in the tree carries `Specs`: the `Specs` field on
each `DevFeature` entry is the proof, checked by attribution. All 30
feature rows (F1–F30) plus the D4 dev row have at least one spec with a
testable assertion, with two degenerate exceptions: F7 (superseded, empty —
use F8) and F14 (leftOut) are 0-spec rows that promise nothing, so the
attestation holds for them trivially.

### D5 — The change is visible

**HOLDS.** Work is committed to the node's branch and visible via `diff`
against base. The branch model (aw4 branch per node) makes every change
attributable to a work item.

### D7 — The tree is generated, formatted, linted and tested before hand-off

**NOT HOLDING.** The declared project check is `make check`
(= `vet test test-race no-leaked-temp-dirs`). It covers lint (`vet`),
test, and the temp-dir leak guard. It does **not** include a gofmt gate:
`make fmt` exists as a standalone target but is not wired into `check`,
so unformatted Go passes the gate.

The gap: `scripts/check/gofmt.sh` does not exist and the Makefile `check`
target has no gofmt step. F6 (subtask `st_1m7vgsp8kckbczwb2zg8p6` in plan
`p_1m7arnhea4drg4cy7vznzw`) closes this: it adds `scripts/check/gofmt.sh`
and wires it into `check` so unformatted Go fails the build, naming the
offending file.

### D9 — A fresh checkout is made ready

**HOLDS.** All dependencies are in `go.mod` (pinned, downloadable via
`go mod download`). Grammar blobs are pre-generated and committed under
`internal/ts/grammars/` (regenerated by `go generate`, not required for a
fresh build). The pure-Go tree-sitter path (no cgo tag) builds without a
C compiler; the cgo fast path needs `gcc` on Linux. `make build` is the
single entry point.

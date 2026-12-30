# Test plan: st_1mb3m9b76fda9qqrbcytm1

List commits in the bisect range c6cd115bb..a7d83c948a and relation to current HEAD.

```sh
set -o pipefail
git log --oneline --decorate c6cd115bb..a7d83c948a | cat
echo ---COUNT---
git rev-list --count c6cd115bb..a7d83c948a
echo ---ENDPOINTS---
git show -s --format='%H %ci %s' a7d83c948a c6cd115bb HEAD
git merge-base --is-ancestor c6cd115bb a7d83c948a && echo ancestor-ok
git merge-base --is-ancestor a7d83c948a HEAD && echo a7-is-ancestor-of-HEAD || echo a7-NOT-ancestor-of-HEAD
git log --oneline a7d83c948a..HEAD | head -20
```

Reproduce TestIdleExitAutoStartEndToEnd at a7d83c948a (falsified commit) in a detached worktree.

```sh
set -o pipefail
WT=$(mktemp -d /tmp/idle-bisect-a7.XXXXXX)
trap 'rm -rf "$WT"' EXIT
git archive a7d83c948a | tar -x -C "$WT"
cd "$WT"
go test -count=1 -timeout 5m -run '^TestIdleExitAutoStartEndToEnd$' -v ./daemon/ 2>&1 | tee /tmp/idle-a7.log
test ${PIPESTATUS[0]} -eq 0
```

Show stats for each of the 4 commits in c6cd115bb..a7d83c948a.

```sh
set -e -o pipefail
for c in a91ee73 c9e3e78 382928d a7d83c9; do echo "=== $c ==="; git show -s --format='%H %ci %s' $c; git show --stat --format= $c | cat; done
```

Show non-test diffs of the three code commits in the range.

```sh
set -e -o pipefail
git show a91ee73 -- daemon/serve.go daemon/upgrade.go | cat
echo '===== c9e3e78 non-test ====='
git show c9e3e78 -- daemon/build.go daemon/proxy.go daemon/upgrade.go | cat
echo '===== a7d83c9 ====='
git show a7d83c9 -- symbols/symbols.go | cat
```

Changed lines only for the three code commits, to judge whether any touches idle-exit, state-file removal, EnsureRunning, or node_query paths.

```sh
set -e -o pipefail
echo '=== c9e3e78 changed lines (non-test) ==='
git show c9e3e78 -- daemon/build.go daemon/proxy.go daemon/upgrade.go | grep -E '^[+-][^+-]' | cat
echo '=== a7d83c9 symbols.go changed lines ==='
git show a7d83c9 -- symbols/symbols.go | grep -E '^[+-][^+-]' | cat
echo '=== a91ee73 changed lines (non-test) ==='
git show a91ee73 -- daemon/serve.go daemon/upgrade.go | grep -E '^[+-][^+-]' | cat
```

Symbols diff at a7d83c9 only.

```sh
set -e -o pipefail
git show a7d83c9 -- symbols/symbols.go | cat
```

Measure pass rate: TestIdleExitAutoStartEndToEnd -count=5 at a7d83c948a in an extracted archive.

```sh
set -e -o pipefail
WT=$(mktemp -d /tmp/idle-bisect-a7c5.XXXXXX)
trap 'rm -rf "$WT"' EXIT
git archive a7d83c948a | tar -x -C "$WT"
cd "$WT"
go test -count=5 -timeout 10m -run '^TestIdleExitAutoStartEndToEnd$' -v ./daemon/ 2>&1 | tee /tmp/idle-a7-count5.log
test ${PIPESTATUS[0]} -eq 0
echo "RESULT a7d83c948a -count=5: PASS 5/5"
```

Confirm the whole range diff touches no idle-exit, state-file, spawn or EnsureRunning code.

```sh
set -e -o pipefail
git diff --stat c6cd115bb a7d83c948a | cat
echo '--- files touching idle/state/spawn/ensure ---'
git diff --name-only c6cd115bb a7d83c948a | cat
git diff c6cd115bb a7d83c948a -- daemon/serve.go daemon/state.go daemon/spawn.go daemon/client.go daemon/registry.go | grep -cE '^[+-][^+-]' || true
```

Baseline: TestIdleExitAutoStartEndToEnd -count=5 at last-green c6cd115bb.

```sh
set -e -o pipefail
WT=$(mktemp -d /tmp/idle-bisect-c6c5.XXXXXX)
trap 'rm -rf "$WT"' EXIT
git archive c6cd115bb | tar -x -C "$WT"
cd "$WT"
go test -count=5 -timeout 10m -run '^TestIdleExitAutoStartEndToEnd$' -v ./daemon/ 2>&1 | tee /tmp/idle-c6-count5.log
test ${PIPESTATUS[0]} -eq 0
echo "RESULT c6cd115bb -count=5: PASS 5/5"
```

Full ./daemon/ package at a7d83c948a, including TestIdleExitAutoStartEndToEnd among all daemon e2e tests.

```sh
set -e -o pipefail
WT=$(mktemp -d /tmp/idle-bisect-a7pkg.XXXXXX)
trap 'rm -rf "$WT"' EXIT
git archive a7d83c948a | tar -x -C "$WT"
cd "$WT"
go test -count=1 -timeout 15m ./daemon/ 2>&1 | tee /tmp/idle-a7-daemon-pkg.log
test ${PIPESTATUS[0]} -eq 0
echo "RESULT a7d83c948a full ./daemon/: PASS"
```

Full suite go test ./... at a7d83c948a to test the cross-package-load flake hypothesis; reports per-package results and any TestIdleExitAutoStartEndToEnd lines.

```sh
set -o pipefail
WT=$(mktemp -d /tmp/idle-bisect-a7all.XXXXXX)
trap 'rm -rf "$WT"' EXIT
git archive a7d83c948a | tar -x -C "$WT"
cd "$WT"
go test -count=1 -timeout 20m ./... > /tmp/idle-a7-all.log 2>&1; rc=$?
echo "go test ./... exit=$rc"
echo '--- package summaries ---'
grep -E '^(ok|FAIL|\?)' /tmp/idle-a7-all.log | cat
echo '--- failing tests ---'
grep -E '^--- FAIL' /tmp/idle-a7-all.log | cat || true
echo '--- idle test mentions ---'
grep -n 'TestIdleExitAutoStartEndToEnd' /tmp/idle-a7-all.log | head -20 | cat || true
test $rc -eq 0
```



Confirm proxy.go change is upgrade-ask only and idle/state/spawn/client paths are untouched in the range.

```sh
set -e -o pipefail
git show c9e3e78 -- daemon/proxy.go | cat
echo '=== range diff to idle/state/spawn/client paths ==='
git diff --name-only c6cd115bb a7d83c948a -- daemon/state.go daemon/spawn.go daemon/client.go daemon/registry.go daemon/lifetime_test.go daemon/idle_autostart_e2e_test.go; echo "(empty = untouched)"
```

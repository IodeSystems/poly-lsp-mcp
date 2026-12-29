# Test plan: st_1mb1mp6vndgx3s3f1xmxme

List commits in the alleged regression range c6cd115bb..c9e3e788ef and the gopls version present, before bisecting.

```sh
set -euo pipefail
git log --oneline --reverse c6cd115bb..c9e3e788ef
echo "COUNT: $(git rev-list --count c6cd115bb..c9e3e788ef)"
git log -1 --format='%H %ci %s' c6cd115bb
git log -1 --format='%H %ci %s' c9e3e788ef
command -v gopls
gopls version 2>&1 | head -5
```

Show what the two commits in c6cd115bb..c9e3e788ef actually changed, and whether any touches UTF-16, rename, or gopls position handling.

```sh
set -euo pipefail
git show --stat --format='%H %s' a91ee73
echo '=== c9e3e78 ==='
git show --stat --format='%H %s' c9e3e78
echo '=== files changed in range ==='
git diff --name-only c6cd115bb..c9e3e788ef
echo '=== any utf16/rename/gopls mentions in range diff ==='
git diff c6cd115bb..c9e3e788ef | grep -inE 'utf16|utf-16|rename|gopls|character|byte' || echo 'NO MATCHES'
```

Run the named test 5 times on the current tree (c9e3e788ef) to check determinism, not a single pass.

```sh
set -euo pipefail
go test -run '^TestRefactorRenameAcrossMultibyteLineViaGopls$' -count=5 -v ./mcp/ 2>&1 | tail -40
```

Run the named test 3 times in git-archive exports of c6cd115bb (last green) and a91ee73 (first commit in range) to bisect the 2-commit range without worktree registration.

```sh
set -euo pipefail
for ref in c6cd115bb a91ee73; do
  d="/tmp/bisect-$ref"
  rm -rf "$d"; mkdir -p "$d"
  git archive "$ref" | tar -x -C "$d"
  echo "=== $ref ==="
  (cd "$d" && go test -run '^TestRefactorRenameAcrossMultibyteLineViaGopls$' -count=3 ./mcp/ 2>&1 | tail -5)
done
```

Trace when the UTF-16 conversion helpers and the rename path were introduced/fixed, relative to the alleged regression range.

```sh
set -euo pipefail
echo '=== history of conversion sites ==='
git log --oneline --follow -- mcp/utf16.go | head -20
echo '--- rename_gopls.go ---'
git log --oneline --follow -- mcp/rename_gopls.go | head -20
echo '--- validate_rename_e2e_test.go ---'
git log --oneline --follow -- mcp/validate_rename_e2e_test.go | head -20
echo '=== were utf16/rename files touched in range? (expect none) ==='
git diff --name-only c6cd115bb..c9e3e788ef -- mcp/ || true
echo '(end)'
```

Confirm the UTF-16 fix predates last-green and that the range commits touch only daemon/ and docs/.

```sh
set -euo pipefail
git merge-base --is-ancestor afccefa c6cd115bb && echo 'afccefa (UTF-16 fix) IS ancestor of c6cd115bb (last green)'
git log -1 --format='%H %ci %s' afccefa
git show --stat --format='%H %s' afccefa | head -30
echo '=== intervening commits between afccefa and c6 (count) ==='
git rev-list --count afccefa..c6cd115bb
echo '=== daemon commits in range: do they touch any mcp/multiplex/server code? ==='
git diff --name-only c6cd115bb..c9e3e788ef | grep -vE '^daemon/|^docs/' || echo 'NONE outside daemon/+docs/'
```

Check the named test under -race and together with its neighbouring rename e2e tests.

```sh
set -euo pipefail
echo '=== race, count=3 ==='
go test -race -run '^TestRefactorRenameAcrossMultibyteLineViaGopls$' -count=3 ./mcp/ 2>&1 | tail -5
echo '=== neighbouring rename e2e, count=2 ==='
go test -run '^(TestRefactorRenameTypeScopedViaGopls|TestRefactorRenameValidateRevertsAllFiles|TestRefactorRenameAcrossMultibyteLineViaGopls)$' -count=2 -v ./mcp/ 2>&1 | grep -E '^(=== RUN|--- (PASS|FAIL)|PASS|FAIL|ok)'
```

Complete the bisect table with the c9e3e788ef export and clean up the temporary exports.

```sh
set -euo pipefail
echo '=== c9e3e788ef export, count=3 (completes bisect table) ==='
d=/tmp/bisect-c9e3e788ef; rm -rf "$d"; mkdir -p "$d"
git archive c9e3e788ef | tar -x -C "$d"
(cd "$d" && go test -run '^TestRefactorRenameAcrossMultibyteLineViaGopls$' -count=3 ./mcp/ 2>&1 | tail -3)
rm -rf /tmp/bisect-c6cd115bb /tmp/bisect-a91ee73 /tmp/bisect-c9e3e788ef
```

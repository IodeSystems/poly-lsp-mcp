# Test plan: st_1mb1tsc839gwase3pvdtf5

Stress the landing-refused LSP caller-resolution test 20 times in a row on this tree, to see whether its landing failure is a repeatable defect on this change or a load-dependent flake.

```sh inputs=mcp/query_resolve_e2e_test.go,mcp/precision.go,mcp/modern.go,mcp/conflict.go
set -o pipefail
go test -count=20 -run '^TestQueryResolveListsOnlyTheAskedFunctionsCallersLabelledLSP$' ./mcp/ 2>&1 | tail -20
```

Measure the landing-refused test's flake rate: 20 consecutive runs, counting PASS vs FAIL and showing the first failure's assertions.

```sh inputs=mcp/query_resolve_e2e_test.go,mcp/precision.go
set -o pipefail
log=$(mktemp)
go test -count=20 -v -run '^TestQueryResolveListsOnlyTheAskedFunctionsCallersLabelledLSP$' ./mcp/ > "$log" 2>&1; rc=$?
grep -E '^--- (FAIL|PASS)' "$log" | sort | uniq -c
grep -B2 -A8 '^--- FAIL' "$log" | head -60
rm -f "$log"
exit $rc
```

Harder stress: 50 consecutive runs of the landing-refused test after the retry/no-cache-on-error fix; expect 50 PASS.

```sh inputs=mcp/query_resolve_e2e_test.go,mcp/precision.go
set -o pipefail
log=$(mktemp)
go test -count=50 -v -run '^TestQueryResolveListsOnlyTheAskedFunctionsCallersLabelledLSP$' ./mcp/ > "$log" 2>&1; rc=$?
grep -E '^--- (FAIL|PASS)' "$log" | sort | uniq -c
grep -B2 -A8 '^--- FAIL' "$log" | head -60
rm -f "$log"
exit $rc
```

Locate the gopls binary used by the precision e2e tests so they can be run deterministically instead of skipping/failing on PATH differences between harness invocations.

```sh
set -e
echo "PATH=$PATH"
command -v go
command -v gopls
ls -l "$(dirname "$(command -v gopls)")"
```

Run the external-stub precision test 10 times on this tree with gopls on PATH, to see whether the full-suite failure is a repeatable regression from the definition retry or a load flake.

```sh inputs=mcp/precision.go,mcp/precision_e2e_test.go
set -o pipefail
log=$(mktemp)
go test -count=10 -v -run '^TestPrecisionResolvesToExternalStub$' ./mcp/ > "$log" 2>&1; rc=$?
grep -E '^--- (FAIL|PASS|SKIP)' "$log" | sort | uniq -c
grep -A8 '^--- FAIL' "$log" | head -40
rm -f "$log"
exit $rc
```

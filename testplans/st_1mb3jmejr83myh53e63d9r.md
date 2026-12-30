# Test plan: st_1mb3jmejr83myh53e63d9r

Probe environment for gopls availability before attempting live run.

```sh
echo "PATH=$PATH"; which go gopls || true; go version; echo "GOPATH=$(go env GOPATH) GOBIN=$(go env GOBIN) GOMODCACHE=$(go env GOMODCACHE) GOFLAGS=$(go env GOFLAGS) GOPROXY=$(go env GOPROXY)"; ls -la "$(go env GOPATH)/bin" 2>&1 || true; ls "$(go env GOMODCACHE)/golang.org/x/tools" 2>&1 | head -20 || true; ls "$(go env GOMODCACHE)/cache/download/golang.org/x/tools/@v/" 2>&1 | grep -i gopls | head -20 || true; go env | grep -i -E '^(HOME|USER|GOCACHE)'
```

Live run of the readiness-wait e2e test against real gopls (PATH explicitly includes GOPATH/bin), requiring a PASS not a SKIP.

```sh produces=run.log inputs=mcp/query_resolve_e2e_test.go,mcp/precision.go,mcp/precision_e2e_test.go
export PATH="$(go env GOPATH)/bin:$HOME/go/bin:$PATH"; which gopls; gopls version; go test ./mcp/ -run '^TestQueryResolveListsOnlyTheAskedFunctionsCallersLabelledLSP$' -count=1 -v -timeout 300s 2>&1 | tee "$OUT/run.log"; rc=${PIPESTATUS[0]}; echo "exit=$rc"; grep -E '^(--- )?(PASS|FAIL|SKIP|ok)' "$OUT/run.log" || true; test $rc -eq 0 && grep -q '^--- PASS: TestQueryResolveListsOnlyTheAskedFunctionsCallersLabelledLSP' "$OUT/run.log"
```

gofmt and vet gate for the edited test file.

```sh inputs=mcp/query_resolve_e2e_test.go
set -e; set -o pipefail; test -z "$(gofmt -l mcp/query_resolve_e2e_test.go)"; go vet ./mcp/; echo GOFMT_AND_VET_OK
```

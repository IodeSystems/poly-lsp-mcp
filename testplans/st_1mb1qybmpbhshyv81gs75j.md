# Test plan: st_1mb1qybmpbhshyv81gs75j

Both gopls e2e tests, with waitPublished readiness waits, run 10 consecutive times under the race detector. Pass requires every iteration of both tests to pass; the log records wall time.

```sh produces=out.log inputs=mcp/diagnostics_e2e_test.go,mcp/watch_lsp_e2e_test.go,mcp/swift_lsp_e2e_test.go
start=$(date +%s)
go test -race -count=10 -timeout 30m -run 'TestNodeEditSurfacesGoplsDiagnostics|TestOutOfBandRewriteDoesNotStrandTheChildLSP' -v ./mcp/ > "$OUT/out.log" 2>&1
rc=$?
end=$(date +%s)
echo "wall_seconds=$((end-start)) rc=$rc" | tee -a "$OUT/out.log"
tail -n 40 "$OUT/out.log"
exit $rc
```

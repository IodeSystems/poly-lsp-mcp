# Test plan: st_1mb1qyezz6as18cdwf2pjm

Each workflow installs pinned gopls v0.21.1, and adds its bin dir to GITHUB_PATH, in both of its `go test` jobs, before the Vet-and-test step, and both files still parse as YAML.

```sh inputs=.github/workflows/ci.yml,.github/workflows/release.yml
set -eu
for f in .github/workflows/ci.yml .github/workflows/release.yml; do
  test "$(grep -c 'Install pinned gopls' "$f")" -eq 2
  test "$(grep -c 'golang.org/x/tools/gopls@v0.21.1' "$f")" -eq 2
  test "$(grep -c 'GITHUB_PATH' "$f")" -eq 2
  awk '/Install pinned gopls/{i=NR} /- name: Vet and test/{if (!(i && NR>i)) exit 1; i=0; v++} END{exit !(v==2)}' "$f"
done
python3 -c "import yaml,sys; [yaml.safe_load(open(f)) for f in sys.argv[1:]]" .github/workflows/ci.yml .github/workflows/release.yml
```

The pinned gopls v0.21.1 builds with the repo's Go toolchain and, when first on PATH, the two gopls e2e tests that self-skip without it pass.

```sh produces=gopls-version.txt
set -eu
export GOBIN="$(mktemp -d)/bin"
mkdir -p "$GOBIN"
go install golang.org/x/tools/gopls@v0.21.1
"$GOBIN/gopls" version | tee "$OUT/gopls-version.txt"
"$GOBIN/gopls" version | grep -q 'v0.21.1'
PATH="$GOBIN:$PATH" go test ./mcp/ -run '^(TestNodeEditSurfacesGoplsDiagnostics|TestOutOfBandRewriteDoesNotStrandTheChildLSP)$' -count=1 -timeout 600s -v
```

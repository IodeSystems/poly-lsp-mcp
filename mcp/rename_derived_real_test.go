package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iodesystems/poly-lsp-mcp/internal/bindings"
	"github.com/iodesystems/poly-lsp-mcp/symbols"
)

// TestRenameDerivedRealResolvers proves the derived-rename cascade over
// roots produced by the real resolvers, not hand-built DerivRoots: the
// sqlc half runs ApplyDerivedSQL over a real migration + derived tag, the
// gat half runs ApplyDerived over a hand-authored @derived pair. Each
// half feeds the resolver's own output to the server and renames through
// node_edit, then checks the cascade report.
func TestRenameDerivedRealResolvers(t *testing.T) {
	t.Run("sqlc", func(t *testing.T) {
		dir := writeTree(t, map[string]string{
			"go.mod":                           "module x\ngo 1.26\n",
			"migrate/files/000001_base.up.sql": "CREATE TABLE account (\n  account_id bigint NOT NULL,\n  display_name text\n);\n",
			"models/models.go":                 "package db\n\ntype Account struct {\n\tDisplayName string `db:\"display_name\" derived:\"account.display_name\" json:\"display_name\"`\n}\n\nfunc display_name() {}\n",
		})

		roots := bindings.NewResolver(dir).ApplyDerivedSQL(symbols.NewIndex())
		if len(roots) != 1 {
			t.Fatalf("ApplyDerivedSQL returned %d roots, want 1: %+v", len(roots), roots)
		}
		if roots[0].Kind != "sqlc-column" || roots[0].Name != "display_name" || roots[0].Table != "account" {
			t.Errorf("ApplyDerivedSQL root = %+v, want sqlc-column display_name with Table account", roots[0])
		}
		if !strings.HasSuffix(roots[0].Source.File, "000001_base.up.sql") {
			t.Errorf("ApplyDerivedSQL root source = %s, want the migration", roots[0].Source.File)
		}

		s := startSessionFull(t, dir, nil, nil)
		defer s.close()
		s.request("initialize", map[string]any{})
		s.notify("notifications/initialized", map[string]any{})
		s.srv.setDerivRoots(roots)

		r := s.callTool("node_edit", map[string]any{"node": "models/models.go#display_name", "rename": "display_label"})
		if r.IsError {
			t.Fatalf("derived rename errored: %s", r.Content[0].Text)
		}
		contracts := cascadeContracts(t, r)
		if !strings.Contains(strings.Join(contracts, "\n"), "renamed DB column account.display_name → account.display_label") {
			t.Errorf("cascade should carry the table-qualified DB column contract; got %q", contracts)
		}
		if !strings.Contains(strings.Join(contracts, "\n"), "needs a migration") {
			t.Errorf("cascade should warn the database needs a migration; got %q", contracts)
		}
		for _, c := range contracts {
			if strings.Contains(c, "GraphQL operation") {
				t.Errorf("sqlc rename should not report a gat-operation contract; got %q", c)
			}
		}
		mig, _ := os.ReadFile(filepath.Join(dir, "migrate/files/000001_base.up.sql"))
		if !strings.Contains(string(mig), "display_label text") || strings.Contains(string(mig), "display_name") {
			t.Errorf("migration source not renamed by the cascade:\n%s", mig)
		}
	})

	t.Run("gat", func(t *testing.T) {
		dir := writeTree(t, map[string]string{
			"go.mod":         "module x\ngo 1.26\n",
			"schema.graphql": "type Mutation {\n  greet: String @derived(operationId: \"Greet\")\n}\n",
			"main.go":        "package main\n\nfunc Greet() {}\n\nvar _ = Op{OperationID: \"Greet\", Path: \"/x\"}\n",
		})

		roots := bindings.NewResolver(dir).ApplyDerived(symbols.NewIndex())
		if len(roots) != 1 {
			t.Fatalf("ApplyDerived returned %d roots, want 1: %+v", len(roots), roots)
		}
		if roots[0].Kind != "gat-operation" || roots[0].Name != "Greet" || roots[0].Table != "" {
			t.Errorf("ApplyDerived root = %+v, want gat-operation Greet with no table", roots[0])
		}
		if !strings.HasSuffix(roots[0].Source.File, "main.go") {
			t.Errorf("ApplyDerived root source = %s, want main.go", roots[0].Source.File)
		}

		s := startSessionFull(t, dir, nil, nil)
		defer s.close()
		s.request("initialize", map[string]any{})
		s.notify("notifications/initialized", map[string]any{})
		s.srv.setDerivRoots(roots)

		r := s.callTool("node_edit", map[string]any{"node": "main.go#Greet", "rename": "Salute"})
		if r.IsError {
			t.Fatalf("derived rename errored: %s", r.Content[0].Text)
		}
		contracts := cascadeContracts(t, r)
		if !strings.Contains(strings.Join(contracts, "\n"), "renamed GraphQL operation Greet → Salute") {
			t.Errorf("cascade should carry the gat-operation contract; got %q", contracts)
		}
		if !strings.Contains(strings.Join(contracts, "\n"), "external clients") {
			t.Errorf("cascade should warn external clients break; got %q", contracts)
		}
		for _, c := range contracts {
			if strings.Contains(c, "DB column") {
				t.Errorf("gat rename should not report a DB column contract; got %q", c)
			}
		}
	})
}

// cascadeContracts extracts the cascade.contracts list from a node_edit
// rename reply.
func cascadeContracts(t *testing.T, r toolResp) []string {
	t.Helper()
	var m struct {
		Cascade struct {
			Contracts []string `json:"contracts"`
		} `json:"cascade"`
	}
	if err := json.Unmarshal([]byte(r.Content[0].Text), &m); err != nil {
		t.Fatalf("decode rename reply: %v\n%s", err, r.Content[0].Text)
	}
	if len(m.Cascade.Contracts) == 0 {
		t.Fatalf("rename reply has no cascade contracts:\n%s", r.Content[0].Text)
	}
	return m.Cascade.Contracts
}

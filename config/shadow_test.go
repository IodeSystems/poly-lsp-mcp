package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShadowDefaults(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{
		"api.ts", "api.js", "api.d.ts", // compiled beside its source
		"lib.d.ts", "lib.js", // a package's types over its body
		"mod.pyi", "mod.py",
		"alone.js", "alone.py", "Comp.tsx", "Comp.jsx",
	} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := Default().Build()
	if err != nil {
		t.Fatal(err)
	}
	c := reg.NewShadowChecker()
	for name, want := range map[string]string{
		"api.js":   "ts over js",
		"api.d.ts": "ts over d.ts",
		"lib.js":   "d.ts over js",
		"mod.py":   "pyi over py",
		"Comp.jsx": "ts over js",
		"api.ts":   "",
		"lib.d.ts": "",
		"alone.js": "",
		"alone.py": "",
	} {
		got, _ := c.Shadowed(filepath.Join(dir, name))
		if got != want {
			t.Errorf("%s: shadowed by %q, want %q", name, got, want)
		}
	}
}

func TestShadowShadows(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{
		"api.ts", "api.js", "api.d.ts",
		"lib.d.ts", "lib.js",
		"mod.pyi", "mod.py",
		"alone.js", "Comp.tsx", "Comp.jsx", "solo.ts",
	} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := Default().Build()
	if err != nil {
		t.Fatal(err)
	}
	c := reg.NewShadowChecker()
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"api.ts", []string{"api.js", "api.d.ts"}},
		{"lib.d.ts", []string{"lib.js"}},
		{"mod.pyi", []string{"mod.py"}},
		{"Comp.tsx", []string{"Comp.jsx"}},
		{"api.js", nil},
		{"alone.js", nil},
		{"solo.ts", nil}, // stronger, but no lesser sibling on disk
	} {
		got := c.Shadows(filepath.Join(dir, tc.name))
		if len(got) != len(tc.want) {
			t.Errorf("Shadows(%s) = %v, want %v", tc.name, got, tc.want)
			continue
		}
		for i, w := range tc.want {
			if got[i] != filepath.Join(dir, w) {
				t.Errorf("Shadows(%s)[%d] = %q, want %q", tc.name, i, got[i], filepath.Join(dir, w))
			}
		}
	}
	var nilChecker *ShadowChecker
	if got := nilChecker.Shadows(filepath.Join(dir, "api.ts")); got != nil {
		t.Errorf("nil checker Shadows = %v, want nil", got)
	}
}

// `shadows: []` turns it off; a missing key keeps the defaults.
func TestShadowsEmptyListDisables(t *testing.T) {
	cfg := Default()
	cfg.Shadows = []ShadowRule{}
	reg, err := cfg.Build()
	if err != nil {
		t.Fatal(err)
	}
	if reg.NewShadowChecker() != nil {
		t.Error("shadows: [] should disable shadowing")
	}
}

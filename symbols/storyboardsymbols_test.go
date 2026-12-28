package symbols

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iodesystems/poly-lsp-mcp/config"
)

// A real-shaped storyboard: one customClass, one outlet and one action,
// surrounded by the key=/id= attributes Interface Builder puts on almost
// every element. Exactly the three Swift-facing names may be indexed —
// no key=, no id=, no customModule, no element names.
func TestStoryboardExtractorIndexesOnlySwiftFacingNames(t *testing.T) {
	src := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<document type="com.apple.InterfaceBuilder3.CocoaTouch.Storyboard" version="3.0">
    <scenes>
        <scene sceneID="qHv-Vp-Q6Y">
            <objects>
                <viewController id="BYZ-38-t0r" customClass="ViewController" customModule="MyApp" sceneMemberID="viewController">
                    <view key="view" id="8bC-Xj-8qe">
                        <rect key="frame" x="0.0" y="0.0" width="390" height="844"/>
                        <subviews>
                            <label opaque="NO" userInteractionEnabled="NO" id="label1">
                                <string key="text">Hello</string>
                            </label>
                        </subviews>
                    </view>
                    <connections>
                        <outlet property="label" destination="label1" id="outlet1"/>
                        <action selector="tap:" destination="BYZ-38-t0r" eventType="touchUpInside" id="action1"/>
                    </connections>
                </viewController>
            </objects>
        </scene>
    </scenes>
</document>`)

	hits := StoryboardExtractor{}.Extract(src)
	if len(hits) != 3 {
		t.Fatalf("got %d hits %v, want exactly 3 (customClass, outlet, action)", len(hits), hits)
	}
	got := names(hits)
	for _, want := range []string{"ViewController", "label", "tap"} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing %q; got %v", want, keys(got))
		}
	}
	// Positions point at the attribute values, not at the tags.
	if h := got["ViewController"]; h.Line != 6 {
		t.Errorf("ViewController line = %d, want 6", h.Line)
	}
	if h := got["label"]; h.Line != 16 {
		t.Errorf("label line = %d, want 16 (the outlet, not the <label> element on line 10)", h.Line)
	}
	if h := got["tap"]; h.Line != 17 {
		t.Errorf("tap line = %d, want 17", h.Line)
	}

	for _, unwanted := range []string{
		// key= values and element names: the junk XMLExtractor would add.
		"view", "frame", "text", "viewController", "label1", "document", "scenes",
		// Interface-Builder-local ids and destinations.
		"BYZ-38-t0r", "8bC-Xj-8qe", "outlet1", "action1",
		// customModule qualifies customClass; it is not a site itself.
		"MyApp",
		// The full selector, colon included, is syntax — only "tap" is a name.
		"tap:",
	} {
		if _, ok := got[unwanted]; ok {
			t.Errorf("indexed unwanted %q; got %v", unwanted, keys(got))
		}
	}
}

func TestStoryboardExtractorSelectorFirstSegmentOnly(t *testing.T) {
	src := []byte(`<document>
    <viewController customClass="DetailViewController">
        <connections>
            <action selector="update(_:with:)" destination="x" id="a1"/>
            <action selector="prepareForSegue(segue:sender:)" destination="x" id="a2"/>
            <action selector="noColon" destination="x" id="a3"/>
            <action selector=":bad" destination="x" id="a4"/>
        </connections>
    </viewController>
    <view customClass="CustomView" customModule="MyApp"/>
    <foo property="notAnOutlet"/>
    <outlet property="title"/>
</document>`)

	got := names(StoryboardExtractor{}.Extract(src))
	for _, want := range []string{"DetailViewController", "CustomView", "update", "prepareForSegue", "noColon", "title"} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing %q; got %v", want, keys(got))
		}
	}
	for _, unwanted := range []string{"update(_", "prepareForSegue(segue", "MyApp", "notAnOutlet"} {
		if _, ok := got[unwanted]; ok {
			t.Errorf("indexed unwanted %q; got %v", unwanted, keys(got))
		}
	}
}

// A dotted value is a qualified name, not the plain Swift name the
// index joins on (class[name=ViewController]); indexing it would
// create a site that can never match the declaration. Plain names in
// the same file must still index.
func TestStoryboardExtractorRejectsQualifiedNames(t *testing.T) {
	src := []byte(`<document>
    <viewController customClass="MyApp.ViewController">
        <connections>
            <outlet property="foo.bar"/>
            <action selector="foo.bar:"/>
            <outlet property="plainOutlet"/>
            <action selector="plainAction:"/>
        </connections>
    </viewController>
</document>`)

	got := names(StoryboardExtractor{}.Extract(src))
	for _, want := range []string{"plainOutlet", "plainAction"} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing plain %q; got %v", want, keys(got))
		}
	}
	for _, unwanted := range []string{"MyApp.ViewController", "foo.bar"} {
		if _, ok := got[unwanted]; ok {
			t.Errorf("indexed qualified name %q; got %v", unwanted, keys(got))
		}
	}
	if len(got) != 2 {
		t.Errorf("got %d hits %v, want exactly 2 plain names", len(got), got)
	}
}

// Malformed / truncated XML must yield what it can rather than nothing.
func TestStoryboardExtractorTolerantOfMalformed(t *testing.T) {
	src := []byte(`<document>
    <viewController customClass="FirstViewController">
    <outlet property="lost`)
	got := names(StoryboardExtractor{}.Extract(src))
	if _, ok := got["FirstViewController"]; !ok {
		t.Errorf("lost names before the break; got %v", keys(got))
	}
}

func TestStoryboardLanguageRegistration(t *testing.T) {
	r, err := config.Default().Build()
	if err != nil {
		t.Fatalf("Default().Build(): %v", err)
	}
	for _, ext := range []string{"storyboard", "xib", ".storyboard", ".xib", "XIB"} {
		got := r.LookupByExt(ext)
		if got == nil || got.Name != "storyboard" {
			t.Errorf("LookupByExt(%q) = %v, want storyboard", ext, got)
			continue
		}
		if got.TreeSitter != "xml" {
			t.Errorf("storyboard TreeSitter = %q, want xml (Build validation)", got.TreeSitter)
		}
	}
	if xml := r.LookupByExt("xml"); xml == nil || xml.Name != "xml" {
		t.Errorf("xml extension hijacked by storyboard registration: %v", xml)
	}
	if _, ok := DefaultExtractor("storyboard").(StoryboardExtractor); !ok {
		t.Errorf("DefaultExtractor(%q) = %T, want StoryboardExtractor", "storyboard", DefaultExtractor("storyboard"))
	}
}

// The F29 composition: a Swift declaration and a storyboard naming it
// land in one Build, so Lookup("ViewController") has a storyboard site
// (the lexical edge a class[name=ViewController]::in query follows),
// while the key=/id= noise around it lands nowhere.
func TestStoryboardBuildIndexesStoryboardAsSwiftReference(t *testing.T) {
	dir := t.TempDir()
	swift := "class ViewController {}\n"
	if err := os.WriteFile(filepath.Join(dir, "ViewController.swift"), []byte(swift), 0o644); err != nil {
		t.Fatal(err)
	}
	storyboard := `<document>
    <viewController id="BYZ-38-t0r" customClass="ViewController" customModule="MyApp">
        <view key="view" id="8bC-Xj-8qe">
            <rect key="frame"/>
        </view>
        <connections>
            <outlet property="label" destination="label1" id="outlet1"/>
            <action selector="tap:" destination="BYZ-38-t0r" id="action1"/>
        </connections>
    </viewController>
</document>`
	if err := os.WriteFile(filepath.Join(dir, "Main.storyboard"), []byte(storyboard), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := config.Default().Build()
	if err != nil {
		t.Fatal(err)
	}
	idx, err := Build(dir, reg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	want := filepath.Join(dir, "Main.storyboard")
	for _, name := range []string{"ViewController", "label", "tap"} {
		found := false
		for _, s := range idx.Lookup(name) {
			if s.File == want {
				found = true
			}
		}
		if !found {
			t.Errorf("Lookup(%q) has no storyboard site; sites = %v", name, idx.Lookup(name))
		}
	}
	for _, junk := range []string{"view", "frame", "BYZ-38-t0r", "MyApp", "label1"} {
		for _, s := range idx.Lookup(junk) {
			if s.File == want {
				t.Errorf("Lookup(%q) has storyboard site %v, want none (junk name)", junk, s)
			}
		}
	}
}

// The file-symbols composition: through FileSymbols("storyboard") a
// real-shaped storyboard yields exactly the three Swift-facing names,
// filed as ViewController / ViewController.titleLabel /
// ViewController.tap with classes class / field / func, Decl spans
// covering the whole element and Name spans covering just the
// attribute value. key=, id=, customModule= and element names yield
// nothing, and a qualified name yields nothing either.
func TestStoryboardFileSymbolsAddressSwiftFacingNames(t *testing.T) {
	src := `<?xml version="1.0" encoding="UTF-8"?>
<document type="com.apple.InterfaceBuilder3.CocoaTouch.Storyboard" version="3.0">
    <scenes>
        <scene sceneID="qHv-Vp-Q6Y">
            <objects>
                <viewController id="BYZ-38-t0r" customClass="ViewController" customModule="MyApp" sceneMemberID="viewController">
                    <view key="view" id="8bC-Xj-8qe">
                        <rect key="frame" x="0.0" y="0.0" width="390" height="844"/>
                        <subviews>
                            <label opaque="NO" id="label1">
                                <string key="text">Hello</string>
                            </label>
                        </subviews>
                    </view>
                    <connections>
                        <outlet property="titleLabel" destination="label1" id="outlet1"/>
                        <action selector="tap:" destination="BYZ-38-t0r" eventType="touchUpInside" id="action1"/>
                    </connections>
                </viewController>
            </objects>
        </scene>
    </scenes>
</document>`
	syms, err := FileSymbols("storyboard", []byte(src))
	if err != nil {
		t.Fatalf("FileSymbols(storyboard): %v", err)
	}
	if len(syms) != 3 {
		t.Fatalf("got %d symbols %v, want exactly 3 (customClass, outlet, action)", len(syms), symKeys(symMap(syms)))
	}
	got := symMap(syms)
	wantClass := map[string]string{
		"ViewController":            "class",
		"ViewController.titleLabel": "field",
		"ViewController.tap":        "func",
	}
	for sym, class := range wantClass {
		s, ok := got[sym]
		if !ok {
			t.Errorf("missing %q; got %v", sym, symKeys(got))
			continue
		}
		if s.Class != class {
			t.Errorf("%q class = %q, want %q", sym, s.Class, class)
		}
	}
	// Source order, owners before members.
	if syms[0].Sym != "ViewController" || syms[1].Sym != "ViewController.titleLabel" || syms[2].Sym != "ViewController.tap" {
		t.Errorf("order = %v, want ViewController, ViewController.titleLabel, ViewController.tap", []string{syms[0].Sym, syms[1].Sym, syms[2].Sym})
	}
	// Decl covers the whole element, close tag included; Name covers
	// just the attribute value, so slicing src by the Name range
	// yields exactly the Swift name (no colon, no tag).
	wantDecl := map[string][2]int{
		"ViewController":            {6, 19},
		"ViewController.titleLabel": {16, 16},
		"ViewController.tap":        {17, 17},
	}
	for sym, lines := range wantDecl {
		s := got[sym]
		if s.DeclStartLine != lines[0] || s.DeclEndLine != lines[1] {
			t.Errorf("%q decl = %d-%d, want %d-%d", sym, s.DeclStartLine, s.DeclEndLine, lines[0], lines[1])
		}
	}
	wantName := map[string]string{
		"ViewController":            "ViewController",
		"ViewController.titleLabel": "titleLabel",
		"ViewController.tap":        "tap",
	}
	for sym, name := range wantName {
		s := got[sym]
		n := s
		n.DeclStartLine, n.DeclStartCol, n.DeclEndLine, n.DeclEndCol =
			s.NameStartLine, s.NameStartCol, s.NameEndLine, s.NameEndCol
		if text := spanTextOf(src, n); text != name {
			t.Errorf("%q name span = %q, want %q", sym, text, name)
		}
	}
	// Absence: the leaf forms are not emitted (members are nested),
	// and nothing key=/id=/customModule=/element-derived appears.
	for _, unwanted := range []string{
		"titleLabel", "tap", "view", "frame", "text", "label", "viewController",
		"BYZ-38-t0r", "8bC-Xj-8qe", "label1", "outlet1", "action1", "MyApp", "tap:",
	} {
		if _, ok := got[unwanted]; ok {
			t.Errorf("emitted unwanted symbol %q; got %v", unwanted, symKeys(got))
		}
	}

	// A customClass on a nested element is a type in its own right
	// (top-level), and an outlet/action with no enclosing customClass
	// is top-level too; a multi-segment selector names only its first
	// segment.
	src2 := `<document>
    <view customClass="CustomView">
        <rect key="frame"/>
    </view>
    <outlet property="standalone"/>
    <action selector="update(_:with:)"/>
</document>`
	syms2, err := FileSymbols("storyboard", []byte(src2))
	if err != nil {
		t.Fatalf("FileSymbols(storyboard) #2: %v", err)
	}
	got2 := symMap(syms2)
	for sym, class := range map[string]string{
		"CustomView": "class",
		"standalone": "field",
		"update":     "func",
	} {
		s, ok := got2[sym]
		if !ok {
			t.Errorf("#2 missing %q; got %v", sym, symKeys(got2))
			continue
		}
		if s.Class != class {
			t.Errorf("#2 %q class = %q, want %q", sym, s.Class, class)
		}
	}
	if len(syms2) != 3 {
		t.Errorf("#2 got %d symbols %v, want exactly 3", len(syms2), symKeys(got2))
	}
	if s := got2["CustomView"]; s.DeclStartLine != 2 || s.DeclEndLine != 4 {
		t.Errorf("#2 CustomView decl = %d-%d, want 2-4 (whole <view> element)", s.DeclStartLine, s.DeclEndLine)
	}
	if s := got2["update"]; s.DeclStartLine != 6 || s.DeclEndLine != 6 {
		t.Errorf("#2 update decl = %d-%d, want 6-6", s.DeclStartLine, s.DeclEndLine)
	}
	n := got2["update"]
	n.DeclStartLine, n.DeclStartCol, n.DeclEndLine, n.DeclEndCol =
		n.NameStartLine, n.NameStartCol, n.NameEndLine, n.NameEndCol
	if text := spanTextOf(src2, n); text != "update" {
		t.Errorf("#2 update name span = %q, want %q (first selector segment only)", text, "update")
	}

	// No Swift-facing names, no symbols — and qualified names do not
	// index, as in the extractor.
	for _, src := range []string{
		`<document><view key="view" id="x"><rect key="frame"/></view></document>`,
		`<viewController customClass="MyApp.ViewController"><outlet property="foo.bar"/></viewController>`,
	} {
		if syms, err := FileSymbols("storyboard", []byte(src)); err != nil || len(syms) != 0 {
			t.Errorf("FileSymbols(storyboard) on %q = %v, %v; want no symbols", src, syms, err)
		}
	}
}

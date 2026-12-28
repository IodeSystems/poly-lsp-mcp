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

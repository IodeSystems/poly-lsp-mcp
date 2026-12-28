package symbols

import (
	"bytes"
	"encoding/xml"
	"io"
	"regexp"
	"sort"
	"strings"
)

// StoryboardExtractor indexes only the names a .storyboard / .xib file
// gives to Swift code:
//
//	customClass="ViewController"  a view controller / view's Swift type
//	<outlet property="label" …/>  an @IBOutlet
//	<action selector="tap:" …/>   an @IBAction — first segment only
//
// It is deliberately NOT XMLExtractor with the extensions claimed for
// "xml": XMLExtractor treats every key= / name= attribute as a declared
// name, which is right for Android resources and wrong for a storyboard,
// where key= appears on almost every element (key="view", key="frame",
// key="backgroundColor", …) and would add hundreds of junk nodes per
// file. Element id= values are Interface-Builder-local and are not
// indexed either, nor is customModule — it qualifies customClass but is
// not itself a Swift name a client queries.
//
// Like XMLExtractor it uses encoding/xml rather than a grammar: there is
// no vendored XML grammar, and the html grammar mis-parses dotted tag
// names and entities. The decoder settings mirror XMLExtractor's so a
// malformed tail loses only the names after it. Hits point at the
// attribute values, not at the tags.
// plainIdentRe is stricter than xmlsymbols' identOnlyRe: a storyboard
// site must carry the plain Swift name (the declaration's name), so a
// dotted value like customClass="MyApp.ViewController" — a qualified
// name that no class[name=…] query on the plain name would match — is
// not indexed. Qualification belongs in customModule, which is read
// but never indexed.
var plainIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type StoryboardExtractor struct{}

func (StoryboardExtractor) Extract(content []byte) []Hit {
	var hits []Hit
	dec := xml.NewDecoder(bytes.NewReader(content))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	dec.Entity = xml.HTMLEntity

	lc := newLineCol(content)
	var prev int64
	for {
		start := prev
		tok, err := dec.Token()
		prev = dec.InputOffset()
		if err != nil {
			// A malformed tail should not lose the names already found.
			if err == io.EOF {
				break
			}
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		span := content[clampInt64(start, len(content)):clampInt64(prev, len(content))]
		line, col := lc.at(int(start))

		for _, a := range se.Attr {
			val := strings.TrimSpace(a.Value)
			if val == "" {
				continue
			}
			var name string
			switch {
			case a.Name.Local == "customClass" && plainIdentRe.MatchString(val):
				name = val
			case se.Name.Local == "outlet" && a.Name.Local == "property" && plainIdentRe.MatchString(val):
				name = val
			case se.Name.Local == "action" && a.Name.Local == "selector":
				// "tap:" and "update(_:with:)" both name the method
				// by their first segment; the trailing colon and any
				// later segments are selector syntax, not name.
				if first, ok := selectorFirstSegment(val); ok {
					name = first
				}
			default:
				// key=, id=, customModule=, destination=, eventType=
				// and every other attribute: not a Swift-facing name.
				continue
			}
			if name == "" {
				continue
			}
			l, c := storyboardAttrPos(span, a.Name.Local, start, lc)
			if l == 0 {
				l, c = line, col
			}
			hits = append(hits, Hit{Name: name, Line: l, Col: c})
		}
	}
	return hits
}

// selectorFirstSegment returns the method name an action selector names:
// the segment before the first ':' or '('. "tap:" and "update(_:with:)"
// both name the method by their first segment; the trailing colon, the
// parenthesised parameter labels and any later segments are selector
// syntax, not name. A selector with neither delimiter is its own first
// segment. The segment must be an identifier-shaped name.
func selectorFirstSegment(selector string) (string, bool) {
	if idx := strings.IndexAny(selector, ":("); idx >= 0 {
		selector = selector[:idx]
	}
	if !plainIdentRe.MatchString(selector) {
		return "", false
	}
	return selector, true
}

// storyboardAttrPos returns the 1-based line/col of an attribute's value
// within a start-element span, so a hit points at the value (the part a
// rename rewrites) rather than at the tag. It locates the attribute by
// name — allowing a namespace prefix before it — and then takes the byte
// after the opening quote; searching for the value text alone would land
// on an earlier, coincidentally identical token in the tag. Falls back
// to (0, 0) when the attribute cannot be located.
func storyboardAttrPos(span []byte, attrName string, start int64, lc *lineCol) (int, int) {
	for off := 0; off < len(span); {
		idx := bytes.Index(span[off:], []byte(attrName))
		if idx < 0 {
			return 0, 0
		}
		abs := off + idx
		after := abs + len(attrName)
		// An attribute name is preceded by whitespace or a namespace
		// colon, and followed by '='. Anything else is the name
		// appearing inside another attribute's value or a longer name.
		if after < len(span) && span[after] == '=' &&
			(abs == 0 || span[abs-1] == ' ' || span[abs-1] == '\t' || span[abs-1] == '\n' || span[abs-1] == '\r' || span[abs-1] == ':') {
			for q := after + 1; q < len(span); q++ {
				if span[q] == '"' || span[q] == '\'' {
					return lc.at(int(start) + q + 1)
				}
				if span[q] == ' ' || span[q] == '\t' || span[q] == '\n' {
					break
				}
			}
		}
		off = abs + len(attrName)
	}
	return 0, 0
}

// ── file symbols ───────────────────────────────────────────────────

// StoryboardFileSymbols builds an addressable symbol list for a
// .storyboard / .xib file, mirroring XMLFileSymbols. Only the three
// Swift-facing names become symbols — key=, id=, customModule= and
// element names never do:
//
//	customClass="ViewController"  -> class
//	<outlet property="label" …/>  -> field  (@IBOutlet)
//	<action selector="tap:" …/>   -> func   (@IBAction, first segment)
//
// An outlet / action is a member of the view controller whose
// customClass encloses it, so it is filed under that class
// ("ViewController.titleLabel", "ViewController.tap") the way a Swift
// member is filed under its type; with no enclosing customClass it is
// top-level. A customClass always names a type in its own right, so
// it is top-level even when nested inside another customClass element.
//
// The Decl span covers the whole element including its close tag, so
// node_edit on the symbol replaces the element; the Name span covers
// just the attribute value (for an action, just the first selector
// segment, colon excluded), so node_read / rename pin on the value
// rather than on the tag.
func StoryboardFileSymbols(content []byte) []Symbol {
	type pending struct {
		sym    string
		class  string
		nameL  int
		nameC  int
		nameLE int
		nameCE int
	}
	type frame struct {
		start   int64
		pending []pending
	}
	var stack []frame
	type emitted struct {
		sym   Symbol
		start int64
	}
	var out []emitted

	dec := xml.NewDecoder(bytes.NewReader(content))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	dec.Entity = xml.HTMLEntity
	lc := newLineCol(content)

	var prev int64
	for {
		tokStart := prev
		tok, err := dec.Token()
		prev = dec.InputOffset()
		if err != nil {
			// An unclosed frame is dropped, as in XMLFileSymbols: its
			// Decl end is unknown. Names in already-closed elements
			// are kept.
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			f := frame{start: tokStart}
			span := content[clampInt64(tokStart, len(content)):clampInt64(prev, len(content))]
			line, col := lc.at(int(tokStart))
			for _, a := range t.Attr {
				val := strings.TrimSpace(a.Value)
				if val == "" {
					continue
				}
				var name, class string
				switch {
				case a.Name.Local == "customClass" && plainIdentRe.MatchString(val):
					name, class = val, "class"
				case t.Name.Local == "outlet" && a.Name.Local == "property" && plainIdentRe.MatchString(val):
					name, class = val, "field"
				case t.Name.Local == "action" && a.Name.Local == "selector":
					if first, ok := selectorFirstSegment(val); ok {
						name, class = first, "func"
					}
				default:
					// key=, id=, customModule=, destination=,
					// eventType= and every other attribute: not a
					// Swift-facing name.
					continue
				}
				if name == "" {
					continue
				}
				p := pending{sym: name, class: class}
				p.nameL, p.nameC = storyboardAttrPos(span, a.Name.Local, tokStart, lc)
				if p.nameL == 0 {
					p.nameL, p.nameC = line, col
				}
				// The name is a single-line identifier token
				// (plainIdentRe / selectorFirstSegment), so the
				// end is the start column plus its length.
				p.nameLE, p.nameCE = p.nameL, p.nameC+len(name)
				f.pending = append(f.pending, p)
			}
			stack = append(stack, f)
		case xml.EndElement:
			if len(stack) == 0 {
				continue
			}
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if len(f.pending) == 0 {
				continue
			}
			// Nearest enclosing customClass, for filing an outlet
			// or action under its view controller. customClass
			// pending entries are always top-level, so they never
			// take a prefix.
			prefix := ""
			for i := len(stack) - 1; i >= 0; i-- {
				for _, p := range stack[i].pending {
					if p.class == "class" {
						prefix = p.sym
						break
					}
				}
				if prefix != "" {
					break
				}
			}
			dsl, dsc := lc.at(int(f.start))
			del, dec2 := lc.at(clampInt64(prev, len(content)))
			for _, p := range f.pending {
				sym := p.sym
				if p.class != "class" && prefix != "" {
					sym = prefix + "." + p.sym
				}
				out = append(out, emitted{
					sym: Symbol{
						Sym: sym, Class: p.class,
						DeclStartLine: dsl, DeclStartCol: dsc,
						DeclEndLine: del, DeclEndCol: dec2,
						NameStartLine: p.nameL, NameStartCol: p.nameC,
						NameEndLine: p.nameLE, NameEndCol: p.nameCE,
					},
					start: f.start,
				})
			}
		}
	}
	// EndElement emits children before their parent; FileSymbols is a
	// flat, source-ordered list with owners before members, so sort
	// by the element's start offset.
	sort.SliceStable(out, func(i, j int) bool { return out[i].start < out[j].start })
	syms := make([]Symbol, 0, len(out))
	for _, e := range out {
		syms = append(syms, e.sym)
	}
	return syms
}

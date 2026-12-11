package lexical

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// normalizeText is Lexical's text normalisation, written independently of
// the package's own merge: adjacent text nodes in normal mode, without the
// unmergeable detail bit and equal apart from their text, become one.
func normalizeText(state any) any {
	out := cloneJSON(state)
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		kids, ok := n["children"].([]any)
		if !ok {
			return
		}
		var merged []any
		for _, k := range kids {
			kn, ok := k.(map[string]any)
			if !ok {
				merged = append(merged, k)
				continue
			}
			walk(kn)
			if len(merged) > 0 {
				if prev, ok := merged[len(merged)-1].(map[string]any); ok && testMergeable(prev, kn) {
					prev["text"] = prev["text"].(string) + kn["text"].(string)
					continue
				}
			}
			merged = append(merged, kn)
		}
		if merged == nil {
			merged = []any{}
		}
		n["children"] = merged
	}
	if root, ok := rootOf(out); ok {
		walk(root)
	}
	return out
}

func testMergeable(a, b map[string]any) bool {
	for _, n := range []map[string]any{a, b} {
		if d, _ := toInt(n["detail"]); n["type"] != "text" || n["mode"] != "normal" || d&2 != 0 {
			return false
		}
	}
	strip := func(m map[string]any) string {
		c := map[string]any{}
		for k, v := range m {
			if k != "text" {
				c[k] = v
			}
		}
		return mustJSONString(c)
	}
	return strip(a) == strip(b)
}

func isNormalized(state any) bool {
	return mustJSONString(normalizeText(state)) == mustJSONString(state)
}

func nodeAt(t *testing.T, state any, path string) Node {
	t.Helper()
	root, _ := rootOf(state)
	n, _, _, err := resolvePath(root, path)
	if err != nil {
		t.Fatalf("no node at %s: %v", path, err)
	}
	return n
}

func blockAt(t *testing.T, state any, path string) Block {
	t.Helper()
	for _, b := range Blocks(state) {
		if b.Path == path {
			return b
		}
	}
	root, _ := rootOf(state)
	n, _, _, err := resolvePath(root, path)
	if err != nil {
		t.Fatalf("no block at %s: %v", path, err)
	}
	return scanBlock(n, path).Block // an empty block Blocks skips
}

const (
	pH      = "root.children[0]"
	pP      = "root.children[1]"
	pItem0  = "root.children[2].children[0]"
	pItemN  = "root.children[2].children[1].children[0].children[1]"
	pQuoteP = "root.children[3].children[0]"
	pQuote  = "root.children[4]"
	pEmpty  = "root.children[8]"
	pAuto   = "root.children[9]"
	pCell   = "root.children[10].children[0].children[1].children[0]"
	pLast   = "root.children[11]"
)

func TestWrapLink(t *testing.T) {
	fields := InternalLinkFields("pages", "47")
	cases := []struct {
		name, path string
		find       string // the anchor, found by its first occurrence; else start/end
		start, end int
		expect     string // "" → the found text
		code       string
		format     int
		exact      bool   // RemoveLink(WrapLink(x)) == x byte for byte
		md         string // a substring of ToMarkdown(result)
		mdLinks    int    // visible pay:pages/47 links in ToMarkdown(result); 0 → 2
	}{
		{name: "single node, start", path: pH, find: "Größere", exact: true, md: "## [Größere](pay:pages/47) Maßnahmen"},
		{name: "single node, middle", path: pH, find: "Maßnahmen", exact: true, md: "## Größere [Maßnahmen](pay:pages/47) für"},
		{name: "single node, end", path: pH, find: "Bäckereien", exact: true, md: "für [Bäckereien](pay:pages/47)\n"},
		{name: "single node, whole", path: pH, find: "Größere Maßnahmen für Bäckereien", exact: true},
		{name: "bold node, whole", path: pP, find: "Kurz gesagt:", format: FormatBold, exact: true, md: "[**Kurz gesagt:**](pay:pages/47)"},
		{name: "bold node, part", path: pP, find: "gesagt", format: FormatBold, exact: true},
		{name: "two equal nodes become one child", path: pP, find: "Content Marketing", md: "[Content Marketing](pay:pages/47)"},
		{name: "list item after a linebreak", path: pItem0, find: "Kennzahl", exact: true},
		{name: "nested list item", path: pItemN, find: "Formular-Events", exact: true},
		{name: "quote of paragraphs", path: pQuoteP, find: "Quelle", exact: true},
		{name: "native quote, ß", path: pQuote, find: "Straße", exact: true, md: "> Zitat mit [Straße](pay:pages/47) und Maß"},
		{name: "table cell", path: pCell, find: "Lead-Qualität", exact: true, mdLinks: 1}, // a table is a lossless placeholder
		{name: "bold italic with umlaut", path: pLast, find: "Größenvorteil", format: FormatBold | FormatItalic, exact: true},
		{name: "before an inline block", path: pLast, find: "alle.", exact: true},
		{name: "after a tab", path: pAuto, find: "Ende", exact: true},

		{name: "across formats", path: pP, find: "hilft dieselbe", code: EditSpanCrossesFormat},
		{name: "inside a link", path: pP, find: "Prozessseite", code: EditSpanInLink},
		{name: "part of a link", path: pP, find: "zesss", code: EditSpanInLink},
		{name: "overlapping a link", path: pP, find: "Siehe Prozess", code: EditSpanInLink},
		{name: "inside an autolink", path: pAuto, find: "example", code: EditSpanInLink},
		{name: "link wins over linebreak", path: pAuto, find: "Größe\nLeitfaden", code: EditSpanInLink},
		{name: "across a linebreak", path: pItem0, find: "festlegen\nWelche", code: EditSpanCrossesNode},
		{name: "across a tab", path: pAuto, find: "Tab\tEnde", code: EditSpanCrossesNode},
		{name: "stale offsets", path: pH, find: "Maßnahmen", expect: "Massnahmen", code: EditTextMismatch},
		{name: "inside ä", path: pH, start: 28, end: 31, code: EditBadOffset},
		{name: "end inside ß", path: pH, start: 9, end: 13, code: EditBadOffset},
		{name: "empty span", path: pH, start: 3, end: 3, code: EditBadOffset},
		{name: "reversed span", path: pH, start: 5, end: 3, code: EditBadOffset},
		{name: "past the end", path: pH, start: 0, end: 1000, code: EditBadOffset},
		{name: "negative", path: pH, start: -1, end: 3, code: EditBadOffset},
		{name: "text node path", path: "root.children[1].children[0]", start: 0, end: 1, code: EditNotTextBlock},
		{name: "list path", path: "root.children[2]", start: 0, end: 1, code: EditNotTextBlock},
		{name: "wrapper item path", path: "root.children[2].children[1]", start: 0, end: 1, code: EditNotTextBlock},
		{name: "quote holding paragraphs", path: "root.children[3]", start: 0, end: 1, code: EditNotTextBlock},
		{name: "upload path", path: "root.children[6]", start: 0, end: 1, code: EditNotTextBlock},
		{name: "no such node", path: "root.children[99]", start: 0, end: 1, code: EditBadPath},
		{name: "dotted path", path: "root.children.1", start: 0, end: 1, code: EditBadPath},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := fixture(t)
			before := mustJSONString(in)
			start, end, expect := tc.start, tc.end, tc.expect
			if tc.find != "" {
				text := blockAt(t, in, tc.path).Text
				start = strings.Index(text, tc.find)
				if start < 0 {
					t.Fatalf("%q not in %q", tc.find, text)
				}
				end = start + len(tc.find)
				if expect == "" {
					expect = tc.find
				}
			}
			out, lp, err := WrapLink(in, tc.path, start, end, expect, fields)
			if mustJSONString(in) != before {
				t.Fatal("WrapLink mutated its input")
			}
			if tc.code != "" {
				if EditCode(err) != tc.code || out != nil || lp != "" {
					t.Fatalf("err = %v (code %q), want %q", err, EditCode(err), tc.code)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			anchor := expect
			checkWrapped(t, in, out, tc.path, lp, start, end, anchor, tc.format)
			md, err := ToMarkdown(out)
			if err != nil {
				t.Fatal(err)
			}
			mdLinks := tc.mdLinks
			if mdLinks == 0 {
				mdLinks = 2
			}
			if strings.Count(md, "](pay:pages/47)") != mdLinks || (tc.md != "" && !strings.Contains(md, tc.md)) {
				t.Errorf("Markdown lacks %q:\n%s", tc.md, md)
			}
			back, err := RemoveLink(out, lp, anchor)
			if err != nil {
				t.Fatal(err)
			}
			if a, b := mustJSONString(normalizeText(back)), mustJSONString(normalizeText(in)); a != b {
				t.Fatalf("RemoveLink(WrapLink(x)) != x after normalisation\n%s\n%s", a, b)
			}
			if tc.exact && mustJSONString(back) != before {
				t.Fatalf("RemoveLink(WrapLink(x)) != x\n%s\n%s", mustJSONString(back), before)
			}
		})
	}
}

// checkWrapped asserts the invariants of a successful WrapLink.
func checkWrapped(t *testing.T, in, out any, path, lp string, start, end int, anchor string, format int) {
	t.Helper()
	if !IsEditorState(out) {
		t.Fatal("result is not an editor state")
	}
	if PlainText(out) != PlainText(in) {
		t.Fatalf("PlainText changed:\n%q\n%q", PlainText(in), PlainText(out))
	}
	link := nodeAt(t, out, lp)
	kids := childrenOf(link)
	if typeOf(link) != "link" || len(kids) != 1 {
		t.Fatalf("link node = %s", mustJSONString(link))
	}
	child, _ := kids[0].(map[string]any)
	if f, _ := intOf(child, "format"); strOf(child, "text") != anchor || f != format {
		t.Fatalf("link child = %s, want text %q format %d", mustJSONString(child), anchor, format)
	}
	b := blockAt(t, out, path)
	found := false
	for _, l := range b.Links {
		if l.Path == lp {
			found = l.Start == start && l.End == end && l.Text == anchor
		}
	}
	if !found {
		t.Fatalf("Blocks of the result lack the link %s at %d–%d: %s", lp, start, end, mustJSONString(b.Links))
	}
}

// The new link node is byte for byte the node FromMarkdown writes for the
// same link, and the split text nodes keep every attribute.
func TestWrapLinkExactShape(t *testing.T) {
	in := decodeState(t, jState(jElem("heading", `"tag":"h2"`,
		`{"detail":0,"format":8,"mode":"normal","style":"color: red","text":"Größere Maßnahmen für Bäckereien","type":"text","version":1}`)))
	out, lp, err := WrapLink(in, pH, 10, 20, "Maßnahmen", InternalLinkFields("pages", "47"))
	if err != nil {
		t.Fatal(err)
	}
	if lp != "root.children[0].children[1]" {
		t.Fatalf("link path = %s", lp)
	}
	txt := func(s string) string {
		return `{"detail":0,"format":8,"mode":"normal","style":"color: red","text":"` + s + `","type":"text","version":1}`
	}
	want := `{"children":[` + txt("Größere ") + `,` +
		`{"children":[` + txt("Maßnahmen") + `],"direction":"ltr","fields":{"doc":{"relationTo":"pages","value":47},"linkType":"internal","newTab":false},"format":"","indent":0,"type":"link","version":3},` +
		txt(" für Bäckereien") + `],"direction":"ltr","format":"","indent":0,"tag":"h2","type":"heading","version":1}`
	if got := mustJSONString(nodeAt(t, out, pH)); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	md := mustFrom(t, "[Maßnahmen](pay:pages/47)")
	mdLink := childrenOf(nodeAt(t, md, "root.children[0]"))[0].(map[string]any)
	mdLink["children"] = childrenOf(nodeAt(t, out, lp))
	if a, b := mustJSONString(nodeAt(t, out, lp)), mustJSONString(mdLink); a != b {
		t.Fatalf("WrapLink's link differs from FromMarkdown's\n%s\n%s", a, b)
	}
}

func TestWrapLinkErrorsOutsideBlocks(t *testing.T) {
	in := fixture(t)
	for _, tc := range []struct {
		state  any
		fields map[string]any
		code   string
	}{
		{"not a state", InternalLinkFields("pages", "1"), EditNotEditorState},
		{in, nil, EditBadFields},
		{in, map[string]any{"url": "https://x"}, EditBadFields},
		{in, map[string]any{"linkType": "weird"}, EditBadFields},
	} {
		if _, _, err := WrapLink(tc.state, pH, 0, 3, "", tc.fields); EditCode(err) != tc.code {
			t.Errorf("err = %v, want %s", err, tc.code)
		}
	}
	// Custom fields work just as well.
	out, lp, err := WrapLink(in, pH, 0, 9, "Größere", CustomLinkFields("https://example.com/x"))
	if err != nil {
		t.Fatal(err)
	}
	if md, _ := ToMarkdown(out); !strings.Contains(md, "[Größere](https://example.com/x)") || lp != "root.children[0].children[0]" {
		t.Fatalf("custom link: %s at %s", md, lp)
	}
}

// A state decoded without UseNumber (float64 numbers) edits the same way.
func TestEditFloat64State(t *testing.T) {
	var in any
	if err := json.Unmarshal([]byte(fixtureJSON), &in); err != nil {
		t.Fatal(err)
	}
	before := mustJSONString(in)
	out, lp, err := WrapLink(in, pP, 5, 11, "gesagt", InternalLinkFields("pages", "47"))
	if err != nil {
		t.Fatal(err)
	}
	checkWrapped(t, in, out, pP, lp, 5, 11, "gesagt", FormatBold)
	back, err := RemoveLink(out, lp, "gesagt")
	if err != nil || mustJSONString(back) != before {
		t.Fatalf("round trip: %v\n%s", err, mustJSONString(back))
	}
	ins, ilp, err := InsertText(in, pP, 12, " Lead-Scoring", 1, 13, InternalLinkFields("pages", "47"))
	if err != nil || ilp == "" {
		t.Fatal(err)
	}
	back, err = RemoveInserted(ins, pP, 12, " Lead-Scoring")
	if err != nil || mustJSONString(back) != before {
		t.Fatalf("insert round trip: %v\n%s", err, mustJSONString(back))
	}
}

func TestRemoveLink(t *testing.T) {
	cases := []struct {
		name, path, block, expect string
		texts                     []string // the block's direct children after, text or [type]
		code                      string
	}{
		{name: "internal link merges into its neighbours", path: "root.children[1].children[5]", block: pP, expect: "Prozessseite",
			texts: []string{"Kurz gesagt:", " Content ", "Marketing hilft ", "dieselbe", " Definition. Siehe Prozessseite."}},
		{name: "autolink", path: "root.children[9].children[0]", block: pAuto, expect: "https://example.org",
			texts: []string{"https://example.org und Tab", "[tab]", "Ende mit Größe", "[linebreak]", "[link]"}},
		{name: "link after a linebreak", path: "root.children[9].children[5]", block: pAuto,
			texts: []string{"[autolink]", " und Tab", "[tab]", "Ende mit Größe", "[linebreak]", "Leitfaden"}},
		{name: "populated link at block start", path: "root.children[11].children[0]", block: pLast, expect: "Startseite",
			texts: []string{"Startseite ist ein ", "Größenvorteil", " für alle.", "[inlineBlock]"}},
		{name: "stale text", path: "root.children[1].children[5]", expect: "Prozess", code: EditTextMismatch},
		{name: "text node", path: "root.children[1].children[0]", code: EditNotLink},
		{name: "root", path: "root", code: EditNotLink},
		{name: "paragraph", path: pP, code: EditNotLink},
		{name: "no such node", path: "root.children[1].children[50]", code: EditBadPath},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := fixture(t)
			before := mustJSONString(in)
			out, err := RemoveLink(in, tc.path, tc.expect)
			if mustJSONString(in) != before {
				t.Fatal("RemoveLink mutated its input")
			}
			if tc.code != "" {
				if EditCode(err) != tc.code || out != nil {
					t.Fatalf("err = %v, want %s", err, tc.code)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if PlainText(out) != PlainText(in) {
				t.Fatal("PlainText changed")
			}
			var texts []string
			for _, k := range childrenOf(nodeAt(t, out, tc.block)) {
				n := k.(map[string]any)
				if typeOf(n) == "text" {
					texts = append(texts, strOf(n, "text"))
				} else {
					texts = append(texts, "["+typeOf(n)+"]")
				}
			}
			if mustJSONString(texts) != mustJSONString(tc.texts) {
				t.Fatalf("children = %q, want %q", texts, tc.texts)
			}
			if a, b := len(blockAt(t, out, tc.block).Links), len(blockAt(t, in, tc.block).Links); a != b-1 {
				t.Fatalf("links %d → %d", b, a)
			}
		})
	}
	if _, err := RemoveLink(nil, "root.children[0]", ""); EditCode(err) != EditNotEditorState {
		t.Errorf("non-state: %v", err)
	}
	// A formatted link child between plain text stays its own node.
	in := mustFrom(t, "vor [**fett**](pay:pages/1) nach")
	out, err := RemoveLink(in, "root.children[0].children[1]", "fett")
	if err != nil {
		t.Fatal(err)
	}
	if md, _ := ToMarkdown(out); md != "vor **fett** nach\n" {
		t.Fatalf("md = %q", md)
	}
}

func TestInsertText(t *testing.T) {
	fields := InternalLinkFields("pages", "47")
	before := func(s string) func(string) int { return func(text string) int { return strings.Index(text, s) } }
	after := func(s string) func(string) int {
		return func(text string) int { return strings.Index(text, s) + len(s) }
	}
	atEnd := func(text string) int { return len(text) }
	at := func(i int) func(string) int { return func(string) int { return i } }
	cases := []struct {
		name, path string
		at         func(string) int
		text       string
		link       string // the linked part of text ("" → no link)
		ls, le     int    // explicit link span when link == ""
		fields     map[string]any
		code       string
		format     int    // the link child's format
		linkPath   string // want
		host       string // with no link: the text node (path) that holds the text
	}{
		{name: "into a text node, no link", path: pH, at: after("Größere "), text: "und kleinere ", host: "root.children[0].children[0]"},
		{name: "into a text node, with link", path: pQuote, at: after("Zitat "), text: "zum Thema Content Marketing ", link: "Content Marketing",
			linkPath: "root.children[4].children[1]"},
		{name: "after bold text takes bold", path: pP, at: after("Kurz gesagt:"), text: " Lead-Scoring", link: "Lead-Scoring",
			format: FormatBold, linkPath: "root.children[1].children[1]"},
		{name: "after a link joins the text after it", path: pP, at: after("Prozessseite"), text: " (Details)", link: "Details",
			linkPath: "root.children[1].children[7]"},
		{name: "before a link joins the text before it", path: pP, at: before("Prozessseite"), text: "die ", host: "root.children[1].children[4]"},
		{name: "block start before a link", path: pLast, at: at(0), text: "Lesen Sie den Ratgeber. ", link: "Ratgeber",
			linkPath: "root.children[11].children[1]"},
		{name: "block start before a link, no link", path: pLast, at: at(0), text: "Mehr: ", host: "root.children[11].children[0]"},
		{name: "after a linebreak before a link", path: pAuto, at: before("Leitfaden"), text: "Siehe ", host: "root.children[9].children[5]"},
		{name: "block end after a link", path: pAuto, at: atEnd, text: " und mehr", link: "mehr", linkPath: "root.children[9].children[7]"},
		{name: "before a trailing inline block", path: pLast, at: atEnd, text: " Mehr im Leitfaden.", link: "Leitfaden",
			linkPath: "root.children[11].children[4]"},
		{name: "empty paragraph", path: pEmpty, at: at(0), text: "Neu: Content Marketing", link: "Content Marketing",
			linkPath: "root.children[8].children[1]"},
		{name: "nested list item end", path: pItemN, at: atEnd, text: " und CRM", link: "CRM",
			linkPath: "root.children[2].children[1].children[0].children[1].children[1]"},
		{name: "after a tab joins the text after it", path: pAuto, at: after("Tab\t"), text: "Das ", host: "root.children[9].children[3]"},
		{name: "whole text is the link", path: pH, at: atEnd, text: "Ratgeber", link: "Ratgeber", linkPath: "root.children[0].children[1]"},
		{name: "umlaut text and offsets", path: pH, at: after("Größere "), text: "süße Größen ", link: "Größen",
			linkPath: "root.children[0].children[1]"},

		{name: "inside a link", path: pP, at: after("Prozess"), text: "x", code: EditSpanInLink},
		{name: "inside an autolink", path: pAuto, at: at(5), text: "x", code: EditSpanInLink},
		{name: "inside ä", path: pH, at: at(28), text: "x", code: EditBadOffset},
		{name: "past the end", path: pH, at: at(1000), text: "x", code: EditBadOffset},
		{name: "negative", path: pH, at: at(-1), text: "x", code: EditBadOffset},
		{name: "empty text", path: pH, at: at(0), text: "", code: EditBadText},
		{name: "newline", path: pH, at: at(0), text: "a\nb", code: EditBadText},
		{name: "tab", path: pH, at: at(0), text: "a\tb", code: EditBadText},
		{name: "invalid UTF-8", path: pH, at: at(0), text: "a\xffb", code: EditBadText},
		{name: "link span past the text", path: pH, at: at(0), text: "abc", ls: 1, le: 9, code: EditBadOffset},
		{name: "link span reversed", path: pH, at: at(0), text: "abc", ls: 2, le: 1, code: EditBadOffset},
		{name: "link span splits ä", path: pH, at: at(0), text: "Bäcker", ls: 2, le: 4, code: EditBadOffset},
		{name: "link without fields", path: pH, at: at(0), text: "abc", ls: 0, le: 1, fields: map[string]any{}, code: EditBadFields},
		{name: "upload", path: "root.children[6]", at: at(0), text: "x", code: EditNotTextBlock},
		{name: "bad path", path: "root.children[2].children[9]", at: at(0), text: "x", code: EditBadPath},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := fixture(t)
			snapshot := mustJSONString(in)
			var old string
			if root, _ := rootOf(in); tc.code != EditBadPath && tc.code != EditNotTextBlock {
				n, _, _, _ := resolvePath(root, tc.path)
				old = scanBlock(n, tc.path).Text
			}
			pos := tc.at(old)
			ls, le := tc.ls, tc.le
			if tc.link != "" {
				ls = strings.Index(tc.text, tc.link)
				le = ls + len(tc.link)
			}
			f := fields
			if tc.fields != nil {
				f = tc.fields
			}
			out, lp, err := InsertText(in, tc.path, pos, tc.text, ls, le, f)
			if mustJSONString(in) != snapshot {
				t.Fatal("InsertText mutated its input")
			}
			if tc.code != "" {
				if EditCode(err) != tc.code || out != nil {
					t.Fatalf("err = %v (code %q), want %q", err, EditCode(err), tc.code)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !IsEditorState(out) {
				t.Fatal("not an editor state")
			}
			if got, want := blockAt(t, out, tc.path).Text, old[:pos]+tc.text+old[pos:]; got != want {
				t.Fatalf("text = %q, want %q", got, want)
			}
			if tc.link == "" {
				if lp != "" {
					t.Fatalf("link path %q without a link", lp)
				}
				if n := nodeAt(t, out, tc.host); typeOf(n) != "text" || !strings.Contains(strOf(n, "text"), tc.text) {
					t.Fatalf("host %s = %s", tc.host, mustJSONString(n))
				}
			} else {
				if lp != tc.linkPath {
					t.Fatalf("link path = %s, want %s", lp, tc.linkPath)
				}
				checkInsertedLink(t, out, tc.path, lp, pos+ls, pos+le, tc.link, tc.format)
			}
			back, err := RemoveInserted(out, tc.path, pos, tc.text)
			if err != nil {
				t.Fatal(err)
			}
			if got := mustJSONString(back); got != snapshot {
				t.Fatalf("RemoveInserted(InsertText(x)) != x\n%s\n%s", got, snapshot)
			}
		})
	}
}

func checkInsertedLink(t *testing.T, out any, path, lp string, start, end int, anchor string, format int) {
	t.Helper()
	link := nodeAt(t, out, lp)
	kids := childrenOf(link)
	if typeOf(link) != "link" || len(kids) != 1 {
		t.Fatalf("link node = %s", mustJSONString(link))
	}
	child, _ := kids[0].(map[string]any)
	if f, _ := intOf(child, "format"); strOf(child, "text") != anchor || f != format {
		t.Fatalf("link child = %s, want %q format %d", mustJSONString(child), anchor, format)
	}
	for _, l := range blockAt(t, out, path).Links {
		if l.Path == lp {
			if l.Start != start || l.End != end || l.Text != anchor {
				t.Fatalf("link %+v, want %d–%d %q", l, start, end, anchor)
			}
			return
		}
	}
	t.Fatalf("Blocks lack the link at %s", lp)
}

func TestRemoveInsertedErrors(t *testing.T) {
	in := fixture(t)
	p := blockAt(t, in, pP).Text
	i0 := blockAt(t, in, pItem0).Text
	for _, tc := range []struct {
		path string
		at   int
		text string
		code string
	}{
		{pP, 0, "", EditBadText},
		{pP, 0, "Kurz", ""},
		{pP, 0, "Lang", EditTextMismatch},
		{pP, len(p) - 1, "..", EditBadOffset},
		{pP, strings.Index(p, "Siehe"), "Siehe Prozess", EditSpanInLink},
		{pItem0, strings.Index(i0, "festlegen"), "festlegen\nWelche", EditSpanCrossesNode},
		{"root.children[6]", 0, "x", EditNotTextBlock},
	} {
		_, err := RemoveInserted(in, tc.path, tc.at, tc.text)
		if EditCode(err) != tc.code {
			t.Errorf("RemoveInserted(%s, %d, %q) = %v, want %q", tc.path, tc.at, tc.text, err, tc.code)
		}
	}
	if _, err := RemoveInserted(42, pP, 0, "x"); EditCode(err) != EditNotEditorState {
		t.Errorf("non-state: %v", err)
	}
}

func TestLinkFields(t *testing.T) {
	for _, tc := range []struct {
		got  map[string]any
		want string
	}{
		{InternalLinkFields("pages", "47"), `{"doc":{"relationTo":"pages","value":47},"linkType":"internal","newTab":false}`},
		{InternalLinkFields("posts", "6671b2c0e4b0a1a2b3c4d5e6"), `{"doc":{"relationTo":"posts","value":"6671b2c0e4b0a1a2b3c4d5e6"},"linkType":"internal","newTab":false}`},
		{InternalLinkFields("pages", "007"), `{"doc":{"relationTo":"pages","value":"007"},"linkType":"internal","newTab":false}`},
		{CustomLinkFields("https://example.com/a?b=1"), `{"linkType":"custom","newTab":false,"url":"https://example.com/a?b=1"}`},
	} {
		if got := mustJSONString(tc.got); got != tc.want {
			t.Errorf("got %s, want %s", got, tc.want)
		}
	}
	// The fields are the ones FromMarkdown writes for pay:pages/47.
	md := mustFrom(t, "[x](pay:pages/47)")
	link := childrenOf(nodeAt(t, md, "root.children[0]"))[0].(map[string]any)
	if mustJSONString(link["fields"]) != mustJSONString(InternalLinkFields("pages", "47")) {
		t.Error("InternalLinkFields differs from FromMarkdown's fields")
	}
}

func TestEditError(t *testing.T) {
	_, _, err := WrapLink(fixture(t), pP, 0, 3, "Lang", InternalLinkFields("pages", "1"))
	if !strings.HasPrefix(err.Error(), "text_mismatch: ") {
		t.Errorf("Error() = %q", err)
	}
	if EditCode(fmt.Errorf("wrap: %w", err)) != EditTextMismatch || EditCode(nil) != "" || EditCode(fmt.Errorf("x")) != "" {
		t.Error("EditCode does not unwrap")
	}
}

// editCorpus is every realistic state the package has: the fixture and the
// golden editor states (stage-shaped and FromMarkdown-built).
func editCorpus(t *testing.T) map[string]any {
	t.Helper()
	out := map[string]any{"fixture": fixture(t)}
	files, err := filepath.Glob(filepath.Join("testdata", "golden", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no golden states: %v", err)
	}
	for _, f := range files {
		out[filepath.Base(f)] = loadState(t, filepath.Base(f))
	}
	return out
}

// Every word of every run outside a link can be wrapped, and every wrap
// satisfies the invariants: PlainText unchanged, the other blocks' text
// unchanged, input untouched, RemoveLink restoring the state (exactly when
// the state is normalised).
func TestWrapLinkEveryWord(t *testing.T) {
	fields := InternalLinkFields("pages", "47")
	for name, in := range editCorpus(t) {
		t.Run(name, func(t *testing.T) {
			snapshot := mustJSONString(in)
			blocksBefore := mustJSONString(blockTexts(Blocks(in)))
			normIn := mustJSONString(normalizeText(in))
			exact := isNormalized(in)
			n := 0
			for _, b := range Blocks(in) {
				for _, r := range b.Runs {
					if r.InLink {
						continue
					}
					for _, w := range words(b.Text, r.Start, r.End) {
						anchor := b.Text[w[0]:w[1]]
						out, lp, err := WrapLink(in, b.Path, w[0], w[1], anchor, fields)
						if err != nil {
							if EditCode(err) == EditSpanCrossesNode && strings.Count(r.Path, ".") > strings.Count(b.Path, ".")+1 {
								continue // text inside an unknown inline element
							}
							t.Fatalf("%s %q: %v", b.Path, anchor, err)
						}
						n++
						checkWrapped(t, in, out, b.Path, lp, w[0], w[1], anchor, r.Format)
						if got := mustJSONString(blockTexts(Blocks(out))); got != blocksBefore {
							t.Fatalf("block texts changed:\n%s\n%s", got, blocksBefore)
						}
						back, err := RemoveLink(out, lp, anchor)
						if err != nil {
							t.Fatal(err)
						}
						if mustJSONString(normalizeText(back)) != normIn {
							t.Fatalf("%s %q: RemoveLink(WrapLink(x)) != x after normalisation", b.Path, anchor)
						}
						if exact && mustJSONString(back) != snapshot {
							t.Fatalf("%s %q: RemoveLink(WrapLink(x)) != x", b.Path, anchor)
						}
					}
				}
			}
			if mustJSONString(in) != snapshot {
				t.Fatal("input mutated")
			}
			if n == 0 {
				t.Skip("no linkable words")
			}
		})
	}
}

// InsertText at every character boundary of every block either refuses
// (strictly inside a link) or inserts, and RemoveInserted undoes it.
func TestInsertTextEveryOffset(t *testing.T) {
	fields := CustomLinkFields("https://example.com/x")
	const ins = "ein Link für "
	for name, in := range editCorpus(t) {
		t.Run(name, func(t *testing.T) {
			snapshot := mustJSONString(in)
			normIn := mustJSONString(normalizeText(in))
			exact := isNormalized(in)
			for _, b := range Blocks(in) {
				for at := 0; at <= len(b.Text); at++ {
					if at < len(b.Text) && !utf8.RuneStart(b.Text[at]) {
						continue
					}
					out, lp, err := InsertText(in, b.Path, at, ins, 4, 8, fields)
					inLink := false
					for _, l := range b.Links {
						inLink = inLink || (l.Start < at && at < l.End)
					}
					if inLink {
						if EditCode(err) != EditSpanInLink {
							t.Fatalf("%s@%d inside a link: %v", b.Path, at, err)
						}
						continue
					}
					if err != nil {
						t.Fatalf("%s@%d: %v", b.Path, at, err)
					}
					if got := blockAt(t, out, b.Path).Text; got != b.Text[:at]+ins+b.Text[at:] {
						t.Fatalf("%s@%d: text %q", b.Path, at, got)
					}
					if typeOf(nodeAt(t, out, lp)) != "link" {
						t.Fatalf("%s@%d: no link at %s", b.Path, at, lp)
					}
					back, err := RemoveInserted(out, b.Path, at, ins)
					if err != nil {
						t.Fatalf("%s@%d: %v", b.Path, at, err)
					}
					if mustJSONString(normalizeText(back)) != normIn {
						t.Fatalf("%s@%d: RemoveInserted(InsertText(x)) != x after normalisation", b.Path, at)
					}
					if exact && mustJSONString(back) != snapshot {
						t.Fatalf("%s@%d: RemoveInserted(InsertText(x)) != x", b.Path, at)
					}
				}
			}
			if mustJSONString(in) != snapshot {
				t.Fatal("input mutated")
			}
		})
	}
}

func blockTexts(bs []Block) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = b.Text
	}
	return out
}

// words returns the byte spans of the space-separated words of text[start:end].
func words(text string, start, end int) [][2]int {
	var out [][2]int
	ws := -1
	for i := start; i <= end; i++ {
		if i == end || text[i] == ' ' {
			if ws >= 0 && ws < i {
				out = append(out, [2]int{ws, i})
			}
			ws = -1
			continue
		}
		if ws < 0 {
			ws = i
		}
	}
	return out
}

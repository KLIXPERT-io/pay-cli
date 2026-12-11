package lexical

import (
	"encoding/json"
	"strings"
	"testing"
)

// The fixture below is written in the exact shapes Payload 3.87 stores (every
// bookkeeping key, as in testdata/golden/*.json), built from small helpers so
// the structure stays readable.

func jq(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func jText(s string, format int) string {
	return `{"detail":0,"format":` + jq(format) + `,"mode":"normal","style":"","text":` + jq(s) + `,"type":"text","version":1}`
}

func jTab() string {
	return `{"detail":2,"format":0,"mode":"normal","style":"","text":"\t","type":"tab","version":1}`
}

func jBreak() string { return `{"type":"linebreak","version":1}` }

func jElem(typ, extra string, kids ...string) string {
	if extra != "" {
		extra += ","
	}
	return `{"children":[` + strings.Join(kids, ",") + `],"direction":"ltr","format":"","indent":0,` + extra + `"type":"` + typ + `","version":1}`
}

func jPara(kids ...string) string {
	return jElem("paragraph", `"textFormat":0,"textStyle":""`, kids...)
}

func jLink(fields string, kids ...string) string {
	return `{"children":[` + strings.Join(kids, ",") + `],"direction":"ltr","fields":` + fields + `,"format":"","indent":0,"type":"link","version":3}`
}

func jState(blocks ...string) string {
	return `{"root":{"children":[` + strings.Join(blocks, ",") + `],"direction":"ltr","format":"","indent":0,"type":"root","version":1}}`
}

const (
	pages47     = `{"doc":{"relationTo":"pages","value":47},"linkType":"internal","newTab":false}`
	postsPop    = `{"doc":{"relationTo":"posts","value":{"id":12,"slug":"start","title":"Start"}},"linkType":"internal","newTab":true}`
	leitfadenNT = `{"linkType":"custom","newTab":true,"url":"https://example.com/leitfaden"}`
)

// fixtureJSON covers every block shape Blocks reads and the editing
// functions edit. Block 1 holds two adjacent equal text nodes (" Content " +
// "Marketing hilft "), the non-normalised shape a paste can leave behind.
var fixtureJSON = jState(
	/* 0 */ jElem("heading", `"tag":"h2"`, jText("Größere Maßnahmen für Bäckereien", 0)),
	/* 1 */ jPara(jText("Kurz gesagt:", FormatBold), jText(" Content ", 0), jText("Marketing hilft ", 0),
		jText("dieselbe", FormatItalic), jText(" Definition. Siehe ", 0), jLink(pages47, jText("Prozessseite", 0)), jText(".", 0)),
	/* 2 */ jElem("list", `"listType":"number","start":1,"tag":"ol"`,
		jElem("listitem", `"value":1`, jText("Ziel festlegen", FormatBold), jBreak(), jText("Welche Kennzahl beschreibt Erfolg?", 0)),
		jElem("listitem", `"value":2`, jElem("list", `"listType":"bullet","start":1,"tag":"ul"`,
			jElem("listitem", `"value":1`, jText("CRM-Status", 0)),
			jElem("listitem", `"value":2`, jText("Formular-Events für Bäcker", 0)))),
		jElem("listitem", `"value":2`, jText("Reporting aufsetzen", 0))),
	/* 3 */ jElem("quote", "", jPara(jText("„Ein Wert ohne Quelle ist eine Meinung.“", 0))),
	/* 4 */ jElem("quote", "", jText("Zitat mit Straße und Maß", 0)),
	/* 5 */ `{"type":"horizontalrule","version":1}`,
	/* 6 */ `{"fields":null,"format":"","relationTo":"media","type":"upload","value":40,"version":3}`,
	/* 7 */ `{"fields":{"blockName":"","blockType":"formBlock","form":2,"id":"bf2f10b4faec25c2fe1ea111"},"format":"","type":"block","version":2}`,
	/* 8 */ `{"children":[],"direction":null,"format":"","indent":0,"textFormat":0,"textStyle":"","type":"paragraph","version":1}`,
	/* 9 */ jPara(`{"children":[`+jText("https://example.org", 0)+`],"direction":"ltr","fields":{"linkType":"custom","url":"https://example.org"},"format":"","indent":0,"type":"autolink","version":2}`,
		jText(" und Tab", 0), jTab(), jText("Ende mit Größe", 0), jBreak(), jLink(leitfadenNT, jText("Leitfaden", 0))),
	/* 10 */ `{"children":[{"children":[`+
		`{"backgroundColor":null,"children":[`+jPara(jText("Kennzahl", 0))+`],"colSpan":1,"direction":null,"format":"","headerState":1,"indent":0,"rowSpan":1,"type":"tablecell","version":1},`+
		`{"backgroundColor":null,"children":[`+jPara(jText("Lead-Qualität", 0))+`],"colSpan":1,"direction":null,"format":"","headerState":1,"indent":0,"rowSpan":1,"type":"tablecell","version":1}`+
		`],"direction":null,"format":"","indent":0,"type":"tablerow","version":1}],"direction":null,"format":"","indent":0,"type":"table","version":1}`,
	/* 11 */ jPara(jLink(postsPop, jText("Startseite", 0)), jText(" ist ein ", 0), jText("Größenvorteil", FormatBold|FormatItalic),
		jText(" für alle.", 0), `{"fields":{"blockType":"badge","id":"x1"},"format":"","type":"inlineBlock","version":1}`),
)

func fixture(t testing.TB) map[string]any { return decodeState(t, fixtureJSON) }

func TestBlocksFixture(t *testing.T) {
	state := fixture(t)
	got := Blocks(state)
	type row struct{ Path, Kind, Tag, Text string }
	want := []row{
		{"root.children[0]", "heading", "h2", "Größere Maßnahmen für Bäckereien"},
		{"root.children[1]", "paragraph", "", "Kurz gesagt: Content Marketing hilft dieselbe Definition. Siehe Prozessseite."},
		{"root.children[2].children[0]", "listitem", "", "Ziel festlegen\nWelche Kennzahl beschreibt Erfolg?"},
		{"root.children[2].children[1].children[0].children[0]", "listitem", "", "CRM-Status"},
		{"root.children[2].children[1].children[0].children[1]", "listitem", "", "Formular-Events für Bäcker"},
		{"root.children[2].children[2]", "listitem", "", "Reporting aufsetzen"},
		{"root.children[3].children[0]", "paragraph", "", "„Ein Wert ohne Quelle ist eine Meinung.“"},
		{"root.children[4]", "quote", "", "Zitat mit Straße und Maß"},
		{"root.children[9]", "paragraph", "", "https://example.org und Tab\tEnde mit Größe\nLeitfaden"},
		{"root.children[10].children[0].children[0].children[0]", "paragraph", "", "Kennzahl"},
		{"root.children[10].children[0].children[1].children[0]", "paragraph", "", "Lead-Qualität"},
		{"root.children[11]", "paragraph", "", "Startseite ist ein Größenvorteil für alle."},
	}
	var rows []row
	for _, b := range got {
		rows = append(rows, row{b.Path, b.Kind, b.Tag, b.Text})
	}
	if mustJSONString(rows) != mustJSONString(want) {
		t.Fatalf("Blocks =\n%s\nwant\n%s", mustJSONString(rows), mustJSONString(want))
	}

	// Every block's text is what PlainText renders for it.
	plain := PlainText(state)
	for _, b := range got {
		if !strings.Contains(plain, b.Text) {
			t.Errorf("block %s text %q is not in PlainText", b.Path, b.Text)
		}
	}

	// Runs and links of the mixed paragraph: byte offsets, formats, paths.
	p := got[1]
	wantRuns := []Run{
		{0, 12, FormatBold, "root.children[1].children[0]", false},
		{12, 21, 0, "root.children[1].children[1]", false},
		{21, 37, 0, "root.children[1].children[2]", false},
		{37, 45, FormatItalic, "root.children[1].children[3]", false},
		{45, 64, 0, "root.children[1].children[4]", false},
		{64, 76, 0, "root.children[1].children[5].children[0]", true},
		{76, 77, 0, "root.children[1].children[6]", false},
	}
	if mustJSONString(p.Runs) != mustJSONString(wantRuns) {
		t.Errorf("runs =\n%s\nwant\n%s", mustJSONString(p.Runs), mustJSONString(wantRuns))
	}
	wantLinks := []Link{{Start: 64, End: 76, Path: "root.children[1].children[5]", Type: "link", LinkType: "internal",
		DocCollection: "pages", DocID: "47", Text: "Prozessseite"}}
	if mustJSONString(p.Links) != mustJSONString(wantLinks) {
		t.Errorf("links =\n%s\nwant\n%s", mustJSONString(p.Links), mustJSONString(wantLinks))
	}

	// Umlauts: offsets are bytes, and Text slices back to whole characters.
	h := got[0]
	if i := strings.Index(h.Text, "Bäckereien"); i != 26 || h.Text[i:i+len("Bäckereien")] != "Bäckereien" {
		t.Errorf("byte offset of Bäckereien = %d", i)
	}

	// Autolink, tab, linebreak and a custom new-tab link.
	ab := got[8]
	wantLinks = []Link{
		{Start: 0, End: 19, Path: "root.children[9].children[0]", Type: "autolink", LinkType: "custom", URL: "https://example.org", Text: "https://example.org"},
		{Start: 45, End: 54, Path: "root.children[9].children[5]", Type: "link", LinkType: "custom", URL: "https://example.com/leitfaden", NewTab: true, Text: "Leitfaden"},
	}
	if mustJSONString(ab.Links) != mustJSONString(wantLinks) {
		t.Errorf("links =\n%s\nwant\n%s", mustJSONString(ab.Links), mustJSONString(wantLinks))
	}
	if len(ab.Runs) != 4 || ab.Runs[2].Start != 28 || ab.Text[27] != '\t' || ab.Text[44] != '\n' {
		t.Errorf("tab/linebreak gaps: runs %s text %q", mustJSONString(ab.Runs), ab.Text)
	}

	// A populated doc value and an inline block (no text, not a run).
	last := got[11]
	if l := last.Links[0]; l.DocCollection != "posts" || l.DocID != "12" || !l.NewTab {
		t.Errorf("populated link = %+v", l)
	}
	if len(last.Runs) != 4 {
		t.Errorf("runs = %s", mustJSONString(last.Runs))
	}
}

// A state decoded without UseNumber (float64 numbers) reads the same, and
// ids render without decimals.
func TestBlocksFloat64(t *testing.T) {
	var state any
	if err := json.Unmarshal([]byte(fixtureJSON), &state); err != nil {
		t.Fatal(err)
	}
	if a, b := mustJSONString(Blocks(state)), mustJSONString(Blocks(fixture(t))); a != b {
		t.Fatalf("float64 state reads differently\n%s\n%s", a, b)
	}
}

func TestBlocksEdgeCases(t *testing.T) {
	for _, v := range []any{nil, "x", 1, map[string]any{"root": "x"}} {
		if Blocks(v) != nil {
			t.Errorf("Blocks(%v) != nil", v)
		}
	}
	if b := Blocks(decodeState(t, jState())); b == nil || len(b) != 0 {
		t.Errorf("an empty state gives %v, want an empty slice", b)
	}
	// A $ref doc value (FromMarkdown's pay:pages/slug=about) reads like
	// ToMarkdown writes it; a non-native list item holding text and a nested
	// list yields the item, then the nested items.
	state := mustFrom(t, "[a](pay:pages/slug=about)\n\n- eins\n  - zwei\n- drei")
	got := Blocks(state)
	if got[0].Links[0].DocID != "slug=about" {
		t.Errorf("ref doc id = %q", got[0].Links[0].DocID)
	}
	var texts []string
	for _, b := range got {
		texts = append(texts, b.Text)
	}
	if strings.Join(texts, "|") != "a|eins|zwei|drei" {
		t.Errorf("texts = %q", texts)
	}
	// The golden article: headings, formatted text, links, nested lists,
	// a quote of paragraphs and a table all read.
	art := Blocks(loadState(t, "article.json"))
	if len(art) == 0 || art[0].Kind != "heading" || art[0].Tag != "h2" {
		t.Fatalf("article blocks = %s", mustJSONString(art))
	}
	plain := PlainText(loadState(t, "article.json"))
	for _, b := range art {
		if !strings.Contains(plain, b.Text) {
			t.Errorf("block %s text %q is not in PlainText", b.Path, b.Text)
		}
	}
}

func TestResolvePath(t *testing.T) {
	root, _ := rootOf(fixture(t))
	for _, tc := range []struct {
		path, typ string
		ok        bool
	}{
		{"root", "root", true},
		{"root.children[0]", "heading", true},
		{"root.children[2].children[1].children[0].children[1]", "listitem", true},
		{"root.children[1].children[5].children[0]", "text", true},
		{"", "", false},
		{"root.children.3", "", false},
		{"root.children[99]", "", false},
		{"root.children[01]", "", false},
		{"root.children[-1]", "", false},
		{"root.children[+1]", "", false},
		{"root.children[1", "", false},
		{"root.children[0].children[0].children[0]", "", false},
		{"rooty", "", false},
	} {
		n, _, _, err := resolvePath(root, tc.path)
		if tc.ok != (err == nil) || (tc.ok && typeOf(n) != tc.typ) {
			t.Errorf("resolvePath(%q) = %v, %v", tc.path, typeOf(n), err)
		}
		if !tc.ok && EditCode(err) != EditBadPath {
			t.Errorf("resolvePath(%q) code = %q", tc.path, EditCode(err))
		}
	}
}

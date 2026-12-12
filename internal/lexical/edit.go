package lexical

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Link editing: WrapLink, InsertText, RemoveLink and RemoveInserted change one
// text block of an editor state the way an editor user would — select text and
// link it, type a sentence with a link in it, unlink — so an internal-link
// engine can apply and revert links without rebuilding the state from
// Markdown (which would drop whatever Markdown cannot spell).
//
// Every one of them deep-copies the state first and never mutates its input;
// on error it returns no state. Offsets are byte offsets into Block.Text
// (Go string indexes) and must fall on UTF-8 character boundaries. Only the
// edited block's children change: element bookkeeping (direction, paragraph
// textFormat/textStyle) is left as it was, since the text a block reads is
// unchanged by a link and Lexical recomputes it on the next edit anyway.
//
// Invariants (pinned by the tests):
//
//   - PlainText(WrapLink(x)) == PlainText(x), and RemoveLink of the new link
//     gives x back: exactly when x is normalised (no two adjacent text nodes
//     Lexical would merge — true of every state the editor saves), and after
//     normalisation otherwise (a span over two equal text nodes comes back as
//     one node).
//   - RemoveInserted(InsertText(x, at, text), at, text) == x under the same
//     condition.
//   - The result is always an editor state; a new link node is exactly the
//     node FromMarkdown writes for the same link.

// EditError is the error every editing function returns. Code is a stable
// reason (one of the Edit* constants) a caller can report per proposed link
// — "already linked" and "stale offsets" call for different follow-ups —
// and Message says what exactly was wrong.
type EditError struct {
	Code    string
	Message string
}

func (e *EditError) Error() string { return e.Code + ": " + e.Message }

// EditCode returns the Code of the *EditError in err's chain, or "" when
// there is none.
func EditCode(err error) string {
	var ee *EditError
	if errors.As(err, &ee) {
		return ee.Code
	}
	return ""
}

func editErr(code, format string, args ...any) error {
	return &EditError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Edit error codes.
const (
	// EditNotEditorState: the value is not a Lexical editor state
	// (IsEditorState is false).
	EditNotEditorState = "not_editor_state"
	// EditBadPath: the path is malformed or names no node.
	EditBadPath = "bad_path"
	// EditNotTextBlock: the block path names a node that is not a paragraph,
	// heading, quote with inline content or list item with inline content.
	EditNotTextBlock = "not_text_block"
	// EditNotLink: RemoveLink's path names a node that is not a link or
	// autolink.
	EditNotLink = "not_link"
	// EditBadOffset: an offset is outside the text, splits a UTF-8
	// character, or a span is empty or reversed.
	EditBadOffset = "bad_offset"
	// EditBadText: the text to insert is empty, not UTF-8, or contains a
	// line break, carriage return or tab (those are nodes, not text).
	EditBadText = "bad_text"
	// EditBadFields: the link fields lack a linkType of "internal" or
	// "custom" (InternalLinkFields / CustomLinkFields build valid ones).
	EditBadFields = "bad_fields"
	// EditTextMismatch: the text at the offsets is not the expected text —
	// the document changed since the offsets were computed.
	EditTextMismatch = "text_mismatch"
	// EditSpanInLink: the span (or insertion point) is inside, or overlaps,
	// an existing link or autolink.
	EditSpanInLink = "span_in_link"
	// EditSpanCrossesFormat: the span covers text nodes with different
	// format, style, mode or detail; a link holding them would have to hold
	// several differently formatted children, which this package does not
	// write.
	EditSpanCrossesFormat = "span_crosses_format"
	// EditSpanCrossesNode: the span covers a linebreak, tab, inline block or
	// another non-text inline node, or would split a token-mode text node.
	EditSpanCrossesNode = "span_crosses_node"
)

// InternalLinkFields is the `fields` object Payload's link feature stores for
// a link to a document — {linkType:"internal", newTab:false,
// doc:{relationTo, value}} — with an all-digit id as a number (Postgres and
// SQLite serial ids) and any other id as a string, exactly as FromMarkdown
// writes [text](pay:COLLECTION/ID).
func InternalLinkFields(collection, id string) map[string]any {
	return linkTarget{internal: true, relation: collection, docID: idValue(id)}.fields()
}

// CustomLinkFields is the `fields` object Payload's link feature stores for a
// link to a URL: {linkType:"custom", newTab:false, url}.
func CustomLinkFields(url string) map[string]any {
	return linkTarget{url: url}.fields()
}

// WrapLink makes Text[start:end) of the block at blockPath a link with the
// given fields, as selecting the text and linking it in the editor does. It
// returns the new state and the path of the new link node.
//
// The span must lie in text nodes that are not inside a link, are siblings
// with nothing between them, and are equal apart from their text (format,
// style, mode, detail). The first and last of them are split into
// before/link/after; the link holds ONE text node with the span's text and
// the nodes' attributes, so a span over two equal adjacent nodes ("Content " +
// "Marketing") becomes one link child — the shape the editor would produce
// after its own normalisation. expect, when not empty, must equal the text
// under the span; it guards against offsets computed from an older version of
// the document.
func WrapLink(state any, blockPath string, start, end int, expect string, fields map[string]any) (any, string, error) {
	if err := checkFields(fields); err != nil {
		return nil, "", err
	}
	out, b, err := editBlock(state, blockPath)
	if err != nil {
		return nil, "", err
	}
	if err := checkSpan(b.Text, start, end, "span"); err != nil {
		return nil, "", err
	}
	if expect != "" && b.Text[start:end] != expect {
		return nil, "", editErr(EditTextMismatch, "the text at %d–%d is %q, not %q", start, end, b.Text[start:end], expect)
	}
	lo, hi, err := b.covered(start, end)
	if err != nil {
		return nil, "", err
	}
	items := b.items[lo : hi+1]
	if err := onlyText(items, start, end); err != nil {
		return nil, "", err
	}
	first, last := items[0], items[len(items)-1]
	for _, it := range items[1:] {
		if !sameAttrs(first.node, it.node) {
			return nil, "", editErr(EditSpanCrossesFormat, "the text at %d–%d spans differently formatted text", start, end)
		}
		if !simpleText(it.node) || !simpleText(first.node) {
			return nil, "", editErr(EditSpanCrossesNode, "the text at %d–%d spans text nodes Lexical keeps apart (token/segmented or unmergeable)", start, end)
		}
	}
	before := first.text()[:start-first.start]
	after := last.text()[end-last.start:]
	for _, cut := range []struct {
		part string
		node Node
	}{{before, first.node}, {after, last.node}} {
		if cut.part != "" && !splittable(cut.node) {
			return nil, "", editErr(EditSpanCrossesNode, "the text at %d–%d would split a %v-mode text node", start, end, cut.node["mode"])
		}
	}
	var repl []any
	if before != "" {
		repl = append(repl, withText(first.node, before))
	}
	linkAt := first.index + len(repl)
	repl = append(repl, newLinkNode(fields, withText(first.node, b.Text[start:end])))
	if after != "" {
		repl = append(repl, withText(last.node, after))
	}
	splice(b.node, first.index, last.index+1, repl)
	return out, blockPath + childPath(linkAt), nil
}

// InsertText inserts text at byte offset at of the block's Text. When
// linkStart < linkEnd, text[linkStart:linkEnd] becomes a link with fields; the
// function then returns the link node's path ("" otherwise).
//
// The inserted text takes the attributes of the text node it lands in, as
// typing does:
//
//   - inside a text node: that node's (the node is split around a link);
//   - at a boundary: the text node ending there, else the one starting
//     there — so text typed after "bold" is bold, and text at a link's edge
//     joins the plain text next to the link, never the link;
//   - at a boundary with no text node on either side (block start before a
//     link, between a link and a linebreak, an empty paragraph): new text
//     nodes without format, placed after the node to the left, else before
//     the node to the right.
//
// An offset strictly inside a link is EditSpanInLink. The text must not
// contain "\n", "\r" or "\t" (linebreaks and tabs are nodes).
func InsertText(state any, blockPath string, at int, text string, linkStart, linkEnd int, fields map[string]any) (any, string, error) {
	if err := checkInsertText(text); err != nil {
		return nil, "", err
	}
	withLink := linkStart != linkEnd
	if withLink {
		if err := checkSpan(text, linkStart, linkEnd, "link span of the inserted text,"); err != nil {
			return nil, "", err
		}
		if err := checkFields(fields); err != nil {
			return nil, "", err
		}
	}
	out, b, err := editBlock(state, blockPath)
	if err != nil {
		return nil, "", err
	}
	if err := checkOffset(b.Text, at, "offset"); err != nil {
		return nil, "", err
	}
	host, pos, err := b.insertPoint(at)
	if err != nil {
		return nil, "", err
	}
	if !withLink {
		if host != nil {
			ht := host.text()
			k := at - host.start
			host.node["text"] = ht[:k] + text + ht[k:]
		} else {
			splice(b.node, pos, pos, []any{newText(text, 0)})
		}
		return out, "", nil
	}
	pre, mid, post := text[:linkStart], text[linkStart:linkEnd], text[linkEnd:]
	// proto is the text node whose attributes the inserted text takes.
	proto := newText("", 0)
	from, to := pos, pos
	if host != nil {
		proto = host.node
		ht := host.text()
		k := at - host.start
		pre, post = ht[:k]+pre, post+ht[k:]
		from, to = host.index, host.index+1
	}
	var repl []any
	if pre != "" {
		repl = append(repl, withText(proto, pre))
	}
	linkAt := from + len(repl)
	repl = append(repl, newLinkNode(fields, withText(proto, mid)))
	if post != "" {
		repl = append(repl, withText(proto, post))
	}
	splice(b.node, from, to, repl)
	return out, blockPath + childPath(linkAt), nil
}

// RemoveLink unwraps the link or autolink node at linkPath: its children take
// its place, and adjacent text nodes that are equal apart from their text
// (format, style, mode "normal", detail without the unmergeable bit) are
// merged across the former link's edges, as Lexical's normalisation does.
// expectText, when not empty, must equal the link's text.
func RemoveLink(state any, linkPath string, expectText string) (any, error) {
	if !IsEditorState(state) {
		return nil, editErr(EditNotEditorState, "the value is not a Lexical editor state")
	}
	out := cloneJSON(state)
	root, _ := rootOf(out)
	n, parent, idx, err := resolvePath(root, linkPath)
	if err != nil {
		return nil, err
	}
	if t := typeOf(n); t != "link" && t != "autolink" {
		return nil, editErr(EditNotLink, "%s is a %s node, not a link", linkPath, typeOrUnknown(t))
	}
	if expectText != "" {
		var s inlineScan
		s.children(n, linkPath, true)
		if got := s.sb.String(); got != expectText {
			return nil, editErr(EditTextMismatch, "the link's text is %q, not %q", got, expectText)
		}
	}
	kids := childrenOf(n)
	splice(parent, idx, idx+1, kids)
	mergeTextRange(parent, idx-1, idx+len(kids))
	return out, nil
}

// RemoveInserted removes text that InsertText inserted — the link inside it
// included — given the same block path, offset and text. The text at that
// offset must be exactly text. The span may cover parts of text nodes and
// whole links, nothing else; text nodes it empties are dropped and the text
// nodes left on either side are merged when equal, so InsertText followed by
// RemoveInserted is the identity on a normalised state.
func RemoveInserted(state any, blockPath string, at int, text string) (any, error) {
	if text == "" {
		return nil, editErr(EditBadText, "there is no text to remove")
	}
	out, b, err := editBlock(state, blockPath)
	if err != nil {
		return nil, err
	}
	end := at + len(text)
	if err := checkSpan(b.Text, at, end, "span"); err != nil {
		return nil, err
	}
	if got := b.Text[at:end]; got != text {
		return nil, editErr(EditTextMismatch, "the text at %d–%d is %q, not %q", at, end, got, text)
	}
	lo, hi, err := b.covered(at, end)
	if err != nil {
		return nil, err
	}
	items := b.items[lo : hi+1]
	var repl []any
	for _, it := range items {
		switch t := it.typ(); t {
		case "text":
			s := it.text()
			keep := s[:max(0, at-it.start)] + s[min(len(s), max(0, end-it.start)):]
			if keep != s && keep != "" && !splittable(it.node) {
				return nil, editErr(EditSpanCrossesNode, "the text at %d–%d would split a %v-mode text node", at, end, it.node["mode"])
			}
			if keep != "" {
				it.node["text"] = keep
				repl = append(repl, it.node)
			}
		case "link", "autolink":
			if it.start < at || it.end > end {
				return nil, editErr(EditSpanInLink, "the text at %d–%d overlaps a %s without covering it", at, end, t)
			}
		default:
			return nil, spanNodeErr(t, at, end)
		}
	}
	first := items[0].index
	splice(b.node, first, items[len(items)-1].index+1, repl)
	mergeTextRange(b.node, first-1, first+len(repl))
	return out, nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// editBlock copies state and finds the text block at blockPath in the copy.
func editBlock(state any, blockPath string) (any, scannedBlock, error) {
	if !IsEditorState(state) {
		return nil, scannedBlock{}, editErr(EditNotEditorState, "the value is not a Lexical editor state")
	}
	out := cloneJSON(state)
	root, _ := rootOf(out)
	n, _, _, err := resolvePath(root, blockPath)
	if err != nil {
		return nil, scannedBlock{}, err
	}
	if _, _, ok := textBlock(n); !ok {
		return nil, scannedBlock{}, editErr(EditNotTextBlock,
			"%s is a %s node, not a paragraph, heading, quote or list item holding text", blockPath, typeOrUnknown(typeOf(n)))
	}
	return out, scanBlock(n, blockPath), nil
}

func typeOrUnknown(t string) string {
	if t == "" {
		return "typeless"
	}
	return t
}

func checkFields(fields map[string]any) error {
	switch lt, _ := fields["linkType"].(string); lt {
	case "internal", "custom":
		return nil
	}
	return editErr(EditBadFields, `link fields need linkType "internal" or "custom" (see InternalLinkFields, CustomLinkFields)`)
}

func checkInsertText(text string) error {
	switch {
	case text == "":
		return editErr(EditBadText, "there is no text to insert")
	case !utf8.ValidString(text):
		return editErr(EditBadText, "the text to insert is not valid UTF-8")
	case strings.ContainsAny(text, "\n\r\t"):
		return editErr(EditBadText, "the text to insert contains a line break or tab (those are nodes, not text)")
	}
	return nil
}

// checkOffset: 0 ≤ at ≤ len(text), on a character boundary.
func checkOffset(text string, at int, what string) error {
	if at < 0 || at > len(text) {
		return editErr(EditBadOffset, "%s %d is outside the text (0–%d bytes)", what, at, len(text))
	}
	// The end of the text (at == len) is a valid offset; anywhere else the
	// byte at the offset must start a character.
	if rest := text[at:]; rest != "" && !utf8.RuneStart(rest[0]) {
		return editErr(EditBadOffset, "%s %d splits a UTF-8 character", what, at)
	}
	return nil
}

// checkSpan: a non-empty span with both ends valid offsets. what names the
// span in messages.
func checkSpan(text string, start, end int, what string) error {
	if err := checkOffset(text, start, what+" start"); err != nil {
		return err
	}
	if err := checkOffset(text, end, what+" end"); err != nil {
		return err
	}
	if start >= end {
		return editErr(EditBadOffset, "the %s %d–%d is empty or reversed", what, start, end)
	}
	return nil
}

// onlyText fails unless every item is a text node; a link among them is
// reported before any other node, since "already linked" is the reason a
// caller most wants to tell apart.
func onlyText(items []inlineItem, start, end int) error {
	for _, it := range items {
		if t := it.typ(); t == "link" || t == "autolink" {
			return spanNodeErr(t, start, end)
		}
	}
	for _, it := range items {
		if t := it.typ(); t != "text" {
			return spanNodeErr(t, start, end)
		}
	}
	return nil
}

func spanNodeErr(typ string, start, end int) error {
	if typ == "link" || typ == "autolink" {
		return editErr(EditSpanInLink, "the text at %d–%d is inside or overlaps a %s", start, end, typ)
	}
	return editErr(EditSpanCrossesNode, "the text at %d–%d covers a %s node", start, end, typeOrUnknown(typ))
}

// covered returns the range of items a non-empty span touches: every item
// with bytes inside it, and zero-width items strictly inside it. The items'
// children must be consecutive (a list item's nested list between two of its
// text nodes would break that).
func (b scannedBlock) covered(start, end int) (lo, hi int, err error) {
	lo, hi = -1, -1
	for i, it := range b.items {
		in := it.end > start && it.start < end
		if it.start == it.end {
			in = it.start > start && it.start < end
		}
		if !in {
			continue
		}
		if lo < 0 {
			lo = i
		} else if it.index != b.items[i-1].index+1 {
			return 0, 0, editErr(EditSpanCrossesNode, "the text at %d–%d is not in consecutive nodes", start, end)
		}
		hi = i
	}
	if lo < 0 {
		// Unreachable for a valid span: items tile the text.
		return 0, 0, editErr(EditBadOffset, "no node holds the text at %d–%d", start, end)
	}
	return lo, hi, nil
}

// insertPoint finds where InsertText puts text at offset at: into a host
// text node, or (host nil) as new nodes at children index pos.
func (b scannedBlock) insertPoint(at int) (host *inlineItem, pos int, err error) {
	var left, right *inlineItem
	for i := range b.items {
		it := &b.items[i]
		if it.start < at && at < it.end {
			switch t := it.typ(); {
			case t == "text" && splittable(it.node):
				return it, 0, nil
			case t == "link" || t == "autolink":
				return nil, 0, editErr(EditSpanInLink, "offset %d is inside a %s", at, t)
			default:
				return nil, 0, editErr(EditSpanCrossesNode, "offset %d is inside a %s node", at, typeOrUnknown(t))
			}
		}
		if it.start == it.end {
			continue
		}
		if it.end == at {
			left = it
		}
		if it.start == at && right == nil {
			right = it
		}
	}
	switch {
	case left != nil && left.typ() == "text" && splittable(left.node):
		return left, 0, nil
	case right != nil && right.typ() == "text" && splittable(right.node):
		return right, 0, nil
	case left != nil:
		return nil, left.index + 1, nil
	case right != nil:
		return nil, right.index, nil
	case len(b.items) > 0:
		return nil, b.items[len(b.items)-1].index + 1, nil
	}
	return nil, 0, nil
}

// newLinkNode is the link node the edits insert: FromMarkdown's shape (type
// link, version 3, element bookkeeping) with a copy of the caller's fields.
func newLinkNode(fields map[string]any, child Node) Node {
	f, _ := cloneJSON(fields).(map[string]any)
	return linkElement("link", f, []any{child})
}

// withText is a copy of text node n with another text.
func withText(n Node, text string) Node {
	c, _ := cloneJSON(n).(map[string]any)
	c["text"] = text
	return c
}

// splice replaces parent's children [from, to) by repl.
func splice(parent Node, from, to int, repl []any) {
	kids := childrenOf(parent)
	out := make([]any, 0, len(kids)-(to-from)+len(repl))
	out = append(out, kids[:from]...)
	out = append(out, repl...)
	out = append(out, kids[to:]...)
	parent["children"] = out
}

// mergeTextRange merges adjacent mergeable text nodes among parent's children
// lo…hi (inclusive, clamped) — Lexical's normalisation, applied only where an
// edit joined nodes, so the rest of the state stays byte for byte.
func mergeTextRange(parent Node, lo, hi int) {
	kids := childrenOf(parent)
	lo, hi = max(lo, 0), min(hi, len(kids)-1)
	if lo >= hi {
		return
	}
	out := make([]any, 0, len(kids))
	out = append(out, kids[:lo+1]...)
	for _, k := range kids[lo+1 : hi+1] {
		if n, ok := k.(map[string]any); ok {
			if prev, ok := out[len(out)-1].(map[string]any); ok && mergeable(prev, n) {
				prev["text"] = strOf(prev, "text") + strOf(n, "text")
				continue
			}
		}
		out = append(out, k)
	}
	out = append(out, kids[hi+1:]...)
	parent["children"] = out
}

// simpleText is Lexical's isSimpleText plus its unmergeable check: a plain
// text node (not a tab) in normal mode without the IS_UNMERGEABLE detail bit
// — the only kind its normalisation merges.
func simpleText(n Node) bool {
	if typeOf(n) != "text" || !splittable(n) {
		return false
	}
	d, _ := intOf(n, "detail")
	return d&2 == 0
}

// splittable: a text node in normal mode (absent counts as normal). Lexical
// never splits token-mode text and splits segmented text only by segment.
func splittable(n Node) bool {
	m, ok := n["mode"]
	if !ok {
		return true
	}
	s, _ := m.(string)
	return s == "normal"
}

func mergeable(a, b Node) bool {
	return simpleText(a) && simpleText(b) && sameAttrs(a, b)
}

// sameAttrs: two nodes with the same keys and values apart from "text"
// (numbers compared by value, so 0 and json.Number("0") are equal).
func sameAttrs(a, b Node) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		if k == "text" {
			continue
		}
		bv, ok := b[k]
		if !ok || !sameJSON(av, bv) {
			return false
		}
	}
	return true
}

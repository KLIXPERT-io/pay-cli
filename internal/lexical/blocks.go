package lexical

import (
	"strconv"
	"strings"
)

// Block is one linkable unit of text in an editor state: a paragraph, a
// heading, a quote holding inline text, or a list item without its nested
// list. An internal-link engine searches Block.Text for anchor phrases; the
// Path and byte offsets into Text it finds are exactly what WrapLink,
// InsertText and RemoveInserted take back, so a match maps to one edit with
// no second parse of the state.
//
// Text follows PlainText's inline rules: text nodes verbatim, a linebreak is
// "\n", a tab "\t", a link contributes its children's text, and inline
// decorators (inline blocks) contribute nothing. Every Block.Text is therefore
// the text PlainText renders for that block.
type Block struct {
	// Path addresses the block node in the editor state, in Walk's path
	// syntax: "root.children[3]", or "root.children[2].children[1]" for a
	// list item. Every editing function accepts it back unchanged.
	Path string `json:"path"`
	// Kind is "paragraph", "heading", "quote" (a quote whose children are
	// inline nodes; a quote holding paragraphs yields those paragraphs) or
	// "listitem".
	Kind string `json:"kind"`
	// Tag is the heading level, "h1" … "h6"; empty for every other kind.
	Tag string `json:"tag,omitempty"`
	// Text is the block's plain text (see the type comment).
	Text string `json:"text"`
	// Runs lists the block's text nodes in order, including those inside
	// links (InLink). Tab and linebreak nodes are not runs: their "\t" and
	// "\n" are the gaps between runs.
	Runs []Run `json:"runs"`
	// Links lists the link and autolink nodes in the block, in order.
	Links []Link `json:"links"`
}

// Run is one text node of a block. It tells a caller in advance whether a
// span is linkable: WrapLink accepts a span only when it lies in runs that
// are not InLink, carry one Format, and are not separated by a tab, a
// linebreak or another inline node.
type Run struct {
	// Start and End are byte offsets of the node's text in Block.Text.
	Start int `json:"start"`
	End   int `json:"end"`
	// Format is the Lexical format bitmask (FormatBold, FormatItalic, …).
	Format int `json:"format"`
	// Path addresses the text node itself.
	Path string `json:"path"`
	// InLink is true for text inside a link or autolink; such text can be
	// neither wrapped nor inserted into.
	InLink bool `json:"in_link"`
}

// Link is one link or autolink node of a block: where its text is, where it
// points, and the path RemoveLink takes to unwrap it again.
type Link struct {
	// Start and End are byte offsets of the link's text in Block.Text.
	Start int `json:"start"`
	End   int `json:"end"`
	// Path addresses the link node.
	Path string `json:"path"`
	// Type is the node type: "link" or "autolink".
	Type string `json:"type"`
	// LinkType is fields.linkType, "internal" or "custom"; a link without
	// one is "custom", as Payload's link feature reads it.
	LinkType string `json:"link_type"`
	// URL is fields.url (custom links).
	URL string `json:"url,omitempty"`
	// DocCollection and DocID are fields.doc.relationTo and the document's
	// id (internal links). DocID accepts a depth-0 id and a populated
	// document alike, and renders a number without decimals ("47"); an
	// unresolved {"$ref"} reads as "FIELD=VALUE", like ToMarkdown writes it.
	DocCollection string `json:"doc_collection,omitempty"`
	DocID         string `json:"doc_id,omitempty"`
	// NewTab is fields.newTab.
	NewTab bool `json:"new_tab"`
	// Text is Block.Text[Start:End].
	Text string `json:"text"`
}

// Blocks lists the text blocks of an editor state in reading order. A quote
// holding paragraphs yields its paragraphs, a list each item (nested items
// after their parent, as they read), a table each cell's paragraphs (Kind
// "paragraph"). Nodes without text of their own (uploads, blocks,
// relationships, horizontal rules) are skipped, and so are blocks whose text
// is empty or only whitespace, which PlainText skips too. It returns nil for
// a value that is not an editor state and an empty slice for one without
// text.
func Blocks(state any) []Block {
	root, ok := rootOf(state)
	if !ok {
		return nil
	}
	out := []Block{}
	collectBlocks(root, "root", &out)
	return out
}

func collectBlocks(n Node, path string, out *[]Block) {
	for i, k := range childrenOf(n) {
		c, ok := k.(map[string]any)
		if !ok {
			continue
		}
		p := path + childPath(i)
		if _, _, ok := textBlock(c); ok {
			if b := scanBlock(c, p); strings.TrimSpace(b.Text) != "" {
				*out = append(*out, b.Block)
			}
			if typeOf(c) == "listitem" {
				// An item holding text and a nested list (a shape the
				// editor never writes, but FromMarkdown reads): the
				// nested items follow the item's own text.
				collectBlocks(c, p, out)
			}
			continue
		}
		if isInlineType(typeOf(c)) {
			continue
		}
		// list, wrapper list item, quote holding blocks, table, row, cell,
		// or an unknown container.
		collectBlocks(c, p, out)
	}
}

// textBlock reports whether n is a block whose inline content Blocks reads
// and the editing functions edit. A quote or list item qualifies when it
// holds inline nodes (or nothing); one holding only blocks — a quote of
// paragraphs, Lexical's wrapper item around a nested list — does not.
// onlyInline is true for a list item: its nested list is not its text.
func textBlock(n Node) (kind string, onlyInline, ok bool) {
	switch t := typeOf(n); t {
	case "paragraph", "heading":
		return t, false, true
	case "quote", "listitem":
		kids := childrenOf(n)
		if len(kids) == 0 || hasInline(kids) {
			return t, t == "listitem", true
		}
	}
	return "", false, false
}

func hasInline(kids []any) bool {
	for _, k := range kids {
		if kn, ok := k.(map[string]any); ok && isInlineType(typeOf(kn)) {
			return true
		}
	}
	return false
}

// childPath is one step of a node path.
func childPath(i int) string { return ".children[" + strconv.Itoa(i) + "]" }

// scannedBlock is a Block plus what the editing functions need to change it:
// the block node itself and its direct inline children with their offsets.
type scannedBlock struct {
	Block
	node  Node
	items []inlineItem
}

// inlineItem is one direct inline child of a text block and the bytes of
// Block.Text it spans. A link (or another inline element) is one item: the
// editing functions splice the block's own children and never reach inside
// one. Items tile Text in order; tabs and linebreaks are one byte wide,
// inline decorators and empty text nodes zero.
type inlineItem struct {
	start, end int
	index      int // in the block node's children
	node       Node
}

func (it inlineItem) typ() string { return typeOf(it.node) }

func (it inlineItem) text() string { return strOf(it.node, "text") }

// scanBlock reads a text block (textBlock(n) must be true).
func scanBlock(n Node, path string) scannedBlock {
	kind, onlyInline, _ := textBlock(n)
	s := inlineScan{runs: []Run{}, links: []Link{}}
	for i, k := range childrenOf(n) {
		c, ok := k.(map[string]any)
		if !ok || (onlyInline && !isInlineType(typeOf(c))) {
			continue
		}
		start := s.sb.Len()
		s.node(c, path+childPath(i), false)
		s.items = append(s.items, inlineItem{start: start, end: s.sb.Len(), index: i, node: c})
	}
	text := s.sb.String()
	for i := range s.links {
		s.links[i].Text = text[s.links[i].Start:s.links[i].End]
	}
	b := Block{Path: path, Kind: kind, Text: text, Runs: s.runs, Links: s.links}
	if kind == "heading" {
		b.Tag = strOf(n, "tag")
	}
	return scannedBlock{Block: b, node: n, items: s.items}
}

// inlineScan accumulates one block's text, runs and links.
type inlineScan struct {
	sb    strings.Builder
	runs  []Run
	links []Link
	items []inlineItem
}

// node appends one inline node, by PlainText's inlineText rules.
func (s *inlineScan) node(n Node, path string, inLink bool) {
	start := s.sb.Len()
	switch t := typeOf(n); t {
	case "text":
		s.sb.WriteString(strOf(n, "text"))
		f, _ := intOf(n, "format")
		s.runs = append(s.runs, Run{Start: start, End: s.sb.Len(), Format: f, Path: path, InLink: inLink})
	case "tab":
		s.sb.WriteByte('\t')
	case "linebreak":
		s.sb.WriteByte('\n')
	case "link", "autolink":
		s.children(n, path, true)
		s.links = append(s.links, linkOf(n, t, path, start, s.sb.Len()))
	default:
		// An inline decorator contributes nothing; an unknown inline
		// element its children's text.
		s.children(n, path, inLink)
	}
}

func (s *inlineScan) children(n Node, path string, inLink bool) {
	for i, k := range childrenOf(n) {
		if c, ok := k.(map[string]any); ok {
			s.node(c, path+childPath(i), inLink)
		}
	}
}

// linkOf reads a link node's target the way ToMarkdown does.
func linkOf(n Node, typ, path string, start, end int) Link {
	fields, _ := n["fields"].(map[string]any)
	l := Link{Start: start, End: end, Path: path, Type: typ}
	l.LinkType, _ = fields["linkType"].(string)
	if l.LinkType == "" {
		l.LinkType = "custom"
	}
	l.URL, _ = fields["url"].(string)
	l.NewTab, _ = fields["newTab"].(bool)
	if doc, ok := fields["doc"].(map[string]any); ok {
		l.DocCollection, _ = doc["relationTo"].(string)
		l.DocID = idString(reduceRelationValue("value", doc["value"]))
		if ref, ok := refDest(l.DocCollection, doc["value"]); ok {
			l.DocID = ref
		}
	}
	return l
}

// resolvePath follows a node path ("root", "root.children[3]",
// "root.children[3].children[0]" — Walk's syntax, which Block, Run and Link
// paths use) from the root. It returns the node, its parent (nil for the
// root) and its index in the parent's children. Indexes must be written
// canonically ("[3]", not "[03]" or "[+3]").
func resolvePath(root Node, path string) (node, parent Node, index int, err error) {
	rest, ok := strings.CutPrefix(path, "root")
	if !ok {
		return nil, nil, 0, editErr(EditBadPath, "path %q does not start at root (want e.g. root.children[3])", path)
	}
	node, index = root, -1
	for rest != "" {
		r, ok := strings.CutPrefix(rest, ".children[")
		j := strings.IndexByte(r, ']')
		if !ok || j < 0 {
			return nil, nil, 0, editErr(EditBadPath, "path %q is not of the form root.children[N].children[M]…", path)
		}
		i, convErr := strconv.Atoi(r[:j])
		if convErr != nil || i < 0 || strconv.Itoa(i) != r[:j] {
			return nil, nil, 0, editErr(EditBadPath, "path %q has a bad index %q", path, r[:j])
		}
		kids := childrenOf(node)
		if i >= len(kids) {
			return nil, nil, 0, editErr(EditBadPath, "path %q: the node has %d children, no index %d", path, len(kids), i)
		}
		c, ok := kids[i].(map[string]any)
		if !ok {
			return nil, nil, 0, editErr(EditBadPath, "path %q: child %d is not a node", path, i)
		}
		parent, node, index = node, c, i
		rest = r[j+1:]
	}
	return node, parent, index, nil
}

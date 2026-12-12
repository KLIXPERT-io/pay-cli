package cli

// pay links index sync: read the editorial collections from Payload, only
// what changed since the last sync, and turn each document into the neutral
// page the engine works on (plan D2, §5.2). Text and links come from the
// Lexical rich-text fields the workspace names as editorial; navigation,
// footer and teasers live elsewhere in Payload, so telling body text from
// navigation is a fact of the data model here, not a guess.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/content"
	"github.com/KLIXPERT-io/interlink/ledger"
	"github.com/KLIXPERT-io/interlink/mapping"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/lexical"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/payload"
	"github.com/KLIXPERT-io/pay-cli/internal/payload/query"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

// indexChunk is how many documents one request reads.
const indexChunk = 50

func newLinksIndexCmd(rt *Runtime) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "index",
		Short: "Read the site's editorial text and links into the workspace",
		Long: `The engine works on an index of the site: every page of the editorial collections with
its paragraphs, their exact position in the rich text, and the links already in them.
` + "`pay links index sync`" + ` fills it from Payload, reading only what changed since the last sync.`,
	}
	cmd.AddCommand(newLinksIndexSyncCmd(rt))
	SetHelp(cmd, linksIndexHelp())
	return cmd
}

type linksIndexFlags struct {
	dir  string
	full bool
}

func newLinksIndexSyncCmd(rt *Runtime) *cobra.Command {
	f := &linksIndexFlags{}
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Read the documents that changed since the last sync (all with --full)",
		Long: `Reads the collections listed in links.toml with --depth 0 and the newest version of each
document, keeps the rich-text fields the workspace names as editorial, and records for
every page its URL, status, paragraphs (with their Lexical node paths) and links.

Only documents whose updatedAt is newer than the last sync are read in full; a cheap
listing of ids finds deleted documents. --full reads everything again, e.g. after
changing the editorial fields in links.toml. Nothing is written to Payload.`,
		Args: cobra.NoArgs,
		RunE: runData(rt, safety.CmdLinksIndexSync, func(ctx context.Context, _ *cobra.Command, d *Deps, _ []string) (*output.Envelope, error) {
			return runLinksIndexSync(ctx, d, f)
		}),
	}
	linksDirFlag(cmd, &f.dir)
	cmd.Flags().BoolVar(&f.full, "full", false, "read every document again, not only the changed ones")
	SetHelp(cmd, linksIndexHelp())
	return cmd
}

func linksIndexHelp() *Help {
	return &Help{
		Synopsis: []string{"pay links index sync [--full] [--dir DIR]"},
		FlagInfo: map[string]FlagInfo{
			"dir":  linksDirInfo,
			"full": {Note: "needed after changing collections or fields in links.toml: unchanged documents are otherwise not read again"},
		},
		Output: OutputSpec{
			Kind:     output.KindOpResult,
			Skeleton: `{"dir","snapshot","synced_at","full","pages","paragraphs","links","read","changed","removed","collections":[{"slug","fields","listed","read","changed","removed","no_url"}],"mapping_diff"}`,
		},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitAuth, apierr.ExitThrottled,
			apierr.ExitValidation, apierr.ExitNetwork, apierr.ExitConfig, apierr.ExitCapability},
		Examples: []Example{
			{Why: "the first read of the site, and every read after it (only changes)", Cmd: "pay links index sync"},
			{Why: "after changing the editorial fields in links.toml", Cmd: "pay links index sync --full"},
			{Why: "a workspace somewhere else", Cmd: "pay links index sync --dir ~/sites/demo/links"},
		},
		Mistakes: []Mistake{
			{Wrong: "Running a cycle on an index that is days old.",
				Right: "`pay links basics run` syncs first by itself; run `index sync` alone to look at the graph."},
			{Wrong: "Leaving [collections.<slug>] fields empty.",
				Right: "Name the editorial rich-text fields (content, layout[*].richText); with none, every rich-text field counts and the run warns links_fields_unconfirmed."},
			{Wrong: "Expecting a changed links.toml to apply to unchanged documents.",
				Right: "Only changed documents are read again; pass --full once."},
		},
		SeeAlso: []string{"pay links graph report", "pay links init"},
	}
}

// indexCollection is the per-collection part of the result.
type indexCollection struct {
	Slug    string   `json:"slug"`
	Fields  []string `json:"fields"`
	Listed  int      `json:"listed"`
	Read    int      `json:"read"`
	Changed int      `json:"changed"`
	Removed int      `json:"removed"`
	// NoURL counts pages whose public URL could not be worked out: they can
	// still be sources, but a mapping target is found only by its URL.
	NoURL int `json:"no_url"`
}

type indexResult struct {
	Dir         string            `json:"dir"`
	Snapshot    string            `json:"snapshot"`
	SyncedAt    time.Time         `json:"synced_at"`
	Full        bool              `json:"full"`
	Pages       int               `json:"pages"`
	Paragraphs  int               `json:"paragraphs"`
	Links       int               `json:"links"`
	Read        int               `json:"read"`
	Changed     int               `json:"changed"`
	Removed     int               `json:"removed"`
	Collections []indexCollection `json:"collections"`
	// MappingDiff is set when the mapping changed since the last sync.
	MappingDiff *mapping.Diff `json:"mapping_diff,omitempty"`
}

func runLinksIndexSync(ctx context.Context, d *Deps, f *linksIndexFlags) (*output.Envelope, error) {
	ws, err := openLinksWorkspace(d.RT, f.dir)
	if err != nil {
		return nil, err
	}
	lk, err := ws.lock(safety.CmdLinksIndexSync)
	if err != nil {
		return nil, err
	}
	defer lk.release()
	res, _, err := syncLinksIndex(ctx, d, ws, f.full)
	if err != nil {
		return nil, err
	}
	return output.New(safety.CmdLinksIndexSync, output.KindOpResult, res), nil
}

// syncLinksIndex is the sync itself, shared with basics run, which syncs
// before every cycle. The caller holds the lock.
func syncLinksIndex(ctx context.Context, d *Deps, ws *linksWorkspace, full bool) (*indexResult, *ledger.Index, error) {
	started := d.RT.Now()
	snap, err := ws.mapping()
	if err != nil {
		return nil, nil, err
	}
	idx, err := ws.index()
	if err != nil {
		return nil, nil, err
	}
	client, err := d.requireClient()
	if err != nil {
		return nil, nil, err
	}
	cfg := d.cfg()
	if cfg.SiteURL == "" {
		return nil, nil, apierr.New(apierr.CodeConfigMissing, "no site_url and no base_url are configured for profile %q", cfg.Profile).
			WithHint("pay config set profiles.%s.site_url https://www.example.com", cfg.Profile)
	}
	locale := ws.Cfg.Locale
	if locale == "" {
		locale = cfg.Locale
	}
	res := &indexResult{Dir: ws.Dir, Snapshot: snap.ID, Full: full}
	if old := ws.snapshot(idx.Snapshot); old != nil && old.ID != snap.ID {
		diff := mapping.Compare(old, snap)
		res.MappingDiff = &diff
	}

	book, err := ws.book()
	if err != nil {
		return nil, nil, err
	}
	// A changed URL setting changes URLs without touching a document, so
	// only a full read brings the index up to date.
	settings := urlSettings(cfg.SiteURL, cfg.URLPaths, cfg.TrailingSlash, locale)
	stored, err := ws.urlSettingsStored()
	if err != nil {
		return nil, nil, err
	}
	if !full && stored != settings && len(idx.Pages) > 0 {
		full, res.Full = true, true
		d.RT.Warn(output.Warning{Code: "links_urls_reread",
			Message: "the profile's URL settings differ from the ones the index was built with (or were never recorded), so every document is read again"})
	}
	r := &indexReader{d: d, ws: ws, client: client, locale: locale, siteURL: cfg.SiteURL, urlPaths: cfg.URLPaths,
		slash: cfg.TrailingSlash, follow: newRelatedDocs(ctx, d, client, locale).follow, noURL: map[string]string{},
		owned: func(ref content.Ref, version string) bool {
			last, ok := book.LastWrite(ref)
			return ok && version != "" && last.Version == version
		}}
	for _, slug := range ws.collections() {
		t, err := d.collection(ctx, slug)
		if err != nil {
			return nil, nil, err
		}
		col, err := r.syncCollection(ctx, t, idx, full)
		if err != nil {
			return nil, nil, err
		}
		res.Collections = append(res.Collections, *col)
		res.Read += col.Read
		res.Changed += col.Changed
		res.Removed += col.Removed
	}
	// Pages of collections no longer listed in links.toml leave the index.
	for k, p := range idx.Pages {
		if _, ok := ws.Cfg.Collections[p.Ref.Collection]; !ok {
			delete(idx.Pages, k)
			res.Removed++
		}
	}
	normalizeLinkTargets(idx)
	alignURLs(idx, snap)
	idx.Snapshot = snap.ID
	idx.SyncedAt = d.RT.Now()
	res.SyncedAt = idx.SyncedAt
	for _, p := range idx.Pages {
		res.Pages++
		res.Paragraphs += len(p.Paragraphs)
		res.Links += len(p.Links)
	}
	if len(r.unconfirmed) > 0 {
		d.RT.Warn(output.Warning{Code: "links_fields_unconfirmed",
			Message: strings.Join(r.unconfirmed, ", ") + " list no editorial fields in links.toml, so every rich-text field was read",
			Hint:    `name them, e.g. [collections.pages] fields = ["layout[*].richText"], then pay links index sync --full`})
	}
	for _, slug := range slices.Sorted(maps.Keys(r.noURL)) {
		d.RT.Warn(output.Warning{Code: "links_url_unresolved", Message: r.noURL[slug],
			Hint: "such pages are never a link target; check profiles." + cfg.Profile + ".url_paths." + slug + " with pay url " + slug + " <id>"})
	}
	if d.cfg().DryRun {
		return res, idx, nil
	}
	if err := ws.saveIndex(idx); err != nil {
		return nil, nil, err
	}
	if err := ws.writeState(linksURLsFile, linksURLs{Format: 1, Settings: settings}); err != nil {
		return nil, nil, err
	}
	synced := idx.SyncedAt
	if err := ws.logRun(ledger.Run{ID: ledger.RunID("index", started), Kind: "index", StartedAt: started,
		EndedAt: d.RT.Now(), Snapshot: snap.ID, SyncedAt: &synced,
		Counts: map[string]int{"pages": res.Pages, "read": res.Read, "changed": res.Changed, "removed": res.Removed}}); err != nil {
		return nil, nil, err
	}
	return res, idx, nil
}

// indexReader reads one workspace's collections.
type indexReader struct {
	d        *Deps
	ws       *linksWorkspace
	client   *payload.Client
	locale   string
	siteURL  string
	urlPaths map[string]string
	slash    bool
	// follow reads related documents for url_paths templates.
	follow func(collection, field, target string, id any) (payload.Doc, string, error)
	// urlErr is a read that failed while building a URL: the sync stops.
	urlErr error
	// noURL says for one page per collection why it got no URL.
	noURL       map[string]string
	unconfirmed []string
	// owned reports whether a version of a page is the engine's own last
	// write: such a draft is not someone's work in progress.
	owned func(ref content.Ref, version string) bool
}

// listed is one document of the cheap id listing.
type listed struct {
	id        any
	idStr     string
	updatedAt time.Time
}

func (r *indexReader) syncCollection(ctx context.Context, t *collTarget, idx *ledger.Index, full bool) (*indexCollection, error) {
	cfgCol := r.ws.Cfg.Collections[t.Slug]
	col := &indexCollection{Slug: t.Slug, Fields: cfgCol.Fields}
	if col.Fields == nil {
		col.Fields = []string{}
		r.unconfirmed = append(r.unconfirmed, t.Slug)
	}
	match, err := fieldMatcher(cfgCol.Fields)
	if err != nil {
		return nil, r.ws.configError("collections.%s.fields: %s", t.Slug, err.Error())
	}
	opts := []payload.Option{payload.WithClassify(classifyFor(t, r.d.cfg(), nil)), payload.WithKnownRoute()}
	drafts := hasDrafts(t)

	// 1. The listing: every id with its updatedAt. Reading the newest
	// version (draft=true) makes a saved draft count as a change.
	var all []listed
	lp := query.Params{Select: []string{"id", "updatedAt"}, Depth: query.IntPtr(0), Limit: query.IntPtr(100),
		Locale: r.locale, Sort: []string{"id"}}
	if drafts {
		lp.Draft = query.BoolPtr(true)
	}
	err = r.client.FindPages(ctx, t.Slug, lp, 0, func(l *payload.ListResult) error {
		for _, doc := range l.Docs {
			all = append(all, listed{id: doc.ID(), idStr: doc.IDString(), updatedAt: docTime(doc, "updatedAt")})
		}
		return nil
	}, opts...)
	if err != nil {
		return nil, err
	}
	col.Listed = len(all)

	since := idx.Since[t.Slug]
	seen := map[string]bool{}
	var want []any
	newest := since
	for _, l := range all {
		ref := content.Ref{Collection: t.Slug, ID: l.idStr, Locale: r.locale}
		seen[ref.String()] = true
		if l.updatedAt.After(newest) {
			newest = l.updatedAt
		}
		if full || idx.Get(ref) == nil || l.updatedAt.After(since) {
			want = append(want, l.id)
		}
	}
	for k, p := range idx.Pages {
		if p.Ref.Collection == t.Slug && !seen[k] {
			delete(idx.Pages, k)
			col.Removed++
		}
	}

	// 2. The changed documents in full, newest version first.
	for chunk := range slices.Chunk(want, indexChunk) {
		docs, err := r.fetch(ctx, t, chunk, drafts, opts)
		if err != nil {
			return nil, err
		}
		for _, doc := range docs {
			p := r.page(t, doc, match)
			if r.urlErr != nil {
				return nil, r.urlErr
			}
			col.Read++
			if p.URL == "" {
				col.NoURL++
			}
			if idx.Put(p) {
				col.Changed++
			}
		}
	}
	if !newest.IsZero() {
		idx.Since[t.Slug] = newest
	}
	return col, nil
}

// indexDoc is a fetched document with what its status means for the engine.
type indexDoc struct {
	doc        payload.Doc
	status     string
	newerDraft bool
}

// fetch reads a chunk of documents. On a collection with drafts it reads the
// newest versions, then asks which of the drafts have a published version
// underneath: those have unpublished changes, and the engine leaves them
// alone (plan §6.1: never overwrite an editor's work in progress).
func (r *indexReader) fetch(ctx context.Context, t *collTarget, ids []any, drafts bool, opts []payload.Option) ([]indexDoc, error) {
	p := query.Params{Where: safety.WhereIDsIn(ids), Depth: query.IntPtr(0), Limit: query.IntPtr(len(ids))}
	// No fallback locale: a field without text in the locale must read as
	// empty, or apply would write the default locale's text into it.
	if _, err := applyWriteLocale(r.d, t, r.locale, &p); err != nil {
		return nil, err
	}
	if drafts {
		p.Draft = query.BoolPtr(true)
	}
	var docs []payload.Doc
	err := r.client.FindPages(ctx, t.Slug, p, len(ids), func(l *payload.ListResult) error {
		docs = append(docs, l.Docs...)
		return nil
	}, opts...)
	if err != nil {
		return nil, err
	}
	out := make([]indexDoc, 0, len(docs))
	var draftIDs []any
	for _, doc := range docs {
		st, _ := doc["_status"].(string)
		if !drafts || st == "" {
			st = content.StatusPublished
		}
		if st != content.StatusPublished {
			draftIDs = append(draftIDs, doc.ID())
		}
		out = append(out, indexDoc{doc: doc, status: st})
	}
	if len(draftIDs) == 0 {
		return out, nil
	}
	bare := query.Params{Where: safety.WhereIDsIn(draftIDs), Select: []string{"id", "_status"}, Depth: query.IntPtr(0),
		Limit: query.IntPtr(len(draftIDs)), Locale: r.locale}
	published := map[string]bool{}
	err = r.client.FindPages(ctx, t.Slug, bare, len(draftIDs), func(l *payload.ListResult) error {
		for _, doc := range l.Docs {
			if st, _ := doc["_status"].(string); st == content.StatusPublished {
				published[doc.IDString()] = true
			}
		}
		return nil
	}, opts...)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].status != content.StatusPublished && published[out[i].doc.IDString()] {
			ref := content.Ref{Collection: t.Slug, ID: out[i].doc.IDString(), Locale: r.locale}
			own := r.owned != nil && r.owned(ref, docString(out[i].doc, "updatedAt"))
			out[i].status, out[i].newerDraft = content.StatusPublished, !own
		}
	}
	return out, nil
}

// page turns one document into the engine's page.
func (r *indexReader) page(t *collTarget, in indexDoc, match func(string) bool) *content.Page {
	doc := in.doc
	p := &content.Page{
		Ref:        content.Ref{Collection: t.Slug, ID: doc.IDString(), Locale: r.locale},
		Title:      docTitle(t, doc),
		Status:     in.status,
		NewerDraft: in.newerDraft,
		UpdatedAt:  docTime(doc, "updatedAt"),
		Paragraphs: []content.Paragraph{},
	}
	route := urlRoute{Template: r.urlPaths[t.Slug], TrailingSlash: r.slash, Locale: r.locale, Follow: r.follow}
	path, _, err := resolveFrontendPath(t.Slug, doc, route)
	var read *relatedReadError
	switch {
	case errors.As(err, &read):
		r.urlErr = read.err
	case err != nil:
		if r.noURL != nil && r.noURL[t.Slug] == "" {
			r.noURL[t.Slug] = err.Error()
		}
	default:
		if u, err := mapping.CanonicalURL(joinSiteURL(r.siteURL, path)); err == nil {
			p.URL = u
		}
	}
	var found []richField
	collectRich(map[string]any(doc), "", &found)
	for _, rf := range found {
		if !match(rf.Path) {
			continue
		}
		p.Fields = append(p.Fields, rf.Path)
		for _, b := range lexical.Blocks(rf.State) {
			para := content.Paragraph{
				Field: rf.Path, Node: b.Path, Kind: blockKind(b.Kind), Text: b.Text,
				Hash: content.ParagraphHash(b.Text), Pos: len(p.Paragraphs),
			}
			for _, run := range b.Runs {
				para.Runs = append(para.Runs, content.Run{Span: content.Span{Start: run.Start, End: run.End},
					Format: run.Format, Node: run.Path})
			}
			for _, l := range b.Links {
				sp := content.Span{Start: l.Start, End: l.End}
				para.Linked = append(para.Linked, sp)
				p.Links = append(p.Links, r.link(len(p.Paragraphs), rf.Path, l, sp))
			}
			p.Paragraphs = append(p.Paragraphs, para)
		}
	}
	return p
}

// link turns a Lexical link into the engine's link. Its Target is filled in
// by normalizeLinkTargets once every page is known.
func (r *indexReader) link(para int, field string, l lexical.Link, sp content.Span) content.Link {
	out := content.Link{Para: para, Field: field, Node: l.Path, Span: sp, Anchor: l.Text, Type: content.LinkCustom}
	if l.LinkType == content.LinkInternal && l.DocCollection != "" && l.DocID != "" {
		out.Type = content.LinkInternal
		out.Doc = &content.Ref{Collection: l.DocCollection, ID: l.DocID}
		return out
	}
	u := strings.TrimSpace(l.URL)
	if strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "//") {
		u = joinSiteURL(r.siteURL, u)
	}
	out.URL = u
	return out
}

// normalizeLinkTargets gives every link the key duplicates are found by:
// the canonical URL, also for an internal link whose document is indexed
// (plan D7), else "doc:collection/id". Pages are sealed afterwards, so the
// page hash covers the resolved targets.
func normalizeLinkTargets(idx *ledger.Index) {
	byDoc := idx.ByDoc()
	for _, p := range idx.Pages {
		resolveLinkTargets(p, byDoc)
	}
}

// resolveLinkTargets fills in one page's link targets and seals it.
func resolveLinkTargets(p *content.Page, byDoc map[string]string) {
	for i := range p.Links {
		l := &p.Links[i]
		switch {
		case l.Doc != nil:
			if u, ok := byDoc[l.Doc.Doc().String()]; ok {
				l.URL, l.Target = u, u
			} else {
				l.Target = content.DocTarget(*l.Doc)
			}
		default:
			if u, err := mapping.CanonicalURL(l.URL); err == nil {
				l.Target = u
			} else {
				l.Target = l.URL
			}
		}
	}
	p.Seal()
}

func blockKind(k string) content.Kind {
	switch k {
	case "listitem":
		return content.KindListItem
	case "quote":
		return content.KindQuote
	case "heading":
		return content.KindHeading
	}
	return content.KindParagraph
}

// docTitle reads the collection's title field, then the usual names.
func docTitle(t *collTarget, doc payload.Doc) string {
	keys := []string{"title", "name"}
	if t.Coll != nil && t.Coll.TitleField != nil {
		keys = append([]string{*t.Coll.TitleField}, keys...)
	}
	for _, k := range keys {
		if s, ok := doc[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func docTime(doc payload.Doc, key string) time.Time {
	s, _ := doc[key].(string)
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// fieldMatcher compiles the editorial field paths of links.toml. A path
// selects that field and every rich-text field nested inside it; `[*]` is any
// array index and `*` any one key. `layout.*.richText` is accepted for
// `layout[*].richText`. No paths select every field.
func fieldMatcher(paths []string) (func(string) bool, error) {
	if len(paths) == 0 {
		return func(string) bool { return true }, nil
	}
	res := make([]*regexp.Regexp, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		p = dottedIndex.ReplaceAllString(p, "[$1]$2")
		q := regexp.QuoteMeta(p)
		q = strings.ReplaceAll(q, `\[\*\]`, `\[\d+\]`)
		q = strings.ReplaceAll(q, `\*`, `[^.\[\]]+`)
		re, err := regexp.Compile(`^` + q + `(?:$|[.\[])`)
		if err != nil {
			return nil, fmt.Errorf("%q is not a field path", p)
		}
		res = append(res, re)
	}
	return func(path string) bool {
		for _, re := range res {
			if re.MatchString(path) {
				return true
			}
		}
		return false
	}, nil
}

// dottedIndex matches `.2` and `.*` used as an array index in a dotted path.
var dottedIndex = regexp.MustCompile(`\.(\d+|\*)(\.|$)`)

// linksKeys returns a map's keys in order.
func linksKeys[V any](m map[string]V) []string {
	keys := slices.Collect(maps.Keys(m))
	sort.Strings(keys)
	return keys
}

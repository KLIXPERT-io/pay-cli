package cli

// The links engine: the mapping, the content index, the rules, the judge and
// the budgets of one workspace put together (plan §6). The commands build one
// with ws.engine and ask it for candidates, re-checks and link fields; the
// logic itself lives in the interlink packages, this file only wires them to
// the workspace's files and to the site.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/KLIXPERT-io/interlink/content"
	"github.com/KLIXPERT-io/interlink/guard"
	"github.com/KLIXPERT-io/interlink/judge"
	"github.com/KLIXPERT-io/interlink/ledger"
	"github.com/KLIXPERT-io/interlink/mapping"
	"github.com/KLIXPERT-io/interlink/match"
	"github.com/KLIXPERT-io/interlink/plan"
	"github.com/KLIXPERT-io/interlink/signals"
	"github.com/KLIXPERT-io/interlink/textnorm"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/lexical"
	"github.com/KLIXPERT-io/pay-cli/internal/payload"
)

// Rules the engine reports itself, beyond guard's.
const (
	// reasonParagraphChanged: the paragraph a proposal was made for is not on
	// the page any more (edited or removed).
	reasonParagraphChanged guard.Reason = "paragraph_changed"
	// reasonMappingChanged: the mapping no longer assigns the phrase to the
	// target, or no longer has the target.
	reasonMappingChanged guard.Reason = "mapping_changed"
)

// linksEngine is one workspace's engine for one command.
type linksEngine struct {
	ws      *linksWorkspace
	snap    *mapping.Snapshot
	an      *textnorm.Analyzer
	ix      *match.Index
	targets map[string]*mapping.Target
	excl    *guard.Exclusions
	project []guard.ProtectedPhrase
	book    *ledger.Book
	idx     *ledger.Index
	// pages are the indexed pages by canonical URL; docs maps a document
	// (collection/id) to its URL.
	pages map[string]*content.Page
	docs  map[string]string
	live  *linksTargets
	gsc   *signals.Table

	siteURL  string
	urlPaths map[string]string
	// runID names the run the proposals are made in.
	runID string
}

// engine loads everything a run needs. idx may be nil: the stored index is
// read then (an empty one when there is none).
func (ws *linksWorkspace) engine(idx *ledger.Index, book *ledger.Book) (*linksEngine, error) {
	snap, err := ws.mapping()
	if err != nil {
		return nil, err
	}
	if idx == nil {
		if idx, err = ws.index(); err != nil {
			return nil, err
		}
	}
	an, err := textnorm.For(ws.Cfg.Language)
	if err != nil {
		return nil, ws.configError("language = %q: %s", ws.Cfg.Language, err.Error())
	}
	alignURLs(idx, snap)
	e := &linksEngine{ws: ws, snap: snap, an: an, book: book, idx: idx, targets: map[string]*mapping.Target{},
		pages: map[string]*content.Page{}, docs: idx.ByDoc()}
	for i := range snap.Targets {
		e.targets[snap.Targets[i].URL] = &snap.Targets[i]
	}
	e.ix = match.New(an, match.Phrases(snap), match.Options{})
	for _, p := range idx.Pages {
		if p.URL != "" {
			e.pages[p.URL] = p
		}
	}
	if cfg := ws.rt.Cfg; cfg != nil {
		e.siteURL, e.urlPaths = cfg.SiteURL, cfg.URLPaths
	}
	if ws.Cfg.Exclusions != "" {
		err := ws.readInput(ws.Cfg.Exclusions, guard.Fix, func(r io.Reader) ([]mapping.Issue, error) {
			x, issues, err := guard.ReadExclusions(r)
			e.excl = x
			return issues, err
		})
		if err != nil {
			return nil, err
		}
	}
	if ws.Cfg.Protected != "" {
		err := ws.readInput(ws.Cfg.Protected, guard.Fix, func(r io.Reader) ([]mapping.Issue, error) {
			x, issues, err := guard.ReadProtected(r)
			e.project = x
			return issues, err
		})
		if err != nil {
			return nil, err
		}
	}
	if ws.Cfg.GSC != "" {
		path := ws.file(ws.Cfg.GSC)
		err := ws.readInput(ws.Cfg.GSC, signals.Fix, func(r io.Reader) ([]mapping.Issue, error) {
			read := signals.ReadCSV
			if strings.EqualFold(pathExt(path), ".json") {
				read = signals.ReadGSCJSON
			}
			x, issues, err := read(r, "search_console")
			e.gsc = x
			return issues, err
		})
		if err != nil {
			return nil, err
		}
	}
	if e.live, err = ws.targetStates(); err != nil {
		return nil, err
	}
	return e, nil
}

func pathExt(p string) string {
	if i := strings.LastIndexByte(p, '.'); i >= 0 && !strings.ContainsAny(p[i:], `/\`) {
		return p[i:]
	}
	return ""
}

// readInput reads one of the workspace's CSV inputs. Errors in it stop the
// run; warnings become envelope warnings.
func (ws *linksWorkspace) readInput(rel string, fix func(string) string, read func(io.Reader) ([]mapping.Issue, error)) error {
	path := ws.file(rel)
	f, err := os.Open(path)
	if err != nil {
		return apierr.Wrap(err, apierr.CodeFileMissing, "%s could not be opened", path).
			WithHint("links.toml names it; fix the path or remove the key")
	}
	defer f.Close()
	issues, err := read(f)
	if err != nil {
		return apierr.Wrap(err, apierr.CodeLinksInputInvalid, "%s could not be read: %s", path, err.Error())
	}
	var failures []apierr.Failure
	for _, is := range issues {
		msg := is.Message
		if h := fix(is.Code); h != "" {
			msg += "; fix: " + h
		}
		if is.Severity != mapping.Error {
			ws.rt.Warnf(is.Code, "%s row %d: %s", path, is.Row, msg)
			continue
		}
		failures = append(failures, apierr.Failure{ID: is.Row, Code: apierr.Code(is.Code), Message: msg,
			Fields: mappingFields(is)})
	}
	if len(failures) > 0 {
		return apierr.New(apierr.CodeLinksInputInvalid, "%s has %d %s; the engine does not run on it until they are fixed",
			path, len(failures), pluralWord(len(failures), "error", "errors")).
			WithHint("error.failures lists them: id is the spreadsheet row (the header is row 1)").WithFailures(failures...)
	}
	return nil
}

// ---------------------------------------------------------------------------
// candidates
// ---------------------------------------------------------------------------

// linksCand is one possible link before selection.
type linksCand struct {
	plan.Candidate
	para int
	tgt  *mapping.Target
}

// scanStats counts what a scan found and why candidates fell out.
type scanStats struct {
	Pages      int            `json:"pages"`
	Paragraphs int            `json:"paragraphs"`
	Hits       int            `json:"hits"`
	Passed     int            `json:"passed"`
	Failed     map[string]int `json:"failed"`
}

func newScanStats() *scanStats { return &scanStats{Failed: map[string]int{}} }

// scan finds the candidates on one page: every phrase occurrence the matcher
// finds, checked against every rule. only, when not nil, limits the targets.
// Candidates that failed a rule are returned too (Select drops them with the
// reason); the stats count them.
func (e *linksEngine) scan(page *content.Page, mode string, only map[string]bool, at time.Time, st *scanStats) []*linksCand {
	return e.scanWith(e.ix, page, mode, only, at, st)
}

// scanWith scans with another phrase index: optimize's, which adds the
// target's paraphrases.
func (e *linksEngine) scanWith(ix *match.Index, page *content.Page, mode string, only map[string]bool, at time.Time,
	st *scanStats) []*linksCand {
	st.Pages++
	prot := guard.Protection(e.an, page, e.targets[page.URL], e.project)
	var out []*linksCand
	for i := range page.Paragraphs {
		para := &page.Paragraphs[i]
		if !para.Kind.Linkable() {
			continue
		}
		st.Paragraphs++
		for _, hit := range ix.Find(para.Text) {
			if only != nil && !slices.ContainsFunc(hit.Targets, func(u string) bool { return only[u] }) {
				continue
			}
			st.Hits++
			tgt := e.targets[hit.Targets[0]]
			if only != nil {
				for _, u := range hit.Targets {
					if only[u] {
						tgt = e.targets[u]
						break
					}
				}
			}
			if tgt == nil {
				continue
			}
			c := e.candidate(page, i, hit, tgt, prot, mode, at)
			if failed, ok := guard.FirstFailure(c.P.Checks); ok {
				st.Failed[string(failed.Rule)]++
			} else {
				st.Passed++
			}
			out = append(out, c)
		}
	}
	return out
}

// candidate checks one occurrence and builds its proposal.
func (e *linksEngine) candidate(page *content.Page, i int, hit match.Hit, tgt *mapping.Target, prot *guard.Protector,
	mode string, at time.Time) *linksCand {
	para := &page.Paragraphs[i]
	tpage := e.pages[tgt.URL]
	checks := guard.Evaluate(guard.Input{Analyzer: e.an, Source: page, Para: i, Hit: hit, Target: *tgt, TargetPage: tpage,
		Docs: e.docs, State: e.targetState(tgt.URL), Protector: prot, Exclusions: e.excl,
		Rejected: e.book != nil && e.book.Rejected(para.Hash, hit.Anchor, tgt.URL)})
	p := &ledger.Proposal{
		Mode: mode, Priority: 1, Snapshot: e.snap.ID, Run: e.runID,
		Target: e.ledgerTarget(tgt),
		Source: ledger.Source{Ref: page.Ref, URL: page.URL, Title: page.Title},
		Field:  para.Field, Node: para.Node, ParagraphHash: para.Hash, Span: hit.Span, Anchor: hit.Anchor,
		Original: para.Text,
		Match:    ledger.Match{Phrase: hit.Phrase, Via: hit.Via, Source: hit.Source, Derived: hit.Derived},
		Checks:   checks, Status: ledger.Proposed, CreatedAt: at, UpdatedAt: at,
	}
	if e.gsc != nil && page.URL != "" {
		p.Evidence = e.gsc.For(page.URL)
	}
	p.ID = ledger.NewID(p)
	c := &linksCand{Candidate: plan.Candidate{P: p, Pos: para.Pos, Page: page, TargetPriority: tgt.Priority,
		TargetRole: tgt.Role}, para: i, tgt: tgt}
	if src := e.targets[page.URL]; src != nil {
		c.SourceRole = src.Role
	}
	return c
}

func (e *linksEngine) ledgerTarget(tgt *mapping.Target) ledger.Target {
	t := ledger.Target{URL: tgt.URL, ID: tgt.ID, MainKeyword: tgt.MainKeyword}
	if p := e.pages[tgt.URL]; p != nil {
		d := p.Ref.Doc()
		t.Doc = &d
	}
	return t
}

func (e *linksEngine) targetState(u string) guard.TargetState {
	if s := e.live.Targets[u]; s != nil {
		return guard.TargetState{Checked: true, OK: s.OK, Detail: s.Detail}
	}
	return guard.TargetState{}
}

// judgeCands runs the cascade over the candidates that passed every rule and
// sets their verdicts.
func (e *linksEngine) judgeCands(ctx context.Context, j *judge.Judge, cands []*linksCand) error {
	var in []judge.Candidate
	var who []*linksCand
	for _, c := range cands {
		if !guard.Passed(c.P.Checks) {
			continue
		}
		in = append(in, judge.Candidate{ID: c.P.ID, Anchor: c.P.Anchor,
			Context: judge.Context(c.Page, c.para, c.P.Span, 1, 1),
			Profile: judge.Profile(*c.tgt, e.pages[c.tgt.URL]), Derived: c.P.Match.Derived})
		who = append(who, c)
	}
	if len(in) == 0 {
		return nil
	}
	vs, err := j.Judge(ctx, in)
	if err != nil {
		return modelError("judge", err)
	}
	for i := range vs {
		v := vs[i]
		who[i].P.Verdict = &v
	}
	return nil
}

// budgets are the link budgets of links.toml over the defaults.
func (ws *linksWorkspace) budgets() plan.Budgets {
	b := plan.DefaultBudgets()
	c := ws.Cfg.Budgets
	if c.PerPage != nil {
		b.PerPage = *c.PerPage
	}
	if c.PerParagraph != nil {
		b.PerParagraph = *c.PerParagraph
	}
	if c.PerTarget != nil {
		b.PerTarget = *c.PerTarget
	}
	if c.Per100Words != nil {
		b.Per100Words = *c.Per100Words
	}
	return b
}

// ---------------------------------------------------------------------------
// re-checks, for apply and for open proposals
// ---------------------------------------------------------------------------

// paragraphOf finds a proposal's paragraph on a page: same field and text,
// the same node when the text occurs more than once.
func paragraphOf(page *content.Page, field, node, hash string) int {
	found := -1
	for i := range page.Paragraphs {
		p := &page.Paragraphs[i]
		if p.Field != field || p.Hash != hash {
			continue
		}
		if p.Node == node {
			return i
		}
		if found == -1 {
			found = i
		} else {
			found = -2
		}
	}
	if found < 0 {
		return -1
	}
	return found
}

// recheck runs the rules again for a proposal on the page as it is now. It
// returns the first failed check, nil when the proposal still holds.
func (e *linksEngine) recheck(p *ledger.Proposal, page *content.Page) *guard.Check {
	i := paragraphOf(page, p.Field, p.Node, p.ParagraphHash)
	if i < 0 {
		return &guard.Check{Rule: reasonParagraphChanged, Detail: "the paragraph was edited or removed since the proposal was made"}
	}
	tgt := e.targets[p.Target.URL]
	if tgt == nil {
		return &guard.Check{Rule: reasonMappingChanged, Detail: "the mapping has no target " + p.Target.URL + " any more"}
	}
	if p.Insert == nil && p.Match.Source != match.SourceParaphrase {
		still := slices.ContainsFunc(e.ix.All(page.Paragraphs[i].Text), func(h match.Hit) bool {
			return h.Span == p.Span && slices.Contains(h.Targets, tgt.URL)
		})
		if !still {
			return &guard.Check{Rule: reasonMappingChanged, Detail: fmt.Sprintf("the mapping no longer assigns %q to %s", p.Anchor, tgt.URL)}
		}
	}
	hit := match.Hit{Span: p.Span, Anchor: p.Anchor, Targets: []string{tgt.URL}, Phrase: p.Match.Phrase, Via: p.Match.Via,
		Source: p.Match.Source, Derived: p.Match.Derived}
	in := guard.Input{Analyzer: e.an, Source: page, Para: i, Hit: hit, Target: *tgt, TargetPage: e.pages[tgt.URL],
		Docs: e.docs, State: e.targetState(tgt.URL), Protector: guard.Protection(e.an, page, e.targets[page.URL], e.project),
		Exclusions: e.excl}
	if p.Insert != nil {
		// The span is in the proposed text, which the page does not hold
		// yet; the text rules ran on it when it was drafted. Only the rules
		// about the page and the target apply.
		in.Hit.Span = content.Span{}
	}
	for _, c := range guard.Evaluate(in) {
		if c.Pass || (p.Insert != nil && !pageRule(c.Rule)) {
			continue
		}
		// The link to this target may be the proposal's own sibling: an
		// ambiguity resolved by optimize is not re-litigated here.
		if c.Rule == guard.Ambiguous {
			continue
		}
		return &c
	}
	return nil
}

// pageRule reports the rules that look at the page and the target, not at
// the anchor's span.
func pageRule(r guard.Reason) bool {
	switch r {
	case guard.SelfLink, guard.AlreadyLinked, guard.TargetPaused, guard.TargetNotOK,
		guard.ExcludedSource, guard.ExcludedTarget, guard.PendingDraft:
		return true
	}
	return false
}

// pageOf reads a document the way index sync does, with the link targets
// resolved against the index.
func (e *linksEngine) pageOf(t *collTarget, doc payload.Doc, ref content.Ref) *content.Page {
	m, err := fieldMatcher(e.ws.Cfg.Collections[t.Slug].Fields)
	if err != nil {
		m = func(string) bool { return true }
	}
	r := &indexReader{ws: e.ws, locale: ref.Locale, siteURL: e.siteURL, urlPaths: e.urlPaths}
	p := r.page(t, indexDoc{doc: doc, status: content.StatusPublished}, m)
	resolveLinkTargets(p, e.docs)
	// Writing a link does not move a page, and the indexed URL was built
	// with everything url_paths needs.
	if old := e.idx.Get(ref); old != nil {
		p.URL = old.URL
	}
	newURLSpellings(e.idx, e.snap).page(p)
	return p
}

// linkFields are the Lexical link fields for a target: an internal link when
// the target is an indexed document (plan D7), else a custom URL — a path
// when the target is on the site's own host.
func (e *linksEngine) linkFields(t ledger.Target) map[string]any {
	if t.Doc != nil {
		return lexical.InternalLinkFields(t.Doc.Collection, t.Doc.ID)
	}
	if p := e.pages[t.URL]; p != nil {
		return lexical.InternalLinkFields(p.Ref.Collection, p.Ref.ID)
	}
	return lexical.CustomLinkFields(e.sitePath(t.URL))
}

func (e *linksEngine) sitePath(u string) string {
	tu, err1 := url.Parse(u)
	su, err2 := url.Parse(e.siteURL)
	if err1 != nil || err2 != nil || su.Host == "" || !strings.EqualFold(tu.Host, su.Host) {
		return u
	}
	out := tu.EscapedPath()
	if out == "" {
		out = "/"
	}
	if tu.RawQuery != "" {
		out += "?" + tu.RawQuery
	}
	return out
}

// findEngineLink finds the link a proposal set in a block: the link at the
// proposal's span, else the only link with its anchor to its target.
func (e *linksEngine) findEngineLink(state any, blockPath string, p *ledger.Proposal) string {
	for _, b := range lexical.Blocks(state) {
		if b.Path != blockPath {
			continue
		}
		var same []string
		for _, l := range b.Links {
			if l.Text != p.Anchor || !e.linksTo(l, p.Target) {
				continue
			}
			if l.Start == p.Span.Start && l.End == p.Span.End {
				return l.Path
			}
			same = append(same, l.Path)
		}
		if len(same) == 1 {
			return same[0]
		}
		return ""
	}
	return ""
}

// linksTo reports whether a Lexical link points at the target.
func (e *linksEngine) linksTo(l lexical.Link, t ledger.Target) bool {
	if l.LinkType == content.LinkInternal {
		ref := t.Doc
		if ref == nil {
			if p := e.pages[t.URL]; p != nil {
				d := p.Ref.Doc()
				ref = &d
			}
		}
		return ref != nil && l.DocCollection == ref.Collection && l.DocID == ref.ID
	}
	u := strings.TrimSpace(l.URL)
	if strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "//") {
		u = joinSiteURL(e.siteURL, u)
	}
	c, err := mapping.CanonicalURL(u)
	return err == nil && sameURL(c, t.URL)
}

// ---------------------------------------------------------------------------
// the targets' live state
// ---------------------------------------------------------------------------

const linksTargetsFile = "state/targets.json"

// targetLiveTTL is how long a live check of a target counts.
const targetLiveTTL = 24 * time.Hour

// linksTargetState is the last live check of one target URL.
type linksTargetState struct {
	CheckedAt time.Time `json:"checked_at"`
	Status    int       `json:"status"`
	OK        bool      `json:"ok"`
	Detail    string    `json:"detail,omitempty"`
	Canonical string    `json:"canonical,omitempty"`
	Noindex   bool      `json:"noindex,omitempty"`
}

type linksTargets struct {
	Format  int                          `json:"format"`
	Targets map[string]*linksTargetState `json:"targets"`
}

func (ws *linksWorkspace) targetStates() (*linksTargets, error) {
	out := &linksTargets{Format: 1, Targets: map[string]*linksTargetState{}}
	raw, ok, err := ws.readState(linksTargetsFile)
	if err != nil || !ok {
		return out, err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		ws.rt.Warnf("links_cache_dropped", "%s was unreadable and is rebuilt: %s", ws.path(linksTargetsFile), err.Error())
		return &linksTargets{Format: 1, Targets: map[string]*linksTargetState{}}, nil
	}
	if out.Targets == nil {
		out.Targets = map[string]*linksTargetState{}
	}
	return out, nil
}

// checkTargets checks the targets whose last check is older than the TTL
// (all of them with force), at most four at a time. It returns how many it
// checked.
func (e *linksEngine) checkTargets(ctx context.Context, client *payload.Client, urls []string, now time.Time, force bool) int {
	var due []string
	for _, u := range urls {
		if s := e.live.Targets[u]; force || s == nil || now.Sub(s.CheckedAt) > targetLiveTTL {
			due = append(due, u)
		}
	}
	slices.Sort(due)
	due = slices.Compact(due)
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, u := range due {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			s := checkTargetLive(ctx, client, u)
			if s == nil {
				return
			}
			s.CheckedAt = now
			mu.Lock()
			e.live.Targets[u] = s
			mu.Unlock()
		}()
	}
	wg.Wait()
	return len(due)
}

func (e *linksEngine) saveTargets() error { return e.ws.writeState(linksTargetsFile, e.live) }

var (
	reCanonical = regexp.MustCompile(`(?is)<link\b[^>]*\brel\s*=\s*["']?canonical["']?[^>]*>`)
	reHref      = regexp.MustCompile(`(?is)\bhref\s*=\s*["']([^"']+)["']`)
	reRobots    = regexp.MustCompile(`(?is)<meta\b[^>]*\bname\s*=\s*["']?(?:robots|googlebot)["']?[^>]*>`)
	reContent   = regexp.MustCompile(`(?is)\bcontent\s*=\s*["']([^"']*)["']`)
)

// checkTargetLive asks the site for one target: it must answer 200, be
// indexable and name itself (or nothing) as canonical. nil means no answer
// arrived; the last state stands then.
func checkTargetLive(ctx context.Context, client *payload.Client, u string) *linksTargetState {
	got, err := client.SiteGet(ctx, payload.SiteRequest{URL: u})
	if err != nil {
		return nil
	}
	s := &linksTargetState{Status: got.Status}
	switch {
	case got.Status >= 300 && got.Status < 400:
		s.Detail = fmt.Sprintf("HTTP %d to %s", got.Status, got.Location)
		return s
	case got.Status != http.StatusOK:
		s.Detail = fmt.Sprintf("HTTP %d", got.Status)
		return s
	}
	var body []byte
	if got.HTTP != nil {
		body = got.HTTP.Body
		if xr := got.HTTP.Header.Get("X-Robots-Tag"); strings.Contains(strings.ToLower(xr), "noindex") {
			s.Noindex = true
		}
	}
	head := body
	if i := bytes.Index(bytes.ToLower(head), []byte("</head>")); i > 0 {
		head = head[:i]
	}
	if m := reCanonical.Find(head); m != nil {
		if h := reHref.FindSubmatch(m); h != nil {
			s.Canonical = string(h[1])
		}
	}
	for _, m := range reRobots.FindAll(head, -1) {
		if c := reContent.FindSubmatch(m); c != nil && strings.Contains(strings.ToLower(string(c[1])), "noindex") {
			s.Noindex = true
		}
	}
	s.OK = true
	if s.Noindex {
		s.OK, s.Detail = false, "noindex"
	}
	if s.Canonical != "" {
		cu := s.Canonical
		if strings.HasPrefix(cu, "/") && !strings.HasPrefix(cu, "//") {
			if base, err := url.Parse(u); err == nil {
				cu = base.Scheme + "://" + base.Host + cu
			}
		}
		if c, err := mapping.CanonicalURL(cu); err == nil && c != u {
			s.OK, s.Detail = false, "canonical points to "+c
		}
	}
	return s
}

package cli

// pay links optimize: a campaign for one target page (plan §6.2, ILA
// "Optimizer"). It picks the pages that should link to the target — its
// cluster, the adjacent clusters, its parents and hubs, the pages it links
// to and, with an embedder, the most similar pages — and looks for anchors
// there: the mapping's phrases, and with --paraphrase also variants a
// drafter suggests (judged with a stricter bar). With --mode draft it also
// writes one sentence into pages that have no anchor yet (a priority-2
// proposal), checked by rules before a person sees it.

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/content"
	"github.com/KLIXPERT-io/interlink/draft"
	"github.com/KLIXPERT-io/interlink/guard"
	"github.com/KLIXPERT-io/interlink/judge"
	"github.com/KLIXPERT-io/interlink/ledger"
	"github.com/KLIXPERT-io/interlink/mapping"
	"github.com/KLIXPERT-io/interlink/match"
	"github.com/KLIXPERT-io/interlink/model"
	"github.com/KLIXPERT-io/interlink/plan"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

type linksOptimizeFlags struct {
	dir, target, mode string
	want, topK        int
	paraphrase        bool
	noSync            bool
}

type optimizeSet struct {
	Name  string `json:"name"`
	Pages int    `json:"pages"`
}

type optimizeResult struct {
	Run         string            `json:"run"`
	Target      ledger.Target     `json:"target"`
	Mode        string            `json:"mode"`
	Inbound     int               `json:"inbound"`
	Sets        []optimizeSet     `json:"sets"`
	Sources     int               `json:"sources"`
	Paraphrases []string          `json:"paraphrases,omitempty"`
	Scan        *scanStats        `json:"scan"`
	Kept        int               `json:"kept"`
	Drafted     int               `json:"drafted"`
	DraftsHeld  map[string]int    `json:"drafts_held,omitempty"`
	Added       int               `json:"added"`
	Dropped     map[string]int    `json:"dropped"`
	Proposals   []proposalRow     `json:"proposals"`
	Models      map[string]string `json:"models,omitempty"`
	CostUSD     float64           `json:"cost_usd,omitempty"`
}

func newLinksOptimizeCmd(rt *Runtime) *cobra.Command {
	f := &linksOptimizeFlags{}
	cmd := &cobra.Command{
		Use:   "optimize",
		Short: "A campaign for one target: find source pages and anchors, draft where none exist",
		Long: `Builds a link campaign for one target page (a URL or a phrase of the mapping):

  sources  the target's cluster, adjacent clusters, its parents and hubs, the pages it
           links to, and with an embedder the --top-k most similar pages
  anchors  the target's phrases in those pages; with --paraphrase also variants the
           drafter suggests (derived: the judge needs a higher score for them)
  drafts   with --mode draft, pages without an anchor get one proposed sentence with the
           link (priority 2), checked: one insertion only, the anchor once, protected
           phrases untouched, short, not a copy of the page or another insertion

Everything ends as proposals for review; nothing is written to the site.`,
		Args: cobra.NoArgs,
		RunE: runData(rt, safety.CmdLinksOptimize, func(ctx context.Context, _ *cobra.Command, d *Deps, _ []string) (*output.Envelope, error) {
			return runLinksOptimize(ctx, d, f)
		}),
	}
	linksDirFlag(cmd, &f.dir)
	cmd.Flags().StringVar(&f.target, "target", "", "the target: its URL, or a phrase of the mapping (required)")
	cmd.Flags().StringVar(&f.mode, "mode", "analyze", "analyze (anchors in the text only) or draft (also write sentences)")
	cmd.Flags().IntVar(&f.want, "want", 10, "how many new links the campaign aims for")
	cmd.Flags().IntVar(&f.topK, "top-k", 30, "how many similar pages the semantic set keeps")
	cmd.Flags().BoolVar(&f.paraphrase, "paraphrase", false, "ask the drafter for more ways to say the target's phrases")
	cmd.Flags().BoolVar(&f.noSync, "no-sync", false, "use the stored index; do not read the site first")
	SetHelp(cmd, &Help{
		Synopsis: []string{"pay links optimize --target <url|phrase> [--mode analyze|draft] [--want N] [--top-k N] [--paraphrase] [--no-sync] [--dir DIR]"},
		FlagInfo: map[string]FlagInfo{"dir": linksDirInfo,
			"mode":       {Note: "draft needs [models] drafter; a hosted drafter is billed per call"},
			"paraphrase": {Note: "needs [models] drafter"}},
		Output: OutputSpec{Kind: output.KindOpResult,
			Skeleton: `{"run","target":{…},"mode","inbound","sets":[{"name","pages"}],"sources","paraphrases","scan":{…},"kept","drafted","drafts_held":{code:n},"added","dropped":{reason:n},"proposals":[…],"cost_usd"}`},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitAuth, apierr.ExitThrottled, apierr.ExitNotFound,
			apierr.ExitValidation, apierr.ExitNetwork, apierr.ExitConfig, apierr.ExitCapability},
		Examples: []Example{
			{Why: "where could links to this page come from?", Cmd: "pay links optimize --target https://www.example.com/sardinien-urlaub"},
			{Why: "by phrase, with drafted sentences", Cmd: "pay links optimize --target 'Sardinien Urlaub' --mode draft --want 8"},
			{Why: "review the campaign", Cmd: "pay links proposals export --mode optimize --target https://www.example.com/sardinien-urlaub --format html --out campaign.html"},
		},
		Mistakes: []Mistake{
			{Wrong: "Approving drafted sentences unread.",
				Right: "Priority-2 proposals change the editorial text; an editor reads each one (the sheet shows original and proposed)."},
			{Wrong: "Running a campaign for a paused target.",
				Right: "Paused targets get no links (target_paused); set the mapping status to active first."},
			{Wrong: "Using --paraphrase to force a keyword in.",
				Right: "Paraphrases are derived matches: the judge needs a higher score, and --auto never approves them."},
		},
		SeeAlso: []string{"pay links graph report", "pay links proposals export", "pay links basics run"},
	})
	return cmd
}

func runLinksOptimize(ctx context.Context, d *Deps, f *linksOptimizeFlags) (*output.Envelope, error) {
	if strings.TrimSpace(f.target) == "" {
		return nil, apierr.New(apierr.CodeInvalidArgs, "optimize needs --target").
			WithHint("pay links optimize --target https://www.example.com/page (or a phrase of the mapping)")
	}
	if f.mode != "analyze" && f.mode != "draft" {
		return nil, apierr.New(apierr.CodeInvalidOption, "--mode %q is not supported", f.mode).WithHint("analyze or draft")
	}
	ws, err := openLinksWorkspace(d.RT, f.dir)
	if err != nil {
		return nil, err
	}
	lk, err := ws.lock(safety.CmdLinksOptimize)
	if err != nil {
		return nil, err
	}
	defer lk.release()
	started := d.RT.Now()
	idx, err := ws.requireIndexOrSync(ctx, d, f.noSync, false, nil)
	if err != nil {
		return nil, err
	}
	book, err := ws.book()
	if err != nil {
		return nil, err
	}
	eng, err := ws.engine(idx, book)
	if err != nil {
		return nil, err
	}
	eng.runID = ledger.RunID("optimize", started)
	tq, err := resolveTarget(eng.snap, f.target)
	if err != nil {
		return nil, err
	}
	tgt := eng.targets[tq.URL]
	set, err := ws.models()
	if err != nil {
		return nil, err
	}
	if (f.mode == "draft" || f.paraphrase) && set.Drafter == nil {
		return nil, apierr.New(apierr.CodeModelUnsupported, "--mode draft and --paraphrase need a drafter, and links.toml configures none").
			WithHint(`set [models] drafter = "local:<model>" or "anthropic:claude-opus-5-5"`)
	}
	res := &optimizeResult{Run: eng.runID, Target: eng.ledgerTarget(tgt), Mode: f.mode, Dropped: map[string]int{},
		Proposals: []proposalRow{}, Models: set.IDs()}
	pages := idx.List()
	for _, p := range pages {
		if p.LinksTo(tgt.URL) {
			res.Inbound++
		}
	}

	// Sources.
	similar, err := eng.similarPages(ctx, set, tgt, pages)
	if err != nil {
		return nil, err
	}
	sets := plan.Sources(*tgt, eng.snap, pages, similar, plan.SourceOptions{TopK: f.topK})
	for _, s := range sets {
		res.Sets = append(res.Sets, optimizeSet{Name: s.Name, Pages: len(s.Pages)})
	}
	keys := plan.Union(sets)
	res.Sources = len(keys)

	// The campaign's phrases.
	phrases := slices.DeleteFunc(match.Phrases(eng.snap), func(p match.Phrase) bool { return p.Target != tgt.URL })
	if f.paraphrase {
		extra, err := eng.paraphrases(ctx, set.Drafter, tgt, phrases)
		if err != nil {
			return nil, err
		}
		res.Paraphrases = extra
		for _, x := range extra {
			phrases = append(phrases, match.Phrase{Text: x, Target: tgt.URL, Source: match.SourceParaphrase, Derived: true})
		}
	}
	ix := match.New(eng.an, phrases, match.Options{})

	// Anchors in the text.
	res.Scan = newScanStats()
	only := map[string]bool{tgt.URL: true}
	var cands []*linksCand
	var srcPages []*content.Page
	for _, k := range keys {
		page := idx.Pages[k]
		if page == nil {
			continue
		}
		srcPages = append(srcPages, page)
		cands = append(cands, eng.scanWith(ix, page, ledger.ModeOptimize, only, started, res.Scan)...)
	}
	client, err := d.requireClient()
	if err != nil {
		return nil, err
	}
	if eng.checkTargets(ctx, client, []string{tgt.URL}, d.RT.Now(), false) > 0 && !d.cfg().DryRun {
		if err := eng.saveTargets(); err != nil {
			return nil, err
		}
	}
	eng.applyTargetStates(cands, res.Scan)
	var cache *judge.MemCache
	var j *judge.Judge
	if set.Reranker != nil || set.Decider != nil {
		if cache, err = ws.cache(); err != nil {
			return nil, err
		}
		j = ws.judgeFor(set, cache)
		if err := eng.judgeCands(ctx, j, cands); err != nil {
			return nil, err
		}
	}
	b := ws.budgets()
	b.PerTarget = f.want
	pcs := make([]plan.Candidate, len(cands))
	for i, c := range cands {
		pcs[i] = c.Candidate
	}
	kept, dropped := plan.Select(pcs, b)
	for _, dr := range dropped {
		res.Dropped[string(dr.Reason)]++
	}
	res.Kept = len(kept)

	// Sentences for pages without an anchor.
	if f.mode == "draft" && len(kept) < f.want {
		covered := map[string]bool{}
		for _, p := range kept {
			covered[p.Source.Ref.String()] = true
		}
		drafted, held, err := eng.draftInsertions(ctx, set, j, tgt, srcPages, covered, f.want-len(kept), started)
		if err != nil {
			return nil, err
		}
		res.Drafted, res.DraftsHeld = len(drafted), held
		kept = append(kept, drafted...)
	}
	if cache != nil {
		if err := ws.saveCache(cache); err != nil {
			return nil, err
		}
	}
	res.CostUSD = set.Cost()

	now := d.RT.Now()
	run := ledger.Run{ID: eng.runID, Kind: "optimize", StartedAt: started, Snapshot: eng.snap.ID, SyncedAt: &idx.SyncedAt,
		Models: set.IDs(), DryRun: d.cfg().DryRun}
	for _, p := range kept {
		got, added := book.Add(p, now)
		if added {
			res.Added++
			run.Proposals = append(run.Proposals, got.ID)
		}
		res.Proposals = append(res.Proposals, rowOf(got))
	}
	run.EndedAt = d.RT.Now()
	run.Counts = map[string]int{"sources": res.Sources, "kept": res.Kept, "drafted": res.Drafted, "added": res.Added}
	if !d.cfg().DryRun {
		if err := ws.saveBook(book); err != nil {
			return nil, err
		}
		if err := ws.logRun(run); err != nil {
			return nil, err
		}
	}
	env := output.New(safety.CmdLinksOptimize, output.KindOpResult, res)
	if set.Embedder == nil {
		env.AddWarning(output.Warning{Code: "links_no_semantic_set",
			Message: "no embedder is configured, so the semantic set is empty: only cluster, parents and links were searched",
			Hint:    "set [models] embedder in links.toml"})
	}
	return env, nil
}

// pageSummary is what a page is embedded as: its title and the start of its
// editorial text.
func pageSummary(p *content.Page) string {
	var b strings.Builder
	b.WriteString(p.Title)
	for _, para := range p.Paragraphs {
		if b.Len() > 1500 {
			break
		}
		b.WriteString("\n")
		b.WriteString(para.Text)
	}
	return b.String()
}

// similarPages ranks the indexed pages by embedding similarity to the
// target's profile; nil without an embedder.
func (e *linksEngine) similarPages(ctx context.Context, set *linksModelSet, tgt *mapping.Target, pages []*content.Page) ([]plan.Scored, error) {
	if set.Embedder == nil {
		return nil, nil
	}
	texts := []string{judge.Profile(*tgt, e.pages[tgt.URL])}
	var keep []*content.Page
	for _, p := range pages {
		if p.URL == tgt.URL || len(p.Paragraphs) == 0 {
			continue
		}
		keep = append(keep, p)
		texts = append(texts, pageSummary(p))
	}
	vecs, err := set.Embedder.Embed(ctx, texts)
	if err != nil {
		return nil, modelError("embedder", err)
	}
	if len(vecs) != len(texts) {
		return nil, apierr.New(apierr.CodeModelUnavailable, "the embedder returned %d vectors for %d texts", len(vecs), len(texts))
	}
	out := make([]plan.Scored, len(keep))
	for i, p := range keep {
		out[i] = plan.Scored{Page: p.Ref.String(), Score: cosine(vecs[0], vecs[i+1])}
	}
	slices.SortStableFunc(out, func(a, b plan.Scored) int {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return strings.Compare(a.Page, b.Page)
	})
	return out, nil
}

func cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func draftTarget(tgt *mapping.Target, page *content.Page) draft.Target {
	t := draft.Target{MainKeyword: tgt.MainKeyword, Topics: tgt.Keywords}
	if page != nil {
		t.Title = page.Title
	}
	return t
}

// paraphrases asks the drafter for more ways to say the target's phrases.
func (e *linksEngine) paraphrases(ctx context.Context, d model.Drafter, tgt *mapping.Target, phrases []match.Phrase) ([]string, error) {
	texts := make([]string, len(phrases))
	for i, p := range phrases {
		texts[i] = p.Text
	}
	req := draft.ParaphrasePrompt(draft.ParaphraseInput{Language: e.ws.Cfg.Language, Target: draftTarget(tgt, e.pages[tgt.URL]),
		Phrases: texts})
	out, err := d.Draft(ctx, req)
	if err != nil {
		return nil, modelError("drafter", err)
	}
	return draft.ParseParaphrases(out, texts), nil
}

// insertionHeld tells why the engine must not draft a sentence for the target
// into this paragraph: one is already proposed or set on the page, or a
// person rejected (or the engine took back) one here. The model's text is
// part of a proposal's id, so only this check keeps a "no" from coming back.
func (e *linksEngine) insertionHeld(page *content.Page, para *content.Paragraph, tgt *mapping.Target) string {
	for _, p := range e.book.Proposals {
		if p.Insert != nil && p.Source.Ref == page.Ref && p.Target.URL == tgt.URL && (p.Status.Open() || p.Status.Live()) {
			return "already_proposed"
		}
	}
	for _, r := range e.book.Rejections {
		if r.ParagraphHash == para.Hash && r.Target == tgt.URL {
			return string(guard.RejectedBefore)
		}
	}
	return ""
}

// draftInsertions writes one sentence with the link into source pages that
// have no anchor, up to want of them, and returns the priority-2 proposals
// that passed every check, with the codes that held the others back.
func (e *linksEngine) draftInsertions(ctx context.Context, set *linksModelSet, j *judge.Judge, tgt *mapping.Target,
	pages []*content.Page, covered map[string]bool, want int, at time.Time) ([]*ledger.Proposal, map[string]int, error) {
	held := map[string]int{}
	var out []*ledger.Proposal
	var inserted []string
	for _, page := range pages {
		if len(out) >= want {
			break
		}
		if covered[page.Ref.String()] {
			continue
		}
		para := e.draftParagraph(ctx, set, tgt, page)
		if para < 0 {
			held["no_paragraph"]++
			continue
		}
		// The page and target rules apply before any model is asked.
		prot := guard.Protection(e.an, page, e.targets[page.URL], e.project)
		probe := guard.Evaluate(guard.Input{Analyzer: e.an, Source: page, Para: para,
			Hit: match.Hit{Anchor: tgt.MainKeyword, Targets: []string{tgt.URL}}, Target: *tgt, TargetPage: e.pages[tgt.URL],
			Docs: e.docs, State: e.targetState(tgt.URL), Protector: prot, Exclusions: e.excl})
		if c, bad := firstPageFailure(probe); bad {
			held[string(c.Rule)]++
			continue
		}
		p := &page.Paragraphs[para]
		if c := e.insertionHeld(page, p, tgt); c != "" {
			held[c]++
			continue
		}
		var protected []string
		for _, ph := range prot.Phrases() {
			protected = append(protected, ph.Phrase)
		}
		before, after := "", ""
		if para > 0 {
			before = page.Paragraphs[para-1].Text
		}
		if para+1 < len(page.Paragraphs) {
			after = page.Paragraphs[para+1].Text
		}
		req := draft.Prompt(draft.PromptInput{Language: e.ws.Cfg.Language, Paragraph: p.Text, Before: before, After: after,
			Target: draftTarget(tgt, e.pages[tgt.URL]), Anchor: tgt.MainKeyword, Protected: protected})
		texts, err := set.Drafter.Draft(ctx, req)
		if err != nil {
			return nil, nil, modelError("drafter", err)
		}
		var results []draft.Result
		var proposed []string
		for _, cand := range draft.ParseCandidates(texts) {
			r := draft.Check(draft.CheckInput{Original: p.Text, Proposed: cand, Anchor: tgt.MainKeyword, Protected: protected,
				Analyzer: e.an, Others: inserted, Constraints: draft.Constraints{Language: e.ws.Cfg.Language},
				Similar: e.similarity(ctx, set)})
			if !r.OK() {
				for _, v := range r.Violations {
					held[v.Code]++
				}
				continue
			}
			results = append(results, r)
			proposed = append(proposed, cand)
		}
		if len(results) == 0 {
			continue
		}
		scores := make([]float64, len(results))
		var verdicts []judge.Verdict
		if j != nil {
			jc := make([]judge.Candidate, len(results))
			for i, r := range results {
				jc[i] = judge.Candidate{ID: fmt.Sprintf("%s#%d", page.Ref.String(), i), Anchor: tgt.MainKeyword,
					Context: judge.Mark(proposed[i], r.Span), Profile: judge.Profile(*tgt, e.pages[tgt.URL])}
			}
			vs, err := j.Judge(ctx, jc)
			if err != nil {
				return nil, nil, modelError("judge", err)
			}
			verdicts = vs
			for i, v := range vs {
				scores[i] = v.P
				if v.Band == judge.Reject {
					scores[i] = math.NaN()
				}
			}
		}
		best, ok := draft.Pick(results, scores)
		if !ok {
			held[string(guard.JudgeRejected)]++
			continue
		}
		r := results[best]
		ins := r.Insert
		prop := &ledger.Proposal{
			Mode: ledger.ModeOptimize, Priority: 2, Snapshot: e.snap.ID, Run: e.runID, Target: e.ledgerTarget(tgt),
			Source: ledger.Source{Ref: page.Ref, URL: page.URL, Title: page.Title},
			Field:  p.Field, Node: p.Node, ParagraphHash: p.Hash, Span: r.Span, Anchor: proposed[best][r.Span.Start:r.Span.End],
			Original: p.Text, Proposed: proposed[best], Insert: &ins,
			Match:  ledger.Match{Phrase: tgt.MainKeyword, Via: "drafted", Source: match.SourceMainKeyword},
			Checks: probe, Status: ledger.Proposed, CreatedAt: at, UpdatedAt: at,
		}
		if verdicts != nil {
			v := verdicts[best]
			prop.Verdict = &v
		}
		if e.gsc != nil && page.URL != "" {
			prop.Evidence = e.gsc.For(page.URL)
		}
		prop.ID = ledger.NewID(prop)
		out = append(out, prop)
		inserted = append(inserted, ins.Text)
	}
	return out, held, nil
}

// firstPageFailure is the first failed rule about the page or the target.
func firstPageFailure(checks []guard.Check) (guard.Check, bool) {
	for _, c := range checks {
		if !c.Pass && pageRule(c.Rule) {
			return c, true
		}
	}
	return guard.Check{}, false
}

// draftParagraph picks the paragraph a sentence goes into: the one the
// reranker scores closest to the target, else the longest linkable one.
func (e *linksEngine) draftParagraph(ctx context.Context, set *linksModelSet, tgt *mapping.Target, page *content.Page) int {
	var idx []int
	var docs []string
	for i, p := range page.Paragraphs {
		if p.Kind.Linkable() && len(strings.Fields(p.Text)) >= 12 {
			idx = append(idx, i)
			docs = append(docs, p.Text)
		}
	}
	if len(idx) == 0 {
		return -1
	}
	if set.Reranker != nil {
		if scores, err := set.Reranker.Rerank(ctx, judge.Profile(*tgt, e.pages[tgt.URL]), docs); err == nil && len(scores) == len(docs) {
			best := 0
			for i := range scores {
				if scores[i] > scores[best] {
					best = i
				}
			}
			return idx[best]
		}
	}
	best := 0
	for i := range docs {
		if len(docs[i]) > len(docs[best]) {
			best = i
		}
	}
	return idx[best]
}

// similarity is draft.Check's near-copy test over the embedder; nil without
// one.
func (e *linksEngine) similarity(ctx context.Context, set *linksModelSet) func(a, b string) (float64, error) {
	if set.Embedder == nil {
		return nil
	}
	return func(a, b string) (float64, error) {
		v, err := set.Embedder.Embed(ctx, []string{a, b})
		if err != nil {
			return 0, err
		}
		if len(v) != 2 {
			return 0, fmt.Errorf("the embedder returned %d vectors for 2 texts", len(v))
		}
		return cosine(v[0], v[1]), nil
	}
}

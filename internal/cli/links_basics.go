package cli

// pay links basics run: one cycle of the Basics Linker (plan §6.1). It reads
// the site, finds every phrase of the mapping in the editorial text, runs the
// rules, lets the models judge what passed, applies the budgets and records
// the result as proposals. With --auto it also approves the accept band and
// writes it as drafts, and publishes when links.toml says publish = "auto".

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/guard"
	"github.com/KLIXPERT-io/interlink/judge"
	"github.com/KLIXPERT-io/interlink/ledger"
	"github.com/KLIXPERT-io/interlink/plan"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

type linksBasicsFlags struct {
	dir            string
	auto           bool
	noSync, full   bool
	noModels       bool
	recheckTargets bool
	limit, show    int
}

func newLinksBasicsCmd(rt *Runtime) *cobra.Command {
	cmd := &cobra.Command{Use: "basics", Short: "The Basics Linker: link mapping phrases already in the text"}
	f := &linksBasicsFlags{}
	run := &cobra.Command{
		Use:   "run",
		Short: "Run one cycle: sync, match, check, judge, budget, record proposals",
		Long: `Runs one cycle of the Basics Linker over every indexed page:

  1. index sync (skip with --no-sync);
  2. find every main keyword, keyword and link variant of the mapping in the editorial text;
  3. run the rules: no self links, no second link to a target, never inside a link, a
     heading or a protected phrase, not on pages with unpublished changes, nothing a person
     rejected before, targets that answer 200 and are indexable (checked live, once a day);
  4. let the models judge whether the meaning fits (skip with --no-models);
  5. apply the budgets and rank;
  6. record the result as proposals (stale ones are marked).

Without --auto nothing is written to the site: review with pay links proposals. With
--auto the accept band is approved and written as drafts with pay links apply's checks,
and published when links.toml has publish = "auto".`,
		Args: cobra.NoArgs,
		RunE: runData(rt, safety.CmdLinksBasicsRun, func(ctx context.Context, cmd *cobra.Command, d *Deps, _ []string) (*output.Envelope, error) {
			return runLinksBasics(ctx, cmd, d, f)
		}),
	}
	linksDirFlag(run, &f.dir)
	run.Flags().BoolVar(&f.auto, "auto", false, "approve the accept band and write it (publish only with publish = \"auto\")")
	run.Flags().BoolVar(&f.noSync, "no-sync", false, "use the stored index; do not read the site first")
	run.Flags().BoolVar(&f.full, "full", false, "re-read every page, not only the changed ones")
	run.Flags().BoolVar(&f.noModels, "no-models", false, "rules only: every proposal stays unjudged")
	run.Flags().BoolVar(&f.recheckTargets, "recheck-targets", false, "check every target live now, not once a day")
	run.Flags().IntVar(&f.limit, "limit", 0, "record at most this many new proposals (0 = what the budgets allow)")
	run.Flags().IntVar(&f.show, "show", 20, "list this many of the new proposals in data.proposals")
	help := &Help{
		Synopsis: []string{"pay links basics run [--auto] [--no-sync] [--full] [--no-models] [--recheck-targets] [--limit N] [--dir DIR]"},
		FlagInfo: map[string]FlagInfo{"dir": linksDirInfo,
			"auto": {Note: "writes to the site: drafts, and publishes only when links.toml sets publish = \"auto\""}},
		Output: OutputSpec{Kind: output.KindOpResult,
			Skeleton: `{"run","snapshot","index":{…},"scan":{"pages","paragraphs","hits","passed","failed":{rule:n}},"targets_checked","models":{role:id},"bands":{band:n},"kept","added","dropped":{reason:n},"stale","proposals":[…],"applied":{…},"cost_usd"}`},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitAuth, apierr.ExitThrottled, apierr.ExitValidation,
			apierr.ExitNetwork, apierr.ExitPartial, apierr.ExitAccessDenied, apierr.ExitConfig, apierr.ExitCapability,
			apierr.ExitConfirmationRequired},
		Examples: []Example{
			{Why: "a nightly cycle that only proposes", Cmd: "pay links basics run"},
			{Why: "rules only, on the stored index (fast, no network)", Cmd: "pay links basics run --no-sync --no-models"},
			{Why: "the automatic cycle, once eval shows the accept band is precise enough", Cmd: "pay links basics run --auto --yes"},
		},
		Mistakes: []Mistake{
			{Wrong: "Running --auto before measuring the accept band.",
				Right: "Run proposal-only cycles, review them, and check `pay links eval` (plan: precision ≥ 0.97 in the accept band)."},
			{Wrong: "Expecting a link on a page with unpublished changes.",
				Right: "The engine never writes over an editor's pending draft (pending_draft); it proposes again once the page is published."},
			{Wrong: "Raising budgets to get more links.",
				Right: "Budgets keep pages readable (ILA: max 3 per page, 1 per paragraph); more targets in the mapping or optimize campaigns add links where they matter."},
		},
		SeeAlso: []string{"pay links proposals list", "pay links apply", "pay links optimize"},
	}
	SetHelp(run, help)
	cmd.AddCommand(run)
	SetHelp(cmd, help)
	return cmd
}

type basicsResult struct {
	Run            string            `json:"run"`
	Snapshot       string            `json:"snapshot"`
	Index          *indexResult      `json:"index,omitempty"`
	Scan           *scanStats        `json:"scan"`
	TargetsChecked int               `json:"targets_checked"`
	Models         map[string]string `json:"models,omitempty"`
	Bands          map[string]int    `json:"bands"`
	Kept           int               `json:"kept"`
	Added          int               `json:"added"`
	Dropped        map[string]int    `json:"dropped"`
	Stale          int               `json:"stale"`
	Proposals      []proposalRow     `json:"proposals"`
	Applied        *linksWriteResult `json:"applied,omitempty"`
	CostUSD        float64           `json:"cost_usd,omitempty"`
}

func runLinksBasics(ctx context.Context, cmd *cobra.Command, d *Deps, f *linksBasicsFlags) (*output.Envelope, error) {
	ws, err := openLinksWorkspace(d.RT, f.dir)
	if err != nil {
		return nil, err
	}
	lk, err := ws.lock(safety.CmdLinksBasicsRun)
	if err != nil {
		return nil, err
	}
	defer lk.release()
	started := d.RT.Now()
	res := &basicsResult{Bands: map[string]int{}, Dropped: map[string]int{}, Proposals: []proposalRow{}}

	idx, err := ws.requireIndexOrSync(ctx, d, f.noSync, f.full, res)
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
	eng.runID = ledger.RunID("basics", started)
	res.Run, res.Snapshot = eng.runID, eng.snap.ID
	client, err := d.requireClient()
	if err != nil {
		return nil, err
	}

	// Scan, then check the targets that matter live, then let the live
	// state into the checks.
	res.Scan = newScanStats()
	var cands []*linksCand
	for _, page := range idx.List() {
		cands = append(cands, eng.scan(page, ledger.ModeBasics, nil, started, res.Scan)...)
	}
	var urls []string
	for _, c := range cands {
		if guard.Passed(c.P.Checks) {
			urls = append(urls, c.tgt.URL)
		}
	}
	res.TargetsChecked = eng.checkTargets(ctx, client, urls, d.RT.Now(), f.recheckTargets)
	if res.TargetsChecked > 0 && !d.cfg().DryRun {
		if err := eng.saveTargets(); err != nil {
			return nil, err
		}
	}
	eng.applyTargetStates(cands, res.Scan)

	// Judge what passed the rules.
	var set *linksModelSet
	if !f.noModels {
		if set, err = ws.models(); err != nil {
			return nil, err
		}
		res.Models = set.IDs()
		if set.Reranker != nil || set.Decider != nil {
			cache, err := ws.cache()
			if err != nil {
				return nil, err
			}
			if err := eng.judgeCands(ctx, ws.judgeFor(set, cache), cands); err != nil {
				return nil, err
			}
			if err := ws.saveCache(cache); err != nil {
				return nil, err
			}
		}
		res.CostUSD = set.Cost()
	}

	// Budgets and ranking.
	pcs := make([]plan.Candidate, len(cands))
	for i, c := range cands {
		pcs[i] = c.Candidate
	}
	kept, dropped := plan.Select(pcs, ws.budgets())
	for _, dr := range dropped {
		res.Dropped[string(dr.Reason)]++
	}
	if f.limit > 0 && len(kept) > f.limit {
		res.Dropped["limit"] += len(kept) - f.limit
		kept = kept[:f.limit]
	}
	res.Kept = len(kept)

	// Record.
	now := d.RT.Now()
	var fresh []*ledger.Proposal
	keptIDs := map[string]bool{}
	for _, p := range kept {
		keptIDs[p.ID] = true
		res.Bands[string(p.Band())]++
		got, added := book.Add(p, now)
		if added {
			res.Added++
			fresh = append(fresh, got)
			continue
		}
		if got.Status == ledger.Proposed || got.Status == ledger.Stale {
			got.Verdict, got.Rank, got.Checks, got.Evidence, got.Run = p.Verdict, p.Rank, p.Checks, p.Evidence, p.Run
			if got.Status == ledger.Stale {
				_, _ = book.Move(got.ID, ledger.Proposed, "engine", "found again in "+eng.runID, now)
			}
		}
	}
	res.Stale = eng.markStale(book, keptIDs, now)
	for i, p := range fresh {
		if i >= f.show {
			break
		}
		res.Proposals = append(res.Proposals, rowOf(p))
	}

	run := ledger.Run{ID: eng.runID, Kind: "basics", StartedAt: started, Snapshot: eng.snap.ID, SyncedAt: &idx.SyncedAt,
		DryRun: d.cfg().DryRun, Counts: map[string]int{"pages": res.Scan.Pages, "hits": res.Scan.Hits,
			"passed": res.Scan.Passed, "kept": res.Kept, "added": res.Added, "stale": res.Stale}}
	if set != nil {
		run.Models = set.IDs()
	}
	for _, p := range fresh {
		run.Proposals = append(run.Proposals, p.ID)
	}
	if !d.cfg().DryRun {
		if err := ws.saveBook(book); err != nil {
			return nil, err
		}
	}

	var w *linksWriter
	if f.auto {
		w, err = eng.autoApply(ctx, cmd, d, book, res, now)
		if err != nil {
			return nil, err
		}
	}
	run.EndedAt = d.RT.Now()
	if !d.cfg().DryRun {
		if err := ws.logRun(run); err != nil {
			return nil, err
		}
	}
	env := output.New(safety.CmdLinksBasicsRun, output.KindOpResult, res)
	if set == nil || (set.Reranker == nil && set.Decider == nil) {
		env.AddWarning(output.Warning{Code: "links_unjudged",
			Message: "no model judged the candidates: every proposal is unjudged and --auto approves none",
			Hint:    "configure [models] reranker (and decider) in links.toml; `pay links models check` tests them"})
	}
	if w != nil && len(w.res.Failed) > 0 {
		failures := make([]apierr.Failure, len(w.res.Failed))
		for i, x := range w.res.Failed {
			failures[i] = apierr.Failure{ID: x.ID, Code: apierr.Code(x.Code), Message: x.Message}
		}
		e := apierr.New(apierr.CodePartialFailure, "the cycle recorded its proposals, but %d of the automatic writes failed",
			len(w.res.Failed)).WithFailures(failures...).WithHint("data.applied lists what was written; the failed ones stay approved")
		errEnv := output.NewError(safety.CmdLinksBasicsRun, e)
		errEnv.Partial, errEnv.Data = true, res
		return errEnv, nil
	}
	return env, nil
}

// requireIndexOrSync syncs the index, or reads the stored one with noSync.
func (ws *linksWorkspace) requireIndexOrSync(ctx context.Context, d *Deps, noSync, full bool, res *basicsResult) (*ledger.Index, error) {
	if noSync {
		return ws.requireIndex()
	}
	ir, idx, err := syncLinksIndex(ctx, d, ws, full)
	if err != nil {
		return nil, err
	}
	if res != nil {
		res.Index = ir
	}
	return idx, nil
}

// applyTargetStates puts the live checks made after the scan into the
// candidates' target_not_ok check.
func (e *linksEngine) applyTargetStates(cands []*linksCand, st *scanStats) {
	for _, c := range cands {
		s := e.targetState(c.tgt.URL)
		if !s.Checked || s.OK {
			continue
		}
		wasPassed := guard.Passed(c.P.Checks)
		for i := range c.P.Checks {
			if c.P.Checks[i].Rule == guard.TargetNotOK {
				c.P.Checks[i].Pass, c.P.Checks[i].Detail = false, s.Detail
			}
		}
		if wasPassed {
			st.Passed--
			st.Failed[string(guard.TargetNotOK)]++
		}
	}
}

// markStale re-checks the open proposals of the indexed pages that this cycle
// did not find again, and marks those that no longer hold stale.
func (e *linksEngine) markStale(book *ledger.Book, found map[string]bool, now time.Time) int {
	n := 0
	for _, p := range book.Proposals {
		if found[p.ID] || (p.Status != ledger.Proposed && p.Status != ledger.Approved) {
			continue
		}
		page := e.idx.Get(p.Source.Ref)
		if page == nil {
			_, _ = book.Move(p.ID, ledger.Stale, "engine", "the source page is not in the index any more", now)
			n++
			continue
		}
		// An editor's unpublished draft is temporary: apply refuses the
		// page while it lasts, and the approval must survive it.
		if c := e.recheck(p, page); c != nil && c.Rule != guard.PendingDraft {
			note := string(c.Rule)
			if c.Detail != "" {
				note += ": " + c.Detail
			}
			if _, err := book.Move(p.ID, ledger.Stale, "engine", note, now); err == nil {
				n++
			}
		}
	}
	return n
}

// autoApply approves the accept band (never derived matches) and writes every
// approved proposal; it publishes only with publish = "auto".
func (e *linksEngine) autoApply(ctx context.Context, cmd *cobra.Command, d *Deps, book *ledger.Book, res *basicsResult,
	now time.Time) (*linksWriter, error) {
	for _, p := range book.List(ledger.Filter{Statuses: []ledger.Status{ledger.Proposed}, Mode: ledger.ModeBasics}) {
		if p.Band() == judge.Accept && !p.Match.Derived {
			_, _ = book.Move(p.ID, ledger.Approved, "auto", "accept band, "+e.runID, now)
		}
	}
	ids := proposalIDs(book.List(ledger.Filter{Statuses: []ledger.Status{ledger.Approved}}))
	if len(ids) == 0 {
		return nil, nil
	}
	slices.Sort(ids)
	f := &linksWriteFlags{dir: e.ws.Dir, publish: e.ws.Cfg.Publish == publishAuto}
	w := newLinksWriter(d, cmd, e.ws, e, book, f, linksVerbApply)
	w.by = "pay links basics run --auto"
	if err := w.execute(ctx, ids); err != nil {
		return nil, fmt.Errorf("auto apply: %w", err)
	}
	if err := w.record(); err != nil {
		return nil, err
	}
	res.Applied = w.res
	return w, nil
}

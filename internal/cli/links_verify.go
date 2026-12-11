package cli

// pay links verify: maintenance of the engine's links (plan §6.1 step 9, P6).
// It checks every link the engine set against the site as it is now: still
// there, published by hand, removed by hand. With --live it also asks the
// site whether each target still answers 200, is indexable and canonical,
// and it reports links whose target the mapping no longer assigns.

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/content"
	"github.com/KLIXPERT-io/interlink/ledger"
	"github.com/KLIXPERT-io/interlink/match"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/lexical"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/payload"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

type linksVerifyFlags struct {
	dir  string
	live bool
}

// verifyItem is one proposal's outcome.
type verifyItem struct {
	ID     string        `json:"id"`
	Source string        `json:"source"`
	URL    string        `json:"url,omitempty"`
	Anchor string        `json:"anchor"`
	Target string        `json:"target"`
	Before ledger.Status `json:"before"`
	After  ledger.Status `json:"after"`
	// State: present, in_draft, published_by_hand, gone, unreadable.
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

type verifyTarget struct {
	URL       string   `json:"url"`
	Status    int      `json:"status"`
	Detail    string   `json:"detail"`
	Proposals []string `json:"proposals"`
}

type verifyResult struct {
	Checked        int            `json:"checked"`
	ByState        map[string]int `json:"by_state"`
	Items          []verifyItem   `json:"items"`
	TargetsChecked int            `json:"targets_checked,omitempty"`
	TargetProblems []verifyTarget `json:"target_problems"`
	MappingChanged []verifyItem   `json:"mapping_changed"`
}

func newLinksVerifyCmd(rt *Runtime) *cobra.Command {
	f := &linksVerifyFlags{}
	cmd := &cobra.Command{
		Use:   "verify [id]...",
		Short: "Check the engine's links on the site: present, published, removed; targets live",
		Long: `Reads every page that carries a link the engine set (drafted, published or verified
proposals, or the ids given) and checks the link is still there:

  present            on the published page: the proposal becomes verified
  in_draft           still only in the draft the engine wrote
  published_by_hand  the draft was published outside pay links publish: recorded as published
  gone               removed or rewritten by an editor: recorded as reverted, and never set again

With --live each target is requested on the site (HTTP 200, no noindex, canonical to
itself); problems are listed in data.target_problems, and the next basics run sets no new
link to such a target. Links whose phrase or target the mapping no longer has are listed
in data.mapping_changed; take them back with pay links revert.`,
		RunE: runData(rt, safety.CmdLinksVerify, func(ctx context.Context, _ *cobra.Command, d *Deps, args []string) (*output.Envelope, error) {
			return runLinksVerify(ctx, d, f, args)
		}),
	}
	linksDirFlag(cmd, &f.dir)
	cmd.Flags().BoolVar(&f.live, "live", false, "also request every target on the site")
	SetHelp(cmd, &Help{
		Synopsis: []string{"pay links verify [id]... [--live] [--dir DIR]"},
		FlagInfo: map[string]FlagInfo{"dir": linksDirInfo, "live": {Note: "one GET per target URL"}},
		Output: OutputSpec{Kind: output.KindOpResult,
			Skeleton: `{"checked","by_state":{state:n},"items":[{"id","source","anchor","target","before","after","state","detail"}],"target_problems":[{"url","status","detail","proposals"}],"mapping_changed":[…]}`},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitAuth, apierr.ExitThrottled, apierr.ExitNotFound,
			apierr.ExitNetwork, apierr.ExitConfig},
		Examples: []Example{
			{Why: "the weekly check", Cmd: "pay links verify --live"},
			{Why: "links an editor removed", Cmd: "pay links verify --path '.items | map(select(.state == \"gone\"))'"},
			{Why: "take back links whose target changed", Cmd: "pay links verify --live --path '.mapping_changed[].id' | xargs pay links revert --yes"},
		},
		Mistakes: []Mistake{
			{Wrong: "Re-adding a link an editor removed.",
				Right: "verify records it as reverted; the engine never sets that link again by itself."},
			{Wrong: "Expecting verify to change the site.",
				Right: "verify only reads the site and updates the ledger; pay links revert takes links back."},
			{Wrong: "Running --live on every cycle.",
				Right: "basics run checks the targets it needs once a day; --live is for the weekly maintenance."},
		},
		SeeAlso: []string{"pay links revert", "pay links graph report"},
	})
	return cmd
}

func runLinksVerify(ctx context.Context, d *Deps, f *linksVerifyFlags, ids []string) (*output.Envelope, error) {
	ws, err := openLinksWorkspace(d.RT, f.dir)
	if err != nil {
		return nil, err
	}
	lk, err := ws.lock(safety.CmdLinksVerify)
	if err != nil {
		return nil, err
	}
	defer lk.release()
	book, err := ws.book()
	if err != nil {
		return nil, err
	}
	eng, err := ws.engine(nil, book)
	if err != nil {
		return nil, err
	}
	client, err := d.requireClient()
	if err != nil {
		return nil, err
	}
	var ps []*ledger.Proposal
	if len(ids) > 0 {
		for _, id := range ids {
			p := book.Get(id)
			if p == nil {
				return nil, proposalNotFound(ws, id)
			}
			ps = append(ps, p)
		}
	} else {
		ps = book.List(ledger.Filter{Statuses: []ledger.Status{ledger.Drafted, ledger.Published, ledger.Verified}})
	}
	res := &verifyResult{ByState: map[string]int{}, Items: []verifyItem{}, TargetProblems: []verifyTarget{},
		MappingChanged: []verifyItem{}}
	now := d.RT.Now()
	dry := d.cfg().DryRun

	// By page, in a stable order.
	groups := map[string][]*ledger.Proposal{}
	var order []string
	for _, p := range ps {
		if !p.Status.Live() && p.Status != ledger.Drafted {
			res.Items = append(res.Items, verifyItem{ID: p.ID, Source: p.Source.Ref.String(), Anchor: p.Anchor,
				Target: p.Target.URL, Before: p.Status, After: p.Status, State: "not_set",
				Detail: "the proposal is " + string(p.Status) + ": the engine set no link for it"})
			continue
		}
		k := p.Source.Ref.String()
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], p)
	}
	slices.Sort(order)
	for _, k := range order {
		eng.verifyPage(ctx, d, client, groups[k], now, dry, res)
	}
	res.Checked = len(res.Items)
	for _, it := range res.Items {
		res.ByState[it.State]++
	}

	// The mapping: is the phrase still assigned to the target?
	for _, p := range book.List(ledger.Filter{Statuses: []ledger.Status{ledger.Published, ledger.Verified, ledger.Drafted}}) {
		if detail := eng.mappingHolds(p); detail != "" {
			res.MappingChanged = append(res.MappingChanged, verifyItem{ID: p.ID, Source: p.Source.Ref.String(),
				URL: p.Source.URL, Anchor: p.Anchor, Target: p.Target.URL, Before: p.Status, After: p.Status,
				State: "mapping_changed", Detail: detail})
		}
	}

	if f.live {
		byTarget := map[string][]string{}
		for _, p := range book.List(ledger.Filter{Statuses: []ledger.Status{ledger.Published, ledger.Verified, ledger.Drafted}}) {
			byTarget[p.Target.URL] = append(byTarget[p.Target.URL], p.ID)
		}
		res.TargetsChecked = eng.checkTargets(ctx, client, linksKeys(byTarget), now, true)
		for _, u := range linksKeys(byTarget) {
			if s := eng.live.Targets[u]; s != nil && !s.OK {
				res.TargetProblems = append(res.TargetProblems, verifyTarget{URL: u, Status: s.Status, Detail: s.Detail,
					Proposals: byTarget[u]})
			}
		}
		if !dry {
			if err := eng.saveTargets(); err != nil {
				return nil, err
			}
		}
	}
	if !dry {
		if err := ws.saveBook(book); err != nil {
			return nil, err
		}
		if err := ws.logRun(ledger.Run{ID: ledger.RunID("verify", now), Kind: "verify", StartedAt: now, EndedAt: d.RT.Now(),
			Snapshot: eng.snap.ID, Counts: res.ByState}); err != nil {
			return nil, err
		}
	}
	env := output.New(safety.CmdLinksVerify, output.KindOpResult, res)
	if n := res.ByState["gone"]; n > 0 {
		env.AddWarning(output.Warning{Code: "links_removed_by_hand",
			Message: fmt.Sprintf("%d engine link(s) were removed or rewritten outside pay links; they are recorded as reverted", n)})
	}
	if len(res.TargetProblems) > 0 {
		env.AddWarning(output.Warning{Code: "links_target_not_ok",
			Message: fmt.Sprintf("%d link target(s) do not answer 200, are noindex or canonical elsewhere", len(res.TargetProblems)),
			Hint:    "fix the target page or the mapping; `pay links revert <id>` takes the links back"})
	}
	return env, nil
}

// verifyPage checks one page's proposals.
func (e *linksEngine) verifyPage(ctx context.Context, d *Deps, client *payload.Client, ps []*ledger.Proposal,
	now time.Time, dry bool, res *verifyResult) {
	ref := ps[0].Source.Ref
	item := func(p *ledger.Proposal) verifyItem {
		return verifyItem{ID: p.ID, Source: ref.String(), URL: p.Source.URL, Anchor: p.Anchor, Target: p.Target.URL,
			Before: p.Status, After: p.Status}
	}
	t, err := d.collection(ctx, ref.Collection)
	var docs *urlDocs
	if err == nil {
		docs, err = fetchLinksDocs(ctx, d, client, t, ref)
	}
	if err != nil {
		for _, p := range ps {
			it := item(p)
			it.State, it.Detail = "unreadable", apierr.From(err).Message
			res.Items = append(res.Items, it)
		}
		return
	}
	published := docs.stored
	if docs.status != nil && *docs.status != content.StatusPublished {
		published = nil
	}
	newest := docs.newest
	if newest == nil {
		newest = docs.stored
	}
	move := func(p *ledger.Proposal, to ledger.Status, note string) {
		if dry {
			return
		}
		if _, err := e.book.Move(p.ID, to, "pay links verify", note, now); err == nil && p.Applied != nil {
			switch to {
			case ledger.Verified:
				at := now
				p.Applied.VerifiedAt = &at
			case ledger.Published:
				if p.Applied.PublishedAt == nil {
					at := now
					p.Applied.PublishedAt = &at
				}
			case ledger.Reverted:
				at := now
				p.Applied.RevertedAt = &at
			}
		}
	}
	for _, p := range ps {
		it := item(p)
		onPublished := published != nil && e.hasEngineLink(published, p)
		onNewest := e.hasEngineLink(newest, p)
		switch {
		case onPublished:
			it.State, it.After = "present", ledger.Verified
			if p.Status == ledger.Drafted {
				it.State, it.After = "published_by_hand", ledger.Published
				move(p, ledger.Published, "published outside pay links")
			} else {
				move(p, ledger.Verified, "")
			}
		case onNewest && p.Status == ledger.Drafted:
			it.State = "in_draft"
		case onNewest:
			// Published before, but the published page lacks it while the
			// draft has it: someone published a version without the link
			// and then restored it in a draft. Leave it for a person.
			it.State, it.Detail = "in_draft", "the published page no longer has the link; the newest draft does"
		default:
			it.State, it.After = "gone", ledger.Reverted
			it.Detail = "the link is not on the page any more (removed or rewritten by an editor)"
			move(p, ledger.Reverted, "removed outside pay links (found by verify)")
		}
		if dry {
			it.After = p.Status
		}
		res.Items = append(res.Items, it)
	}
}

// hasEngineLink looks for the proposal's link anywhere in the proposal's
// field: in its paragraph first, then in any block (an editor may have moved
// the paragraph).
func (e *linksEngine) hasEngineLink(doc payload.Doc, p *ledger.Proposal) bool {
	if doc == nil {
		return false
	}
	state, ok := lookupPath(map[string]any(doc), p.Field)
	if !ok {
		return false
	}
	hash := p.ParagraphHash
	if p.Insert != nil {
		hash = content.ParagraphHash(p.Proposed)
	}
	if block, ok := locateBlock(state, p.Node, hash); ok && e.findEngineLink(state, block, p) != "" {
		return true
	}
	for _, b := range lexical.Blocks(state) {
		for _, l := range b.Links {
			if l.Text == p.Anchor && e.linksTo(l, p.Target) {
				return true
			}
		}
	}
	return false
}

// mappingHolds reports why the mapping no longer backs a link: "" when it
// still does.
func (e *linksEngine) mappingHolds(p *ledger.Proposal) string {
	tgt := e.targets[p.Target.URL]
	if tgt == nil {
		return "the mapping has no target " + p.Target.URL + " any more"
	}
	if tgt.Status != "" && tgt.Status != "active" {
		return "the target is " + tgt.Status + " in the mapping"
	}
	if p.Match.Source == match.SourceParaphrase || p.Insert != nil {
		return ""
	}
	for _, h := range e.ix.All(p.Anchor) {
		if h.Span.Start == 0 && h.Span.End == len(p.Anchor) {
			if slices.Contains(h.Targets, tgt.URL) {
				return ""
			}
			return fmt.Sprintf("the mapping now assigns %q to %s", p.Anchor, h.Targets[0])
		}
	}
	return fmt.Sprintf("the mapping no longer has the phrase %q", p.Anchor)
}

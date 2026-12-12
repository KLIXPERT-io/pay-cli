package cli

// pay links graph report: the read-only link graph of the index (plan §1,
// P1). Links pointing to each mapping target, orphan pages, and the anchors
// used for each target. It needs no model and writes nothing to Payload, so
// it shows where internal links are missing before any link is set.

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/content"
	"github.com/KLIXPERT-io/interlink/ledger"
	"github.com/KLIXPERT-io/interlink/mapping"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/fsatomic"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

func newLinksGraphCmd(rt *Runtime) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "graph",
		Short: "Report the internal-link graph of the indexed site",
	}
	cmd.AddCommand(newLinksGraphReportCmd(rt))
	SetHelp(cmd, linksGraphHelp())
	return cmd
}

type linksGraphFlags struct {
	dir, target, out string
	top              int
}

func newLinksGraphReportCmd(rt *Runtime) *cobra.Command {
	f := &linksGraphFlags{}
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Links per mapping target, orphan pages and anchors (from the index, no network)",
		Long: `Reads the index of the last ` + "`pay links index sync`" + ` and the workspace's mapping, and reports
for every mapping target how many pages link to it and with which anchors, which
targets are not in the index, and which pages no other page links to (orphans).
Only links in the editorial rich text count: navigation and footer links are not in
the index. --out writes the same report as Markdown for people.`,
		Args: cobra.NoArgs,
		RunE: runOffline(rt, safety.CmdLinksGraphReport, func(_ context.Context, _ *cobra.Command, d *Deps, _ []string) (*output.Envelope, error) {
			return runLinksGraph(d, f)
		}),
	}
	linksDirFlag(cmd, &f.dir)
	cmd.Flags().StringVar(&f.target, "target", "", "report one target only (URL, /path or keyword)")
	cmd.Flags().StringVar(&f.out, "out", "", "also write the report as Markdown to this file")
	cmd.Flags().IntVar(&f.top, "top", 10, "anchors listed per target")
	SetHelp(cmd, linksGraphHelp())
	return cmd
}

func linksGraphHelp() *Help {
	return &Help{
		Synopsis: []string{"pay links graph report [--target URL|/path|keyword] [--out report.md] [--top N] [--dir DIR]"},
		FlagInfo: map[string]FlagInfo{
			"dir":    linksDirInfo,
			"target": {Note: "looked up like `pay links mapping show`; an ambiguous keyword is an error"},
			"out":    {Note: "Markdown for people; the envelope carries the same numbers as JSON"},
			"top":    {Note: "0 lists every anchor"},
		},
		Output: OutputSpec{
			Kind:     output.KindOpResult,
			Skeleton: `{"snapshot","synced_at","pages","links":{"editorial","internal","to_targets"},"targets":[{"url","main_keyword","cluster","indexed","inbound","sources","engine","anchors":[{"anchor","count"}],"top_anchor_share"}],"unindexed_targets","orphans":[{"ref","url","title"}],"out"}`,
		},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitNotFound, apierr.ExitValidation, apierr.ExitConfig},
		Examples: []Example{
			{Why: "where are internal links missing?", Cmd: "pay links graph report --out graph.md"},
			{Why: "targets nobody links to, first", Cmd: "pay links graph report --path '.targets | map(select(.inbound == 0)) | .[].url'"},
			{Why: "one target with every anchor", Cmd: "pay links graph report --target /sardinien-urlaub/ --top 0"},
		},
		Mistakes: []Mistake{
			{Wrong: "Reading orphans as pages without any link.",
				Right: "Orphans have no link from another indexed page's editorial text; navigation links are not counted."},
			{Wrong: "Running it before `pay links index sync`.",
				Right: "The report reads the index; an empty index is the error no_input."},
			{Wrong: "Comparing counts with a crawler's.",
				Right: "A crawler counts every link in the HTML; this counts the editorial rich text only, which is what the engine can change."},
		},
		SeeAlso: []string{"pay links index sync", "pay links basics run"},
	}
}

type graphAnchor struct {
	Anchor string `json:"anchor"`
	Count  int    `json:"count"`
}

type graphTarget struct {
	URL         string `json:"url"`
	MainKeyword string `json:"main_keyword"`
	Cluster     string `json:"cluster,omitempty"`
	Status      string `json:"status"`
	// Indexed is false when no indexed page has the target's URL: the URL in
	// the mapping is wrong, or the page is not in an editorial collection.
	Indexed bool `json:"indexed"`
	// Inbound counts links to the target; Sources the pages they are on.
	Inbound int `json:"inbound"`
	Sources int `json:"sources"`
	// Engine counts the links the engine set and still owns.
	Engine  int           `json:"engine"`
	Anchors []graphAnchor `json:"anchors"`
	// TopAnchorShare is the share of the most used anchor: near 1 means
	// every page links with the same words (plan §15, over-linking risk).
	TopAnchorShare *float64 `json:"top_anchor_share,omitempty"`
}

type graphPage struct {
	Ref   string `json:"ref"`
	URL   string `json:"url,omitempty"`
	Title string `json:"title,omitempty"`
}

type graphLinks struct {
	Editorial int `json:"editorial"`
	Internal  int `json:"internal"`
	ToTargets int `json:"to_targets"`
}

type graphReport struct {
	Snapshot         string        `json:"snapshot"`
	SyncedAt         string        `json:"synced_at"`
	Pages            int           `json:"pages"`
	Links            graphLinks    `json:"links"`
	Targets          []graphTarget `json:"targets"`
	UnindexedTargets []string      `json:"unindexed_targets"`
	Orphans          []graphPage   `json:"orphans"`
	Out              string        `json:"out,omitempty"`
}

func runLinksGraph(d *Deps, f *linksGraphFlags) (*output.Envelope, error) {
	ws, err := openLinksWorkspace(d.RT, f.dir)
	if err != nil {
		return nil, err
	}
	snap, err := ws.mapping()
	if err != nil {
		return nil, err
	}
	idx, err := ws.requireIndex()
	if err != nil {
		return nil, err
	}
	book, err := ws.book()
	if err != nil {
		return nil, err
	}
	targets := snap.Targets
	if f.target != "" {
		t, err := resolveTarget(snap, f.target)
		if err != nil {
			return nil, err
		}
		targets = []mapping.Target{t}
	}
	alignURLs(idx, snap)
	rep := buildGraph(idx, book, snap, targets, f.top)
	if f.out != "" {
		if err := fsatomic.Write(f.out, renderGraphMarkdown(rep), 0o644); err != nil {
			return nil, apierr.Wrap(err, apierr.CodeInternal, "write %s", f.out)
		}
		rep.Out = f.out
	}
	return output.New(safety.CmdLinksGraphReport, output.KindOpResult, rep), nil
}

// resolveTarget looks a target up the way `pay links mapping show` does and
// insists on exactly one: the engine never guesses a target (ILA §4 A).
func resolveTarget(snap *mapping.Snapshot, q string) (mapping.Target, error) {
	ms := resolveMapping(snap, q)
	switch len(ms) {
	case 0:
		return mapping.Target{}, apierr.New(apierr.CodeMappingNoMatch, "no target of mapping %s matches %q", snap.ID, q).
			WithHint("pay links mapping show <mapping.csv> '%s' explains how a query matches", q)
	case 1:
		return ms[0].Target, nil
	}
	urls := make([]string, len(ms))
	for i, m := range ms {
		urls[i] = m.Target.URL
	}
	return mapping.Target{}, apierr.New(apierr.CodeMatchAmbiguous, "%q matches %d targets: %s", q, len(ms), strings.Join(urls, ", ")).
		WithHint("name the target by its URL or path instead")
}

func buildGraph(idx *ledger.Index, book *ledger.Book, snap *mapping.Snapshot, targets []mapping.Target, top int) *graphReport {
	rep := &graphReport{Snapshot: snap.ID, Pages: len(idx.Pages), Targets: []graphTarget{},
		UnindexedTargets: []string{}, Orphans: []graphPage{}}
	if !idx.SyncedAt.IsZero() {
		rep.SyncedAt = idx.SyncedAt.UTC().Format("2006-01-02T15:04:05Z")
	}
	byURL := idx.ByURL()
	isTarget := map[string]bool{}
	for _, t := range snap.Targets {
		isTarget[t.URL] = true
	}
	// inbound[target] = the links, by source page, excluding self-links.
	type in struct {
		sources map[string]bool
		anchors map[string]int
		n       int
	}
	inbound := map[string]*in{}
	for _, p := range idx.List() {
		for _, l := range p.Links {
			rep.Links.Editorial++
			if l.Type == content.LinkInternal || byURL[l.Target] != nil {
				rep.Links.Internal++
			}
			if l.Target == "" || l.Target == p.URL {
				continue
			}
			if isTarget[l.Target] {
				rep.Links.ToTargets++
			}
			e := inbound[l.Target]
			if e == nil {
				e = &in{sources: map[string]bool{}, anchors: map[string]int{}}
				inbound[l.Target] = e
			}
			e.n++
			e.sources[p.Ref.String()] = true
			e.anchors[strings.TrimSpace(l.Anchor)]++
		}
	}
	engine := map[string]int{}
	for _, pr := range book.Live() {
		engine[pr.Target.URL]++
	}
	for _, t := range targets {
		g := graphTarget{URL: t.URL, MainKeyword: t.MainKeyword, Cluster: t.Cluster, Status: t.Status,
			Indexed: byURL[t.URL] != nil, Engine: engine[t.URL], Anchors: []graphAnchor{}}
		if !g.Indexed {
			rep.UnindexedTargets = append(rep.UnindexedTargets, t.URL)
		}
		if e := inbound[t.URL]; e != nil {
			g.Inbound, g.Sources = e.n, len(e.sources)
			for a, n := range e.anchors {
				g.Anchors = append(g.Anchors, graphAnchor{Anchor: a, Count: n})
			}
			slices.SortFunc(g.Anchors, func(a, b graphAnchor) int {
				return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Anchor, b.Anchor))
			})
			share := float64(g.Anchors[0].Count) / float64(e.n)
			g.TopAnchorShare = &share
			if top > 0 && len(g.Anchors) > top {
				g.Anchors = g.Anchors[:top]
			}
		}
		rep.Targets = append(rep.Targets, g)
	}
	slices.SortStableFunc(rep.Targets, func(a, b graphTarget) int {
		return cmp.Or(cmp.Compare(a.Inbound, b.Inbound), cmp.Compare(a.URL, b.URL))
	})
	for _, p := range idx.List() {
		if p.URL == "" || p.Status != content.StatusPublished {
			continue
		}
		if e := inbound[p.URL]; e == nil || len(e.sources) == 0 {
			rep.Orphans = append(rep.Orphans, graphPage{Ref: p.Ref.String(), URL: p.URL, Title: p.Title})
		}
	}
	return rep
}

func renderGraphMarkdown(rep *graphReport) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# Internal-link graph\n\nMapping %s · index of %s · %d pages · %d editorial links (%d internal, %d to mapping targets)\n\n",
		rep.Snapshot, rep.SyncedAt, rep.Pages, rep.Links.Editorial, rep.Links.Internal, rep.Links.ToTargets)
	b.WriteString("## Targets, fewest links first\n\n| Target | Main keyword | Links | Pages | Engine | Top anchors |\n|---|---|---:|---:|---:|---|\n")
	for _, t := range rep.Targets {
		anchors := make([]string, 0, len(t.Anchors))
		for _, a := range t.Anchors {
			anchors = append(anchors, fmt.Sprintf("%s (%d)", mdCell(a.Anchor), a.Count))
		}
		note := ""
		if !t.Indexed {
			note = " ⚠ not in the index"
		}
		fmt.Fprintf(&b, "| %s%s | %s | %d | %d | %d | %s |\n", t.URL, note, mdCell(t.MainKeyword), t.Inbound, t.Sources,
			t.Engine, strings.Join(anchors, ", "))
	}
	if len(rep.UnindexedTargets) > 0 {
		b.WriteString("\n## Targets not in the index\n\nNo indexed page has these URLs: the mapping URL is wrong, the page is not published, or its collection is not in links.toml.\n\n")
		for _, u := range rep.UnindexedTargets {
			fmt.Fprintf(&b, "- %s\n", u)
		}
	}
	fmt.Fprintf(&b, "\n## Orphan pages (%d)\n\nNo other indexed page links to these in its editorial text.\n\n", len(rep.Orphans))
	for _, p := range rep.Orphans {
		fmt.Fprintf(&b, "- %s — %s (%s)\n", p.URL, mdCell(p.Title), p.Ref)
	}
	return b.Bytes()
}

// mdCell keeps a value on one table row.
func mdCell(s string) string {
	return strings.NewReplacer("|", `\|`, "\n", " ").Replace(s)
}

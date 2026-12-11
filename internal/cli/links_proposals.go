package cli

// pay links proposals: the review side of the engine. Proposals are listed,
// shown, approved and rejected here, and exported as a review sheet (ILA §6)
// in Markdown, HTML or JSON. A rejection is remembered by paragraph text,
// anchor and target, so the same suggestion is not made again until the
// paragraph changes (plan §5.3).

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"html/template"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/eval"
	"github.com/KLIXPERT-io/interlink/judge"
	"github.com/KLIXPERT-io/interlink/ledger"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/fsatomic"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

func newLinksProposalsCmd(rt *Runtime) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "proposals",
		Short: "List, review, approve, reject and export link proposals",
	}
	cmd.AddCommand(
		newLinksProposalsListCmd(rt),
		newLinksProposalsShowCmd(rt),
		newLinksProposalsDecideCmd(rt, true),
		newLinksProposalsDecideCmd(rt, false),
		newLinksProposalsExportCmd(rt),
	)
	SetHelp(cmd, linksProposalsHelp())
	return cmd
}

func linksProposalsHelp() *Help {
	return &Help{
		Synopsis: []string{
			"pay links proposals list    [--status S]... [--mode basics|optimize] [--band B] [--source REF] [--target URL] [--run ID]",
			"pay links proposals show    <id>",
			"pay links proposals approve <id>... [--note TEXT] [--by NAME]",
			"pay links proposals reject  <id>... [--note TEXT] [--by NAME]",
			"pay links proposals export  [--format md|html|json|gold] [--out FILE] [filters as list]",
		},
		FlagInfo: map[string]FlagInfo{"dir": linksDirInfo},
		Output: OutputSpec{
			Kind:     output.KindOpResult,
			Skeleton: `list: {"count","by_status","proposals":[{"id","status","band","p","priority","rank","source","anchor","target"}]}   show: the proposal   approve/reject: {"changed":[…],"failed":[…]}   export: {"format","out","count"}`,
		},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitNotFound, apierr.ExitValidation, apierr.ExitConfig},
		Examples: []Example{
			{Why: "what waits for review, best first", Cmd: "pay links proposals list --status proposed"},
			{Why: "a review sheet for the SEO team", Cmd: "pay links proposals export --status proposed --format html --out review.html"},
			{Why: "decide", Cmd: "pay links proposals approve lp-3f2a9c01de lp-77b0e1aa20 --by anna && pay links proposals reject lp-0c1d2e3f40 --note 'falscher Kontext' --by anna"},
		},
		Mistakes: []Mistake{
			{Wrong: "Deleting a proposal you do not want.",
				Right: "Reject it: the rejection is remembered and stops the same suggestion in every later cycle."},
			{Wrong: "Approving and expecting the link on the site.",
				Right: "Approval only records the decision; `pay links apply` writes it as a draft and `pay links publish` publishes it."},
			{Wrong: "Parsing the Markdown sheet back in.",
				Right: "Decisions go through approve/reject (scriptable with ids); the JSON export carries every field."},
		},
		SeeAlso: []string{"pay links apply", "pay links basics run", "pay links optimize"},
	}
}

// linksFilterFlags are the list and export filters.
type linksFilterFlags struct {
	dir                        string
	statuses                   []string
	mode, band, source, target string
	run                        string
	limit                      int
}

func (f *linksFilterFlags) bind(cmd *cobra.Command) {
	linksDirFlag(cmd, &f.dir)
	cmd.Flags().StringSliceVar(&f.statuses, "status", nil, "proposed, approved, rejected, drafted, published, verified, stale, reverted (repeatable)")
	cmd.Flags().StringVar(&f.mode, "mode", "", "basics or optimize")
	cmd.Flags().StringVar(&f.band, "band", "", "accept, review, reject or unjudged")
	cmd.Flags().StringVar(&f.source, "source", "", "source page, collection/id")
	cmd.Flags().StringVar(&f.target, "target", "", "target URL")
	cmd.Flags().StringVar(&f.run, "run", "", "the run that made them")
	cmd.Flags().IntVar(&f.limit, "limit", 0, "at most this many (0 = all)")
}

func (f *linksFilterFlags) filter(book *ledger.Book) ([]*ledger.Proposal, error) {
	var sts []ledger.Status
	for _, s := range f.statuses {
		st := ledger.Status(strings.TrimSpace(s))
		if !slices.Contains(ledger.Statuses, st) {
			return nil, apierr.New(apierr.CodeInvalidOption, "--status %q is not a proposal status", s).
				WithHint("one of proposed, approved, rejected, drafted, published, verified, stale, reverted")
		}
		sts = append(sts, st)
	}
	if f.band != "" && !slices.Contains([]judge.Band{judge.Accept, judge.Review, judge.Reject, judge.Unjudged}, judge.Band(f.band)) {
		return nil, apierr.New(apierr.CodeInvalidOption, "--band %q is not a band", f.band).WithHint("accept, review, reject or unjudged")
	}
	target := f.target
	if target != "" {
		target = targetKey(target)
	}
	out := book.List(ledger.Filter{Statuses: sts, Mode: f.mode, Source: f.source, Target: target, Run: f.run})
	if f.band != "" {
		out = slices.DeleteFunc(out, func(p *ledger.Proposal) bool { return string(p.Band()) != f.band })
	}
	if f.limit > 0 && len(out) > f.limit {
		out = out[:f.limit]
	}
	return out, nil
}

// proposalRow is the list view of a proposal.
type proposalRow struct {
	ID       string        `json:"id"`
	Status   ledger.Status `json:"status"`
	Mode     string        `json:"mode"`
	Priority int           `json:"priority"`
	Rank     int           `json:"rank,omitempty"`
	Band     judge.Band    `json:"band"`
	P        *float64      `json:"p,omitempty"`
	Source   string        `json:"source"`
	URL      string        `json:"url,omitempty"`
	Anchor   string        `json:"anchor"`
	Target   string        `json:"target"`
	Derived  bool          `json:"derived,omitempty"`
	Failed   []string      `json:"failed,omitempty"`
}

func rowOf(p *ledger.Proposal) proposalRow {
	r := proposalRow{ID: p.ID, Status: p.Status, Mode: p.Mode, Priority: p.Priority, Rank: p.Rank, Band: p.Band(),
		Source: p.Source.Ref.String(), URL: p.Source.URL, Anchor: p.Anchor, Target: p.Target.URL, Derived: p.Match.Derived}
	if p.Verdict != nil {
		v := p.Verdict.P
		r.P = &v
	}
	for _, c := range p.Failed() {
		r.Failed = append(r.Failed, string(c.Rule))
	}
	return r
}

type proposalList struct {
	Count     int            `json:"count"`
	ByStatus  map[string]int `json:"by_status"`
	Proposals []proposalRow  `json:"proposals"`
}

func newLinksProposalsListCmd(rt *Runtime) *cobra.Command {
	f := &linksFilterFlags{}
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List proposals, best rank first",
		Args:  cobra.NoArgs,
		RunE: runOffline(rt, safety.CmdLinksProposalsList, func(_ context.Context, _ *cobra.Command, d *Deps, _ []string) (*output.Envelope, error) {
			ws, err := openLinksWorkspace(d.RT, f.dir)
			if err != nil {
				return nil, err
			}
			book, err := ws.book()
			if err != nil {
				return nil, err
			}
			ps, err := f.filter(book)
			if err != nil {
				return nil, err
			}
			out := proposalList{Count: len(ps), ByStatus: map[string]int{}, Proposals: []proposalRow{}}
			for _, p := range book.Proposals {
				out.ByStatus[string(p.Status)]++
			}
			for _, p := range ps {
				out.Proposals = append(out.Proposals, rowOf(p))
			}
			return output.New(safety.CmdLinksProposalsList, output.KindOpResult, out), nil
		}),
	}
	f.bind(cmd)
	SetHelp(cmd, linksProposalsHelp())
	return cmd
}

func newLinksProposalsShowCmd(rt *Runtime) *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "show <id>",
		Short: "Show one proposal with its checks, scores, evidence and history",
		Args:  cobra.ExactArgs(1),
		RunE: runOffline(rt, safety.CmdLinksProposalsShow, func(_ context.Context, _ *cobra.Command, d *Deps, args []string) (*output.Envelope, error) {
			ws, err := openLinksWorkspace(d.RT, dir)
			if err != nil {
				return nil, err
			}
			book, err := ws.book()
			if err != nil {
				return nil, err
			}
			p := book.Get(args[0])
			if p == nil {
				return nil, proposalNotFound(ws, args[0])
			}
			return output.New(safety.CmdLinksProposalsShow, output.KindOpResult, p), nil
		}),
	}
	linksDirFlag(cmd, &dir)
	SetHelp(cmd, linksProposalsHelp())
	return cmd
}

func proposalNotFound(ws *linksWorkspace, id string) error {
	return apierr.New(apierr.CodeProposalNotFound, "no proposal %s in %s", id, ws.Dir).
		WithHint("pay links proposals list --dir %s shows the ids", ws.Dir)
}

type decideResult struct {
	Changed []proposalRow      `json:"changed"`
	Failed  []linksWriteFailed `json:"failed"`
}

func newLinksProposalsDecideCmd(rt *Runtime, approve bool) *cobra.Command {
	var dir, note, by string
	verb, command, to := "reject", safety.CmdLinksProposalsReject, ledger.Rejected
	short := "Reject proposals; the rejection is remembered until the paragraph changes"
	if approve {
		verb, command, to = "approve", safety.CmdLinksProposalsApprove, ledger.Approved
		short = "Approve proposals for `pay links apply`"
	}
	cmd := &cobra.Command{
		Use:   verb + " <id>...",
		Short: short,
		Args:  cobra.MinimumNArgs(1),
		RunE: runOffline(rt, command, func(_ context.Context, _ *cobra.Command, d *Deps, args []string) (*output.Envelope, error) {
			ws, err := openLinksWorkspace(d.RT, dir)
			if err != nil {
				return nil, err
			}
			lk, err := ws.lock(command)
			if err != nil {
				return nil, err
			}
			defer lk.release()
			book, err := ws.book()
			if err != nil {
				return nil, err
			}
			who := by
			if who == "" {
				who = d.RT.Env.Get("USER")
			}
			res := decideResult{Changed: []proposalRow{}, Failed: []linksWriteFailed{}}
			for _, id := range args {
				if book.Get(id) == nil {
					return nil, proposalNotFound(ws, id)
				}
			}
			for _, id := range args {
				p, err := book.Move(id, to, who, note, d.RT.Now())
				if err != nil {
					res.Failed = append(res.Failed, linksWriteFailed{ID: id, Code: string(apierr.CodeProposalState), Message: err.Error()})
					continue
				}
				res.Changed = append(res.Changed, rowOf(p))
			}
			if len(res.Changed) > 0 {
				if err := ws.saveBook(book); err != nil {
					return nil, err
				}
			}
			if len(res.Failed) > 0 && len(res.Changed) == 0 {
				return nil, apierr.New(apierr.CodeProposalState, "%s", res.Failed[0].Message).
					WithHint("pay links proposals show <id> shows a proposal's status and history")
			}
			env := output.New(command, output.KindOpResult, res)
			for _, f := range res.Failed {
				env.AddWarning(output.Warning{Code: string(apierr.CodeProposalState), Message: f.Message, Paths: []string{f.ID}})
			}
			return env, nil
		}),
	}
	linksDirFlag(cmd, &dir)
	cmd.Flags().StringVar(&note, "note", "", "why, kept with the decision")
	cmd.Flags().StringVar(&by, "by", "", "who decided (default $USER)")
	SetHelp(cmd, linksProposalsHelp())
	return cmd
}

type exportResult struct {
	Format string `json:"format"`
	Out    string `json:"out,omitempty"`
	Count  int    `json:"count"`
	// Sheet is the rendered sheet when no --out is given.
	Sheet string `json:"sheet,omitempty"`
}

func newLinksProposalsExportCmd(rt *Runtime) *cobra.Command {
	f := &linksFilterFlags{}
	var format, out string
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Write a review sheet (Markdown, HTML or JSON) with every ILA §6 field",
		Long: `The review sheet shows per proposal the source page, the paragraph with the anchor marked,
the target and its main keyword, how the anchor matched, the models' scores, the Search
Console numbers when there are any, every rule check and the status. For a priority-2
proposal it shows the original and the proposed paragraph with the inserted text marked.
The JSON form carries the complete proposals. The gold form writes the decided ones as rows
of a test set for pay links eval: approved and set links are labelled ok, rejected ones
wrong_meaning unless the reviewer's note starts with another label (wrong_target,
not_helpful).`,
		Args: cobra.NoArgs,
		RunE: runOffline(rt, safety.CmdLinksProposalsExport, func(_ context.Context, _ *cobra.Command, d *Deps, _ []string) (*output.Envelope, error) {
			ws, err := openLinksWorkspace(d.RT, f.dir)
			if err != nil {
				return nil, err
			}
			book, err := ws.book()
			if err != nil {
				return nil, err
			}
			ps, err := f.filter(book)
			if err != nil {
				return nil, err
			}
			var sheet []byte
			switch format {
			case "md":
				sheet = renderReviewMarkdown(ps)
			case "html":
				sheet, err = renderReviewHTML(ps)
			case "json":
				sheet, err = json.MarshalIndent(ps, "", "  ")
			case "gold":
				sheet, err = renderGold(ps)
			default:
				return nil, apierr.New(apierr.CodeInvalidOption, "--format %q is not supported", format).WithHint("md, html, json or gold")
			}
			if err != nil {
				return nil, apierr.Wrap(err, apierr.CodeInternal, "render the review sheet")
			}
			res := exportResult{Format: format, Count: len(ps)}
			if out == "" {
				res.Sheet = string(sheet)
			} else {
				if err := fsatomic.Write(out, sheet, 0o644); err != nil {
					return nil, apierr.Wrap(err, apierr.CodeInternal, "write %s", out)
				}
				res.Out = out
			}
			return output.New(safety.CmdLinksProposalsExport, output.KindOpResult, res), nil
		}),
	}
	f.bind(cmd)
	cmd.Flags().StringVar(&format, "format", "md", "md, html, json, or gold (decided proposals as rows for pay links eval)")
	cmd.Flags().StringVar(&out, "out", "", "write the sheet to this file (default: data.sheet)")
	SetHelp(cmd, linksProposalsHelp())
	return cmd
}

// renderGold writes the decided proposals as gold.csv rows.
func renderGold(ps []*ledger.Proposal) ([]byte, error) {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	if err := w.Write(eval.GoldColumns); err != nil {
		return nil, err
	}
	for _, p := range ps {
		label := goldLabel(p)
		if label == "" || p.Source.URL == "" {
			continue
		}
		derived := ""
		if p.Match.Derived {
			derived = "yes"
		}
		if err := w.Write([]string{p.Source.URL, p.Anchor, p.Target.URL, oneLine(marked(p, judge.MarkOpen, judge.MarkClose)),
			"", derived, string(label), p.Note}); err != nil {
			return nil, err
		}
	}
	w.Flush()
	return b.Bytes(), w.Error()
}

// goldLabel is a decided proposal's label; "" for an undecided one.
func goldLabel(p *ledger.Proposal) eval.Label {
	switch p.Status {
	case ledger.Approved, ledger.Drafted, ledger.Published, ledger.Verified:
		return eval.LabelOK
	case ledger.Rejected:
		note := strings.ToLower(strings.TrimSpace(p.Note))
		for _, l := range eval.Labels {
			if l != eval.LabelOK && strings.HasPrefix(note, string(l)) {
				return l
			}
		}
		return eval.LabelWrongMeaning
	}
	return ""
}

// marked returns the paragraph with the anchor wrapped in before/after.
func marked(p *ledger.Proposal, before, after string) string {
	text := p.Original
	if p.Proposed != "" {
		text = p.Proposed
	}
	if p.Span.Start < 0 || p.Span.End > len(text) || p.Span.Start >= p.Span.End {
		return text
	}
	return text[:p.Span.Start] + before + text[p.Span.Start:p.Span.End] + after + text[p.Span.End:]
}

func pct(v float64) string { return fmt.Sprintf("%.0f%%", v*100) }

func renderReviewMarkdown(ps []*ledger.Proposal) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# Link proposals (%d)\n\n", len(ps))
	for _, p := range ps {
		fmt.Fprintf(&b, "## %s · %s · priority %d", p.ID, p.Status, p.Priority)
		if p.Rank > 0 {
			fmt.Fprintf(&b, " · rank %d", p.Rank)
		}
		b.WriteString("\n\n")
		fmt.Fprintf(&b, "- **Source:** %s (%s)\n", orDash(p.Source.URL), p.Source.Ref.String())
		fmt.Fprintf(&b, "- **Target:** %s — %s\n", p.Target.URL, orDash(p.Target.MainKeyword))
		fmt.Fprintf(&b, "- **Anchor:** %s (matched %s via %s", p.Anchor, p.Match.Phrase, p.Match.Via)
		if p.Match.Derived {
			b.WriteString(", derived")
		}
		b.WriteString(")\n")
		if p.Verdict != nil {
			fmt.Fprintf(&b, "- **Judge:** %s, %s", p.Verdict.Band, pct(p.Verdict.P))
			for _, s := range p.Verdict.Scores {
				fmt.Fprintf(&b, "; %s %s %.2f", s.Stage, s.Model, s.Value)
			}
			b.WriteString("\n")
		}
		if e := p.Evidence; e != nil {
			fmt.Fprintf(&b, "- **Search Console** (%s, %s):", e.Source, orDash(e.Period))
			if e.Impressions != nil {
				fmt.Fprintf(&b, " %.0f impressions", *e.Impressions)
			}
			if e.Clicks != nil {
				fmt.Fprintf(&b, ", %.0f clicks", *e.Clicks)
			}
			if e.Position != nil {
				fmt.Fprintf(&b, ", position %.1f", *e.Position)
			}
			b.WriteString("\n")
		}
		if failed := p.Failed(); len(failed) > 0 {
			names := make([]string, len(failed))
			for i, c := range failed {
				names[i] = string(c.Rule)
			}
			fmt.Fprintf(&b, "- **Failed checks:** %s\n", strings.Join(names, ", "))
		}
		b.WriteString("\n")
		if p.Insert != nil {
			fmt.Fprintf(&b, "Original:\n\n> %s\n\nProposed (inserted: _%s_):\n\n> %s\n\n", oneLine(p.Original),
				oneLine(p.Insert.Text), oneLine(marked(p, "**[", "]**")))
		} else {
			fmt.Fprintf(&b, "> %s\n\n", oneLine(marked(p, "**[", "]**")))
		}
		if p.Reviewer != "" || p.Note != "" {
			fmt.Fprintf(&b, "Decision: %s %s\n\n", p.Reviewer, p.Note)
		}
	}
	return b.Bytes()
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func oneLine(s string) string { return strings.ReplaceAll(s, "\n", " ") }

var reviewHTML = template.Must(template.New("review").Funcs(template.FuncMap{
	"pct":   pct,
	"deref": func(f *float64) float64 { return *f },
	"para": func(p *ledger.Proposal) template.HTML {
		text := p.Original
		if p.Proposed != "" {
			text = p.Proposed
		}
		if p.Span.Start < 0 || p.Span.End > len(text) || p.Span.Start >= p.Span.End {
			return template.HTML(template.HTMLEscapeString(text)) //nolint:gosec // escaped
		}
		esc := template.HTMLEscapeString
		return template.HTML(esc(text[:p.Span.Start]) + "<mark>" + esc(text[p.Span.Start:p.Span.End]) + //nolint:gosec // escaped
			"</mark>" + esc(text[p.Span.End:]))
	},
	"failed": func(p *ledger.Proposal) string {
		var names []string
		for _, c := range p.Failed() {
			names = append(names, string(c.Rule))
		}
		return strings.Join(names, ", ")
	},
}).Parse(`<!DOCTYPE html>
<html lang="de"><head><meta charset="utf-8"><title>Link proposals</title>
<style>
body{font:15px/1.5 system-ui,sans-serif;margin:2rem;color:#1b1b1b}
table{border-collapse:collapse;width:100%}th,td{border-bottom:1px solid #ddd;padding:.5rem;vertical-align:top;text-align:left}
th{background:#f4f4f4;position:sticky;top:0}mark{background:#ffe58a;padding:0 .1em}
.id{font-family:ui-monospace,monospace;font-size:13px;white-space:nowrap}.muted{color:#5c5c5c;font-size:13px}
</style></head><body>
<h1>Link proposals ({{len .}})</h1>
<table><thead><tr><th>Proposal</th><th>Source</th><th>Paragraph</th><th>Target</th><th>Judge</th><th>Search Console</th><th>Decision</th></tr></thead><tbody>
{{range .}}<tr>
<td class="id">{{.ID}}<div class="muted">{{.Status}} · P{{.Priority}}{{if .Rank}} · #{{.Rank}}{{end}}</div></td>
<td>{{if .Source.URL}}<a href="{{.Source.URL}}">{{.Source.URL}}</a>{{end}}<div class="muted">{{.Source.Ref.Collection}}/{{.Source.Ref.ID}}{{if .Source.Title}} · {{.Source.Title}}{{end}}</div></td>
<td>{{para .}}{{if .Insert}}<div class="muted">inserted: {{.Insert.Text}}</div>{{end}}<div class="muted">matched “{{.Match.Phrase}}” via {{.Match.Via}}{{if .Match.Derived}} (derived){{end}}</div>{{with failed .}}<div class="muted">failed: {{.}}</div>{{end}}</td>
<td><a href="{{.Target.URL}}">{{.Target.URL}}</a><div class="muted">{{.Target.MainKeyword}}</div></td>
<td>{{with .Verdict}}{{.Band}} {{pct .P}}{{range .Scores}}<div class="muted">{{.Stage}} {{.Model}} {{printf "%.2f" .Value}}</div>{{end}}{{else}}unjudged{{end}}</td>
<td>{{with .Evidence}}{{if .Impressions}}{{printf "%.0f" (deref .Impressions)}} impr.{{end}}<div class="muted">{{.Source}} {{.Period}}</div>{{else}}—{{end}}</td>
<td>{{.Reviewer}} {{.Note}}</td>
</tr>{{end}}
</tbody></table></body></html>
`))

func renderReviewHTML(ps []*ledger.Proposal) ([]byte, error) {
	var b bytes.Buffer
	if err := reviewHTML.Execute(&b, ps); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

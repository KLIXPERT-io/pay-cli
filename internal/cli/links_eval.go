package cli

// pay links eval: measure the judge on the labelled test set (plan §7.5).
// Every configured model answers every item; the report shows precision in
// the accept band, recall, the review workload, the good links lost and the
// time and cost per 1,000 candidates. --calibrate searches the thresholds
// that keep precision at the bar with the most automatic recall, and --write
// stores them in links.toml.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/eval"
	"github.com/KLIXPERT-io/interlink/judge"
	"github.com/KLIXPERT-io/interlink/mapping"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/fsatomic"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

type linksEvalFlags struct {
	dir, gold     string
	calibrate     bool
	write, cached bool
	minPrecision  float64
}

type evalResult struct {
	Gold      string            `json:"gold"`
	Items     int               `json:"items"`
	Positives int               `json:"positives"`
	Report    eval.Report       `json:"report"`
	Table     string            `json:"table"`
	Written   *judge.Thresholds `json:"written,omitempty"`
}

func newLinksEvalCmd(rt *Runtime) *cobra.Command {
	f := &linksEvalFlags{}
	cmd := &cobra.Command{
		Use:   "eval",
		Short: "Measure the models and thresholds on the labelled test set",
		Long: `Reads the labelled test set (gold.csv: source_url, anchor, target_url, context, label,
and optionally profile, derived, note) and asks every configured model about every item.
The report shows, for the thresholds in links.toml (and with --calibrate for the best
thresholds found):

  PRECISION  share of the accept band labelled ok — automatic publishing needs ≥ 0.97
  RECALL     share of good links not rejected (accepted, or left for review)
  AUTO       share of good links accepted without a person
  REVIEW     share of all candidates left to the editors
  LOST OK    good links rejected for good
  S/1000, USD/1000  model time and cost per 1,000 candidates through the cascade

Measure with an empty cache (the default): cached answers take no time and cost nothing.
Labels: ok, wrong_meaning, wrong_target, not_helpful. pay links proposals export --format
gold turns reviewed proposals into rows for this file.`,
		Args: cobra.NoArgs,
		RunE: runOffline(rt, safety.CmdLinksEval, func(ctx context.Context, _ *cobra.Command, d *Deps, _ []string) (*output.Envelope, error) {
			return runLinksEval(ctx, d, f)
		}),
	}
	linksDirFlag(cmd, &f.dir)
	cmd.Flags().StringVar(&f.gold, "gold", "", "the test set (default: gold in links.toml)")
	cmd.Flags().BoolVar(&f.calibrate, "calibrate", false, "also search the thresholds that meet --min-precision with the most automatic recall")
	cmd.Flags().BoolVar(&f.write, "write", false, "store the calibrated thresholds in links.toml (needs --calibrate)")
	cmd.Flags().BoolVar(&f.cached, "cached", false, "use the model cache (faster and free, but time and cost are not measured)")
	cmd.Flags().Float64Var(&f.minPrecision, "min-precision", eval.DefaultMinPrecision, "the precision the accept band must reach")
	SetHelp(cmd, &Help{
		Synopsis: []string{"pay links eval [--gold FILE] [--calibrate [--write]] [--min-precision 0.97] [--cached] [--dir DIR]"},
		FlagInfo: map[string]FlagInfo{"dir": linksDirInfo,
			"write": {Note: "rewrites only the [thresholds] section of links.toml"}},
		Output: OutputSpec{Kind: output.KindOpResult,
			Skeleton: `{"gold","items","positives","report":{"min_precision","rows":[{"backends","thresholds","calibrated","metrics":{…}}]},"table","written"}`},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitAuth, apierr.ExitThrottled, apierr.ExitValidation,
			apierr.ExitNetwork, apierr.ExitConfig, apierr.ExitCapability},
		Examples: []Example{
			{Why: "how good is the current setup?", Cmd: "pay links eval"},
			{Why: "find and store thresholds", Cmd: "pay links eval --calibrate --write"},
			{Why: "the table only", Cmd: "pay links eval --calibrate --path .table --output raw"},
		},
		Mistakes: []Mistake{
			{Wrong: "Calibrating on a few dozen items.",
				Right: "Use 300+ labelled candidates (plan §7.5), with the hard cases: same phrase, different meaning."},
			{Wrong: "Measuring speed with --cached.",
				Right: "Cached answers take no time; measure with the default empty cache."},
			{Wrong: "Changing a model without measuring again.",
				Right: "Thresholds belong to models: after a model change run eval --calibrate --write again."},
		},
		SeeAlso: []string{"pay links models check", "pay links proposals export"},
	})
	return cmd
}

func runLinksEval(ctx context.Context, d *Deps, f *linksEvalFlags) (*output.Envelope, error) {
	ws, err := openLinksWorkspace(d.RT, f.dir)
	if err != nil {
		return nil, err
	}
	if f.write && !f.calibrate {
		return nil, apierr.New(apierr.CodeInvalidOption, "--write stores calibrated thresholds and needs --calibrate").
			WithHint("pay links eval --calibrate --write")
	}
	gold := f.gold
	if gold == "" {
		gold = ws.Cfg.Gold
	}
	if gold == "" {
		return nil, apierr.New(apierr.CodeNoInput, "no test set: pass --gold or set gold in links.toml").
			WithHint("label 300+ candidates in a gold.csv; pay links proposals export --format gold starts one from reviewed proposals")
	}
	var items []eval.Item
	if err := ws.readInput(gold, eval.Fix, func(r io.Reader) ([]mapping.Issue, error) {
		x, issues, err := eval.ReadGold(r)
		items = x
		return issues, err
	}); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, apierr.New(apierr.CodeNoInput, "%s has no labelled rows", ws.file(gold))
	}
	eng, err := ws.engine(nil, nil)
	if err != nil {
		return nil, err
	}
	var missing []apierr.Failure
	for i := range items {
		it := &items[i]
		if strings.TrimSpace(it.Profile) != "" {
			continue
		}
		u, err := mapping.CanonicalURL(it.TargetURL)
		tgt := eng.targets[u]
		if err != nil || tgt == nil {
			missing = append(missing, apierr.Failure{ID: it.Row, Code: "unknown_target",
				Message: fmt.Sprintf("row %d: %s is not a target of the mapping, and the row has no profile", it.Row, it.TargetURL)})
			continue
		}
		it.Profile = judge.Profile(*tgt, eng.pages[u])
	}
	if len(missing) > 0 {
		return nil, apierr.New(apierr.CodeLinksInputInvalid, "%d row(s) of %s name a target the mapping does not have", len(missing),
			ws.file(gold)).WithHint("fill the profile column for them, or add the targets to the mapping").WithFailures(missing...)
	}
	set, err := ws.models()
	if err != nil {
		return nil, err
	}
	if set.Reranker == nil && set.Decider == nil {
		return nil, apierr.New(apierr.CodeModelUnsupported, "eval measures the judge, and links.toml configures no reranker and no decider").
			WithHint("set [models] server and reranker (and decider) in links.toml")
	}
	var cache judge.Cache = judge.NewMemCache()
	if f.cached {
		mc, err := ws.cache()
		if err != nil {
			return nil, err
		}
		cache = mc
		defer func() { _ = ws.saveCache(mc) }()
	}
	j := ws.judgeFor(set, cache)
	results, metrics, err := eval.Run(ctx, j, items, d.RT.Now)
	if err != nil {
		return nil, modelError("judge", err)
	}
	report := eval.Report{MinPrecision: f.minPrecision}
	report.Add(eval.Row{Backends: eval.Backends(j), Thresholds: j.Thresholds(), Metrics: metrics})
	res := &evalResult{Gold: ws.file(gold), Items: metrics.N, Positives: metrics.Positives}
	var calibrated *eval.Row
	if f.calibrate {
		row := eval.Evaluate(j, results, metrics.Spend, f.minPrecision)
		report.Add(row)
		calibrated = &row
	}
	res.Report = report
	var tbl bytes.Buffer
	if err := report.WriteTable(&tbl); err != nil {
		return nil, apierr.Wrap(err, apierr.CodeInternal, "render the eval table")
	}
	res.Table = tbl.String()
	env := output.New(safety.CmdLinksEval, output.KindOpResult, res)
	if f.calibrate && !calibrated.Calibrated {
		env.AddWarning(output.Warning{Code: "links_not_calibrated",
			Message: fmt.Sprintf("no thresholds reach precision %.2f on this test set with these models", f.minPrecision),
			Hint:    "label more items, try a stronger decider, or keep publish = \"manual\""})
	}
	if f.write && calibrated.Calibrated && !d.cfg().DryRun {
		measured := fmt.Sprintf("%s, %d items, %s, %s", gold, metrics.N, eval.Backends(j), d.RT.Now().UTC().Format("2006-01-02"))
		if err := ws.writeThresholds(calibrated.Thresholds, measured); err != nil {
			return nil, err
		}
		t := calibrated.Thresholds
		res.Written = &t
	}
	if len(items) < 300 {
		env.AddWarning(output.Warning{Code: "links_gold_small",
			Message: fmt.Sprintf("the test set has %d items; thresholds from fewer than 300 are rough", len(items))})
	}
	return env, nil
}

var reTOMLSection = regexp.MustCompile(`(?m)^\s*\[`)

// writeThresholds replaces the [thresholds] section of links.toml (or appends
// one), leaving the rest of the file, comments included, as it is.
func (ws *linksWorkspace) writeThresholds(t judge.Thresholds, measured string) error {
	path := ws.configPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		return apierr.Wrap(err, apierr.CodeInternal, "read %s", path)
	}
	section := fmt.Sprintf("[thresholds]\n# Calibrated by pay links eval; measure again after a model change.\nhi = %.2f\nlo = %.2f\ndec = %.2f\nderived_margin = %.2f\nmeasured_with = %q\n",
		t.Hi, t.Lo, t.Dec, t.DerivedMargin, measured)
	text := string(raw)
	start := regexp.MustCompile(`(?m)^\s*\[thresholds\]\s*$`).FindStringIndex(text)
	if start == nil {
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += "\n" + section
	} else {
		end := len(text)
		if loc := reTOMLSection.FindStringIndex(text[start[1]:]); loc != nil {
			end = start[1] + loc[0]
		}
		text = text[:start[0]] + section + "\n" + strings.TrimLeft(text[end:], "\n")
	}
	if err := fsatomic.Write(path, []byte(text), 0o644); err != nil {
		return apierr.Wrap(err, apierr.CodeInternal, "write %s", path)
	}
	return nil
}

package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/mapping"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/fsatomic"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

// `pay links` is the internal-link engine. The logic lives in the
// github.com/KLIXPERT-io/interlink module, which does no I/O against a CMS;
// this file is the CLI around it. The engine's plan (docs/PLAN.md there) puts
// all of its commands here, because pay already has what surrounds the
// matching: the Payload client, Lexical, backups, the audit log and the
// envelope.
//
// The first family is the keyword mapping: the list that assigns each target
// page its keywords and link variants. The SEO team keeps it in a spreadsheet
// and exports it as CSV (docs/INPUT-FORMATS.md in interlink); an accepted
// mapping is stored as a snapshot whose id is derived from its content. Every
// verb is L0 and runs with no profile, no credential and no network.

func init() { Register(newLinksCmd) }

func newLinksCmd(rt *Runtime) *cobra.Command {
	cmd := &cobra.Command{
		GroupID: GroupOther,
		Use:     "links",
		Short:   "Internal links: propose, review, write and maintain links from the keyword mapping",
		Long: `The internal-link engine links phrases that already exist in the editorial text to the
page the keyword mapping assigns them to. Its logic is the interlink module
(github.com/KLIXPERT-io/interlink); these commands are the CLI around it.

Rules find the phrases; models only judge whether the meaning fits in context; every
write goes through pay's update path as a draft, with a backup and an audit record, and
publishing is a separate approval. The engine records every link it sets and never
touches links written by editors.

A workspace (pay links init) holds links.toml, the mapping CSV and the engine's state.
The flow: index sync → basics run (or optimize) → proposals approve → apply → publish →
verify.`,
	}
	cmd.AddCommand(
		newLinksMappingCmd(rt),
		newLinksInitCmd(rt),
		newLinksIndexCmd(rt),
		newLinksGraphCmd(rt),
		newLinksBasicsCmd(rt),
		newLinksOptimizeCmd(rt),
		newLinksProposalsCmd(rt),
		newLinksApplyCmd(rt),
		newLinksPublishCmd(rt),
		newLinksRevertCmd(rt),
		newLinksVerifyCmd(rt),
		newLinksEvalCmd(rt),
		newLinksModelsCmd(rt),
	)
	SetHelp(cmd, linksFamilyHelp())
	return cmd
}

func newLinksMappingCmd(rt *Runtime) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mapping",
		Short: "Check, import, compare and look up the keyword mapping",
		Long: `The keyword mapping assigns each target page its main keyword, further keywords,
link variants and cluster. It is a CSV exported from a spreadsheet, one row per page,
with the columns url, main_keyword, keywords, link_variants, never_anchor, protected,
cluster, role, priority, language, market, status, id and notes. Several phrases in
one cell are separated by | or a line break.

An imported mapping is a snapshot: a JSON file whose id (km-…) is derived from its
content, so importing the same sheet twice gives the same id. Phrases are compared
the way a German reader would: case, umlauts (ä = ae), hyphens and compounds
(Sardinien-Urlaub = Sardinienurlaub), inflection and word order make no difference.`,
	}
	cmd.AddCommand(
		newLinksMappingValidateCmd(rt),
		newLinksMappingImportCmd(rt),
		newLinksMappingDiffCmd(rt),
		newLinksMappingShowCmd(rt),
	)
	SetHelp(cmd, linksMappingFamilyHelp())
	return cmd
}

// linksFamilyHelp is the help of `pay links` itself: the whole flow.
func linksFamilyHelp() *Help {
	return &Help{
		Synopsis: []string{
			"pay links init [--collections a,b]            create the workspace (links.toml)",
			"pay links mapping validate|import|diff|show   the keyword mapping",
			"pay links index sync [--full]                 read the site's editorial text and links",
			"pay links graph report                        links per target, orphans, anchors",
			"pay links basics run [--auto]                 one cycle: propose (or apply) links",
			"pay links optimize --target <url|keyword>     a campaign for one target page",
			"pay links proposals list|show|approve|reject|export",
			"pay links apply|publish|revert <id>...        write, publish, take back (drafts first)",
			"pay links verify [--live]                     check the engine's links and the targets",
			"pay links eval [--calibrate]                  measure models and thresholds on the test set",
			"pay links models check                        are the model backends up",
		},
		Output: OutputSpec{Kind: output.KindOpResult, Skeleton: `see each subcommand`},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitAuth, apierr.ExitThrottled, apierr.ExitNotFound,
			apierr.ExitValidation, apierr.ExitNetwork, apierr.ExitPartial, apierr.ExitAccessDenied, apierr.ExitConfig,
			apierr.ExitCapability, apierr.ExitConfirmationRequired},
		Examples: []Example{
			{Why: "set up a workspace and read the site", Cmd: "pay links init --project demo --collections pages,posts && pay links index sync"},
			{Why: "a nightly cycle that only proposes", Cmd: "pay links basics run"},
			{Why: "review, write as drafts, publish", Cmd: "pay links proposals export --status proposed --format html --out review.html"},
		},
		Mistakes: []Mistake{
			{Wrong: "Editing links.toml thresholds by feel.",
				Right: "Measure: `pay links eval --calibrate` picks thresholds from the labelled test set."},
			{Wrong: "Switching on publish = \"auto\" before measuring.",
				Right: "Run proposal-only cycles and check the precision in the accept band first (plan: ≥ 0.97 over 4 weeks)."},
			{Wrong: "Deleting an engine link in the admin.",
				Right: "Use `pay links revert <id>`: the ledger then knows the link is gone and never sets it again by itself."},
		},
		SeeAlso: []string{"pay links init --help", "pay links basics run --help"},
	}
}

// linksMappingExitCodes: the mapping verbs fail only on their input.
var linksMappingExitCodes = []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitValidation}

// mappingMistakes are the three errors every verb of the family invites.
var mappingMistakes = []Mistake{
	{Wrong: "Marking the main keyword in bold in the sheet.",
		Right: "A CSV export drops formatting; put the main keyword in the main_keyword column."},
	{Wrong: "Listing every spelling of a keyword (Sardinien-Urlaub, Sardinienurlaub, Urlaub Sardinien).",
		Right: "Case, umlauts, hyphens, compounds, inflection and word order are recognised; put a phrase in link_variants only when it really is a different phrase."},
	{Wrong: "Reading data.issues[].message to decide what to do.",
		Right: "Branch on the code (keyword_conflict, url_has_query, …); every issue carries its fix, and error.failures[].id is the spreadsheet row."},
}

func linksMappingFamilyHelp() *Help {
	return &Help{
		Synopsis: []string{
			"pay links mapping validate <mapping.csv> [--language de|en] [--market M]",
			"pay links mapping import   <mapping.csv> --out <snapshot.json> [--language de|en] [--project P]",
			"pay links mapping diff     <old> <new>   (each a snapshot .json or a mapping .csv)",
			"pay links mapping show     <snapshot.json|mapping.csv> <url|/path|keyword>",
		},
		Output: OutputSpec{
			Kind:     output.KindOpResult,
			Skeleton: `validate/import: {"file","snapshot_id","targets","errors","warnings","by_code","issues"}   diff: {"from","to","added","removed","changed","unchanged"}   show: {"snapshot_id","query","ambiguous","matches"}`,
		},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitNotFound, apierr.ExitValidation},
		Examples: []Example{
			{Why: "check a sheet exported as CSV (File → Download → Comma-separated values)",
				Cmd: "pay links mapping validate mapping.csv --language de"},
			{Why: "store it as a versioned snapshot; refused while it has errors",
				Cmd: "pay links mapping import mapping.csv --language de --out snapshots/latest.json"},
			{Why: "what changed in a new export?",
				Cmd: "pay links mapping diff snapshots/latest.json mapping.csv --language de"},
			{Why: "which page owns a keyword?",
				Cmd: "pay links mapping show snapshots/latest.json 'Urlaub auf Sardinien'"},
		},
		Mistakes: mappingMistakes,
		SeeAlso: []string{
			"pay links mapping validate --help   # every issue code and its fix",
		},
	}
}

// ---------------------------------------------------------------------------
// shared plumbing
// ---------------------------------------------------------------------------

// linksMappingFlags are what a CSV leaves open.
type linksMappingFlags struct {
	language, market, project string
}

var mappingLanguages = []string{"de", "en"}

func (f *linksMappingFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.language, "language", "", "language of rows whose language cell is empty: de or en")
	cmd.Flags().StringVar(&f.market, "market", "", "market of rows whose market cell is empty, e.g. AT, DE, CH")
}

func (f *linksMappingFlags) flagInfo() map[string]FlagInfo {
	return map[string]FlagInfo{
		"language": {Values: mappingLanguages, Note: "a row's own language cell wins; a row with neither is the error missing_language"},
		"market":   {Note: "free text stored with each target; phrases conflict only within one language and market"},
	}
}

func (f *linksMappingFlags) options(rt *Runtime, path string) mapping.Options {
	return mapping.Options{
		Language: f.language,
		Market:   f.market,
		Project:  f.project,
		Source:   filepath.Base(path),
		Now:      rt.Now(),
	}
}

// mappingIssue is one finding of the importer together with its fix.
type mappingIssue struct {
	mapping.Issue
	Fix string `json:"fix"`
}

// mappingReport is the data of validate and import.
type mappingReport struct {
	File       string         `json:"file"`
	SnapshotID string         `json:"snapshot_id"`
	Targets    int            `json:"targets"`
	Errors     int            `json:"errors"`
	Warnings   int            `json:"warnings"`
	ByCode     map[string]int `json:"by_code"`
	Issues     []mappingIssue `json:"issues"`
	Out        string         `json:"out,omitempty"`
	// ContentHash is the full hash the id is cut from. It is not called
	// "hash": pay masks that key everywhere, as Payload's password hash.
	ContentHash string `json:"content_hash,omitempty"`
}

func newMappingReport(path string, s *mapping.Snapshot, issues []mapping.Issue) mappingReport {
	nerr, nwarn := mapping.Count(issues)
	r := mappingReport{
		File:       path,
		SnapshotID: s.ID,
		Targets:    len(s.Targets),
		Errors:     nerr,
		Warnings:   nwarn,
		ByCode:     map[string]int{},
		Issues:     make([]mappingIssue, 0, len(issues)),
	}
	for _, is := range issues {
		r.ByCode[is.Code]++
		r.Issues = append(r.Issues, mappingIssue{Issue: is, Fix: mapping.Fix(is.Code)})
	}
	return r
}

// readMappingFile reads a mapping or snapshot file.
func readMappingFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, apierr.Wrap(err, apierr.CodeFileMissing, "%s could not be read", path).
			WithHint("pass the path of an existing file")
	}
	return b, nil
}

// readMappingCSV imports a CSV and returns every issue. It does not refuse a
// mapping with errors: validate reports them, the other verbs refuse.
func readMappingCSV(rt *Runtime, path string, f *linksMappingFlags) (*mapping.Snapshot, []mapping.Issue, error) {
	raw, err := readMappingFile(path)
	if err != nil {
		return nil, nil, err
	}
	s, issues, err := mapping.Import(bytes.NewReader(raw), f.options(rt, path))
	if err != nil {
		return nil, nil, apierr.New(apierr.CodeMappingInvalid, "%s is not a readable CSV file: %s", path, err.Error()).
			WithHint("export the sheet as CSV (File → Download → Comma-separated values) and pass that file")
	}
	return s, issues, nil
}

// usableMapping loads one side of diff or show: a snapshot (.json), or a CSV
// that has no errors. A CSV's warnings become envelope warnings.
func usableMapping(rt *Runtime, path string, f *linksMappingFlags) (*mapping.Snapshot, error) {
	if strings.EqualFold(filepath.Ext(path), ".json") {
		raw, err := readMappingFile(path)
		if err != nil {
			return nil, err
		}
		s, err := mapping.Decode(bytes.NewReader(raw))
		if err != nil {
			return nil, apierr.New(apierr.CodeMappingInvalid, "%s is not a usable snapshot: %s", path, err.Error()).
				WithHint("snapshots are written by `pay links mapping import` and must not be edited by hand; import the CSV again")
		}
		return s, nil
	}
	s, issues, err := readMappingCSV(rt, path, f)
	if err != nil {
		return nil, err
	}
	rt.Warn(mappingWarnings(path, issues)...)
	if mapping.HasErrors(issues) {
		return nil, mappingInvalid(path, issues)
	}
	return s, nil
}

// mappingInvalid is the error for a CSV with errors. Each error is one
// failure whose id is its spreadsheet row (0 = the file as a whole).
func mappingInvalid(path string, issues []mapping.Issue) error {
	nerr, nwarn := mapping.Count(issues)
	failures := make([]apierr.Failure, 0, nerr)
	for _, is := range issues {
		if is.Severity != mapping.Error {
			continue
		}
		msg := is.Message
		if fix := mapping.Fix(is.Code); fix != "" {
			msg += "; fix: " + fix
		}
		failures = append(failures, apierr.Failure{
			ID:      is.Row,
			Code:    apierr.Code(is.Code),
			Message: msg,
			Fields:  mappingFields(is),
		})
	}
	text := fmt.Sprintf("%s has %d %s", filepath.Base(path), nerr, pluralWord(nerr, "error", "errors"))
	if nwarn > 0 {
		text += fmt.Sprintf(" (and %d %s, which do not block)", nwarn, pluralWord(nwarn, "warning", "warnings"))
	}
	return apierr.New(apierr.CodeMappingInvalid, "%s; the mapping cannot be used until the errors are fixed", text).
		WithHint("error.failures lists the errors: id is the spreadsheet row (the header is row 1, 0 is the whole file). "+
			"Fix them in the sheet, export it again and run `pay links mapping validate %s`", path).
		WithFailures(failures...)
}

// mappingFields names the cell of an issue, so the row and the column point
// at it together.
func mappingFields(is mapping.Issue) []apierr.Field {
	if is.Column == "" {
		return []apierr.Field{}
	}
	f := apierr.Field{Path: is.Column, Message: is.Value}
	if len(is.RelatedRows) > 0 {
		rows := make([]string, len(is.RelatedRows))
		for i, r := range is.RelatedRows {
			rows[i] = strconv.Itoa(r)
		}
		f.Label = "rows " + strings.Join(rows, ", ")
	}
	return []apierr.Field{f}
}

// mappingWarnings groups the warnings of a CSV into one envelope warning per
// code, with the rows it occurred in (capped so a long sheet cannot flood the
// envelope).
func mappingWarnings(path string, issues []mapping.Issue) []output.Warning {
	const maxRows = 20
	byCode := map[string][]mapping.Issue{}
	var order []string
	for _, is := range issues {
		if is.Severity != mapping.Warning {
			continue
		}
		if _, seen := byCode[is.Code]; !seen {
			order = append(order, is.Code)
		}
		byCode[is.Code] = append(byCode[is.Code], is)
	}
	out := make([]output.Warning, 0, len(order))
	for _, code := range order {
		list := byCode[code]
		msg := filepath.Base(path) + ": " + list[0].Message
		if len(list) > 1 {
			msg = fmt.Sprintf("%s: %d occurrences; first: %s", filepath.Base(path), len(list), list[0].Message)
		}
		var rows []string
		for i, is := range list {
			if i == maxRows {
				rows = append(rows, fmt.Sprintf("… and %d more", len(list)-maxRows))
				break
			}
			if is.Row > 0 {
				rows = append(rows, "row "+strconv.Itoa(is.Row))
			}
		}
		out = append(out, output.Warning{
			Code:    "mapping_" + code,
			Message: msg,
			Paths:   dedupe(rows),
			Hint:    mapping.Fix(code),
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// pay links mapping validate
// ---------------------------------------------------------------------------

func newLinksMappingValidateCmd(rt *Runtime) *cobra.Command {
	var f linksMappingFlags
	cmd := &cobra.Command{
		Use:   "validate <mapping.csv>",
		Short: "Check a mapping CSV and list every problem by spreadsheet row",
		Long: `Checks a mapping CSV without writing anything.

Errors make the mapping unusable, because a link could go to the wrong page: the
command fails with mapping_invalid (exit 5) and error.failures lists them. Warnings
break a team rule or look doubtful; they do not block, and data.issues lists them.
Row numbers are spreadsheet rows: the header is row 1.`,
		Args: exactArgs(1, "pay links mapping validate <mapping.csv>"),
	}
	f.bind(cmd)

	cmd.RunE = runOffline(rt, safety.CmdLinksMappingValidate, func(_ context.Context, _ *cobra.Command, d *Deps, args []string) (*output.Envelope, error) {
		s, issues, err := readMappingCSV(d.RT, args[0], &f)
		if err != nil {
			return nil, err
		}
		if mapping.HasErrors(issues) {
			d.RT.Warn(mappingWarnings(args[0], issues)...)
			return nil, mappingInvalid(args[0], issues)
		}
		return output.New(safety.CmdLinksMappingValidate, output.KindOpResult, newMappingReport(args[0], s, issues)), nil
	})

	SetHelp(cmd, &Help{
		Synopsis: []string{"pay links mapping validate <mapping.csv> [--language de|en] [--market M]"},
		Args: []ArgSpec{
			{Name: "mapping.csv", Required: true, Type: "path", Example: "mapping.csv  (a sheet exported as CSV)"},
		},
		FlagInfo: f.flagInfo(),
		Output: OutputSpec{
			Kind:     output.KindOpResult,
			Skeleton: `{"file":"mapping.csv","snapshot_id":"km-4dcd4fb9f4b3","targets":5,"errors":0,"warnings":1,"by_code":{"keyword_overlap":1},"issues":[{"severity":"warning","code":"keyword_overlap","row":3,"column":"keywords","value":"…","message":"…","related_rows":[2,3],"fix":"…"}]}`,
		},
		ExitCodes: linksMappingExitCodes,
		Notes:     mappingCodeNotes(),
		Examples: []Example{
			{Why: "check a sheet; the language column may be empty when --language is given",
				Cmd: "pay links mapping validate mapping.csv --language de --market AT"},
			{Why: "just the counts per code",
				Cmd: "pay links mapping validate mapping.csv --language de --path .by_code"},
			{Why: "the rows of a mapping that does not pass",
				Cmd: "pay links mapping validate mapping.csv --language de | jq '.error.failures[] | {row: .id, code, message}'"},
		},
		Mistakes: mappingMistakes,
		SeeAlso:  []string{"pay links mapping import <mapping.csv> --out <snapshot.json>"},
	})
	return cmd
}

// mappingCodeNotes lists the issue codes for help. Their fixes are in the
// output itself (data.issues[].fix, error.failures[].message).
func mappingCodeNotes() []string {
	return []string{
		"Every issue carries its fix. Issue codes: " + strings.Join(mapping.Codes(), ", ") + ".",
		"The sheet format and every code: docs/INPUT-FORMATS.md in github.com/KLIXPERT-io/interlink.",
	}
}

// ---------------------------------------------------------------------------
// pay links mapping import
// ---------------------------------------------------------------------------

func newLinksMappingImportCmd(rt *Runtime) *cobra.Command {
	var f linksMappingFlags
	var out string
	cmd := &cobra.Command{
		Use:   "import <mapping.csv> --out <snapshot.json>",
		Short: "Check a mapping CSV and, if it has no errors, write it as a snapshot",
		Long: `Checks a mapping CSV like validate and writes it as a snapshot: a JSON file whose
id (km-…) is derived from the targets, so the same sheet always gives the same id,
whatever the row order, the order of phrases in a cell or the notes. A file with
errors is refused and nothing is written (mapping_invalid, exit 5); warnings do not
block. The directory of --out is created if it is missing.`,
		Args: exactArgs(1, "pay links mapping import <mapping.csv> --out <snapshot.json>"),
	}
	f.bind(cmd)
	cmd.Flags().StringVar(&f.project, "project", "", "project name stored in the snapshot")
	cmd.Flags().StringVar(&out, "out", "", "where to write the snapshot JSON (required)")

	cmd.RunE = runOffline(rt, safety.CmdLinksMappingImport, func(_ context.Context, _ *cobra.Command, d *Deps, args []string) (*output.Envelope, error) {
		if out == "" {
			return nil, apierr.New(apierr.CodeInvalidArgs, "pay links mapping import needs --out").
				WithHint("name the snapshot file: --out snapshots/latest.json")
		}
		s, issues, err := readMappingCSV(d.RT, args[0], &f)
		if err != nil {
			return nil, err
		}
		if mapping.HasErrors(issues) {
			d.RT.Warn(mappingWarnings(args[0], issues)...)
			return nil, mappingInvalid(args[0], issues)
		}
		var buf bytes.Buffer
		if err := mapping.Encode(&buf, s); err != nil {
			return nil, apierr.Wrap(err, apierr.CodeInternal, "the snapshot could not be encoded")
		}
		// fsatomic creates a missing directory of --out.
		if err := fsatomic.Write(out, buf.Bytes(), 0o644); err != nil {
			return nil, apierr.Wrap(err, apierr.CodeInternal, "%s could not be written", out).
				WithHint("choose an --out path in a writable directory")
		}
		r := newMappingReport(args[0], s, issues)
		r.Out, r.ContentHash = out, s.Hash
		return output.New(safety.CmdLinksMappingImport, output.KindOpResult, r), nil
	})

	info := f.flagInfo()
	info["out"] = FlagInfo{Grammar: "PATH", Note: "overwritten if it exists; written atomically, so a reader never sees half a snapshot"}
	info["project"] = FlagInfo{Note: "stored in the snapshot for people reading it; not part of the id"}
	SetHelp(cmd, &Help{
		Synopsis: []string{"pay links mapping import <mapping.csv> --out <snapshot.json> [--language de|en] [--market M] [--project P]"},
		Args: []ArgSpec{
			{Name: "mapping.csv", Required: true, Type: "path", Example: "mapping.csv  (a sheet exported as CSV)"},
		},
		FlagInfo: info,
		Output: OutputSpec{
			Kind:     output.KindOpResult,
			Skeleton: `{"file":"mapping.csv","snapshot_id":"km-4dcd4fb9f4b3","targets":5,"errors":0,"warnings":0,"by_code":{},"issues":[],"out":"snapshots/latest.json","content_hash":"4dcd4fb9f4b3…"}`,
		},
		ExitCodes: linksMappingExitCodes,
		Examples: []Example{
			{Why: "import the current sheet",
				Cmd: "pay links mapping import mapping.csv --language de --project demo --out snapshots/latest.json"},
			{Why: "keep every version, named by its id",
				Cmd: "pay links mapping import mapping.csv --language de --out snapshots/new.json --path .snapshot_id"},
			{Why: "check first, then import",
				Cmd: "pay links mapping validate mapping.csv --language de && pay links mapping import mapping.csv --language de --out snapshots/latest.json"},
		},
		Mistakes: []Mistake{
			{Wrong: "Editing a snapshot JSON by hand.",
				Right: "Its id is a hash of its content, and a changed snapshot is refused (mapping_invalid). Change the sheet and import again."},
			{Wrong: "Expecting a new id after re-sorting the sheet or editing notes.",
				Right: "The id covers only what affects linking; row order, phrase order in a cell and notes do not change it."},
			mappingMistakes[0],
		},
		SeeAlso: []string{"pay links mapping diff <old> <new>"},
	})
	return cmd
}

// ---------------------------------------------------------------------------
// pay links mapping diff
// ---------------------------------------------------------------------------

func newLinksMappingDiffCmd(rt *Runtime) *cobra.Command {
	var f linksMappingFlags
	cmd := &cobra.Command{
		Use:   "diff <old> <new>",
		Short: "Show which targets changed between two mappings (snapshot JSON or CSV)",
		Long: `Compares two mappings by target URL. Each side is a snapshot (.json) or a mapping
CSV, so the last snapshot can be compared with a fresh sheet export directly; a CSV
with errors is refused. Phrase lists compare as sets, so reordering a cell is not a
change, and notes are not compared.`,
		Args: exactArgs(2, "pay links mapping diff <old> <new>"),
	}
	f.bind(cmd)

	cmd.RunE = runOffline(rt, safety.CmdLinksMappingDiff, func(_ context.Context, _ *cobra.Command, d *Deps, args []string) (*output.Envelope, error) {
		old, err := usableMapping(d.RT, args[0], &f)
		if err != nil {
			return nil, err
		}
		cur, err := usableMapping(d.RT, args[1], &f)
		if err != nil {
			return nil, err
		}
		return output.New(safety.CmdLinksMappingDiff, output.KindOpResult, mapping.Compare(old, cur)), nil
	})

	SetHelp(cmd, &Help{
		Synopsis: []string{"pay links mapping diff <old> <new> [--language de|en] [--market M]"},
		Args: []ArgSpec{
			{Name: "old", Required: true, Type: "path", Example: "snapshots/latest.json"},
			{Name: "new", Required: true, Type: "path", Example: "mapping.csv"},
		},
		FlagInfo: f.flagInfo(),
		Output: OutputSpec{
			Kind:     output.KindOpResult,
			Skeleton: `{"from":"km-…","to":"km-…","added":["https://…"],"removed":[],"changed":[{"url":"https://…","fields":[{"field":"keywords","added":["…"],"removed":["…"]}]}],"unchanged":3}`,
		},
		ExitCodes: linksMappingExitCodes,
		Notes:     []string{"--language and --market apply to a CSV side only; a snapshot carries its own."},
		Examples: []Example{
			{Why: "the last snapshot against a fresh export",
				Cmd: "pay links mapping diff snapshots/latest.json mapping.csv --language de"},
			{Why: "two snapshots",
				Cmd: "pay links mapping diff snapshots/2026-11.json snapshots/latest.json"},
			{Why: "only the pages whose phrases changed",
				Cmd: "pay links mapping diff snapshots/latest.json mapping.csv --language de --path .changed"},
		},
		Mistakes: []Mistake{
			{Wrong: "Diffing two CSV exports with a text diff.",
				Right: "A text diff reports reordered rows and cells; this one compares targets by URL and phrases as sets."},
			{Wrong: "Treating a changed URL as a changed target.",
				Right: "Targets are keyed by URL: a new URL is one target removed and one added. Keep URLs stable in the sheet."},
			mappingMistakes[1],
		},
		SeeAlso: []string{"pay links mapping import <mapping.csv> --out <snapshot.json>"},
	})
	return cmd
}

// ---------------------------------------------------------------------------
// pay links mapping show
// ---------------------------------------------------------------------------

// mappingMatches is the data of show.
type mappingMatches struct {
	SnapshotID string          `json:"snapshot_id"`
	Query      string          `json:"query"`
	Ambiguous  bool            `json:"ambiguous"`
	Matches    []mapping.Match `json:"matches"`
}

func newLinksMappingShowCmd(rt *Runtime) *cobra.Command {
	var f linksMappingFlags
	cmd := &cobra.Command{
		Use:   "show <snapshot.json|mapping.csv> <url|/path|keyword>",
		Short: "Find the target page of a URL, a path or a keyword",
		Long: `Finds the target a URL, a path or a keyword belongs to. A query starting with / is a
path, one with a scheme is a URL, anything else is a keyword. Keywords match exactly
first, then with other spacing or hyphens (compact), then with the same words in
another order or form (similar); only the strongest kind is returned.

More than one match means the mapping gives the phrase to several pages:
data.ambiguous is true and a mapping_ambiguous warning says so. No match is
mapping_no_match (exit 4).`,
		Args: exactArgs(2, "pay links mapping show <snapshot.json|mapping.csv> <url|/path|keyword>"),
	}
	f.bind(cmd)

	cmd.RunE = runOffline(rt, safety.CmdLinksMappingShow, func(_ context.Context, _ *cobra.Command, d *Deps, args []string) (*output.Envelope, error) {
		s, err := usableMapping(d.RT, args[0], &f)
		if err != nil {
			return nil, err
		}
		query := args[1]
		matches := mapping.Resolve(s, query)
		if len(matches) == 0 {
			return nil, apierr.New(apierr.CodeMappingNoMatch, "no target of %s matches %q", s.ID, query).
				WithHint("check the spelling, or look the page up by its URL or its path (starting with /)")
		}
		env := output.New(safety.CmdLinksMappingShow, output.KindOpResult, mappingMatches{
			SnapshotID: s.ID, Query: query, Ambiguous: len(matches) > 1, Matches: matches,
		})
		if len(matches) > 1 {
			urls := make([]string, len(matches))
			for i, m := range matches {
				urls[i] = m.Target.URL
			}
			env.AddWarning(output.Warning{
				Code:    "mapping_ambiguous",
				Message: fmt.Sprintf("%d targets match %q", len(matches), query),
				Paths:   urls,
				Hint:    "the mapping gives this phrase to several pages; fix the sheet, or choose the page by its URL",
			})
		}
		return env, nil
	})

	SetHelp(cmd, &Help{
		Synopsis: []string{"pay links mapping show <snapshot.json|mapping.csv> <url|/path|keyword> [--language de|en] [--market M]"},
		Args: []ArgSpec{
			{Name: "mapping", Required: true, Type: "path", Example: "snapshots/latest.json"},
			{Name: "query", Required: true, Type: "string", Example: "'Urlaub auf Sardinien'  or  /sardinien-urlaub/  or  https://www.example.com/sardinien-urlaub/"},
		},
		FlagInfo: f.flagInfo(),
		Output: OutputSpec{
			Kind:     output.KindOpResult,
			Skeleton: `{"snapshot_id":"km-…","query":"Urlaub auf Sardinien","ambiguous":false,"matches":[{"target":{"url":"https://…","main_keyword":"…",…},"by":"link_variant","phrase":"Urlaub auf Sardinien","strength":"exact"}]}`,
		},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitNotFound, apierr.ExitValidation},
		Examples: []Example{
			{Why: "which page owns a keyword",
				Cmd: "pay links mapping show snapshots/latest.json 'Urlaub auf Sardinien'"},
			{Why: "the mapping entry of a page, by path",
				Cmd: "pay links mapping show snapshots/latest.json /sardinien-urlaub/"},
			{Why: "straight from a sheet export",
				Cmd: "pay links mapping show mapping.csv Sardinienurlaub --language de --path .matches[0].target.url"},
		},
		Mistakes: []Mistake{
			{Wrong: "Taking matches[0] when data.ambiguous is true.",
				Right: "Two pages own the phrase; fix the sheet or choose by URL, never by position."},
			{Wrong: "Expecting a substring to match (Rom finding Romantik).",
				Right: "Only whole words match, by design: a link must never land inside another word."},
			{Wrong: "Looking a page up by a path with a query string.",
				Right: "Targets are canonical pages; pass the path alone (/sardinien-urlaub/) or the full canonical URL."},
		},
		SeeAlso: []string{"pay links mapping validate <mapping.csv>"},
	})
	return cmd
}

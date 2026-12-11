package cli

// pay links init: create a links workspace. With --collections it reads a
// few documents of each and proposes the editorial rich-text fields from what
// it finds (plan D2: proposed from the data, confirmed once per project).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/fsatomic"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/payload"
	"github.com/KLIXPERT-io/pay-cli/internal/payload/query"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

// initSample is how many documents per collection --collections reads.
const initSample = 5

type linksInitFlags struct {
	dir, project, language, market string
	collections                    []string
	print, force                   bool
}

func newLinksInitCmd(rt *Runtime) *cobra.Command {
	f := &linksInitFlags{}
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create a links workspace (links.toml and state/)",
		Long: `Creates the workspace folder with a commented links.toml and a .gitignore that keeps
state/ (page text, proposals, caches) out of version control. links.toml says which
collections are editorial, where the mapping CSV is, the link budgets, the models and
whether basics may publish on its own (it may not, until a person sets publish = "auto").

With --collections the command reads a few documents of each collection from the
configured profile and proposes their rich-text fields; check the list, because only
editorial body text should be linked (not teasers or call-to-action blocks).`,
		Args: cobra.NoArgs,
		RunE: runOffline(rt, safety.CmdLinksInit, func(ctx context.Context, _ *cobra.Command, d *Deps, _ []string) (*output.Envelope, error) {
			return runLinksInit(ctx, d, f)
		}),
	}
	linksDirFlag(cmd, &f.dir)
	cmd.Flags().StringVar(&f.project, "project", "", "project name recorded in snapshots and runs")
	cmd.Flags().StringVar(&f.language, "language", "de", "content language: de or en")
	cmd.Flags().StringVar(&f.market, "market", "", "market, e.g. AT")
	cmd.Flags().StringSliceVar(&f.collections, "collections", nil, "editorial collections whose rich-text fields to propose (reads the site)")
	cmd.Flags().BoolVar(&f.print, "print", false, "print the template instead of writing it")
	cmd.Flags().BoolVar(&f.force, "force", false, "overwrite an existing links.toml")
	SetHelp(cmd, &Help{
		Synopsis: []string{"pay links init [--dir DIR] [--project P] [--language de|en] [--market M] [--collections a,b] [--print] [--force]"},
		FlagInfo: map[string]FlagInfo{
			"dir":         linksDirInfo,
			"collections": {Note: "needs a configured profile; without it the template lists example collections"},
			"print":       {Note: "the template goes to data.links_toml; nothing is written"},
			"force":       {Note: "state/ is never touched, only links.toml"},
		},
		Output: OutputSpec{
			Kind:     output.KindOpResult,
			Skeleton: `{"dir","written":["links.toml",".gitignore"],"collections":{"<slug>":["<field path>"]},"links_toml"}`,
		},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitAuth, apierr.ExitValidation, apierr.ExitNetwork,
			apierr.ExitConfig, apierr.ExitCapability},
		Examples: []Example{
			{Why: "a workspace for the configured site, with its editorial fields proposed",
				Cmd: "pay links init --project demo --market AT --collections pages,posts"},
			{Why: "look at the template first", Cmd: "pay links init --print --path .links_toml"},
			{Why: "a second site in its own folder", Cmd: "pay links init --dir sites/demo/links --project demo"},
		},
		Mistakes: []Mistake{
			{Wrong: "Keeping every proposed field.",
				Right: "Keep the body text only; a teaser or call-to-action block linked by the engine looks wrong on the page."},
			{Wrong: `Setting publish = "auto" right away.`,
				Right: "Run proposal-only cycles first and check the precision `pay links eval` reports (plan: ≥ 0.97 over 4 weeks)."},
			{Wrong: "Committing state/ to git.",
				Right: "state/ holds page text and caches; the .gitignore init writes keeps it out."},
		},
		SeeAlso: []string{"pay links index sync", "pay links mapping validate"},
	})
	return cmd
}

type initResult struct {
	Dir         string              `json:"dir"`
	Written     []string            `json:"written"`
	Collections map[string][]string `json:"collections"`
	LinksTOML   string              `json:"links_toml,omitempty"`
}

func runLinksInit(ctx context.Context, d *Deps, f *linksInitFlags) (*output.Envelope, error) {
	if !slices.Contains(mappingLanguages, f.language) {
		return nil, apierr.New(apierr.CodeInvalidOption, "--language %q is not supported", f.language).WithHint("--language de or en")
	}
	dir := resolveLinksDir(d.RT, f.dir)
	res := &initResult{Dir: dir, Written: []string{}, Collections: map[string][]string{}}
	if len(f.collections) > 0 {
		dd, err := dataDeps(ctx, d.RT)
		if err != nil {
			return nil, err
		}
		for _, slug := range f.collections {
			fields, err := proposeFields(ctx, dd, strings.TrimSpace(slug))
			if err != nil {
				return nil, err
			}
			res.Collections[slug] = fields
		}
	}
	tmpl := linksTemplate(f, res.Collections)
	if f.print {
		res.LinksTOML = tmpl
		return output.New(safety.CmdLinksInit, output.KindOpResult, res), nil
	}
	cfgPath := filepath.Join(dir, linksConfigFile)
	if _, err := os.Stat(cfgPath); err == nil && !f.force {
		return nil, apierr.New(apierr.CodeInvalidArgs, "%s already exists", cfgPath).
			WithHint("edit it, or pass --force to replace it (state/ is kept)")
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, apierr.Wrap(err, apierr.CodeInternal, "check %s", cfgPath)
	}
	if err := fsatomic.Write(cfgPath, []byte(tmpl), 0o644); err != nil {
		return nil, apierr.Wrap(err, apierr.CodeInternal, "write %s", cfgPath)
	}
	res.Written = append(res.Written, linksConfigFile)
	ignore := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(ignore); errors.Is(err, fs.ErrNotExist) {
		if err := fsatomic.Write(ignore, []byte("# written by pay links init: page text, proposals and caches stay local\n/state/\n"), 0o644); err != nil {
			return nil, apierr.Wrap(err, apierr.CodeInternal, "write %s", ignore)
		}
		res.Written = append(res.Written, ".gitignore")
	}
	return output.New(safety.CmdLinksInit, output.KindOpResult, res), nil
}

// proposeFields reads a few documents and returns their rich-text field paths
// with array indexes generalised: layout[2].richText → layout[*].richText.
func proposeFields(ctx context.Context, d *Deps, slug string) ([]string, error) {
	client, err := d.requireClient()
	if err != nil {
		return nil, err
	}
	t, err := d.collection(ctx, slug)
	if err != nil {
		return nil, err
	}
	list, err := client.Find(ctx, t.Slug, query.Params{Depth: query.IntPtr(0), Limit: query.IntPtr(initSample),
		Sort: []string{"-updatedAt"}}, payload.WithClassify(classifyFor(t, d.cfg(), nil)), payload.WithKnownRoute())
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, doc := range list.Docs {
		var found []richField
		collectRich(map[string]any(doc), "", &found)
		for _, rf := range found {
			seen[arrayIndex.ReplaceAllString(rf.Path, "[*]")] = true
		}
	}
	return linksKeys(seen), nil
}

var arrayIndex = regexp.MustCompile(`\[\d+\]`)

func linksTemplate(f *linksInitFlags, cols map[string][]string) string {
	var b strings.Builder
	b.WriteString("# pay links workspace. Reference: pay links init --help, and the interlink docs\n")
	b.WriteString("# (https://github.com/KLIXPERT-io/interlink/blob/main/docs/INPUT-FORMATS.md).\n\n")
	fmt.Fprintf(&b, "project = %q\nlanguage = %q\nmarket = %q\n\n", f.project, f.language, f.market)
	b.WriteString(`# Inputs, relative to this folder. Only the mapping is required.
mapping = "mapping.csv"          # the keyword mapping, exported from the sheet as CSV
# exclusions = "exclusions.csv"  # pages never edited or never linked to
# protected = "protected.csv"    # phrases that must never become a link
# gsc = "gsc.csv"                # Search Console export, used for ranking only
# gold = "gold.csv"              # the labelled test set for pay links eval

# locale = "de"                  # the Payload locale to read; default: the profile's

# Who publishes. "manual": every publication is a person's decision
# (pay links publish). "auto": basics --auto publishes what the models accept.
# Set it only after proposal-only runs measured the precision (pay links eval).
publish = "manual"

# hosted = false                 # forbid hosted models (Jev, Anthropic) for this project

`)
	if len(cols) == 0 {
		b.WriteString(`# The editorial collections and their body-text fields. Only these are read and linked;
# a path selects that rich-text field and everything inside it, [*] is any row.
[collections.posts]
fields = ["content"]

# [collections.pages]
# fields = ["layout[*].richText"]

`)
	} else {
		b.WriteString("# The editorial collections and their body-text fields, proposed from the site's\n")
		b.WriteString("# documents: keep the body text only (no teasers, buttons or call-to-action blocks).\n")
		for _, slug := range linksKeys(cols) {
			quoted := make([]string, len(cols[slug]))
			for i, p := range cols[slug] {
				quoted[i] = fmt.Sprintf("%q", p)
			}
			fmt.Fprintf(&b, "[collections.%s]\nfields = [%s]\n\n", slug, strings.Join(quoted, ", "))
		}
	}
	b.WriteString(`# Link budgets per cycle (all apply together; 0 switches one off).
[budgets]
per_page = 3          # new links per source page
per_paragraph = 1     # new links per paragraph
per_target = 10       # new links per target
per_100_words = 1.0   # all links on a page, existing ones included

# Models. Local models run in an OpenAI-compatible server (llama.cpp, Ollama, vLLM, TEI).
# Without [models] the engine runs on the rules alone and every proposal needs review.
[models]
# server = "http://localhost:8080/v1"
# key_env = "LLAMA_API_KEY"          # the variable holding the server's key, if it wants one
# embedder = "Qwen3-Embedding-0.6B"
# reranker = "bge-reranker-v2-m3"
# rerank_api = "jina"                # jina (llama.cpp, vLLM) or tei
# decider = "local:qwen3-8b"         # or "jev:typesafe-ai/jev" (AI_GATEWAY_API_KEY)
# drafter = "local:qwen3-14b"        # or "anthropic:claude-opus-5-5" (ANTHROPIC_API_KEY)
# decider_options = { chat_template_kwargs = { enable_thinking = false } }   # Qwen3 on llama.cpp/vLLM
# timeout = "60s"

# Cascade thresholds, set by: pay links eval --calibrate --write
[thresholds]
# hi = 0.85
# lo = 0.15
# dec = 0.75
# derived_margin = 0.05
`)
	return b.String()
}

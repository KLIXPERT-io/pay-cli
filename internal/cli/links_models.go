package cli

// The models of the links engine (plan §7): built from links.toml, keys from
// the environment, hosted backends only where the project allows them.
// `pay links models check` asks each configured model one small question.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/judge"
	"github.com/KLIXPERT-io/interlink/model"
	"github.com/KLIXPERT-io/interlink/model/aigateway"
	"github.com/KLIXPERT-io/interlink/model/anthropic"
	"github.com/KLIXPERT-io/interlink/model/openaicompat"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/fsatomic"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

// The keys of the hosted backends, read from the environment only: a key
// never goes into links.toml.
const (
	EnvAIGatewayKey = "AI_GATEWAY_API_KEY"
	EnvAnthropicKey = "ANTHROPIC_API_KEY"
)

// defaultModelTimeout bounds one model call when links.toml sets none.
const defaultModelTimeout = 2 * time.Minute

// linksModels is the set of backends one run uses. A nil member is a role
// that is not configured.
type linksModelSet struct {
	Embedder model.Embedder
	Reranker model.Reranker
	Decider  model.Decider
	Drafter  model.Drafter
	local    *openaicompat.Client
	metered  []model.Metered
}

// IDs maps each configured role to its model id, for the run log.
func (m *linksModelSet) IDs() map[string]string {
	out := map[string]string{}
	if m.Embedder != nil {
		out["embedder"] = m.Embedder.ID()
	}
	if m.Reranker != nil {
		out["reranker"] = m.Reranker.ID()
	}
	if m.Decider != nil {
		out["decider"] = m.Decider.ID()
	}
	if m.Drafter != nil {
		out["drafter"] = m.Drafter.ID()
	}
	return out
}

// Cost sums what the metered backends reported.
func (m *linksModelSet) Cost() float64 {
	var c float64
	for _, x := range m.metered {
		c += x.Usage().CostUSD
	}
	return c
}

// models builds the configured backends. It contacts nothing.
func (ws *linksWorkspace) models() (*linksModelSet, error) {
	mc := ws.Cfg.Models
	timeout := defaultModelTimeout
	if mc.Timeout != "" {
		d, err := time.ParseDuration(mc.Timeout)
		if err != nil || d <= 0 {
			return nil, ws.configError("models.timeout = %q is not a duration like \"60s\"", mc.Timeout)
		}
		timeout = d
	}
	// The transport is the one tests inject; nil is Go's default, which
	// honours the proxy environment.
	hc := &http.Client{Transport: ws.rt.App.HTTP, Timeout: timeout}
	set := &linksModelSet{}
	localOf := func(role string) (*openaicompat.Client, error) {
		if set.local != nil {
			return set.local, nil
		}
		if strings.TrimSpace(mc.Server) == "" {
			return nil, ws.configError("models.%s needs models.server, the OpenAI-compatible server's URL", role).
				WithHint(`server = "http://localhost:8080/v1" (llama.cpp llama-server, Ollama, vLLM or TEI)`)
		}
		key := ""
		if mc.KeyEnv != "" {
			key = ws.rt.Env.Get(mc.KeyEnv)
		}
		set.local = openaicompat.New(mc.Server, key, hc)
		return set.local, nil
	}
	if mc.Embedder != "" {
		c, err := localOf("embedder")
		if err != nil {
			return nil, err
		}
		set.Embedder = c.Embedder(mc.Embedder)
	}
	if mc.Reranker != "" {
		c, err := localOf("reranker")
		if err != nil {
			return nil, err
		}
		set.Reranker = c.Reranker(mc.Reranker, openaicompat.RerankOptions{API: mc.RerankAPI})
	}
	if mc.Decider != "" {
		backend, name := splitBackend(mc.Decider)
		switch backend {
		case "local":
			c, err := localOf("decider")
			if err != nil {
				return nil, err
			}
			dd := c.Decider(name)
			dd.Extra = mc.DeciderOptions
			set.Decider = dd
		case "jev", "aigateway":
			if err := ws.hosted("decider", mc.Decider); err != nil {
				return nil, err
			}
			if name == "" {
				name = "typesafe-ai/jev"
			}
			d := aigateway.New(ws.rt.Env.Get(EnvAIGatewayKey), "", hc).Decider(name)
			set.Decider = d
			set.metered = append(set.metered, d)
		default:
			return nil, ws.configError("models.decider = %q: the backend is local or jev", mc.Decider).
				WithHint(`decider = "local:qwen3-8b" or "jev:typesafe-ai/jev"`)
		}
	}
	if mc.Drafter != "" {
		backend, name := splitBackend(mc.Drafter)
		switch backend {
		case "local":
			c, err := localOf("drafter")
			if err != nil {
				return nil, err
			}
			dr := c.Drafter(name)
			dr.Extra = mc.DrafterOptions
			set.Drafter = dr
		case "anthropic":
			if err := ws.hosted("drafter", mc.Drafter); err != nil {
				return nil, err
			}
			if name == "" {
				name = "claude-opus-5-5"
			}
			d := anthropic.New(ws.rt.Env.Get(EnvAnthropicKey), "", hc).Drafter(name)
			set.Drafter = d
			set.metered = append(set.metered, d)
		default:
			return nil, ws.configError("models.drafter = %q: the backend is local or anthropic", mc.Drafter).
				WithHint(`drafter = "local:qwen3-14b" or "anthropic:claude-opus-5-5"`)
		}
	}
	return set, nil
}

// hosted refuses a hosted backend on a project that forbids sending text out.
func (ws *linksWorkspace) hosted(role, value string) error {
	if ws.hostedAllowed() {
		return nil
	}
	return apierr.New(apierr.CodeModelUnsupported, "%s: models.%s = %q is a hosted model, and this project sets hosted = false",
		ws.configPath(), role, value).
		WithHint("use a local model (local:<name> on models.server), or remove hosted = false if the contract allows it")
}

// splitBackend splits "local:qwen3-8b" into its backend and model name. A
// value without a backend is a local model.
func splitBackend(v string) (string, string) {
	if b, name, ok := strings.Cut(strings.TrimSpace(v), ":"); ok && !strings.Contains(b, "/") {
		return strings.ToLower(b), strings.TrimSpace(name)
	}
	return "local", strings.TrimSpace(v)
}

// modelError maps a backend failure to pay's codes.
func modelError(role string, err error) error {
	if err == nil {
		return nil
	}
	var me *model.Error
	if !errors.As(err, &me) {
		if errors.Is(err, context.DeadlineExceeded) {
			return apierr.Wrap(err, apierr.CodeModelUnavailable, "the %s timed out", role).
				WithHint("raise [models] timeout in links.toml, or check the server's load")
		}
		return apierr.Wrap(err, apierr.CodeModelUnavailable, "the %s failed: %s", role, err.Error())
	}
	code := apierr.CodeModelUnavailable
	switch me.Kind {
	case model.KindAuth, model.KindQuota:
		code = apierr.CodeModelAuth
	case model.KindThrottled:
		code = apierr.CodeRateLimited
	case model.KindUnsupported, model.KindRequest:
		code = apierr.CodeModelUnsupported
	}
	return apierr.Wrap(err, code, "the %s failed: %s", role, me.Error())
}

// judgeFor builds the cascade from the configured models and thresholds.
func (ws *linksWorkspace) judgeFor(set *linksModelSet, cache judge.Cache) *judge.Judge {
	t := judge.DefaultThresholds()
	th := ws.Cfg.Thresholds
	if th.Hi != nil {
		t.Hi = *th.Hi
	}
	if th.Lo != nil {
		t.Lo = *th.Lo
	}
	if th.Dec != nil {
		t.Dec = *th.Dec
	}
	if th.DerivedMargin != nil {
		t.DerivedMargin = *th.DerivedMargin
	}
	return &judge.Judge{Reranker: set.Reranker, Decider: set.Decider, T: t, Cache: cache}
}

// cache reads the model cache; an empty one when there is none yet.
func (ws *linksWorkspace) cache() (*judge.MemCache, error) {
	raw, ok, err := ws.readState(linksCacheFile)
	if err != nil {
		return nil, err
	}
	if !ok {
		return judge.NewMemCache(), nil
	}
	c, err := judge.DecodeMemCache(bytes.NewReader(raw))
	if err != nil {
		// The cache only saves model calls; a damaged one is dropped.
		ws.rt.Warnf("links_cache_dropped", "%s was unreadable and is rebuilt: %s", ws.path(linksCacheFile), err.Error())
		return judge.NewMemCache(), nil
	}
	return c, nil
}

func (ws *linksWorkspace) saveCache(c *judge.MemCache) error {
	var buf bytes.Buffer
	if err := c.Encode(&buf); err != nil {
		return apierr.Wrap(err, apierr.CodeInternal, "encode the model cache")
	}
	if err := fsatomic.Write(ws.path(linksCacheFile), buf.Bytes(), linksStatePerm); err != nil {
		return apierr.Wrap(err, apierr.CodeInternal, "write %s", ws.path(linksCacheFile))
	}
	return nil
}

// ---------------------------------------------------------------------------
// pay links models check
// ---------------------------------------------------------------------------

type modelCheck struct {
	Role    string `json:"role"`
	Model   string `json:"model"`
	OK      bool   `json:"ok"`
	Skipped bool   `json:"skipped,omitempty"`
	MS      int64  `json:"ms"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	// Note says something the caller should know even when the call worked:
	// a decider server without token probabilities, for one.
	Note string `json:"note,omitempty"`
}

type modelsCheckResult struct {
	Server       string       `json:"server,omitempty"`
	ServerModels []string     `json:"server_models,omitempty"`
	Hosted       bool         `json:"hosted"`
	Checks       []modelCheck `json:"checks"`
}

func newLinksModelsCmd(rt *Runtime) *cobra.Command {
	cmd := &cobra.Command{Use: "models", Short: "Check the model backends links.toml configures"}
	var dir string
	var draft bool
	check := &cobra.Command{
		Use:   "check",
		Short: "Ask each configured model one small question",
		Long: `Builds every model links.toml configures and sends each one a tiny request: one
embedding, one rerank, one yes/no question, and (with --draft) one short draft. It reports
per role whether the model answered, how long it took, and what failed. For a local
server it also lists the models the server reports as loaded.`,
		Args: cobra.NoArgs,
		RunE: runOffline(rt, safety.CmdLinksModelsCheck, func(ctx context.Context, _ *cobra.Command, d *Deps, _ []string) (*output.Envelope, error) {
			return runLinksModelsCheck(ctx, d, dir, draft)
		}),
	}
	linksDirFlag(check, &dir)
	check.Flags().BoolVar(&draft, "draft", false, "also ask the drafter for one sentence (costs a hosted call)")
	help := &Help{
		Synopsis: []string{"pay links models check [--draft] [--dir DIR]"},
		FlagInfo: map[string]FlagInfo{"dir": linksDirInfo,
			"draft": {Note: "off by default: a draft on a hosted backend is billed"}},
		Output: OutputSpec{Kind: output.KindOpResult,
			Skeleton: `{"server","server_models","hosted","checks":[{"role","model","ok","ms","code","message","note"}]}`},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitAuth, apierr.ExitThrottled, apierr.ExitNetwork,
			apierr.ExitConfig, apierr.ExitCapability},
		Examples: []Example{
			{Why: "is the model server up and are the models loaded?", Cmd: "pay links models check"},
			{Why: "include the drafter", Cmd: "pay links models check --draft"},
			{Why: "only the failures", Cmd: "pay links models check --path '.checks | map(select(.ok | not))'"},
		},
		Mistakes: []Mistake{
			{Wrong: "Putting a key into links.toml.",
				Right: "Keys come from the environment: AI_GATEWAY_API_KEY, ANTHROPIC_API_KEY, or the variable [models] key_env names."},
			{Wrong: "Using a decider server without token probabilities.",
				Right: "Without logprobs the yes/no answer is 0 or 1 only; the check notes it. llama.cpp and vLLM return them."},
			{Wrong: "Comparing model setups by hand.",
				Right: "`pay links eval` runs every setup on the labelled test set and prints one table."},
		},
		SeeAlso: []string{"pay links eval", "pay links init"},
	}
	SetHelp(check, help)
	cmd.AddCommand(check)
	SetHelp(cmd, help)
	return cmd
}

func runLinksModelsCheck(ctx context.Context, d *Deps, dir string, draft bool) (*output.Envelope, error) {
	ws, err := openLinksWorkspace(d.RT, dir)
	if err != nil {
		return nil, err
	}
	set, err := ws.models()
	if err != nil {
		return nil, err
	}
	res := modelsCheckResult{Server: ws.Cfg.Models.Server, Hosted: ws.hostedAllowed(), Checks: []modelCheck{}}
	if set.local != nil {
		if ids, err := set.local.Models(ctx); err == nil {
			res.ServerModels = ids
		}
	}
	timed := func(role, id string, f func() (string, error)) {
		start := d.RT.Now()
		note, err := f()
		c := modelCheck{Role: role, Model: id, OK: err == nil, MS: d.RT.Now().Sub(start).Milliseconds(), Note: note}
		if err != nil {
			e := apierr.From(modelError(role, err))
			c.Code, c.Message = string(e.Code), e.Message
		}
		res.Checks = append(res.Checks, c)
	}
	if set.Embedder != nil {
		timed("embedder", set.Embedder.ID(), func() (string, error) {
			v, err := set.Embedder.Embed(ctx, []string{"Urlaub auf Sardinien"})
			if err == nil && (len(v) != 1 || len(v[0]) == 0) {
				return "", errors.New("the server returned no vector")
			}
			if err == nil {
				return fmt.Sprintf("%d dimensions", len(v[0])), nil
			}
			return "", err
		})
	}
	if set.Reranker != nil {
		timed("reranker", set.Reranker.ID(), func() (string, error) {
			s, err := set.Reranker.Rerank(ctx, "Urlaub auf Sardinien", []string{"Ferien auf Sardinien: Strände und Hotels"})
			if err == nil && len(s) != 1 {
				return "", fmt.Errorf("the server returned %d scores for 1 document", len(s))
			}
			if err == nil {
				return fmt.Sprintf("score %.2f", s[0]), nil
			}
			return "", err
		})
	}
	if set.Decider != nil {
		timed("decider", set.Decider.ID(), func() (string, error) {
			p, err := set.Decider.Decide(ctx, "Sardinien ist eine Insel im Mittelmeer.",
				[]model.Question{{Name: "check", Text: "Is this sentence about an island?"}})
			if err != nil {
				return "", err
			}
			note := ""
			if len(p) == 1 {
				note = fmt.Sprintf("p(yes) %.2f", p[0])
				if math.IsNaN(p[0]) {
					note = "the model declined to answer"
				}
			}
			if lm, ok := set.Decider.(interface{ LogprobsMissing() bool }); ok && lm.LogprobsMissing() {
				note += "; the server returned no token probabilities, so answers are 0 or 1 only"
			}
			return note, nil
		})
	}
	if set.Drafter != nil {
		if !draft {
			res.Checks = append(res.Checks, modelCheck{Role: "drafter", Model: set.Drafter.ID(), Skipped: true,
				Note: "pass --draft to ask it"})
		} else {
			timed("drafter", set.Drafter.ID(), func() (string, error) {
				out, err := set.Drafter.Draft(ctx, model.DraftRequest{System: "Answer in German, one short sentence.",
					Prompt: "Schreibe einen Satz über Sardinien.", N: 1, MaxTokens: 200})
				if err == nil && len(out) == 0 {
					return "", errors.New("the drafter returned no text")
				}
				return "", err
			})
		}
	}
	env := output.New(safety.CmdLinksModelsCheck, output.KindOpResult, res)
	var failures []apierr.Failure
	for _, c := range res.Checks {
		if !c.OK && !c.Skipped {
			failures = append(failures, apierr.Failure{ID: c.Role, Code: apierr.Code(c.Code), Message: c.Message})
		}
	}
	if len(res.Checks) == 0 {
		env.AddWarning(output.Warning{Code: "links_no_models", Message: "links.toml configures no model: the engine runs on its rules alone",
			Hint: "set [models] server and reranker (and decider) in links.toml"})
	}
	if len(failures) == 0 {
		return env, nil
	}
	e := apierr.New(failures[0].Code, "%d of %d model check(s) failed; the first: %s", len(failures), len(res.Checks),
		failures[0].Message).WithFailures(failures...)
	errEnv := output.NewError(safety.CmdLinksModelsCheck, e)
	errEnv.Data = res
	return errEnv, nil
}

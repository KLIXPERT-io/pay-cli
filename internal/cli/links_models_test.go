package cli

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeModels is an OpenAI-compatible model server: embeddings, a Jina-style
// rerank endpoint and chat completions with token probabilities. Its answers
// follow the words of the text, so tests can steer them:
//
//   - rerank and decide say yes to a text with "Strand" or "Reisen" in it,
//     no to one with "Römer", and maybe to anything else;
//   - the drafter appends one sentence with the link phrase to a paragraph
//     that starts with "Die schönsten Inseln".
type fakeModels struct {
	*httptest.Server
	mu     sync.Mutex
	calls  map[string]int
	broken map[string]bool
}

func newFakeModels(t *testing.T) *fakeModels {
	t.Helper()
	f := &fakeModels{calls: map[string]int{}, broken: map[string]bool{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func fakeScore(text string) float64 {
	switch {
	case strings.Contains(text, "Römer"):
		return 0.05
	case strings.Contains(text, "Strand"), strings.Contains(text, "Reisen"):
		return 0.95
	}
	return 0.5
}

// fakeVector embeds a text as its letter counts, so texts that share words
// are close.
func fakeVector(text string) []float32 {
	v := make([]float32, 26)
	for _, r := range strings.ToLower(text) {
		if r >= 'a' && r <= 'z' {
			v[r-'a']++
		}
	}
	return v
}

func (f *fakeModels) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1")
	f.mu.Lock()
	f.calls[path]++
	broken := f.broken[path]
	f.mu.Unlock()
	if broken {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"the model is not loaded"}}`)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	switch path {
	case "/models":
		_ = enc.Encode(map[string]any{"data": []any{map[string]any{"id": "embed"}, map[string]any{"id": "rerank"},
			map[string]any{"id": "decide"}}})
	case "/embeddings":
		var data []any
		for i, in := range body["input"].([]any) {
			data = append(data, map[string]any{"index": i, "embedding": fakeVector(in.(string))})
		}
		_ = enc.Encode(map[string]any{"data": data})
	case "/rerank":
		var res []any
		for i, doc := range body["documents"].([]any) {
			res = append(res, map[string]any{"index": i, "relevance_score": fakeScore(body["query"].(string) + doc.(string))})
		}
		_ = enc.Encode(map[string]any{"results": res})
	case "/chat/completions":
		msgs := body["messages"].([]any)
		user := msgs[len(msgs)-1].(map[string]any)["content"].(string)
		if body["logprobs"] == true {
			p := fakeScore(user)
			_ = enc.Encode(map[string]any{"choices": []any{map[string]any{
				"message": map[string]any{"content": "yes"}, "finish_reason": "length",
				"logprobs": map[string]any{"content": []any{map[string]any{"token": "yes", "logprob": math.Log(p),
					"top_logprobs": []any{
						map[string]any{"token": "yes", "logprob": math.Log(p)},
						map[string]any{"token": "no", "logprob": math.Log(1 - p)},
					}}}},
			}}})
			return
		}
		out := "[]"
		const para = "Die schönsten Inseln im Mittelmeer bieten Sonne, Strände und gutes Essen für die ganze Familie."
		if strings.Contains(user, para) {
			b, _ := json.Marshal([]string{para + " Tipps dazu stehen in unserem Sardinien Urlaub Ratgeber."})
			out = string(b)
		}
		_ = enc.Encode(map[string]any{"choices": []any{map[string]any{
			"message": map[string]any{"content": out}, "finish_reason": "stop"}}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeModels) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[path]
}

// modelsTOML configures every local role on the fake server.
func modelsTOML(f *fakeModels) string {
	return `
[models]
server = "` + f.URL + `/v1"
embedder = "embed"
reranker = "rerank"
decider = "local:decide"
drafter = "local:draft"
`
}

func TestLinksModelsCheck(t *testing.T) {
	site := linksDemoSite(t)
	fm := newFakeModels(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), modelsTOML(fm))

	r := mustOK(t, linksCLI(t, site, home, "models", "check", "--dir", dir))
	d := r.data(t)
	checks := d["checks"].([]any)
	if len(checks) != 4 {
		t.Fatalf("checks: %v", checks)
	}
	for _, c := range checks {
		c := c.(map[string]any)
		if c["role"] == "drafter" {
			if c["skipped"] != true {
				t.Fatalf("the drafter was asked without --draft: %v", c)
			}
			continue
		}
		if c["ok"] != true {
			t.Fatalf("check failed: %v", c)
		}
	}
	if len(d["server_models"].([]any)) != 3 {
		t.Fatalf("server models: %v", d["server_models"])
	}

	// A model the server cannot answer fails the check with its role named.
	fm.broken["/rerank"] = true
	r = linksCLI(t, site, home, "models", "check", "--dir", dir)
	if r.Code != 6 || r.code(t) != "model_unavailable" || !strings.Contains(r.Stdout, `"id": "reranker"`) {
		t.Fatalf("broken reranker: exit %d %s", r.Code, r.Stdout)
	}
}

func TestLinksHostedModelsCanBeForbidden(t *testing.T) {
	site := linksDemoSite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "hosted = false\n")
	// hosted is a top-level key: put it before the first table.
	cfg := filepath.Join(dir, "links.toml")
	raw, _ := os.ReadFile(cfg)
	text := strings.Replace(string(raw), "hosted = false\n", "", 1)
	text = "hosted = false\n" + text + "\n[models]\ndecider = \"jev:typesafe-ai/jev\"\n"
	if err := os.WriteFile(cfg, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	r := linksCLI(t, site, home, "models", "check", "--dir", dir)
	if r.Code != 10 || r.code(t) != "model_unsupported" {
		t.Fatalf("a hosted decider on a local-only project: exit %d %s", r.Code, r.Stdout)
	}
}

func TestLinksBasicsJudgedAndAuto(t *testing.T) {
	site := linksDemoSite(t)
	fm := newFakeModels(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), modelsTOML(fm))

	r := mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--auto", "--yes"))
	d := r.data(t)
	if numData(d["bands"].(map[string]any), "accept") < 1 || fm.count("/rerank") == 0 {
		t.Fatalf("nothing was judged into the accept band: %s", r.Stdout)
	}
	// --auto approved and wrote the accept band as a draft; publish is
	// manual by default, so nothing went live.
	applied, _ := d["applied"].(map[string]any)
	if applied == nil || len(applied["done"].([]any)) < 1 {
		t.Fatalf("auto applied nothing: %s", r.Stdout)
	}
	for _, p := range site.patches {
		if !p.Draft {
			t.Fatalf("auto published without publish = \"auto\": %+v", p)
		}
	}
	p := findProposal(t, linksProposals(t, site, home, dir), "Sardinien Reisen")
	if p["status"] != "drafted" || p["band"] != "accept" {
		t.Fatalf("proposal after --auto: %v", p)
	}

	// The second cycle asks no model again: the answers are cached.
	before := fm.count("/rerank")
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir))
	if fm.count("/rerank") != before {
		t.Fatalf("the cache was not used: %d rerank calls, was %d", fm.count("/rerank"), before)
	}
}

func TestLinksEvalCalibratesAndWrites(t *testing.T) {
	site := linksDemoSite(t)
	fm := newFakeModels(t)
	home := linksHome(t, site)
	target := site.URL + "/sardinien-urlaub"
	gold := "source_url,anchor,target_url,context,label\n"
	for i := 0; i < 6; i++ {
		n := strconv.Itoa(i)
		gold += site.URL + "/a" + n + ",Sardinien Urlaub," + target + ",Am Strand " + n + ": der «Sardinien Urlaub» für Familien.,ok\n"
		gold += site.URL + "/b" + n + ",Sardinien Urlaub," + target + ",Die Römer " + n + " und der «Sardinien Urlaub» der Kaiser.,wrong_meaning\n"
	}
	dir := linksWorkspaceDir(t, linksMapping(site.URL), modelsTOML(fm))
	writeFile(t, dir, "gold.csv", gold)

	r := mustOK(t, linksCLI(t, site, home, "eval", "--dir", dir, "--gold", "gold.csv", "--calibrate", "--write"))
	d := r.data(t)
	rows := d["report"].(map[string]any)["rows"].([]any)
	if numData(d, "items") != 12 || len(rows) != 2 {
		t.Fatalf("eval: %s", r.Stdout)
	}
	cal := rows[1].(map[string]any)
	if cal["calibrated"] != true || d["written"] == nil {
		t.Fatalf("calibration: %s", r.Stdout)
	}
	if !strings.Contains(strData(d, "table"), "PRECISION") {
		t.Fatalf("table: %q", strData(d, "table"))
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "links.toml"))
	if !containsAll(string(raw), "[thresholds]", "measured_with = \"gold.csv, 12 items", "[collections.pages]", "[models]") {
		t.Fatalf("links.toml after --write:\n%s", raw)
	}
	// The written file still opens.
	mustOK(t, linksCLI(t, site, home, "models", "check", "--dir", dir))
}

func TestLinksOptimizeFindsAnchorsAndDrafts(t *testing.T) {
	site := newLinksSite(t,
		linksPage(t, 1, "sardinien-urlaub", "Sardinien Urlaub", "published", "Strände und Buchten auf der Insel."),
		linksPage(t, 3, "kreta-urlaub", "Kreta Urlaub", "published",
			"Kreta im Herbst ist mild. Wer Sardinien Reisen plant, vergleicht beide Inseln."),
		linksPage(t, 4, "inseln", "Inseln", "published",
			"Die schönsten Inseln im Mittelmeer bieten Sonne, Strände und gutes Essen für die ganze Familie."),
	)
	fm := newFakeModels(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), modelsTOML(fm))

	r := mustOK(t, linksCLI(t, site, home, "optimize", "--dir", dir, "--target", "Sardinien Urlaub", "--mode", "draft"))
	d := r.data(t)
	if numData(d, "sources") < 2 || numData(d, "kept") != 1 || numData(d, "drafted") != 1 {
		t.Fatalf("optimize: %s", r.Stdout)
	}
	ps := linksProposals(t, site, home, dir, "--mode", "optimize")
	drafted := findProposal(t, ps, "Sardinien Urlaub")
	if drafted["priority"] != json.Number("2") || drafted["source"] != "pages/4" {
		t.Fatalf("drafted proposal: %v", drafted)
	}
	findProposal(t, ps, "Sardinien Reisen")

	// The drafted sentence goes in as text with the link, and nothing else
	// on the page changes.
	id := drafted["id"].(string)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", id, "--dir", dir))
	mustOK(t, linksCLI(t, site, home, "apply", id, "--dir", dir, "--yes"))
	text, links := pageLinks(t, site.newest["4"])
	if !strings.HasSuffix(text, "Tipps dazu stehen in unserem Sardinien Urlaub Ratgeber.") || len(links) != 1 ||
		links[0].Text != "Sardinien Urlaub" || links[0].DocID != "1" {
		t.Fatalf("after apply: %q %+v", text, links)
	}
	// revert removes the sentence again.
	mustOK(t, linksCLI(t, site, home, "revert", id, "--dir", dir, "--yes"))
	text, links = pageLinks(t, site.newest["4"])
	if text != "Die schönsten Inseln im Mittelmeer bieten Sonne, Strände und gutes Essen für die ganze Familie." || len(links) != 0 {
		t.Fatalf("after revert: %q %+v", text, links)
	}
}

func TestLinksGoldExportFeedsEval(t *testing.T) {
	site := linksDemoSite(t)
	fm := newFakeModels(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), modelsTOML(fm))
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-models"))
	ps := linksProposals(t, site, home, dir)
	if len(ps) < 2 {
		t.Fatalf("want two proposals to decide: %v", ps)
	}
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", ps[0]["id"].(string), "--dir", dir))
	mustOK(t, linksCLI(t, site, home, "proposals", "reject", ps[1]["id"].(string), "--dir", dir, "--note", "wrong_target: Kreta"))

	out := filepath.Join(dir, "gold.csv")
	mustOK(t, linksCLI(t, site, home, "proposals", "export", "--dir", dir, "--format", "gold", "--out", out))
	raw, _ := os.ReadFile(out)
	if !containsAll(string(raw), "source_url,anchor,target_url,context,profile,derived,label,note", ",ok,", ",wrong_target,", "«") {
		t.Fatalf("gold export:\n%s", raw)
	}
	r := mustOK(t, linksCLI(t, site, home, "eval", "--dir", dir, "--gold", "gold.csv"))
	if numData(r.data(t), "items") != 2 {
		t.Fatalf("eval on the export: %s", r.Stdout)
	}
}

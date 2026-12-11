package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/KLIXPERT-io/pay-cli/internal/lexical"
	"github.com/KLIXPERT-io/pay-cli/internal/payloadtest"
)

// linksSite is a small Payload site with drafts for the pay links tests: a
// `pages` collection whose layout blocks carry Lexical rich text. It keeps
// the stored (published) row and the newest version apart, the way Payload
// does, so pending drafts, draft writes and publishing behave as on a server.
type linksSite struct {
	*payloadtest.Server
	t       *testing.T
	mu      sync.Mutex
	stored  map[string]map[string]any
	newest  map[string]map[string]any
	clock   int
	patches []linksPatch
	// reads are the query strings of every document read.
	reads []string
}

type linksPatch struct {
	ID    string
	Draft bool
	Body  map[string]any
}

// linksPage builds a page document whose layout holds one content block per
// Markdown paragraph group.
func linksPage(t *testing.T, id int, slug, title, status string, blocks ...string) map[string]any {
	t.Helper()
	layout := []any{}
	for _, md := range blocks {
		st, err := lexical.FromMarkdown(md)
		if err != nil {
			t.Fatal(err)
		}
		layout = append(layout, map[string]any{"blockType": "content", "id": fmt.Sprintf("b%d-%d", id, len(layout)),
			"richText": st})
	}
	return map[string]any{"id": id, "slug": slug, "title": title, "_status": status,
		"updatedAt": "2026-12-01T10:00:00.000Z", "layout": layout,
		"hero": map[string]any{"type": "lowImpact", "links": []any{}}}
}

func newLinksSite(t *testing.T, docs ...map[string]any) *linksSite {
	t.Helper()
	s := &linksSite{t: t, stored: map[string]map[string]any{}, newest: map[string]map[string]any{}}
	for _, d := range docs {
		id := fmt.Sprint(d["id"])
		s.stored[id] = d
		s.newest[id] = cloneJSON(d).(map[string]any)
	}
	opts := []payloadtest.Option{payloadtest.WithHandler("GET", "/api/pages", s.find)}
	for id, d := range s.stored {
		opts = append(opts,
			payloadtest.WithHandler("GET", "/api/pages/"+id, s.get(id)),
			payloadtest.WithHandler("PATCH", "/api/pages/"+id, s.patch(id)),
			payloadtest.WithHandler("GET", "/"+fmt.Sprint(d["slug"]), func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, "<html><head><title>x</title></head><body>ok</body></html>")
			}))
	}
	s.Server = payloadtest.NewServer(t, opts...)
	return s
}

// draft stores a newer draft of a page, as an editor saving without
// publishing does.
func (s *linksSite) draft(id string, change func(doc map[string]any)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := cloneJSON(s.newest[id]).(map[string]any)
	change(d)
	d["_status"] = "draft"
	d["updatedAt"] = s.tick()
	s.newest[id] = d
}

func (s *linksSite) tick() string {
	s.clock++
	return fmt.Sprintf("2026-12-11T10:%02d:00.000Z", s.clock)
}

func (s *linksSite) get(id string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reads = append(s.reads, r.URL.RawQuery)
		doc := s.stored[id]
		if r.URL.Query().Get("draft") == "true" {
			doc = s.newest[id]
		}
		writeJSON(w, 200, doc)
	}
}

func (s *linksSite) find(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = append(s.reads, r.URL.RawQuery)
	pool := s.stored
	if r.URL.Query().Get("draft") == "true" {
		pool = s.newest
	}
	var where map[string]map[string][]any
	_ = json.Unmarshal([]byte(r.URL.Query().Get("where")), &where)
	var want map[string]bool
	if in, ok := where["id"]["in"]; ok {
		want = map[string]bool{}
		for _, v := range in {
			want[fmt.Sprint(v)] = true
		}
	}
	ids := slices.Sorted(maps.Keys(pool))
	slices.SortFunc(ids, func(a, b string) int {
		x, _ := strconv.Atoi(a)
		y, _ := strconv.Atoi(b)
		return x - y
	})
	docs := []any{}
	for _, id := range ids {
		if want == nil || want[id] {
			docs = append(docs, pool[id])
		}
	}
	writeJSON(w, 200, map[string]any{"docs": docs, "totalDocs": len(docs), "limit": 100, "page": 1,
		"totalPages": 1, "hasNextPage": false, "hasPrevPage": false})
}

func (s *linksSite) patch(id string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			writeJSON(w, 400, map[string]any{"errors": []any{map[string]any{"message": "bad body " + r.Method + " " + r.Header.Get("Content-Type") + " " + string(raw[:min(len(raw), 200)])}}})
			return
		}
		draft := r.URL.Query().Get("draft") == "true"
		s.patches = append(s.patches, linksPatch{ID: id, Draft: draft, Body: body})
		doc := cloneJSON(s.newest[id]).(map[string]any)
		maps.Copy(doc, body)
		doc["updatedAt"] = s.tick()
		switch {
		case draft:
			doc["_status"] = "draft"
			s.newest[id] = doc
		default:
			if body["_status"] == nil {
				doc["_status"] = s.stored[id]["_status"]
			}
			s.stored[id] = doc
			s.newest[id] = cloneJSON(doc).(map[string]any)
		}
		writeJSON(w, 200, map[string]any{"doc": doc, "message": "Updated successfully."})
	}
}

// linksWorkspaceDir writes a workspace with the given mapping CSV.
func linksWorkspaceDir(t *testing.T, mappingCSV string, extra string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "links")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `project = "demo"
language = "de"
market = "AT"
mapping = "mapping.csv"

[collections.pages]
fields = ["layout[*].richText"]

# The test pages are a sentence long; the real density budget would allow
# no link on them.
[budgets]
per_100_words = 20.0
` + extra
	writeFile(t, dir, "links.toml", cfg)
	writeFile(t, dir, "mapping.csv", mappingCSV)
	return dir
}

// linksCLI runs pay links against a site with a workspace. The site URL is
// the fake server's, so live checks of targets stay local.
func linksCLI(t *testing.T, site *linksSite, home string, args ...string) cliResult {
	t.Helper()
	return cliRun(t, invocation{Home: home, Args: append([]string{"links"}, args...),
		Env: append(seededEnv(site.URL), "PAY_SITE_URL="+site.URL), HTTP: linksTransport})
}

// linksTransport reaches the test's own servers (the fake site and the fake
// model server); TestMain makes Go's default transport panic.
var linksTransport = &http.Transport{Proxy: http.ProxyFromEnvironment}

// linksMapping is the demo mapping for a site.
func linksMapping(site string) string {
	return "url,main_keyword,keywords,link_variants,cluster,role,language\n" +
		site + "/sardinien-urlaub,Sardinien Urlaub,Sardinien Reisen,,sardinien,hub,de\n" +
		site + "/kreta-urlaub,Kreta Urlaub,,Kreta,kreta,hub,de\n"
}

// linksDemoSite has a Sardinia page, a blog page and a Crete page; the
// target pages answer as HTML so live checks pass.
func linksDemoSite(t *testing.T) *linksSite {
	t.Helper()
	return newLinksSite(t,
		linksPage(t, 1, "sardinien-urlaub", "Sardinien Urlaub", "published",
			"Strände und Buchten: alles für den Sardinien-Urlaub."),
		linksPage(t, 2, "reiseblog", "Reiseblog", "published",
			"## Tipps\n\nEin Urlaub auf Sardinien lohnt sich im Mai.\n\nMehr zu [Kreta](pay:pages/3) gibt es auch."),
		linksPage(t, 3, "kreta-urlaub", "Kreta Urlaub", "published",
			"Kreta im Herbst ist mild. Wer Sardinien Reisen plant, vergleicht beide Inseln."),
	)
}

func strData(d map[string]any, key string) string {
	s, _ := d[key].(string)
	return s
}

func numData(d map[string]any, key string) int {
	n, _ := d[key].(json.Number)
	i, _ := strconv.Atoi(n.String())
	return i
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

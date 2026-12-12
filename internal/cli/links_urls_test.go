package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KLIXPERT-io/pay-cli/internal/payloadtest"
)

// index sync builds URLs from the url_paths template, following the category
// a page only holds the id of, and reads everything again when the URL
// settings change.
func TestLinksIndexSyncFollowsRelatedDocsInURLPaths(t *testing.T) {
	page := func(id int, slug string) map[string]any {
		p := linksPage(t, id, slug, slug, "published", "Ein Satz.")
		p["primaryCategory"] = 48
		return p
	}
	site := newLinksSite(t, page(1, "nuraghen"), page(2, "straende"))
	var categoryReads atomic.Int32
	site.Server = payloadtest.NewServer(t,
		payloadtest.WithHandler("GET", "/api/pages", site.find),
		payloadtest.WithHandler("GET", "/api/categories/48", func(w http.ResponseWriter, _ *http.Request) {
			categoryReads.Add(1)
			writeJSON(w, 200, map[string]any{"id": 48, "slug": "sardinien"})
		}))
	home := t.TempDir()
	config := func(slash string) {
		body := "[profiles.default]\ntrailing_slash = " + slash + "\n" +
			"[profiles.default.url_paths]\npages = \"/blog/{primaryCategory:categories.slug}/{slug}\"\n"
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")

	config("true")
	mustOK(t, linksCLI(t, site, home, "index", "sync", "--dir", dir))
	index := func() string {
		raw, err := os.ReadFile(filepath.Join(dir, "state", "index.json"))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if got := index(); !strings.Contains(got, site.URL+"/blog/sardinien/nuraghen/\"") ||
		!strings.Contains(got, site.URL+"/blog/sardinien/straende/\"") {
		t.Fatalf("index URLs:\n%s", got)
	}
	if n := categoryReads.Load(); n != 1 {
		t.Errorf("category read %d times, want once", n)
	}

	config("false")
	r := mustOK(t, linksCLI(t, site, home, "index", "sync", "--dir", dir))
	if got := index(); !strings.Contains(got, site.URL+"/blog/sardinien/nuraghen\"") {
		t.Fatalf("a changed URL setting did not re-read the index:\n%s\n%s", r.Stdout, got)
	}
}

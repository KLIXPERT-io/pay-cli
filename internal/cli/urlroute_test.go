package cli

import (
	"errors"
	"fmt"
	"testing"

	"github.com/KLIXPERT-io/interlink/content"
	"github.com/KLIXPERT-io/interlink/ledger"
	"github.com/KLIXPERT-io/interlink/mapping"

	"github.com/KLIXPERT-io/pay-cli/internal/payload"
)

func crumbs(url string) []any {
	return []any{map[string]any{"url": "/first"}, map[string]any{"url": url}}
}

func TestResolveFrontendPathRoutes(t *testing.T) {
	follow := func(collection, field, target string, id any) (payload.Doc, string, error) {
		if target == "" && field == "known" {
			target = "categories"
		}
		if target != "categories" || fmt.Sprint(id) != "48" {
			return nil, "", errors.New("no such document")
		}
		return payload.Doc{"slug": "sardinien"}, target, nil
	}
	for _, tc := range []struct {
		name, tmpl   string
		slash        bool
		doc          payload.Doc
		path, source string
	}{
		{"no template keeps breadcrumbs", "", false, payload.Doc{"slug": "b", "breadcrumbs": crumbs("/a/b")}, "/a/b", PathSourceBreadcrumbs},
		{"template beats breadcrumbs", "/x/{slug}", false, payload.Doc{"slug": "b", "breadcrumbs": crumbs("/a/b")}, "/x/b", PathSourceTemplate},
		{"breadcrumb url in a template", "/reiseziele{breadcrumbs.-1.url}/", true, payload.Doc{"breadcrumbs": crumbs("/italien/sardinien")}, "/reiseziele/italien/sardinien/", PathSourceTemplate},
		{"trailing slash", "", true, payload.Doc{"breadcrumbs": crumbs("/sardinien-urlaub")}, "/sardinien-urlaub/", PathSourceBreadcrumbs},
		{"home", "", true, payload.Doc{"breadcrumbs": crumbs("/home")}, "/", PathSourceHome},
		{"home through a slashed template", "/{slug}/", false, payload.Doc{"slug": "home"}, "/", PathSourceHome},
		{"slash before a query", "/p?id={id}", true, payload.Doc{"id": float64(7)}, "/p/?id=7", PathSourceTemplate},
		{"related by named collection", "/blog/{primaryCategory:categories.slug}/{slug}", true, payload.Doc{"slug": "p", "primaryCategory": float64(48)}, "/blog/sardinien/p/", PathSourceTemplate},
		{"related by schema", "/blog/{known.slug}", false, payload.Doc{"known": float64(48)}, "/blog/sardinien", PathSourceTemplate},
		{"related in a list", "/c/{categories:categories.0.slug}", false, payload.Doc{"categories": []any{float64(48)}}, "/c/sardinien", PathSourceTemplate},
		{"populated relationship", "/blog/{primaryCategory.slug}", false, payload.Doc{"primaryCategory": map[string]any{"slug": "s"}}, "/blog/s", PathSourceTemplate},
		{"polymorphic relationship", "/{ref.slug}", false, payload.Doc{"ref": map[string]any{"relationTo": "categories", "value": float64(48)}}, "/sardinien", PathSourceTemplate},
	} {
		path, source, err := resolveFrontendPath("posts", tc.doc,
			urlRoute{Template: tc.tmpl, TrailingSlash: tc.slash, Follow: follow})
		if err != nil || path != tc.path || source != tc.source {
			t.Errorf("%s: got %q (%s) err %v, want %q (%s)", tc.name, path, source, err, tc.path, tc.source)
		}
	}
	for _, doc := range []payload.Doc{{"slug": "p"}, {"slug": "p", "primaryCategory": nil}, {"slug": "p", "primaryCategory": float64(1)}} {
		if path, _, err := resolveFrontendPath("posts", doc,
			urlRoute{Template: "/blog/{primaryCategory:categories.slug}/{slug}", Follow: follow}); err == nil {
			t.Errorf("%v resolved to %q, want an error", doc, path)
		}
	}
}

func TestAlignURLsIgnoresTrailingSlash(t *testing.T) {
	idx := &ledger.Index{Pages: map[string]*content.Page{}}
	ref := func(id string) content.Ref { return content.Ref{Collection: "pages", ID: id} }
	idx.Put(&content.Page{Ref: ref("1"), URL: "https://s.test/urlaub"})
	idx.Put(&content.Page{Ref: ref("2"), URL: "https://s.test/kulinarik",
		Links: []content.Link{{Target: "https://s.test/urlaub"}, {Target: "https://s.test/kulinarik/"}}})
	snap := &mapping.Snapshot{Targets: []mapping.Target{{URL: "https://s.test/urlaub/"}}}
	alignURLs(idx, snap)

	if got := idx.Get(ref("1")).URL; got != "https://s.test/urlaub/" {
		t.Errorf("target page URL = %q", got)
	}
	p := idx.Get(ref("2"))
	if p.Links[0].Target != "https://s.test/urlaub/" || p.Links[1].Target != p.URL {
		t.Errorf("link targets = %+v, page %q", p.Links, p.URL)
	}
	rep := buildGraph(idx, ledger.NewBook(), snap, snap.Targets, 0)
	if len(rep.UnindexedTargets) != 0 || rep.Targets[0].Inbound != 1 {
		t.Errorf("unindexed %v, inbound %d", rep.UnindexedTargets, rep.Targets[0].Inbound)
	}
	if got := resolveMapping(snap, "https://s.test/urlaub"); len(got) != 1 {
		t.Errorf("slashless lookup found %d targets", len(got))
	}
}

package cli

// A trailing slash is not a different page. The engine compares URLs as
// strings (self links, links a page already has, inbound counts, target
// lookup), so every page URL and link target takes one spelling: the
// mapping's where it has the page, else the page's own.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/KLIXPERT-io/interlink/content"
	"github.com/KLIXPERT-io/interlink/ledger"
	"github.com/KLIXPERT-io/interlink/mapping"
)

// slashless is a URL without the slash that ends its path; "/" stays, and so
// does anything with a query or a fragment.
func slashless(u string) string {
	if strings.ContainsAny(u, "?#") {
		return u
	}
	t := strings.TrimSuffix(u, "/")
	if i := strings.Index(t, "://"); i >= 0 && !strings.Contains(t[i+3:], "/") {
		return t + "/"
	}
	return t
}

func sameURL(a, b string) bool { return slashless(a) == slashless(b) }

// resolveMapping is mapping.Resolve, where a URL or path that differs only in
// its trailing slash still names its target.
func resolveMapping(snap *mapping.Snapshot, q string) []mapping.Match {
	ms := mapping.Resolve(snap, q)
	q = strings.TrimSpace(q)
	if len(ms) > 0 || (!strings.HasPrefix(q, "/") && !strings.Contains(q, "://")) {
		return ms
	}
	other, cut := strings.CutSuffix(q, "/")
	if !cut {
		other = q + "/"
	}
	return mapping.Resolve(snap, other)
}

// urlSpellings is the one spelling of every URL the mapping and the index
// know, by its slashless form.
type urlSpellings struct {
	targets map[string]bool
	by      map[string]string
}

func newURLSpellings(idx *ledger.Index, snap *mapping.Snapshot) urlSpellings {
	s := urlSpellings{targets: map[string]bool{}, by: map[string]string{}}
	for _, p := range idx.List() {
		if p.URL != "" && s.by[slashless(p.URL)] == "" {
			s.by[slashless(p.URL)] = p.URL
		}
	}
	claimed := map[string]string{}
	for _, t := range snap.Targets {
		s.targets[t.URL] = true
		k := slashless(t.URL)
		if other, ok := claimed[k]; ok && other != t.URL {
			// The mapping itself tells both spellings apart: keep them apart.
			delete(s.by, k)
			continue
		}
		claimed[k] = t.URL
		s.by[k] = t.URL
	}
	return s
}

func (s urlSpellings) of(u string) string {
	if u == "" || s.targets[u] {
		return u
	}
	if v := s.by[slashless(u)]; v != "" {
		return v
	}
	return u
}

// page respells one page and seals it again when something changed.
func (s urlSpellings) page(p *content.Page) {
	changed := false
	if u := s.of(p.URL); u != p.URL {
		p.URL, changed = u, true
	}
	for i := range p.Links {
		l := &p.Links[i]
		if strings.HasPrefix(l.Target, "doc:") {
			continue
		}
		if u := s.of(l.Target); u != l.Target {
			l.Target, changed = u, true
		}
	}
	if changed {
		p.Seal()
	}
}

func alignURLs(idx *ledger.Index, snap *mapping.Snapshot) urlSpellings {
	s := newURLSpellings(idx, snap)
	for _, p := range idx.List() {
		s.page(p)
	}
	return s
}

// linksURLsFile records the settings the index's URLs were built with.
const linksURLsFile = "state/urls.json"

type linksURLs struct {
	Format   int    `json:"format"`
	Settings string `json:"settings"`
}

// urlSettings fingerprints everything that decides a page's URL.
func urlSettings(siteURL string, paths map[string]string, slash bool, locale string) string {
	raw, _ := json.Marshal([]any{siteURL, paths, slash, locale})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func (ws *linksWorkspace) urlSettingsStored() (string, error) {
	raw, ok, err := ws.readState(linksURLsFile)
	if err != nil || !ok {
		return "", err
	}
	var v linksURLs
	// An unreadable file leaves v empty, which reads as changed: the index is
	// read again and the file rewritten.
	_ = json.Unmarshal(raw, &v)
	return v.Settings, nil
}

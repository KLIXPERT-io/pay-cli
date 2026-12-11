package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KLIXPERT-io/pay-cli/internal/lexical"
)

// linksHome is a PAY_HOME with the recorded discovery seeded: in it,
// pages has drafts, as on a real site.
func linksHome(t *testing.T, site *linksSite) string {
	t.Helper()
	home := t.TempDir()
	seedDiscovery(t, home, site.URL)
	return home
}

// mustOK fails the test unless the run exited 0.
func mustOK(t *testing.T, r cliResult) cliResult {
	t.Helper()
	if r.Code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", r.Code, r.Stdout, r.Stderr)
	}
	return r
}

// linksProposals lists the proposals of a workspace.
func linksProposals(t *testing.T, site *linksSite, home, dir string, args ...string) []map[string]any {
	t.Helper()
	r := mustOK(t, linksCLI(t, site, home, append([]string{"proposals", "list", "--dir", dir}, args...)...))
	raw, _ := r.data(t)["proposals"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, x := range raw {
		out = append(out, x.(map[string]any))
	}
	return out
}

func findProposal(t *testing.T, ps []map[string]any, anchor string) map[string]any {
	t.Helper()
	for _, p := range ps {
		if p["anchor"] == anchor {
			return p
		}
	}
	t.Fatalf("no proposal with anchor %q in %v", anchor, ps)
	return nil
}

// pageText is the plain text and the links of a stored page's layout.
func pageLinks(t *testing.T, doc map[string]any) (text string, links []lexical.Link) {
	t.Helper()
	layout, _ := doc["layout"].([]any)
	var parts []string
	for _, b := range layout {
		st := b.(map[string]any)["richText"]
		for _, blk := range lexical.Blocks(st) {
			parts = append(parts, blk.Text)
			links = append(links, blk.Links...)
		}
	}
	return strings.Join(parts, "\n"), links
}

func TestLinksFlowFromIndexToRevert(t *testing.T) {
	site := linksDemoSite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")

	// index sync reads the three pages, their paragraphs and the one link.
	r := mustOK(t, linksCLI(t, site, home, "index", "sync", "--dir", dir))
	d := r.data(t)
	if numData(d, "pages") != 3 || numData(d, "links") != 1 {
		t.Fatalf("index sync: %v", d)
	}

	// basics run finds "Sardinien Reisen" on the Crete page; the Crete page's
	// own name is a self link and the blog's Kreta is already a link.
	r = mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-sync", "--no-models"))
	d = r.data(t)
	if numData(d, "added") < 1 {
		t.Fatalf("basics run added nothing: %s", r.Stdout)
	}
	ps := linksProposals(t, site, home, dir, "--status", "proposed")
	p := findProposal(t, ps, "Sardinien Reisen")
	if p["target"] != site.URL+"/sardinien-urlaub" || p["source"] != "pages/3" || p["band"] != "unjudged" {
		t.Fatalf("proposal: %v", p)
	}
	for _, q := range ps {
		if q["anchor"] == "Kreta" || q["anchor"] == "Kreta Urlaub" {
			t.Fatalf("a self or duplicate link was proposed: %v", q)
		}
	}
	id := p["id"].(string)

	// A second cycle finds the same proposal again and adds nothing.
	r = mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-sync", "--no-models"))
	if numData(r.data(t), "added") != 0 {
		t.Fatalf("the second cycle added proposals: %s", r.Stdout)
	}

	// apply refuses what nobody approved.
	r = linksCLI(t, site, home, "apply", id, "--dir", dir, "--yes")
	if r.Code == 0 || r.code(t) != "proposal_state" {
		t.Fatalf("apply of an unapproved proposal: exit %d %s", r.Code, r.Stdout)
	}
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", id, "--dir", dir, "--by", "tester"))

	// apply writes a draft: one PATCH with draft=true, the link in it, the
	// published page untouched.
	r = mustOK(t, linksCLI(t, site, home, "apply", id, "--dir", dir, "--yes"))
	if len(site.patches) != 1 || !site.patches[0].Draft || site.patches[0].ID != "3" {
		t.Fatalf("patches: %+v", site.patches)
	}
	text, links := pageLinks(t, site.newest["3"])
	if len(links) != 1 || links[0].Text != "Sardinien Reisen" || links[0].DocID != "1" || links[0].LinkType != "internal" {
		t.Fatalf("draft links: %+v", links)
	}
	if want := "Kreta im Herbst ist mild. Wer Sardinien Reisen plant, vergleicht beide Inseln."; text != want {
		t.Fatalf("the text changed: %q", text)
	}
	if _, pub := pageLinks(t, site.stored["3"]); len(pub) != 0 {
		t.Fatalf("the published page changed: %+v", pub)
	}
	if got := findProposal(t, linksProposals(t, site, home, dir), "Sardinien Reisen")["status"]; got != "drafted" {
		t.Fatalf("status after apply: %v", got)
	}

	// publish makes it live.
	mustOK(t, linksCLI(t, site, home, "publish", id, "--dir", dir, "--yes"))
	if _, pub := pageLinks(t, site.stored["3"]); len(pub) != 1 || site.stored["3"]["_status"] != "published" {
		t.Fatalf("published page: %v", site.stored["3"])
	}

	// verify finds it on the published page.
	r = mustOK(t, linksCLI(t, site, home, "verify", "--dir", dir, "--live"))
	d = r.data(t)
	if numData(d["by_state"].(map[string]any), "present") != 1 {
		t.Fatalf("verify: %s", r.Stdout)
	}
	if got := findProposal(t, linksProposals(t, site, home, dir), "Sardinien Reisen")["status"]; got != "verified" {
		t.Fatalf("status after verify: %v", got)
	}

	// The graph now counts the engine's link.
	r = mustOK(t, linksCLI(t, site, home, "index", "sync", "--dir", dir))
	r = mustOK(t, linksCLI(t, site, home, "graph", "report", "--dir", dir, "--target", site.URL+"/sardinien-urlaub"))
	if !strings.Contains(r.Stdout, `"inbound": 1`) {
		t.Fatalf("graph after publish: %s", r.Stdout)
	}

	// revert takes it back and publishes the removal; the text is as before.
	mustOK(t, linksCLI(t, site, home, "revert", id, "--dir", dir, "--yes"))
	text, links = pageLinks(t, site.stored["3"])
	if len(links) != 0 || !strings.Contains(text, "Wer Sardinien Reisen plant") {
		t.Fatalf("after revert: %q %+v", text, links)
	}
	if got := findProposal(t, linksProposals(t, site, home, dir), "Sardinien Reisen")["status"]; got != "reverted" {
		t.Fatalf("status after revert: %v", got)
	}
}

func TestLinksApplyLeavesAnEditorsDraftAlone(t *testing.T) {
	site := linksDemoSite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-models"))
	id := findProposal(t, linksProposals(t, site, home, dir), "Sardinien Reisen")["id"].(string)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", id, "--dir", dir))

	// An editor saves a draft of the page without publishing it.
	site.draft("3", func(doc map[string]any) { doc["title"] = "Kreta Urlaub (neu)" })
	r := linksCLI(t, site, home, "apply", id, "--dir", dir, "--yes")
	if r.Code == 0 || !strings.Contains(r.Stdout, "pending_draft") {
		t.Fatalf("apply over a pending draft: exit %d %s", r.Code, r.Stdout)
	}
	if len(site.patches) != 0 {
		t.Fatalf("the page was written: %+v", site.patches)
	}
	if got := findProposal(t, linksProposals(t, site, home, dir), "Sardinien Reisen")["status"]; got != "approved" {
		t.Fatalf("the proposal should wait, approved: %v", got)
	}
}

func TestLinksApplyMarksAChangedParagraphStale(t *testing.T) {
	site := linksDemoSite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-models"))
	id := findProposal(t, linksProposals(t, site, home, dir), "Sardinien Reisen")["id"].(string)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", id, "--dir", dir))

	// The paragraph is rewritten and published.
	page := linksPage(t, 3, "kreta-urlaub", "Kreta Urlaub", "published", "Kreta im Herbst ist mild und ruhig.")
	site.stored["3"], site.newest["3"] = page, cloneJSON(page).(map[string]any)

	r := mustOK(t, linksCLI(t, site, home, "apply", id, "--dir", dir, "--yes"))
	if !strings.Contains(r.Stdout, `"stale"`) || len(site.patches) != 0 {
		t.Fatalf("apply on a changed paragraph: %s %+v", r.Stdout, site.patches)
	}
	if got := findProposal(t, linksProposals(t, site, home, dir), "Sardinien Reisen")["status"]; got != "stale" {
		t.Fatalf("status: %v", got)
	}
}

func TestLinksRejectionIsRemembered(t *testing.T) {
	site := linksDemoSite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-models"))
	id := findProposal(t, linksProposals(t, site, home, dir), "Sardinien Reisen")["id"].(string)
	mustOK(t, linksCLI(t, site, home, "proposals", "reject", id, "--dir", dir, "--note", "falscher Kontext", "--by", "tester"))

	r := mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-sync", "--no-models"))
	d := r.data(t)
	if numData(d, "added") != 0 || numData(d["scan"].(map[string]any)["failed"].(map[string]any), "rejected_before") != 1 {
		t.Fatalf("a rejected proposal came back: %s", r.Stdout)
	}
	p := findProposal(t, linksProposals(t, site, home, dir, "--status", "rejected"), "Sardinien Reisen")
	if p["status"] != "rejected" {
		t.Fatalf("status: %v", p)
	}
}

func TestLinksProposalsExport(t *testing.T) {
	site := linksDemoSite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-models"))

	r := mustOK(t, linksCLI(t, site, home, "proposals", "export", "--dir", dir, "--format", "md"))
	sheet := strData(r.data(t), "sheet")
	if !containsAll(sheet, "# Link proposals", "**[Sardinien Reisen]**", site.URL+"/sardinien-urlaub") {
		t.Fatalf("markdown sheet:\n%s", sheet)
	}
	out := filepath.Join(t.TempDir(), "review.html")
	mustOK(t, linksCLI(t, site, home, "proposals", "export", "--dir", dir, "--format", "html", "--out", out))
	html, err := os.ReadFile(out)
	if err != nil || !containsAll(string(html), "<mark>Sardinien Reisen</mark>", "<!DOCTYPE html>") {
		t.Fatalf("html sheet (%v):\n%s", err, html)
	}
	r = mustOK(t, linksCLI(t, site, home, "proposals", "export", "--dir", dir, "--format", "json"))
	var ps []map[string]any
	if err := json.Unmarshal([]byte(strData(r.data(t), "sheet")), &ps); err != nil || len(ps) == 0 {
		t.Fatalf("json sheet: %v %s", err, r.Stdout)
	}
}

func TestLinksWriteCommandsNeedConfirmation(t *testing.T) {
	site := linksDemoSite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-models"))
	id := findProposal(t, linksProposals(t, site, home, dir), "Sardinien Reisen")["id"].(string)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", id, "--dir", dir))
	r := linksCLI(t, site, home, "apply", id, "--dir", dir)
	if r.Code != 11 || len(site.patches) != 0 {
		t.Fatalf("apply without --yes: exit %d, %d patches\n%s", r.Code, len(site.patches), r.Stdout)
	}
}

package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KLIXPERT-io/pay-cli/internal/payloadtest"
)

// The tests in this file pin the write path's safety rules: what the engine
// may publish, which drafts it may treat as its own, and what it must never
// propose again.

// safetySite has one page (pages/4) with two linkable phrases in two
// paragraphs: "Sardinien Reisen" (→ /sardinien-urlaub/) and "Kreta"
// (→ /kreta-urlaub/).
func safetySite(t *testing.T) *linksSite {
	t.Helper()
	return newLinksSite(t,
		linksPage(t, 1, "sardinien-urlaub", "Sardinien Urlaub", "published",
			"Strände und Buchten: alles für den Sardinien-Urlaub."),
		linksPage(t, 3, "kreta-urlaub", "Kreta Urlaub", "published",
			"Die Insel im Herbst ist mild."),
		linksPage(t, 4, "korsika", "Korsika", "published",
			"Wer Sardinien Reisen plant, liest hier weiter und lange.",
			"Auch Kreta ist im Herbst schön und ruhig, sagen viele."),
	)
}

// safetyProposals runs one cycle and returns the ids of the two proposals on
// pages/4.
func safetyProposals(t *testing.T, site *linksSite, home, dir string) (sardinien, kreta string) {
	t.Helper()
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-models"))
	ps := linksProposals(t, site, home, dir)
	a := findProposal(t, ps, "Sardinien Reisen")
	b := findProposal(t, ps, "Kreta")
	if !strings.HasPrefix(a["source"].(string), "pages/4") || !strings.HasPrefix(b["source"].(string), "pages/4") {
		t.Fatalf("sources: %v, %v", a["source"], b["source"])
	}
	return a["id"].(string), b["id"].(string)
}

func proposalStatus(t *testing.T, site *linksSite, home, dir, anchor string) any {
	t.Helper()
	return findProposal(t, linksProposals(t, site, home, dir), anchor)["status"]
}

func failureCodes(t *testing.T, r cliResult) []string {
	t.Helper()
	var env struct {
		Error struct {
			Failures []struct {
				Code string `json:"code"`
			} `json:"failures"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(r.Stdout), &env); err != nil {
		t.Fatalf("envelope: %v\n%s", err, r.Stdout)
	}
	var out []string
	for _, f := range env.Error.Failures {
		out = append(out, f.Code)
	}
	return out
}

func TestLinksRevertRefusesToPublishAnotherDraft(t *testing.T) {
	site := safetySite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	a, b := safetyProposals(t, site, home, dir)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", a, "--dir", dir))
	mustOK(t, linksCLI(t, site, home, "apply", a, "--dir", dir, "--yes"))
	mustOK(t, linksCLI(t, site, home, "publish", a, "--dir", dir, "--yes"))
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", b, "--dir", dir))
	mustOK(t, linksCLI(t, site, home, "apply", b, "--dir", dir, "--yes"))

	// Reverting the live link would publish the page, and with it the
	// drafted link nobody approved for publishing.
	r := linksCLI(t, site, home, "revert", a, "--dir", dir, "--yes")
	if r.Code == 0 || !strings.Contains(strings.Join(failureCodes(t, r), ","), "unpublished_links") {
		t.Fatalf("revert = exit %d, want unpublished_links\n%s", r.Code, r.Stdout)
	}
	if _, live := pageLinks(t, site.stored["4"]); len(live) != 1 || live[0].Text != "Sardinien Reisen" {
		t.Fatalf("live links after the refused revert: %+v", live)
	}
	if st := proposalStatus(t, site, home, dir, "Kreta"); st != "drafted" {
		t.Fatalf("Kreta = %v, want drafted", st)
	}

	// Taking both back in one call is allowed.
	mustOK(t, linksCLI(t, site, home, "revert", a, b, "--dir", dir, "--yes"))
	if _, live := pageLinks(t, site.stored["4"]); len(live) != 0 {
		t.Fatalf("live links after reverting both: %+v", live)
	}
}

func TestLinksEngineDraftsDoNotLockTheEngineOut(t *testing.T) {
	site := safetySite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	a, b := safetyProposals(t, site, home, dir)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", a, b, "--dir", dir))
	mustOK(t, linksCLI(t, site, home, "apply", a, "--dir", dir, "--yes"))

	// The next cycle sees the engine's own draft: the other approval stays.
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-models"))
	if st := proposalStatus(t, site, home, dir, "Kreta"); st != "approved" {
		t.Fatalf("Kreta after a cycle over the engine's draft = %v, want approved", st)
	}

	// Writing into its own draft, taking a link back as a draft, then
	// publishing what is left: none of it is someone else's work.
	mustOK(t, linksCLI(t, site, home, "apply", b, "--dir", dir, "--yes"))
	mustOK(t, linksCLI(t, site, home, "revert", a, "--dir", dir, "--yes", "--draft-only"))
	mustOK(t, linksCLI(t, site, home, "publish", b, "--dir", dir, "--yes"))
	if _, live := pageLinks(t, site.stored["4"]); len(live) != 1 || live[0].Text != "Kreta" {
		t.Fatalf("live links: %+v", live)
	}

	// An editor's draft after that is theirs again.
	site.draft("4", func(doc map[string]any) { doc["title"] = "Korsika (neu)" })
	r := linksCLI(t, site, home, "revert", b, "--dir", dir, "--yes")
	if codes := failureCodes(t, r); len(codes) != 1 || codes[0] != "pending_draft" {
		t.Fatalf("revert over an editor's draft = %v, want pending_draft\n%s", codes, r.Stdout)
	}
}

func TestLinksApplyPublishWritesADraftThenPublishes(t *testing.T) {
	site := safetySite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	a, b := safetyProposals(t, site, home, dir)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", a, b, "--dir", dir))
	mustOK(t, linksCLI(t, site, home, "apply", a, "--dir", dir, "--yes"))

	// A's draft is on the page and nobody approved publishing it.
	r := linksCLI(t, site, home, "apply", b, "--dir", dir, "--yes", "--publish")
	if codes := failureCodes(t, r); len(codes) != 1 || codes[0] != "unpublished_links" {
		t.Fatalf("apply --publish over another engine draft = %v\n%s", codes, r.Stdout)
	}
	mustOK(t, linksCLI(t, site, home, "publish", a, "--dir", dir, "--yes"))

	before := len(site.patches)
	mustOK(t, linksCLI(t, site, home, "apply", b, "--dir", dir, "--yes", "--publish"))
	if p := site.patches[before]; !p.Draft {
		t.Fatalf("apply --publish must write a draft first, then publish: %+v", site.patches[before:])
	}
	if _, live := pageLinks(t, site.stored["4"]); len(live) != 2 {
		t.Fatalf("live links: %+v", live)
	}
	if st := proposalStatus(t, site, home, dir, "Kreta"); st != "published" {
		t.Fatalf("Kreta = %v, want published", st)
	}
}

func TestLinksPublishNeedsTheLinkOnThePage(t *testing.T) {
	site := safetySite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	a, _ := safetyProposals(t, site, home, dir)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", a, "--dir", dir))
	mustOK(t, linksCLI(t, site, home, "apply", a, "--dir", dir, "--yes"))

	// The editor publishes a version without the engine's link.
	page := linksPage(t, 4, "korsika", "Korsika", "published",
		"Wer Sardinien Reisen plant, liest hier weiter und lange.",
		"Auch Kreta ist im Herbst schön und ruhig, sagen viele.")
	page["updatedAt"] = "2026-12-11T11:59:00.000Z"
	site.stored["4"], site.newest["4"] = page, cloneJSON(page).(map[string]any)

	r := linksCLI(t, site, home, "publish", a, "--dir", dir, "--yes")
	if codes := failureCodes(t, r); len(codes) != 1 || codes[0] != "link_missing" {
		t.Fatalf("publish = %v, want link_missing\n%s", codes, r.Stdout)
	}
	if st := proposalStatus(t, site, home, dir, "Sardinien Reisen"); st != "drafted" {
		t.Fatalf("status = %v, want drafted", st)
	}
}

func TestLinksBasicsDryRunWritesNoState(t *testing.T) {
	site := safetySite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-models", "--dry-run"))
	for _, f := range []string{"state/index.json", "state/runs.jsonl", "state/proposals.json", "state/lock"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("a dry run wrote %s", f)
		}
	}
}

func TestLinksWrapAndInsertionInOneParagraph(t *testing.T) {
	site := safetySite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	a, b := safetyProposals(t, site, home, dir)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", a, "--dir", dir))

	// Hand-build an approved priority-2 proposal for Kreta in A's paragraph.
	path := filepath.Join(dir, "state", "proposals.json")
	var book map[string]any
	if err := json.Unmarshal(readFileT(t, path), &book); err != nil {
		t.Fatal(err)
	}
	ps := book["proposals"].([]any)
	var pa, pb map[string]any
	for _, x := range ps {
		switch m := x.(map[string]any); m["id"] {
		case a:
			pa = m
		case b:
			pb = m
		}
	}
	ins := cloneJSON(pa).(map[string]any)
	orig := pa["original"].(string)
	text := " Mehr zu Kreta hier."
	proposed := orig + text
	at := strings.Index(proposed, "Kreta")
	ins["id"], ins["mode"], ins["priority"] = "lp-insert00001", "optimize", 2
	ins["insert"] = map[string]any{"at": len(orig), "text": text}
	ins["proposed"], ins["anchor"], ins["target"] = proposed, "Kreta", pb["target"]
	ins["span"] = map[string]any{"start": at, "end": at + len("Kreta")}
	ins["match"] = map[string]any{"phrase": "Kreta Urlaub", "via": "drafted", "source": "main_keyword"}
	book["proposals"] = append(ps, ins)
	out, _ := json.Marshal(book)
	writeFile(t, filepath.Dir(path), "proposals.json", string(out))

	mustOK(t, linksCLI(t, site, home, "apply", a, "lp-insert00001", "--dir", dir, "--yes"))
	got, links := pageLinks(t, site.newest["4"])
	if !strings.Contains(got, "plant, liest hier weiter und lange. Mehr zu Kreta hier.") || len(links) != 2 {
		t.Fatalf("draft = %q, links %+v", got, links)
	}
	for _, id := range []string{a, "lp-insert00001"} {
		var st any
		for _, p := range linksProposals(t, site, home, dir) {
			if p["id"] == id {
				st = p["status"]
			}
		}
		if st != "drafted" {
			t.Errorf("%s = %v, want drafted", id, st)
		}
	}
}

func TestLinksARemovedLinkIsNotProposedAgain(t *testing.T) {
	site := safetySite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	a, _ := safetyProposals(t, site, home, dir)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", a, "--dir", dir))
	mustOK(t, linksCLI(t, site, home, "apply", a, "--dir", dir, "--yes", "--publish"))

	// The editor removes the link and adds a paragraph above, so the
	// paragraph's node path shifts and a new proposal would get a new id.
	page := linksPage(t, 4, "korsika", "Korsika", "published",
		"Ein neuer Absatz ganz oben auf der Seite.",
		"Wer Sardinien Reisen plant, liest hier weiter und lange.",
		"Auch Kreta ist im Herbst schön und ruhig, sagen viele.")
	page["updatedAt"] = "2026-12-11T11:59:00.000Z"
	site.stored["4"], site.newest["4"] = page, cloneJSON(page).(map[string]any)
	mustOK(t, linksCLI(t, site, home, "verify", "--dir", dir))
	if st := proposalStatus(t, site, home, dir, "Sardinien Reisen"); st != "reverted" {
		t.Fatalf("after verify = %v, want reverted", st)
	}
	mustOK(t, linksCLI(t, site, home, "basics", "run", "--dir", dir, "--no-models"))
	for _, p := range linksProposals(t, site, home, dir) {
		if p["anchor"] == "Sardinien Reisen" && p["source"] == "pages/4" && p["status"] == "proposed" {
			t.Fatalf("the link the editor removed is proposed again: %v", p["id"])
		}
	}
}

func TestLinksReadsALocaleWithoutFallback(t *testing.T) {
	site := safetySite(t)
	home := linksHome(t, site)
	seedLocalized(t, home, site.URL) // localisation not known to be off
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	cfg := filepath.Join(dir, "links.toml")
	writeFile(t, dir, "links.toml", "locale = \"de\"\n"+string(readFileT(t, cfg)))
	a, _ := safetyProposals(t, site, home, dir)
	mustOK(t, linksCLI(t, site, home, "proposals", "approve", a, "--dir", dir))
	mustOK(t, linksCLI(t, site, home, "apply", a, "--dir", dir, "--yes"))
	full := 0
	for _, q := range site.reads {
		if strings.Contains(q, "select") {
			continue // id and status listings: no field content
		}
		full++
		if !strings.Contains(q, "fallback-locale=none") {
			t.Errorf("a read of page content used the fallback locale: %s", q)
		}
	}
	if full < 3 { // the index, apply's read and the read-back
		t.Fatalf("only %d content reads recorded: %q", full, site.reads)
	}
}

func TestLinksLockOfACrashedRunIsTakenOver(t *testing.T) {
	site := safetySite(t)
	home := linksHome(t, site)
	dir := linksWorkspaceDir(t, linksMapping(site.URL), "")
	host, _ := os.Hostname()
	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	lock := func(pid int) {
		writeFile(t, filepath.Join(dir, "state"), "lock",
			fmt.Sprintf("basics run\n%d\n%s\n%s\n", pid, payloadtest.Epoch.Format(time.RFC3339Nano), host))
	}

	// A process that ran and exited: its pid is free.
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Skip("no `true` binary:", err)
	}
	lock(c.Process.Pid)
	r := linksCLI(t, site, home, "index", "sync", "--dir", dir)
	mustOK(t, r)
	if !strings.Contains(r.Stdout, "links_lock_taken_over") {
		t.Fatalf("no takeover warning:\n%s", r.Stdout)
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "lock")); err == nil {
		t.Fatal("the run left its lock behind")
	}

	// A live process holds it: wait.
	lock(os.Getpid())
	r = linksCLI(t, site, home, "index", "sync", "--dir", dir)
	if r.Code != 3 || !strings.Contains(r.Stdout, "links_locked") {
		t.Fatalf("index sync under a live lock = exit %d\n%s", r.Code, r.Stdout)
	}
}

func readFileT(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

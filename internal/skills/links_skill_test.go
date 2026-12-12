package skills

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
)

// wantLinksFiles is the pay-links skill's tree. SKILL.md links to each
// reference by name, so a missing file is a dangling link in the skill.
var wantLinksFiles = []string{
	"SKILL.md",
	"references/errors.md",
	"references/inputs.md",
	"references/proposals.md",
	"references/workspace.md",
}

func TestSkillNames(t *testing.T) {
	got := SkillNames()
	if strings.Join(got, ",") != Name+","+LinksName {
		t.Fatalf("SkillNames() = %v, want [%s %s]", got, Name, LinksName)
	}
	got[0] = "mutated"
	if SkillNames()[0] != Name {
		t.Fatal("SkillNames returned the package's own slice")
	}
}

func TestLinksSkillFiles(t *testing.T) {
	got := NamesOf(LinksName)
	if strings.Join(got, "\n") != strings.Join(wantLinksFiles, "\n") {
		t.Fatalf("embedded files = %v, want %v", got, wantLinksFiles)
	}
	skill, err := ReadOf(LinksName, SkillFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range wantLinksFiles[1:] {
		if !strings.Contains(string(skill), "`"+f+"`") {
			t.Errorf("SKILL.md never points to %s", f)
		}
	}
	// No reference may point to a file the skill does not ship.
	ref := regexp.MustCompile("`(references/[a-z-]+\\.md)`")
	for _, f := range FilesOf(LinksName) {
		for _, m := range ref.FindAllStringSubmatch(string(f.Data), -1) {
			if m[1] == "references/errors.md" && strings.Contains(string(f.Data), "skill's `references/errors.md`") {
				continue // the pay skill's errors.md, named as such
			}
			if _, err := ReadOf(LinksName, m[1]); err != nil {
				t.Errorf("%s points to %s, which the skill does not ship", f.Path, m[1])
			}
		}
	}
}

func TestLinksSkillFrontmatter(t *testing.T) {
	b, err := ReadOf(LinksName, SkillFile)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.HasPrefix(s, "---\n") {
		t.Fatal("SKILL.md must start with YAML frontmatter")
	}
	end := strings.Index(s[4:], "\n---\n")
	if end < 0 {
		t.Fatal("SKILL.md frontmatter is not terminated")
	}
	front := s[4 : 4+end]
	if !strings.Contains(front, "name: "+LinksName+"\n") {
		t.Errorf("frontmatter name must be %s (the directory name):\n%s", LinksName, front)
	}
	for _, want := range []string{"internal links", "keyword mapping", "orphan pages", "link proposals", "`pay links`"} {
		if !strings.Contains(front, want) {
			t.Errorf("frontmatter description is missing the trigger %q", want)
		}
	}
}

// TestLinksSkillTeachesTheRules pins the sentences that stop an agent from
// making a person's decision or working around an editor: each one guards a
// write that cannot be taken back quietly.
func TestLinksSkillTeachesTheRules(t *testing.T) {
	b, err := ReadOf(LinksName, SkillFile)
	if err != nil {
		t.Fatal(err)
	}
	s := NormalizeProse(string(b))
	for _, want := range []string{
		"Run `pay links --help` first",
		"Never approve, reject or publish for a person.",
		"`publish = \"auto\"` in `links.toml` is a person's decision",
		"`pending_draft` means an editor's unpublished work is on that page.",
		"Take an engine link out with `pay links revert`, never by editing the page.",
		"Fix the spreadsheet, never the snapshot.",
		"API keys come from the environment",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("SKILL.md lost the rule %q", want)
		}
	}
}

func TestLinksSkillNoSecret(t *testing.T) {
	forbidden := []string{"paycli-dev-key-", "API-Key paycli", "eyJhbGciOi", "sk-ant-"}
	for _, f := range FilesOf(LinksName) {
		for _, bad := range forbidden {
			if strings.Contains(string(f.Data), bad) {
				t.Errorf("%s contains %q", f.Path, bad)
			}
		}
	}
}

func TestCheckSkills(t *testing.T) {
	all := strings.Join(SkillNames(), ",")
	tests := []struct {
		in   []string
		want string
	}{
		{nil, all},
		{[]string{""}, all},
		{[]string{"all"}, all},
		{[]string{"pay-links"}, LinksName},
		{[]string{" PAY "}, Name},
		{[]string{"pay-links", "pay", "pay"}, Name + "," + LinksName},
	}
	for _, tc := range tests {
		got, err := CheckSkills(tc.in)
		if err != nil {
			t.Fatalf("CheckSkills(%q) = %v", tc.in, err)
		}
		if strings.Join(got, ",") != tc.want {
			t.Errorf("CheckSkills(%q) = %v, want %s", tc.in, got, tc.want)
		}
	}
	_, err := CheckSkills([]string{"pay-link"})
	if apierr.CodeOf(err) != apierr.CodeInvalidOption {
		t.Fatalf("code = %s, want invalid_option", apierr.CodeOf(err))
	}
	if e, _ := apierr.As(err); len(e.DidYouMean) == 0 || e.DidYouMean[0] != LinksName {
		t.Fatalf("did_you_mean = %v, want %s", e.DidYouMean, LinksName)
	}
}

func TestSplitSkillPath(t *testing.T) {
	tests := []struct{ in, skill, doc string }{
		{"", Name, ""},
		{"recipes", Name, "recipes"},
		{"pay-links", LinksName, ""},
		{"pay-links/inputs", LinksName, "inputs"},
		{"pay-links/references/inputs.md", LinksName, "references/inputs.md"},
		{"pay/references/errors.md", Name, "references/errors.md"},
		{"references/errors.md", Name, "references/errors.md"},
	}
	for _, tc := range tests {
		skill, doc := SplitSkillPath(tc.in, Name)
		if skill != tc.skill || doc != tc.doc {
			t.Errorf("SplitSkillPath(%q) = %q, %q; want %q, %q", tc.in, skill, doc, tc.skill, tc.doc)
		}
	}
	if got := ResolveIn(LinksName, "inputs"); got != "references/inputs.md" {
		t.Fatalf("ResolveIn(pay-links, inputs) = %q", got)
	}
}

func TestInstallWritesEverySkillAndOnlyOneSkillOnRequest(t *testing.T) {
	root := t.TempDir()
	opts := baseOptions(t, root)
	opts.Agents = []string{"claude"}
	opts.Project = []byte("# PROJECT\n")

	res, err := Install(opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Targets) != 2 || res.Targets[0].Skill != Name || res.Targets[1].Skill != LinksName {
		t.Fatalf("targets = %+v, want pay then pay-links", res.Targets)
	}
	links := filepath.Join(root, ".claude", "skills", LinksName)
	for _, f := range wantLinksFiles {
		if _, err := os.Stat(filepath.Join(links, filepath.FromSlash(f))); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(links, filepath.FromSlash(ProjectFile))); err == nil {
		t.Error("PROJECT.md belongs to the pay skill only, but was written into pay-links")
	}
	m, err := LoadManifest(links)
	if err != nil || m == nil {
		t.Fatalf("pay-links manifest = %v, %v", m, err)
	}
	if len(m.Files) != len(wantLinksFiles) || m.DiscoveryRevision != "" {
		t.Fatalf("pay-links manifest = %+v, want its own files and no discovery revision", m)
	}

	// --skill pay-links touches only that skill.
	only := baseOptions(t, root)
	only.Agents = []string{"codex"}
	only.Skills = []string{LinksName}
	res, err = Install(only)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Targets) != 1 || res.Targets[0].Skill != LinksName {
		t.Fatalf("targets = %+v, want only pay-links", res.Targets)
	}
	if _, err := os.Stat(filepath.Join(root, ".codex", "skills", Name)); err == nil {
		t.Fatal("--skill pay-links installed the pay skill too")
	}

	// Uninstalling one skill leaves the other alone.
	rm := baseOptions(t, root)
	rm.Agents = []string{"claude"}
	rm.Skills = []string{LinksName}
	if _, err := Uninstall(rm); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(links); err == nil {
		t.Fatal("pay-links survived its uninstall")
	}
	if _, err := os.Stat(filepath.Join(root, ".claude", "skills", Name, SkillFile)); err != nil {
		t.Fatalf("uninstalling pay-links removed the pay skill: %v", err)
	}
}

func TestStatusNeverCallsTheLinksSkillProjectStale(t *testing.T) {
	root := t.TempDir()
	opts := baseOptions(t, root)
	opts.Agents = []string{"claude"}
	if _, err := Install(opts); err != nil {
		t.Fatal(err)
	}
	statusOpts := baseOptions(t, root)
	statusOpts.DiscoveryRevision = "2026-10-01T00:00:00Z"
	rep, err := Status(statusOpts)
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range rep.Targets {
		if ts.Skill == LinksName && (ts.ProjectDocStale || ts.Stale) {
			t.Fatalf("pay-links reported stale: %+v", ts)
		}
		if ts.Skill == Name && !ts.ProjectDocStale {
			t.Fatalf("pay should be project-stale: %+v", ts)
		}
	}
}

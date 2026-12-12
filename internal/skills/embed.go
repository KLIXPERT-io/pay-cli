// Package skills installs the agent-facing documentation that ships inside the
// binary (§14) into an agent's skill directory.
//
// It does not own the skills' bytes. The canonical — and only — copy of each
// skill lives at the repository root under skills/<name>/ (skills/pay/,
// skills/pay-links/), which is both the layout `npx skills add .../skills
// --skill <name>` expects and, through skills/embed.go, a Go package that owns
// the //go:embed directive. This package imports it, so the trees that ship
// inside `pay` are byte-for-byte the trees in the repository: one copy, no
// sync step, nothing to drift (§1 conflict 18).
package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	root "github.com/KLIXPERT-io/pay-cli/skills"
)

const (
	// Name is the main skill's directory name and the name agents refer to it
	// by. It is the root package's Dir, so the directory `pay skills install`
	// creates and the directory the skill is stored in cannot disagree.
	Name = root.Dir
	// LinksName is the internal-link engine's skill (`pay links`).
	LinksName = root.LinksDir
	// SkillFile is the entry point every agent reads first.
	SkillFile = "SKILL.md"
	// ReferenceDir holds the deep-dive documents.
	ReferenceDir = "references"
	// ProjectFile is the optional, discovery-generated project snapshot.
	ProjectFile = "references/PROJECT.md"
	// DirPerm is the mode for created skill directories (§14).
	DirPerm fs.FileMode = 0o755
	// FilePerm is the mode for installed skill files (§14).
	FilePerm fs.FileMode = 0o644
)

// File is one embedded skill document.
type File struct {
	// Path is relative to the skill root, slash-separated ("SKILL.md",
	// "references/errors.md").
	Path string `json:"path"`
	// Data is the file's content.
	Data []byte `json:"-"`
	// SHA256 is the hex digest recorded in the install manifest.
	SHA256 string `json:"sha256"`
}

// SkillNames lists every embedded skill, main skill first.
func SkillNames() []string { return slices.Clone(root.Dirs) }

// KnownSkill reports whether name is an embedded skill.
func KnownSkill(name string) bool { return slices.Contains(root.Dirs, name) }

// CheckSkills validates skill names given by the user (--skill). Empty means
// every skill and returns SkillNames(); "all" is accepted for the same.
func CheckSkills(names []string) ([]string, error) {
	var out []string
	for _, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		switch {
		case n == "":
			continue
		case n == "all":
			return SkillNames(), nil
		case !KnownSkill(n):
			return nil, apierr.New(apierr.CodeInvalidOption, "unknown skill %q.", n).
				WithDidYouMean(apierr.DidYouMean(n, SkillNames())...).
				WithHint("the skills this binary embeds: %s", strings.Join(SkillNames(), ", "))
		case !slices.Contains(out, n):
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return SkillNames(), nil
	}
	// Keep the embedded order, so the main skill is always handled first.
	sort.SliceStable(out, func(i, j int) bool {
		return slices.Index(root.Dirs, out[i]) < slices.Index(root.Dirs, out[j])
	})
	return out, nil
}

// FS returns the main skill's embedded tree rooted at its directory, so
// fs.ReadFile(skills.FS(), "SKILL.md") works. It is the root skills package's
// embedded copy of skills/pay/ — this package never embeds its own.
func FS() fs.FS { return root.FS() }

// FSOf returns one embedded skill's tree. skill must be one of SkillNames().
func FSOf(skill string) fs.FS { return root.FSOf(skill) }

// Files returns every document of the main skill, sorted by path, with its
// digest.
func Files() []File { return FilesOf(Name) }

// FilesOf returns every document of one skill, sorted by path, with its
// digest.
func FilesOf(skill string) []File {
	tree := FSOf(skill)
	var out []File
	_ = fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, readErr := fs.ReadFile(tree, p)
		if readErr != nil {
			return readErr
		}
		out = append(out, File{Path: p, Data: data, SHA256: Sum(data)})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Names lists the main skill's document paths, sorted.
func Names() []string { return NamesOf(Name) }

// NamesOf lists one skill's document paths, sorted. `pay skills list` prints
// it.
func NamesOf(skill string) []string {
	files := FilesOf(skill)
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, f.Path)
	}
	return out
}

// Read returns one document of the main skill by its skill-relative path.
func Read(name string) ([]byte, error) { return ReadOf(Name, name) }

// ReadOf returns one embedded document of a skill by its skill-relative path.
// `pay skills print [NAME]` uses it; NAME defaults to SKILL.md and may be given
// without the .md suffix or the references/ prefix.
func ReadOf(skill, name string) ([]byte, error) {
	return fs.ReadFile(FSOf(skill), ResolveIn(skill, name))
}

// Resolve maps a document name onto a path of the main skill.
func Resolve(name string) string { return ResolveIn(Name, name) }

// ResolveIn maps a user-supplied document name onto a path of one skill. It
// accepts "", "SKILL.md", "skill", "errors", "references/errors.md" and
// "errors.md".
func ResolveIn(skill, name string) string {
	tree := FSOf(skill)
	n := strings.TrimSpace(name)
	n = strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(n, "\\", "/")), "/")
	switch strings.ToLower(n) {
	case "", ".", "skill", "skill.md":
		return SkillFile
	}
	if _, err := fs.Stat(tree, n); err == nil {
		return n
	}
	if !strings.HasSuffix(n, ".md") {
		n += ".md"
	}
	if _, err := fs.Stat(tree, n); err == nil {
		return n
	}
	return path.Join(ReferenceDir, path.Base(n))
}

// SplitSkillPath splits "pay-links/references/errors.md" or "pay-links" into
// the skill and the document name, so `pay skills print` can address any
// skill's file by one argument. A name that does not start with a skill's
// directory belongs to fallback.
func SplitSkillPath(name, fallback string) (skill, doc string) {
	n := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"), "/")
	first, rest, _ := strings.Cut(n, "/")
	if KnownSkill(first) {
		return first, rest
	}
	return fallback, name
}

// Sum is the digest recorded in .pay-skill.json and compared on reinstall.
func Sum(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// MandatoryStatements are the four sentences §14 requires verbatim in both
// SKILL.md and references/gotchas.md. Each one is a place where the obvious
// agent behaviour produces a confidently wrong answer, so they are asserted by
// a unit test rather than left to review.
var MandatoryStatements = []string{
	// §9.6.2 — the draft-read rule.
	"A read without `--draft` does **not** filter out unpublished documents — documents that were never published are returned with `_status:\"draft\"`. To get only published content, always pass `--published-only` (`_status = published`). `--draft` additionally swaps in the newest draft for documents that **do** have a published version.",
	// §9.10.3 — whole-document validation and what error.fields[].sent means.
	"Payload validates the **whole document** on update: a `PATCH` of one field re-validates every field of the stored document, so the error can name fields you never sent. `error.fields[].sent` is `true` only for paths that were leaves of the body PayCLI actually sent; when every entry is `sent: false`, the stored document was already invalid and your change was rejected by pre-existing state, not by your input.",
	// §7.9 — the localisation rule.
	"`--locale de` on an untranslated field returns the **default locale's** text unless `fallback-locale=none`, which PayCLI sends by default and reports in `meta.locale`.",
	// §11.2 — the closing rule.
	"**Never branch on `error.message` — it is translated.** Payload runs its error strings through i18n, so the same failure reads differently on a German project, and a proxy can change the language by injecting `Accept-Language`. `error.code`, `error.exit` and `ok` are the stable signals.",
}

var (
	blockquotePrefix = regexp.MustCompile(`(?m)^[ \t]*>[ \t]?`)
	whitespaceRun    = regexp.MustCompile(`\s+`)
)

// NormalizeProse strips Markdown blockquote markers and collapses whitespace so
// a required statement can be compared regardless of how it was wrapped or
// indented. It is how the mandatory-statement test compares text.
func NormalizeProse(s string) string {
	return whitespaceRun.ReplaceAllString(blockquotePrefix.ReplaceAllString(s, ""), " ")
}

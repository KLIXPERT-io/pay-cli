package cli

// The links workspace: one directory per project that holds what the team
// provides (links.toml, the mapping CSV, exclusions, protected phrases, Search
// Console data, the labelled test set) and, under state/, what the engine
// remembers between runs (the content index, proposals, the run log, the
// model cache, mapping snapshots). The interlink library does no I/O; this
// file is where its documents are read and written, always through fsatomic.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/ledger"
	"github.com/KLIXPERT-io/interlink/mapping"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/fsatomic"
)

// EnvLinksDir names the workspace when --dir is not given.
const EnvLinksDir = "PAY_LINKS_DIR"

// defaultLinksDir is the workspace when neither --dir nor $PAY_LINKS_DIR says
// otherwise: a links/ folder in the current directory, next to the project's
// other files.
const defaultLinksDir = "links"

// The state files, relative to the workspace.
const (
	linksConfigFile = "links.toml"
	linksStateDir   = "state"
	linksIndexFile  = "state/index.json"
	linksBookFile   = "state/proposals.json"
	linksRunsFile   = "state/runs.jsonl"
	linksCacheFile  = "state/cache.json"
	linksLockFile   = "state/lock"
	linksSnapDir    = "state/snapshots"
)

// linksStatePerm keeps the state private: it holds page text.
const linksStatePerm fs.FileMode = 0o600

// publish modes (plan decision 4).
const (
	publishManual = "manual"
	publishAuto   = "auto"
)

// linksConfig is links.toml.
type linksConfig struct {
	Project  string `toml:"project"`
	Language string `toml:"language"`
	Market   string `toml:"market"`
	// Mapping, Exclusions, Protected, GSC and Gold are file paths, relative
	// to the workspace unless absolute. Only Mapping is required.
	Mapping    string `toml:"mapping"`
	Exclusions string `toml:"exclusions"`
	Protected  string `toml:"protected"`
	GSC        string `toml:"gsc"`
	Gold       string `toml:"gold"`
	// Locale is the Payload locale to read; empty means the profile's.
	Locale string `toml:"locale"`
	// Publish is manual (default) or auto. Only a person sets auto, and only
	// basics --auto acts on it (plan decision 4).
	Publish string `toml:"publish"`
	// Hosted allows hosted model backends (Jev, Anthropic). Some contracts
	// forbid sending text out; false keeps every model call local.
	Hosted *bool `toml:"hosted"`

	Collections map[string]linksCollection `toml:"collections"`
	Budgets     linksBudgets               `toml:"budgets"`
	Models      linksModels                `toml:"models"`
	Thresholds  linksThresholds            `toml:"thresholds"`
}

// linksCollection is one editorial collection.
type linksCollection struct {
	// Fields are the editorial rich-text field paths: `content`,
	// `layout[*].richText`. Empty means every rich-text field, which is
	// reported as a warning until someone confirms the list.
	Fields []string `toml:"fields"`
}

// linksBudgets are plan §6.1 step 3's link budgets (decision 7). A nil value
// takes the default; 0 switches that budget off.
type linksBudgets struct {
	PerPage      *int     `toml:"per_page"`
	PerParagraph *int     `toml:"per_paragraph"`
	PerTarget    *int     `toml:"per_target"`
	Per100Words  *float64 `toml:"per_100_words"`
}

// linksModels picks the model backends (plan §7).
type linksModels struct {
	// Server is the OpenAI-compatible server's base URL, e.g.
	// http://localhost:8080/v1 (llama.cpp, Ollama, vLLM, TEI).
	Server string `toml:"server"`
	// KeyEnv names the environment variable holding the server's key, for a
	// server that wants one. The key itself never goes in this file.
	KeyEnv   string `toml:"key_env"`
	Embedder string `toml:"embedder"`
	Reranker string `toml:"reranker"`
	// RerankAPI is jina (llama.cpp, vLLM) or tei.
	RerankAPI string `toml:"rerank_api"`
	// Decider and Drafter are backend:model, e.g. local:qwen3-8b,
	// jev:typesafe-ai/jev, anthropic:claude-opus-5-5.
	Decider string `toml:"decider"`
	Drafter string `toml:"drafter"`
	// DeciderOptions and DrafterOptions are extra fields sent with every
	// request of a local decider or drafter, e.g. for Qwen3 on llama.cpp:
	// decider_options = { chat_template_kwargs = { enable_thinking = false } }
	DeciderOptions map[string]any `toml:"decider_options"`
	DrafterOptions map[string]any `toml:"drafter_options"`
	// Timeout bounds one model call, e.g. "60s".
	Timeout string `toml:"timeout"`
}

// linksThresholds are the cascade thresholds (plan §7.4), written by
// `pay links eval --calibrate --write` together with the models they were
// measured with.
type linksThresholds struct {
	Hi            *float64 `toml:"hi"`
	Lo            *float64 `toml:"lo"`
	Dec           *float64 `toml:"dec"`
	DerivedMargin *float64 `toml:"derived_margin"`
	MeasuredWith  string   `toml:"measured_with"`
}

// linksWorkspace is an opened workspace.
type linksWorkspace struct {
	Dir string
	Cfg linksConfig
	rt  *Runtime
}

// linksDirFlag binds --dir on a workspace command.
func linksDirFlag(cmd *cobra.Command, dir *string) {
	cmd.Flags().StringVar(dir, "dir", "", "the links workspace (default $"+EnvLinksDir+", else ./links)")
}

var linksDirInfo = FlagInfo{Note: "the folder `pay links init` created: links.toml, the input files and state/"}

// resolveLinksDir applies --dir, then $PAY_LINKS_DIR, then ./links.
func resolveLinksDir(rt *Runtime, flag string) string {
	if flag != "" {
		return flag
	}
	if v := strings.TrimSpace(rt.Env.Get(EnvLinksDir)); v != "" {
		return v
	}
	return defaultLinksDir
}

// openLinksWorkspace reads links.toml and checks it.
func openLinksWorkspace(rt *Runtime, flag string) (*linksWorkspace, error) {
	dir := resolveLinksDir(rt, flag)
	path := filepath.Join(dir, linksConfigFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, apierr.New(apierr.CodeConfigMissing, "no links workspace at %s: %s does not exist", dir, path).
				WithHint("create one with `pay links init --dir %s`, or point --dir / $%s at an existing one", dir, EnvLinksDir)
		}
		return nil, apierr.Wrap(err, apierr.CodeConfigMissing, "%s could not be read", path)
	}
	var cfg linksConfig
	md, err := toml.Decode(string(raw), &cfg)
	if err != nil {
		return nil, apierr.New(apierr.CodeConfigMissing, "%s is not valid TOML: %s", path, err.Error()).
			WithHint("fix the line named in the message; `pay links init --print` shows a commented template")
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		return nil, apierr.New(apierr.CodeConfigMissing, "%s has unknown keys: %s", path, strings.Join(keys, ", ")).
			WithHint("check the spelling against `pay links init --print`")
	}
	ws := &linksWorkspace{Dir: dir, Cfg: cfg, rt: rt}
	if err := ws.check(); err != nil {
		return nil, err
	}
	return ws, nil
}

func (ws *linksWorkspace) configPath() string { return filepath.Join(ws.Dir, linksConfigFile) }

func (ws *linksWorkspace) configError(format string, args ...any) *apierr.Error {
	return apierr.New(apierr.CodeConfigMissing, "%s: "+format, append([]any{ws.configPath()}, args...)...)
}

func (ws *linksWorkspace) check() error {
	c := &ws.Cfg
	if strings.TrimSpace(c.Mapping) == "" {
		return ws.configError("mapping is not set").WithHint(`set mapping = "mapping.csv" (the sheet exported as CSV)`)
	}
	if c.Language == "" {
		c.Language = "de"
	}
	if !slices.Contains(mappingLanguages, c.Language) {
		return ws.configError("language %q is not supported", c.Language).WithHint(`language = "de" or "en"`)
	}
	switch c.Publish {
	case "":
		c.Publish = publishManual
	case publishManual, publishAuto:
	default:
		return ws.configError("publish = %q; it is manual or auto", c.Publish).
			WithHint(`publish = "manual" keeps every publication a person's decision`)
	}
	if len(c.Collections) == 0 {
		return ws.configError("no [collections.<slug>] section: the engine does not know which collections are editorial").
			WithHint("add e.g. [collections.posts] with fields = [\"content\"]; `pay links init` proposes them from the schema")
	}
	for slug, col := range c.Collections {
		for _, f := range col.Fields {
			if strings.TrimSpace(f) == "" {
				return ws.configError("collections.%s.fields has an empty path", slug)
			}
		}
	}
	if c.Models.RerankAPI != "" && c.Models.RerankAPI != "jina" && c.Models.RerankAPI != "tei" {
		return ws.configError("models.rerank_api = %q; it is jina or tei", c.Models.RerankAPI)
	}
	for name, v := range map[string]*float64{"hi": c.Thresholds.Hi, "lo": c.Thresholds.Lo, "dec": c.Thresholds.Dec,
		"derived_margin": c.Thresholds.DerivedMargin, "budgets.per_100_words": c.Budgets.Per100Words} {
		if v != nil && (*v < 0 || (*v > 1 && !strings.HasPrefix(name, "budgets"))) {
			return ws.configError("%s = %v is out of range", name, *v)
		}
	}
	for name, v := range map[string]*int{"per_page": c.Budgets.PerPage, "per_paragraph": c.Budgets.PerParagraph,
		"per_target": c.Budgets.PerTarget} {
		if v != nil && *v < 0 {
			return ws.configError("budgets.%s = %d is negative", name, *v)
		}
	}
	return nil
}

// hostedAllowed is the data-protection switch; hosted backends are allowed
// unless the project says otherwise (plan decision 2).
func (ws *linksWorkspace) hostedAllowed() bool { return ws.Cfg.Hosted == nil || *ws.Cfg.Hosted }

// file resolves a path from links.toml against the workspace.
func (ws *linksWorkspace) file(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(ws.Dir, p)
}

func (ws *linksWorkspace) path(rel string) string {
	return filepath.Join(ws.Dir, filepath.FromSlash(rel))
}

// collections returns the editorial collection slugs, sorted.
func (ws *linksWorkspace) collections() []string {
	out := make([]string, 0, len(ws.Cfg.Collections))
	for slug := range ws.Cfg.Collections {
		out = append(out, slug)
	}
	slices.Sort(out)
	return out
}

// ---------------------------------------------------------------------------
// the mapping
// ---------------------------------------------------------------------------

// mapping imports the workspace's mapping CSV (or reads a snapshot .json),
// refuses it when it has errors, and keeps a copy of every new snapshot under
// state/snapshots so a later diff can compare against it.
func (ws *linksWorkspace) mapping() (*mapping.Snapshot, error) {
	f := &linksMappingFlags{language: ws.Cfg.Language, market: ws.Cfg.Market, project: ws.Cfg.Project}
	s, err := usableMapping(ws.rt, ws.file(ws.Cfg.Mapping), f)
	if err != nil {
		return nil, err
	}
	snap := ws.path(linksSnapDir + "/" + s.ID + ".json")
	if _, err := os.Stat(snap); errors.Is(err, fs.ErrNotExist) {
		var buf bytes.Buffer
		if err := mapping.Encode(&buf, s); err != nil {
			return nil, apierr.Wrap(err, apierr.CodeInternal, "encode the mapping snapshot")
		}
		if err := fsatomic.Write(snap, buf.Bytes(), linksStatePerm); err != nil {
			return nil, apierr.Wrap(err, apierr.CodeInternal, "write %s", snap)
		}
	}
	return s, nil
}

// snapshot reads a stored snapshot by id; nil when it is not there.
func (ws *linksWorkspace) snapshot(id string) *mapping.Snapshot {
	if id == "" {
		return nil
	}
	raw, err := os.ReadFile(ws.path(linksSnapDir + "/" + id + ".json"))
	if err != nil {
		return nil
	}
	s, err := mapping.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	return s
}

// ---------------------------------------------------------------------------
// state documents
// ---------------------------------------------------------------------------

func (ws *linksWorkspace) readState(rel string) ([]byte, bool, error) {
	raw, err := os.ReadFile(ws.path(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, apierr.Wrap(err, apierr.CodeInternal, "read %s", ws.path(rel))
	}
	return raw, true, nil
}

func (ws *linksWorkspace) stateCorrupt(rel string, err error) error {
	return apierr.New(apierr.CodeCacheCorrupt, "%s is damaged: %s", ws.path(rel), err.Error()).
		WithHint("restore it from a backup of the workspace, or move it away to start over (%s is rebuilt by the next run)", rel)
}

func (ws *linksWorkspace) writeState(rel string, v any) error {
	var buf bytes.Buffer
	if err := ledger.Encode(&buf, v); err != nil {
		return apierr.Wrap(err, apierr.CodeInternal, "encode %s", rel)
	}
	if err := fsatomic.Write(ws.path(rel), buf.Bytes(), linksStatePerm); err != nil {
		return apierr.Wrap(err, apierr.CodeInternal, "write %s", ws.path(rel))
	}
	return nil
}

// index reads the content index; an empty one before the first sync.
func (ws *linksWorkspace) index() (*ledger.Index, error) {
	raw, ok, err := ws.readState(linksIndexFile)
	if err != nil {
		return nil, err
	}
	if !ok {
		return ledger.NewIndex(ws.Cfg.Project), nil
	}
	x, err := ledger.DecodeIndex(bytes.NewReader(raw))
	if err != nil {
		return nil, ws.stateCorrupt(linksIndexFile, err)
	}
	return x, nil
}

// requireIndex is index for the commands that have nothing to do before
// the first sync.
func (ws *linksWorkspace) requireIndex() (*ledger.Index, error) {
	x, err := ws.index()
	if err != nil {
		return nil, err
	}
	if len(x.Pages) == 0 {
		return nil, apierr.New(apierr.CodeNoInput, "the content index in %s is empty", ws.Dir).
			WithHint("read the site first: pay links index sync --dir %s", ws.Dir)
	}
	return x, nil
}

func (ws *linksWorkspace) saveIndex(x *ledger.Index) error { return ws.writeState(linksIndexFile, x) }

// book reads the proposals; an empty book before the first cycle.
func (ws *linksWorkspace) book() (*ledger.Book, error) {
	raw, ok, err := ws.readState(linksBookFile)
	if err != nil {
		return nil, err
	}
	if !ok {
		return ledger.NewBook(), nil
	}
	b, err := ledger.DecodeBook(bytes.NewReader(raw))
	if err != nil {
		return nil, ws.stateCorrupt(linksBookFile, err)
	}
	return b, nil
}

func (ws *linksWorkspace) saveBook(b *ledger.Book) error { return ws.writeState(linksBookFile, b) }

// logRun appends one run to the log. The log is rewritten whole through
// fsatomic rather than appended in place, so a crash never leaves a torn
// line; at one cycle a night it stays small.
func (ws *linksWorkspace) logRun(r ledger.Run) error {
	raw, _, err := ws.readState(linksRunsFile)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.Write(raw)
	if err := ledger.EncodeRun(&buf, r); err != nil {
		return apierr.Wrap(err, apierr.CodeInternal, "encode the run")
	}
	if err := fsatomic.Write(ws.path(linksRunsFile), buf.Bytes(), linksStatePerm); err != nil {
		return apierr.Wrap(err, apierr.CodeInternal, "write %s", ws.path(linksRunsFile))
	}
	return nil
}

// ---------------------------------------------------------------------------
// the run lock (plan §10: one run per project at a time)
// ---------------------------------------------------------------------------

// linksLock is a held workspace lock.
type linksLock struct{ path, body string }

// lock takes the workspace lock, so basics, optimize and apply never write the
// state (or the site) at the same time. A lock is taken over when its owner
// is gone: a process on this host that no longer runs, or any lock older than
// a day (no run lasts that long).
func (ws *linksWorkspace) lock(command string) (*linksLock, error) {
	path := ws.path(linksLockFile)
	if err := os.MkdirAll(filepath.Dir(path), fsatomic.DirPerm); err != nil {
		return nil, apierr.Wrap(err, apierr.CodeInternal, "create %s", filepath.Dir(path))
	}
	now := ws.rt.Now()
	host, _ := os.Hostname()
	body := fmt.Sprintf("%s\n%d\n%s\n%s\n", command, os.Getpid(), now.UTC().Format(time.RFC3339Nano), host)
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, linksStatePerm)
		if err == nil {
			_, werr := f.WriteString(body)
			cerr := f.Close()
			if werr != nil || cerr != nil {
				_ = os.Remove(path)
				return nil, apierr.New(apierr.CodeInternal, "write the lock %s", path)
			}
			return &linksLock{path: path, body: body}, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, apierr.Wrap(err, apierr.CodeInternal, "create the lock %s", path)
		}
		held := readLinksLock(path)
		dead := held.host != "" && held.host == host && held.pid > 0 && !processAlive(held.pid)
		old := !held.at.IsZero() && now.Sub(held.at) > 24*time.Hour
		if attempt == 0 && (dead || old) && takeOverLinksLock(path, held.raw) {
			why := "its process is gone"
			if !dead {
				why = "it is older than a day"
			}
			ws.rt.Warnf("links_lock_taken_over", "took over the lock left by %q at %s: %s", held.holder,
				held.at.Format(time.RFC3339), why)
			continue
		}
		since := "an unknown time"
		if !held.at.IsZero() {
			since = held.at.Format(time.RFC3339)
		}
		return nil, apierr.New(apierr.CodeLinksLocked, "another pay links run (%s) holds %s since %s", held.holder, path, since).
			WithHint("wait for it to finish; if no run is active (it crashed on another machine), delete %s", path)
	}
	return nil, apierr.New(apierr.CodeLinksLocked, "could not take the lock %s", path)
}

// heldLock is what a lock file says about its owner.
type heldLock struct {
	raw    string
	holder string
	pid    int
	at     time.Time
	host   string
}

func readLinksLock(path string) heldLock {
	raw, err := os.ReadFile(path)
	if err != nil {
		return heldLock{holder: "unknown"}
	}
	h := heldLock{raw: string(raw)}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	h.holder = lines[0]
	if len(lines) > 1 {
		if pid, err := strconv.Atoi(lines[1]); err == nil {
			h.pid = pid
			h.holder = fmt.Sprintf("%s, pid %d", h.holder, pid)
		}
	}
	if len(lines) > 2 {
		h.at, _ = time.Parse(time.RFC3339Nano, lines[2])
	}
	if len(lines) > 3 {
		h.host = lines[3]
	}
	return h
}

// takeOverLinksLock removes a dead lock, but only the one that was read: two
// runs that both found it dead must not delete each other's fresh lock. The
// file is moved aside first (only one rename wins) and checked afterwards; a
// lock that turns out to be someone's new one is put back.
func takeOverLinksLock(path, raw string) bool {
	aside := fmt.Sprintf("%s.%d.stale", path, os.Getpid())
	if err := os.Rename(path, aside); err != nil {
		return false
	}
	got, err := os.ReadFile(aside)
	if err == nil && string(got) == raw {
		_ = os.Remove(aside)
		return true
	}
	_ = os.Link(aside, path)
	_ = os.Remove(aside)
	return false
}

// processAlive reports whether a process with the pid runs on this host.
func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

// release drops the lock. Safe on nil.
func (l *linksLock) release() {
	if l == nil {
		return
	}
	// Only our own lock: if it was taken over meanwhile, it is not ours.
	if got, err := os.ReadFile(l.path); err == nil && string(got) == l.body {
		_ = os.Remove(l.path)
	}
}

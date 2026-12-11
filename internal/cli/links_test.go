package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// linksNoNetwork fails the test on any HTTP request: the mapping verbs read
// local files only, even with a profile configured.
type linksNoNetwork struct{ t *testing.T }

func (n linksNoNetwork) RoundTrip(r *http.Request) (*http.Response, error) {
	n.t.Errorf("pay links made an HTTP request: %s %s", r.Method, r.URL)
	return nil, http.ErrHandlerTimeout
}

func linksRun(t *testing.T, args ...string) cliResult {
	t.Helper()
	return cliRun(t, invocation{
		Args: append([]string{"links", "mapping"}, args...),
		HTTP: linksNoNetwork{t},
		Env:  []string{"PAY_BASE_URL=http://127.0.0.1:9", "PAY_API_KEY=paycli-dev-key-links"},
	})
}

const goodMapping = "url,main_keyword,keywords,link_variants,cluster,language\n" +
	"https://www.example.com/sardinien-urlaub/,Sardinien Urlaub,Sardinien Reisen,Ferien auf Sardinien,sardinien,de\n" +
	"https://www.example.com/kreta-urlaub/,Kreta Urlaub,,Kreta,kreta,de\n"

// Row 2 has a query string, row 3 gives row 4's main keyword to itself, and
// "volume" is a column the importer does not read.
const badMapping = "url,main_keyword,keywords,volume\n" +
	"https://www.example.com/a/?x=1,Alpha,,10\n" +
	"https://www.example.com/b/,Beta Reise,Gamma,5\n" +
	"https://www.example.com/c/,Gamma,,3\n"

func TestLinksMappingValidate(t *testing.T) {
	dir := t.TempDir()
	r := linksRun(t, "validate", writeFile(t, dir, "mapping.csv", goodMapping))
	if r.Code != 0 {
		t.Fatalf("exit %d: %s", r.Code, r.Stdout)
	}
	if r.Env["command"] != "links mapping validate" || r.Env["data_kind"] != "op_result" {
		t.Errorf("envelope = %v / %v", r.Env["command"], r.Env["data_kind"])
	}
	d := r.data(t)
	if id, _ := d["snapshot_id"].(string); !strings.HasPrefix(id, "km-") {
		t.Errorf("snapshot_id = %v", d["snapshot_id"])
	}
	if d["targets"] != json.Number("2") || d["errors"] != json.Number("0") {
		t.Errorf("targets/errors = %v/%v", d["targets"], d["errors"])
	}
	if meta, _ := r.Env["meta"].(map[string]any); meta["http_requests"] != json.Number("0") {
		t.Errorf("http_requests = %v", meta["http_requests"])
	}
}

func TestLinksMappingValidateReportsErrorsByRow(t *testing.T) {
	dir := t.TempDir()
	r := linksRun(t, "validate", writeFile(t, dir, "mapping.csv", badMapping), "--language", "de")
	if r.Code != 5 || r.code(t) != "mapping_invalid" {
		t.Fatalf("exit %d, code %q: %s", r.Code, r.code(t), r.Stdout)
	}
	errObj, _ := r.Env["error"].(map[string]any)
	failures, _ := errObj["failures"].([]any)
	rows := map[string]string{}
	for _, f := range failures {
		m, _ := f.(map[string]any)
		id, _ := m["id"].(json.Number)
		rows[m["code"].(string)] = id.String()
		if msg, _ := m["message"].(string); !strings.Contains(msg, "; fix: ") {
			t.Errorf("failure %v carries no fix", m)
		}
	}
	if rows["url_has_query"] != "2" || rows["keyword_conflict"] == "" {
		t.Errorf("failures by code = %v, want url_has_query on row 2 and a keyword_conflict", rows)
	}
	// Warnings do not block, but they must not be lost on the error path.
	if !r.hasWarning(t, "mapping_unknown_column") {
		t.Errorf("warnings = %v, want mapping_unknown_column", r.warnings(t))
	}
}

func TestLinksMappingImportWritesASnapshot(t *testing.T) {
	dir := t.TempDir()
	csv := writeFile(t, dir, "mapping.csv", goodMapping)
	out := filepath.Join(dir, "snapshots", "latest.json")
	r := linksRun(t, "import", csv, "--out", out, "--project", "demo")
	if r.Code != 0 {
		t.Fatalf("exit %d: %s", r.Code, r.Stdout)
	}
	d := r.data(t)
	if d["out"] != out || d["content_hash"] == "" {
		t.Errorf("out/content_hash = %v/%v", d["out"], d["content_hash"])
	}
	if r.hasWarning(t, "data_redacted") {
		t.Errorf("the report was redacted: %v", r.warnings(t))
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("snapshot not written: %v", err)
	}
	var snap map[string]any
	if err := json.Unmarshal(raw, &snap); err != nil || snap["id"] != d["snapshot_id"] || snap["project"] != "demo" {
		t.Errorf("snapshot = %.200s (%v)", raw, err)
	}

	// The same sheet, rows reversed, is the same snapshot.
	lines := strings.Split(strings.TrimSpace(goodMapping), "\n")
	reordered := lines[0] + "\n" + lines[2] + "\n" + lines[1] + "\n"
	again := linksRun(t, "validate", writeFile(t, dir, "reordered.csv", reordered))
	if again.data(t)["snapshot_id"] != d["snapshot_id"] {
		t.Errorf("reordering rows changed the id: %v vs %v", again.data(t)["snapshot_id"], d["snapshot_id"])
	}
}

func TestLinksMappingImportRefusesAnInvalidMapping(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "latest.json")
	r := linksRun(t, "import", writeFile(t, dir, "mapping.csv", badMapping), "--language", "de", "--out", out)
	if r.Code != 5 || r.code(t) != "mapping_invalid" {
		t.Fatalf("exit %d, code %q", r.Code, r.code(t))
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("a snapshot was written for an invalid mapping: %v", err)
	}
}

func TestLinksMappingImportNeedsOut(t *testing.T) {
	dir := t.TempDir()
	r := linksRun(t, "import", writeFile(t, dir, "mapping.csv", goodMapping))
	if r.Code != 5 || r.code(t) != "invalid_args" {
		t.Fatalf("exit %d, code %q", r.Code, r.code(t))
	}
}

func TestLinksMappingDiffSnapshotAgainstCSV(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "latest.json")
	if r := linksRun(t, "import", writeFile(t, dir, "old.csv", goodMapping), "--out", out); r.Code != 0 {
		t.Fatalf("import: exit %d: %s", r.Code, r.Stdout)
	}
	changed := strings.Replace(goodMapping, ",Kreta,kreta,", ",Kreta|Kreta-Reise,kreta,", 1) +
		"https://www.example.com/rhodos/,Rhodos Urlaub,,,rhodos,de\n"
	r := linksRun(t, "diff", out, writeFile(t, dir, "new.csv", changed))
	if r.Code != 0 {
		t.Fatalf("exit %d: %s", r.Code, r.Stdout)
	}
	d := r.data(t)
	added, _ := d["added"].([]any)
	ch, _ := d["changed"].([]any)
	if len(added) != 1 || added[0] != "https://www.example.com/rhodos/" || len(ch) != 1 {
		t.Errorf("diff = %v", d)
	}
}

func TestLinksMappingShow(t *testing.T) {
	dir := t.TempDir()
	csv := writeFile(t, dir, "mapping.csv", goodMapping)

	r := linksRun(t, "show", csv, "Sardinienurlaub")
	if r.Code != 0 {
		t.Fatalf("exit %d: %s", r.Code, r.Stdout)
	}
	matches, _ := r.data(t)["matches"].([]any)
	if len(matches) != 1 {
		t.Fatalf("matches = %v", matches)
	}
	m, _ := matches[0].(map[string]any)
	target, _ := m["target"].(map[string]any)
	if target["url"] != "https://www.example.com/sardinien-urlaub/" || m["strength"] != "compact" {
		t.Errorf("match = %v", m)
	}

	if r := linksRun(t, "show", csv, "/kreta-urlaub/"); r.Code != 0 || r.data(t)["ambiguous"] != false {
		t.Errorf("by path: exit %d: %s", r.Code, r.Stdout)
	}

	miss := linksRun(t, "show", csv, "Mallorca")
	if miss.Code != 4 || miss.code(t) != "mapping_no_match" {
		t.Errorf("no match: exit %d, code %q", miss.Code, miss.code(t))
	}
}

func TestLinksMappingShowAmbiguous(t *testing.T) {
	dir := t.TempDir()
	// The same words in another order on two pages: a keyword_overlap warning,
	// so the mapping is usable, but the phrase has two owners.
	csv := writeFile(t, dir, "mapping.csv", "url,main_keyword,cluster\n"+
		"https://www.example.com/a/,Urlaub auf Sardinien,s\n"+
		"https://www.example.com/b/,Sardinien Urlaub,s\n")
	r := linksRun(t, "show", csv, "Urlaub Sardinien", "--language", "de")
	if r.Code != 0 {
		t.Fatalf("exit %d: %s", r.Code, r.Stdout)
	}
	if r.data(t)["ambiguous"] != true || !r.hasWarning(t, "mapping_ambiguous") {
		t.Errorf("ambiguous = %v, warnings = %v", r.data(t)["ambiguous"], r.warnings(t))
	}
	if !r.hasWarning(t, "mapping_keyword_overlap") {
		t.Errorf("the CSV's own warning was dropped: %v", r.warnings(t))
	}
}

func TestLinksMappingRefusesAnEditedSnapshot(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "latest.json")
	if r := linksRun(t, "import", writeFile(t, dir, "mapping.csv", goodMapping), "--out", out); r.Code != 0 {
		t.Fatalf("import: exit %d", r.Code)
	}
	raw, _ := os.ReadFile(out)
	edited := strings.Replace(string(raw), "Kreta Urlaub", "Kreta Ferien", 1)
	if err := os.WriteFile(out, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	r := linksRun(t, "show", out, "Kreta")
	if r.Code != 5 || r.code(t) != "mapping_invalid" {
		t.Errorf("exit %d, code %q", r.Code, r.code(t))
	}
}

func TestLinksMappingMissingFile(t *testing.T) {
	r := linksRun(t, "validate", filepath.Join(t.TempDir(), "nope.csv"))
	if r.Code != 5 || r.code(t) != "file_missing" {
		t.Errorf("exit %d, code %q", r.Code, r.code(t))
	}
}

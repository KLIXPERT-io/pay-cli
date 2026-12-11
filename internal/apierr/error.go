package apierr

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/KLIXPERT-io/pay-cli/internal/redact"
)

// Confidence says how the code was decided (§11.1). It is always present.
//
//	certain  — the classification rests on errors[].name, JSON structure or an
//	           HTTP status: signals the project's i18n config cannot change.
//	probable — it rests on a structural heuristic and the confirming English
//	           string was absent. §11.5's file_missing row is the only one.
type Confidence string

const (
	ConfidenceCertain  Confidence = "certain"
	ConfidenceProbable Confidence = "probable"
)

// DefaultDocs is error.docs on every error PayCLI produces.
const DefaultDocs = "pay explain --section exit_codes"

// Field is one entry of error.fields.
type Field struct {
	Path    string `json:"path"`
	Label   string `json:"label,omitempty"`
	Message string `json:"message"`
	// Sent is true iff Path is a leaf of the request body PayCLI actually sent.
	// It exists because Payload validates the WHOLE document on PATCH and
	// therefore reports fields the caller never touched.
	Sent bool `json:"sent"`
}

// HTTP is error.http: what was on the wire when the failure happened.
type HTTP struct {
	Status int    `json:"status"`
	Method string `json:"method"`
	URL    string `json:"url"`
	// PayloadErrorName is errors[0].name verbatim — the signal the normaliser
	// classified on, exposed so an agent can audit the decision.
	PayloadErrorName string `json:"payload_error_name,omitempty"`
	Attempts         int    `json:"attempts"`
	RetryAfter       string `json:"retry_after,omitempty"`
	// BodyExcerpt is at most excerptLimit characters of a non-JSON body.
	BodyExcerpt string `json:"body_excerpt,omitempty"`
}

// Cause is one entry of error.likely_causes, used to diagnose opaque 500s
// (§11.3). Confidence is "high" | "medium" | "low".
type Cause struct {
	Cause      string `json:"cause"`
	Confidence string `json:"confidence"`
	Detail     string `json:"detail,omitempty"`
	Fix        string `json:"fix,omitempty"`
}

// Cause confidence levels.
const (
	CauseHigh   = "high"
	CauseMedium = "medium"
	CauseLow    = "low"
)

// Failure is one entry of error.failures on a partial_failure (§12.5).
type Failure struct {
	ID      any     `json:"id"`
	Code    Code    `json:"code"`
	Message string  `json:"message"`
	Fields  []Field `json:"fields"`
}

// Error is the error half of the envelope (§11.1). Field order is the JSON key
// order: §11.1's listing, with failures and likely_causes inserted after fields
// (§12.5 and §11.3 add them to the same object and the two listings disagree
// on their position; fields-then-failures keeps all the per-item detail
// together).
type Error struct {
	Code         Code            `json:"code"`
	Exit         int             `json:"exit"`
	Message      string          `json:"message"`
	Hint         string          `json:"hint,omitempty"`
	Retriable    bool            `json:"retriable"`
	Confidence   Confidence      `json:"confidence"`
	Fields       []Field         `json:"fields"`
	Failures     []Failure       `json:"failures,omitempty"`
	LikelyCauses []Cause         `json:"likely_causes,omitempty"`
	DidYouMean   []string        `json:"did_you_mean"`
	Docs         string          `json:"docs,omitempty"`
	HTTP         *HTTP           `json:"http,omitempty"`
	Raw          json.RawMessage `json:"raw,omitempty"`

	// RawRedactedPaths is non-empty when redaction modified Raw. The CLI turns
	// it into the warnings[] entry {"code":"raw_redacted","paths":[…]} so the
	// agent knows the bytes differ from the wire (§11.1).
	RawRedactedPaths []string `json:"-"`

	// wrapped is the underlying Go error, for errors.Is/errors.As. It is
	// unexported so it can never reach the envelope.
	wrapped error
}

// New builds an error from a code and a message. The exit status, retriability
// and the default hint all follow from the code, so no caller can invent a
// mapping. The message is scrubbed: server messages routinely embed URLs, and
// a URL can carry a credential.
func New(code Code, format string, args ...any) *Error {
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	return &Error{
		Code:       code,
		Exit:       code.Exit(),
		Message:    redact.Text(msg),
		Hint:       DefaultHint(code),
		Retriable:  code.Retriable(),
		Confidence: ConfidenceCertain,
		Fields:     []Field{},
		DidYouMean: []string{},
		Docs:       DefaultDocs,
	}
}

// Wrap attaches a code and message to an existing error, preserving the chain
// for errors.Is / errors.As.
func Wrap(err error, code Code, format string, args ...any) *Error {
	e := New(code, format, args...)
	e.wrapped = err
	return e
}

// Error renders the one-line human form used on stderr (§11.1).
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%s (exit %d): %s", e.Code, e.Exit, e.Message)
}

// Unwrap exposes the wrapped cause.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.wrapped
}

// Is lets errors.Is(err, apierr.New(code, "")) match on the code alone.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t != nil && e != nil && t.Code == e.Code
}

// WithHint replaces the default hint. Every "you cannot X" must be followed by
// "do Y instead", so a hint is effectively mandatory.
func (e *Error) WithHint(format string, args ...any) *Error {
	if len(args) > 0 {
		e.Hint = redact.Text(fmt.Sprintf(format, args...))
	} else {
		e.Hint = redact.Text(format)
	}
	return e
}

// WithConfidence overrides the default ConfidenceCertain.
func (e *Error) WithConfidence(c Confidence) *Error {
	e.Confidence = c
	return e
}

// WithFields sets error.fields, sorted sent-first (§11.1).
func (e *Error) WithFields(fields ...Field) *Error {
	e.Fields = SortFields(fields)
	return e
}

// WithFailures sets error.failures for a partial_failure (§12.5).
func (e *Error) WithFailures(failures ...Failure) *Error {
	e.Failures = failures
	return e
}

// WithCauses sets error.likely_causes (§11.3).
func (e *Error) WithCauses(causes ...Cause) *Error {
	e.LikelyCauses = causes
	return e
}

// WithDidYouMean sets error.did_you_mean.
func (e *Error) WithDidYouMean(suggestions ...string) *Error {
	if suggestions == nil {
		suggestions = []string{}
	}
	e.DidYouMean = suggestions
	return e
}

// WithHTTP records the wire context, redacting the URL (§5.3 makes redaction
// of error.http.url mandatory).
func (e *Error) WithHTTP(h *HTTP) *Error {
	if h != nil {
		cp := *h
		cp.URL = redact.URL(cp.URL)
		cp.BodyExcerpt = redact.Text(cp.BodyExcerpt)
		e.HTTP = &cp
	}
	return e
}

// WithRaw attaches the server's body after redaction. When redaction changed
// the bytes, RawRedactedPaths names what moved so the caller can emit the
// raw_redacted warning. noRedact reproduces the true bytes for --no-redact.
func (e *Error) WithRaw(body []byte, noRedact bool) *Error {
	if len(body) == 0 {
		return e
	}
	if noRedact {
		e.Raw = rawJSON(body)
		e.RawRedactedPaths = nil
		return e
	}
	res := redact.JSON(body)
	e.Raw = rawJSON(res.Data)
	if res.Changed {
		e.RawRedactedPaths = res.Paths
	}
	return e
}

// rawJSON makes a server body safe to embed in the envelope. A Payload body is
// JSON, but a misrouted request reaches Next.js and comes back as an HTML error
// page (verified: GET /pages on the live instance), and splicing those bytes
// into a json.RawMessage makes the WHOLE envelope unencodable — an exit-1
// "internal" for an error PayCLI had already classified correctly. A non-JSON
// body is therefore carried as a JSON string instead of being dropped.
func rawJSON(body []byte) json.RawMessage {
	if len(body) == 0 {
		return nil
	}
	if json.Valid(body) {
		return json.RawMessage(body)
	}
	quoted, err := json.Marshal(string(body))
	if err != nil {
		return nil
	}
	return json.RawMessage(quoted)
}

// WithWrapped attaches an underlying Go error after construction.
func (e *Error) WithWrapped(err error) *Error {
	e.wrapped = err
	return e
}

// Recode changes the code, keeping everything else, and re-derives the exit
// status and retriability. It is how a layer with more context sharpens a
// classification — the normaliser cannot tell route_not_found from
// collection_unknown without the manifest, for example.
func (e *Error) Recode(code Code) *Error {
	wasDefault := e.Hint == "" || e.Hint == DefaultHint(e.Code)
	e.Code = code
	e.Exit = code.Exit()
	e.Retriable = code.Retriable()
	if wasDefault {
		e.Hint = DefaultHint(code)
	}
	return e
}

// SortFields orders entries sent-first while preserving the server's order
// inside each group (§11.1).
func SortFields(fields []Field) []Field {
	out := make([]Field, len(fields))
	copy(out, fields)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Sent && !out[j].Sent })
	if out == nil {
		return []Field{}
	}
	return out
}

// AnySent reports whether any field was part of the request body PayCLI sent.
func AnySent(fields []Field) bool {
	for _, f := range fields {
		if f.Sent {
			return true
		}
	}
	return false
}

// As finds the first *Error in err's chain.
func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) && e != nil {
		return e, true
	}
	return nil, false
}

// CodeOf returns the code of the first *Error in err's chain, or CodeInternal.
func CodeOf(err error) Code {
	if e, ok := As(err); ok {
		return e.Code
	}
	if err == nil {
		return ""
	}
	return CodeInternal
}

// HasCode reports whether err carries the given code.
func HasCode(err error, code Code) bool {
	e, ok := As(err)
	return ok && e.Code == code
}

// From coerces any error into an *Error so the envelope always has one.
// A nil error yields nil.
func From(err error) *Error {
	if err == nil {
		return nil
	}
	if e, ok := As(err); ok {
		return e
	}
	return Wrap(err, CodeInternal, "%s", err.Error())
}

// defaultHints keeps the "every failure names its remedy" rule enforceable:
// every code has a starting hint, and callers sharpen it with WithHint when
// they know the profile, slug or field involved.
//
//nolint:gosec // G101: these are hint STRINGS keyed by error code, not credentials.
var defaultHints = map[Code]string{
	CodeInternal:                 "This is a bug in PayCLI. Re-run with --log-level debug and open an issue with the request_id from meta.",
	CodeUnknown:                  "PayCLI could not classify this response. error.raw holds the server's body verbatim (after redaction); `pay doctor` checks the endpoint.",
	CodeCacheCorrupt:             "Run `pay cache clear` and retry; the command re-discovers automatically.",
	CodeUpdateVerificationFailed: "The downloaded binary did not match its checksum. Nothing was installed. Re-run `pay update-self`, or install from https://github.com/KLIXPERT-io/pay-cli/releases.",
	CodeAuditWriteFailed:         "The command itself may have succeeded. Check the audit path in `pay config explain`, or set PAY_NO_AUDIT=1 to disable auditing.",

	CodeBackupFailed: "Nothing was written: the pre-write backup could not be taken. Fix the backup directory (`pay doctor` checks it), or pass --no-backup to write without one.",

	CodeAuthMissing:             "No credential resolved. Run `pay auth login --profile <p> --base-url <url>`, or set PAY_API_KEY.",
	CodeAuthInvalid:             "The credential was rejected. Verify it with `pay auth status`, then re-run `pay auth login`.",
	CodeAuthRequired:            "You are not authenticated. Run `pay auth login --profile <p>`; anonymous callers see a reduced collection list and reduced fields.",
	CodeAuthLocked:              "The account is locked after too many failed logins. Wait for Payload's lockout window to pass, or have an admin unlock it.",
	CodeAuthUnverifiedEmail:     "The account's email is not verified. Verify it in the Payload admin UI, then retry.",
	CodeAuthInsecurePermissions: "The credentials file is group- or world-readable. Run `pay auth fix-perms`.",
	CodeAuthHelperFailed:        "The profile's credential_helper exited non-zero. Run it by hand to see its stderr, or clear it with `pay config set profiles.<p>.credential_helper ''`.",

	CodeRateLimited: "Retried automatically and still throttled. Lower --concurrency, or wait and retry.",
	CodeDocLocked:   "Another editor holds a lock on this document. Retry shortly, or clear the lock in the admin UI.",
	CodeServerBusy:  "The server asked for a retry later. PayCLI honoured Retry-After and still failed; retry when the server recovers.",

	CodeDocNotFound:     "No document with that id. `pay find <collection> --limit 5` lists real ids.",
	CodeRouteNotFound:   "Payload has no route at that path. `pay collections` lists the slugs this project actually serves.",
	CodeVersionNotFound: "No version with that id. `pay versions list <collection> --id <id>` lists the versions that exist.",
	CodeNotPublished:    "The document exists but has no published state (never published, or unpublished). Drop --published-only to read it as it is, or add --draft for its newest draft.",
	CodeRefUnresolved:   "A {\"$ref\": …} in the body matched no document (or a plan-local \"@key\" names no item of the plan). `pay find <collection> --where 'slug eq <value>' --draft` shows whether the target exists.",
	CodeSelectorNoMatch: "No row matched. `pay blocks ls` prints every row with a ready-made selector for it; error.did_you_mean lists the blockTypes that are present.",

	CodeValidationFailed:    "Fix every path in error.fields and retry. `pay describe <collection> --required-only` lists all required fields with their types. To store an incomplete document instead, add --draft: Payload skips required-field validation for drafts, and `pay publish` will re-run it later.",
	CodeQueryPathInvalid:    "That path cannot be queried. `pay describe <collection>` lists queryable paths; relationship subfields need depth-aware paths like `author.name`.",
	CodeInvalidArgs:         "Check the flag values against `pay <command> --help`.",
	CodeInvalidWhereSyntax:  "--where takes `PATH OP VALUE`, e.g. --where '_status = published'. `pay explain --section query_syntax` prints the full operator table.",
	CodeInvalidSortField:    "Payload returns 200 and silently ignores an unknown --sort field, so PayCLI rejects it here. `pay describe <collection>` lists the sortable fields.",
	CodeUnknownField:        "Payload returns 200 and silently drops unknown --select keys, so PayCLI rejects it here. `pay describe <collection>` lists the real field names.",
	CodeInvalidOption:       "Use one of the values listed in error.did_you_mean.",
	CodeInvalidID:           "The id does not match this collection's id type. `pay describe <collection>` reports id_type; pass an id of that type.",
	CodeBadRequestBody:      "The request body was rejected before validation. Check the JSON you passed to --data / --set.",
	CodeWhereRequired:       "Payload requires a `where` on this operation. Add --where, or --all to match every document.",
	CodeFileMissing:         "This is an upload collection: a file is required. Add --file <path>.",
	CodeNotUploadCollection: "This collection does not accept uploads. `pay collections --kind upload` lists the ones that do.",
	CodeUnsupportedOperator: "This operator is not supported by the project's database adapter. `pay explain --section query_syntax` lists PayCLI's operators and their adapter caveats.",
	CodeBulkLimitExceeded:   "The match exceeds the configured bulk limit. Narrow --where, or raise the cap with --max-docs N.",
	CodeRequestTooLarge:     "The request body or URL is too large. Use --per-doc for bulk writes, or shrink the payload.",
	CodeFormatUnsupported:   "This command does not support that --output format. The supported ones are named in the message.",
	CodeSelectorAmbiguous:   "The selector matched several rows. Subscript it (`type:cta[1]`), address the row by `id:` from `pay blocks ls`, or pass --all if every match was intended.",
	CodeFieldAmbiguous:      "This collection has more than one blocks field, so PayCLI will not guess. Pass --field <path>; the candidates are in error.did_you_mean.",
	CodeNoInput:             "This command edits a document it reads from stdin. Pipe one in: `pay get <collection> <id> --depth 0 | pay blocks ls`.",
	CodeNoEdits:             "`pay apply` writes back only the fields a transform touched, and this envelope records none. Put a `pay blocks` stage in the pipe, or use `pay update <collection> <id> --data @-` to write the whole document.",
	CodeNotRichText:         "The input holds no Lexical rich text there. `pay lexical to-md` accepts an editor state ({\"root\":…}), a document or a `pay get` envelope; error.did_you_mean lists the rich-text paths that DO exist, ready for --field.",
	CodeRichTextRendered:    "This document's rich text was rendered for reading (--richtext md|text), so its richText fields hold strings, not Lexical editor states. Re-read it without --richtext (or with --richtext json) before writing; to write Markdown into a field use --set-md FIELD=@file.md.",
	CodeInvalidPathExpr:     "--path supports exactly three forms: `.a.b` (field access), `.a[0]` (index) and `.a[]` (iterate). This is not jq; pipe the envelope to jq for full expressions.",

	CodeBackupTargetMismatch: "The backup was taken from a different profile or server. `pay backups show <file>` prints where it came from; re-run with that --profile, or pass --ignore-target if restoring it here is really intended.",
	CodeSlugAmbiguous:        "More than one document has that slug (slugs are unique per locale, or not unique at all on this collection). Address the document by id; error.did_you_mean lists the matching ids.",
	CodeMatchAmbiguous:       "More than one document matches the --match fields, so upsert cannot tell which one to update. Add a field to --match that makes the match unique, or update the document by id; error.did_you_mean lists the matching ids.",
	CodeRefAmbiguous:         "A {\"$ref\": …} matched more than one document. Add a field (or a \"where\") that makes it unique, or write the id itself; error.did_you_mean lists the matching ids.",
	CodeRefCycle:             "Items of the plan reference each other in a cycle that contains a document still to be created, so no order gives every item the id it needs. Create one side first without the reference (a separate manifest), then add it.",
	CodeManifestInvalid:      "The manifest cannot be planned. error.failures names every item (file#index) and what is wrong with it; `pay sync --help` documents the item format.",
	CodeMappingInvalid:       "The keyword mapping cannot be used. error.failures names every error by its spreadsheet row (the header is row 1) with the fix; correct the sheet, export it again and rerun `pay links mapping validate`.",
	CodeMappingNoMatch:       "No target of the mapping matches. Check the spelling, or look the page up by its URL or its path (/sardinien-urlaub/); `pay links mapping show --help` explains how keywords match.",
	CodeLinksLocked:          "Another `pay links` run holds the workspace lock (state/lock). Wait for it; if no run is active, it crashed: delete the lock file the message names and rerun.",
	CodeProposalNotFound:     "No proposal with that id in this workspace. `pay links proposals list` shows the ids; check --dir points at the right workspace.",
	CodeLinksInputInvalid:    "An input file of the links workspace has errors; error.failures lists them by spreadsheet row (the header is row 1). Fix the sheet, export it again and rerun.",
	CodeProposalState:        "A proposal moves proposed → approved → drafted → published → verified (or rejected, stale, reverted). `pay links proposals show <id>` shows where it is and its history.",
	CodeModelUnavailable:     "The model server could not be reached or failed. Check that it runs and that [models] server in links.toml points at it: `pay links models check`.",
	CodeModelAuth:            "The model backend refused its key, or the key is not set: AI_GATEWAY_API_KEY for jev, ANTHROPIC_API_KEY for anthropic, the variable [models] key_env names for the local server.",
	CodeModelUnsupported:     "The model backend does not offer this: the server has no such endpoint or model, or hosted backends are switched off (hosted = false). `pay links models check` lists what answers.",

	CodeNetworkUnreachable: "The host could not be reached. Check base_url in `pay config explain` and that the server is running.",
	CodeDNSFailure:         "The hostname did not resolve. Check base_url in `pay config explain`.",
	CodeTLSError:           "The TLS handshake failed. For a local self-signed certificate, set insecure_skip_verify in the profile.",
	CodeTimeout:            "The request timed out. Raise --timeout, or narrow the query with --limit / --select.",
	CodeServerError:        "Payload returned 500. It is NOT retried automatically, because a write may already have committed. error.likely_causes ranks the usual causes; `debug: true` in payload.config.ts reveals the real message.",
	CodeServerUnavailable:  "The server or a proxy in front of it is unavailable. Retried automatically and still failing.",
	CodeNonJSONResponse:    "The endpoint returned something that is not JSON. `pay doctor` checks whether base_url + api_path really point at a Payload REST API.",

	CodePartialFailure: "THE SUCCESSFUL WRITES ARE ALREADY COMMITTED. Payload bulk operations are NOT transactional over the REST API - do not re-run this command or you will re-apply it. Retry only the failed ids using next.cmd.",

	CodeAccessDenied:      "Your identity is valid but lacks permission for this operation. `pay can <op> <collection>` shows what this credential may do; ask an admin to widen access control.",
	CodePreviewDenied:     "The site's preview route refused the handshake: the preview secret does not match the site's, or the route did not accept this profile's credential as a logged-in user. Check the secret source with `pay auth preview-secret`.",
	CodeAdminAccessDenied: "This credential cannot use the admin panel. Use the REST commands instead, or ask an admin to grant admin access.",

	CodeConfigMissing:           "No config file was found. Run `pay auth login --base-url <url>` to create a profile, or pass --base-url explicitly.",
	CodeConfigSecretInPlaintext: "An API key is stored in config.toml in plaintext. Move it with `pay auth login --profile <p>`, which writes credentials.json with mode 0600.",
	CodeProfileUnknown:          "`pay auth list` shows the profiles this config defines.",
	CodeBaseURLInvalid:          "base_url must be an absolute http(s) URL, e.g. http://localhost:3000.",
	CodeEndpointNotPayload:      "That base_url + api_path does not serve a Payload REST API. `pay doctor` probes it and reports what it found instead.",
	CodePreviewSecretMissing:    "No preview secret is configured for this profile. Set PAY_PREVIEW_SECRET, point preview_secret_env at the variable your site reads, or store it with `pay auth preview-secret --stdin`.",
	CodeAuthCollectionUnknown:   "The configured auth collection does not exist on this project. `pay doctor` lists the collections that have auth enabled.",

	CodeCollectionUnknown:    "`pay collections` lists the slugs this project actually serves.",
	CodeGlobalUnknown:        "`pay globals` lists the globals this project actually serves.",
	CodeFeatureUnavailable:   "This project does not have that feature enabled for this collection. `pay describe <collection>` reports its flags.",
	CodeOperationUnsupported: "Payload does not expose that operation on this route. `pay collections` lists the operations each collection supports.",
	CodeDiscoveryFailed:      "PayCLI could not learn this project's schema. Run `pay discover --refresh`; `pay doctor` reports which discovery stage failed and why.",
	CodeGraphQLDisabled:      "This project does not serve GraphQL, so GraphQL-derived facts are unavailable. PayCLI degrades to REST-only discovery; pin the missing facts in the profile if you need them.",
	CodeSchemaStale:          "The cached schema no longer matches the server. Run `pay discover --refresh`.",
	CodePreviewFailed:        "The site answered the preview handshake without issuing a cookie. Check preview_path in `pay config explain` against the site's preview route.",
	CodeBlockTypeUnknown:     "Payload DROPS a block row whose blockType it does not recognise and still answers 201, so PayCLI rejects it here. `pay describe <collection> --field <path> --path .block_types` lists the slugs this field accepts.",

	CodeConfirmationRequired: "Re-run with --yes to confirm, or narrow the blast radius with --where / --max-docs. `--dry-run` shows exactly what would change.",
}

// DefaultHint returns the starting hint for a code.
func DefaultHint(code Code) string { return defaultHints[code] }

// HumanLine renders the one-line stderr summary (§11.1):
//
//	pay: validation_failed (exit 5): 3 fields are invalid on "pages" — hint: …
func HumanLine(e *Error) string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("pay: ")
	b.WriteString(string(e.Code))
	fmt.Fprintf(&b, " (exit %d): ", e.Exit)
	b.WriteString(e.Message)
	if e.Hint != "" {
		b.WriteString(" — hint: ")
		b.WriteString(e.Hint)
	}
	return b.String()
}

package cli

// pay links apply | publish | revert: the engine's writes (plan §8). Every
// write goes through the same path as `pay update … --draft` (runUpdateOne):
// a backup, an audit record, the guard against unpublishing a live page, and
// --dry-run with a diff. Before a write the proposal is checked again on the
// document as it is now; the edit is made on the Lexical JSON itself, never
// through Markdown, and the edited document is compared with the original to
// prove that nothing outside the expected paragraph changed.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/KLIXPERT-io/interlink/content"
	"github.com/KLIXPERT-io/interlink/guard"
	"github.com/KLIXPERT-io/interlink/ledger"
	"github.com/KLIXPERT-io/interlink/mapping"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/lexical"
	"github.com/KLIXPERT-io/pay-cli/internal/output"
	"github.com/KLIXPERT-io/pay-cli/internal/payload"
	"github.com/KLIXPERT-io/pay-cli/internal/payload/query"
	"github.com/KLIXPERT-io/pay-cli/internal/safety"
)

// linksWriteFlags are the flags of the three write verbs.
type linksWriteFlags struct {
	dir string
	// publish: apply also publishes; revert of a published link publishes
	// the removal (the default) unless draftOnly.
	publish, draftOnly bool
}

// Failure codes of single proposals in a write. They name what stopped one
// proposal; the run's own code is partial_failure or the first failure's.
const (
	failPendingDraft = "pending_draft"
	failDraftChanged = "draft_changed"
	failNotFound     = "paragraph_missing"
	failLinkMissing  = "link_missing"
	failNoDrafts     = "no_drafts"
	failEdit         = "edit_refused"
	failOutsideEdit  = "diff_outside_paragraph"
	failOtherDrafts  = "unpublished_links"
)

func newLinksApplyCmd(rt *Runtime) *cobra.Command {
	f := &linksWriteFlags{}
	cmd := &cobra.Command{
		Use:   "apply <proposal-id>...",
		Short: "Write approved proposals into their pages as drafts",
		Long: `Writes each approved proposal into its page and saves the page as a draft, through the same
path as ` + "`pay update --draft`" + `: a backup first, an audit record, and the guard that refuses to
take a live page offline. Proposals on one page are written together, in one save.

Before writing, every proposal is checked again on the page as it is now (plan §8): the
paragraph must be unchanged, the mapping must still give the anchor to the target, and
every rule must still pass. A proposal that fails becomes stale instead of being written.
A page with an unpublished draft by someone else is never written; the engine's own draft
(the version it read back after its last write) is not someone else's. Pages are read in
their locale without fallback, so an untranslated field is never filled with the default
locale's text. The link is a Payload document link (linkType internal), so it survives a
slug change.

--dry-run shows each page's diff and writes nothing. --publish writes the draft and then
publishes it; it is refused (unpublished_links) while the page holds other drafted engine
links, which nobody approved for publishing. Without --publish the drafts wait for
` + "`pay links publish`" + `.`,
		Args: cobra.MinimumNArgs(1),
		RunE: runData(rt, safety.CmdLinksApply, func(ctx context.Context, cmd *cobra.Command, d *Deps, args []string) (*output.Envelope, error) {
			return runLinksWrite(ctx, cmd, d, f, linksVerbApply, args)
		}),
	}
	linksDirFlag(cmd, &f.dir)
	cmd.Flags().BoolVar(&f.publish, "publish", false, "publish each page right after writing its draft")
	SetHelp(cmd, linksWriteHelp(linksVerbApply))
	return cmd
}

func newLinksPublishCmd(rt *Runtime) *cobra.Command {
	f := &linksWriteFlags{}
	cmd := &cobra.Command{
		Use:   "publish <proposal-id>...",
		Short: "Publish the drafts apply wrote (a separate approval)",
		Long: `Publishes the pages holding drafted proposals. Publishing is a separate decision from
approving (plan §8 step 5): look at the draft first (` + "`pay url <collection> <id> --preview`" + `).

A page is published only while its newest version is still the engine's own draft. If
someone saved the page after the engine, publishing would also publish their unfinished
work, so the page is refused with draft_changed. All drafted engine links of a page are
published together, so name them all: a page that holds drafted links not in the call is
refused (unpublished_links). A page someone published by other means counts only if the
engine's link is on it (link_missing otherwise).`,
		Args: cobra.MinimumNArgs(1),
		RunE: runData(rt, safety.CmdLinksPublish, func(ctx context.Context, cmd *cobra.Command, d *Deps, args []string) (*output.Envelope, error) {
			return runLinksWrite(ctx, cmd, d, f, linksVerbPublish, args)
		}),
	}
	linksDirFlag(cmd, &f.dir)
	SetHelp(cmd, linksWriteHelp(linksVerbPublish))
	return cmd
}

func newLinksRevertCmd(rt *Runtime) *cobra.Command {
	f := &linksWriteFlags{}
	cmd := &cobra.Command{
		Use:   "revert <proposal-id>...",
		Short: "Take the engine's link (or inserted sentence) out again",
		Long: `Removes exactly what the engine wrote: the link node (its text stays), or for a
priority-2 proposal the inserted text with its link. Links written by editors are never
touched. The removal is written as a draft; when the link was already published, the
page is published again so the link disappears from the site, unless --draft-only (that
publish is refused while the page holds other drafted engine links: unpublished_links). A
reverted link is remembered like a rejection: it is not proposed again for that paragraph.
pay's backups of every write remain the safety net.`,
		Args: cobra.MinimumNArgs(1),
		RunE: runData(rt, safety.CmdLinksRevert, func(ctx context.Context, cmd *cobra.Command, d *Deps, args []string) (*output.Envelope, error) {
			return runLinksWrite(ctx, cmd, d, f, linksVerbRevert, args)
		}),
	}
	linksDirFlag(cmd, &f.dir)
	cmd.Flags().BoolVar(&f.draftOnly, "draft-only", false, "leave the removal as a draft even when the link is live")
	SetHelp(cmd, linksWriteHelp(linksVerbRevert))
	return cmd
}

type linksVerb string

const (
	linksVerbApply   linksVerb = "apply"
	linksVerbPublish linksVerb = "publish"
	linksVerbRevert  linksVerb = "revert"
)

func linksWriteHelp(v linksVerb) *Help {
	h := &Help{
		FlagInfo: map[string]FlagInfo{"dir": linksDirInfo},
		Output: OutputSpec{
			Kind:     output.KindOpResult,
			Skeleton: `{"verb","dry_run","done":[{"id","status","source","url","anchor","target"}],"failed":[{"id","code","message"}],"pages":[{"source","proposals","backups","diff"}]}`,
		},
		ExitCodes: []int{apierr.ExitOK, apierr.ExitInternal, apierr.ExitAuth, apierr.ExitThrottled, apierr.ExitNotFound,
			apierr.ExitValidation, apierr.ExitNetwork, apierr.ExitPartial, apierr.ExitAccessDenied, apierr.ExitConfig,
			apierr.ExitCapability, apierr.ExitConfirmationRequired},
		SeeAlso: []string{"pay links proposals list", "pay links verify", "pay backups list"},
	}
	switch v {
	case linksVerbApply:
		h.Synopsis = []string{"pay links apply <proposal-id>... [--publish] [--dry-run] [--yes] [--dir DIR]"}
		h.FlagInfo["publish"] = FlagInfo{Note: "skips the separate publish approval; basics --auto uses it only with publish = \"auto\""}
		h.Examples = []Example{
			{Why: "see the diffs first", Cmd: "pay links apply lp-3f2a9c01de lp-77b0e1aa20 --dry-run"},
			{Why: "write the approved proposals as drafts", Cmd: "pay links proposals list --status approved --path '.proposals[].id' --output raw | xargs pay links apply --yes"},
			{Why: "write and publish one", Cmd: "pay links apply lp-3f2a9c01de --publish --yes"},
		}
		h.Mistakes = []Mistake{
			{Wrong: "Applying proposals that are still `proposed`.",
				Right: "Approve them first (`pay links proposals approve <id>`): apply writes approved proposals only."},
			{Wrong: "Treating a stale proposal as an error to retry.",
				Right: "Stale means the page changed; the next `pay links basics run` proposes again on the new text."},
			{Wrong: "Saving the page in the admin between apply and publish.",
				Right: "Publish refuses a draft someone else changed (draft_changed); publish it in the admin after review instead."},
		}
	case linksVerbPublish:
		h.Synopsis = []string{"pay links publish <proposal-id>... [--dry-run] [--yes] [--dir DIR]"}
		h.Examples = []Example{
			{Why: "look at the draft, then publish it", Cmd: "pay links publish lp-3f2a9c01de --yes"},
			{Why: "everything drafted", Cmd: "pay links proposals list --status drafted --path '.proposals[].id' --output raw | xargs pay links publish --yes"},
			{Why: "what would be published", Cmd: "pay links publish lp-3f2a9c01de --dry-run"},
		}
		h.Mistakes = []Mistake{
			{Wrong: "Expecting only the named link to go live.",
				Right: "Publishing publishes the page: every drafted link on it goes live and is reported in data.done."},
			{Wrong: "Publishing a page an editor changed after apply.",
				Right: "It is refused (draft_changed); the editor's work is reviewed and published in the admin."},
			{Wrong: "Skipping the check of the live page.",
				Right: "Run `pay links verify --live` afterwards: it confirms the link on the published page."},
		}
	case linksVerbRevert:
		h.Synopsis = []string{"pay links revert <proposal-id>... [--draft-only] [--dry-run] [--yes] [--dir DIR]"}
		h.FlagInfo["draft-only"] = FlagInfo{Note: "a published link stays on the site until the draft is published"}
		h.Examples = []Example{
			{Why: "take a link out again", Cmd: "pay links revert lp-3f2a9c01de --yes"},
			{Why: "prepare the removal for review", Cmd: "pay links revert lp-3f2a9c01de --draft-only --yes"},
			{Why: "see what would be removed", Cmd: "pay links revert lp-3f2a9c01de --dry-run"},
		}
		h.Mistakes = []Mistake{
			{Wrong: "Reverting a link an editor wrote.",
				Right: "revert only removes links the engine set (proposals it drafted or published)."},
			{Wrong: "Deleting the link in the admin instead.",
				Right: "The ledger then still owns it and `pay links verify` reports link_missing; revert keeps both in step."},
			{Wrong: "Reverting while the page has someone's unpublished draft.",
				Right: "Refused (pending_draft): the removal would land in their draft. Publish or discard it first."},
		}
	}
	return h
}

// linksWriteDone and linksWriteFailed are the per-proposal results.
type linksWriteDone struct {
	ID     string           `json:"id"`
	Status ledger.Status    `json:"status"`
	Source string           `json:"source"`
	URL    string           `json:"url,omitempty"`
	Anchor string           `json:"anchor"`
	Target string           `json:"target"`
	Stale  *guard.Reason    `json:"stale,omitempty"`
	Node   string           `json:"link_node,omitempty"`
	Ref    *content.Ref     `json:"-"`
	Prop   *ledger.Proposal `json:"-"`
}

type linksWriteFailed struct {
	ID      string `json:"id"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type linksWritePage struct {
	Source    string   `json:"source"`
	Proposals []string `json:"proposals"`
	Backups   []string `json:"backups,omitempty"`
	// Diff is the dry run's diff of the page.
	Diff any `json:"diff,omitempty"`
}

type linksWriteResult struct {
	Verb   linksVerb          `json:"verb"`
	DryRun bool               `json:"dry_run"`
	Done   []linksWriteDone   `json:"done"`
	Failed []linksWriteFailed `json:"failed"`
	Pages  []linksWritePage   `json:"pages"`
}

// linksWriter carries one write invocation.
type linksWriter struct {
	d      *Deps
	cmd    *cobra.Command
	ws     *linksWorkspace
	eng    *linksEngine
	book   *ledger.Book
	client *payload.Client
	f      *linksWriteFlags
	verb   linksVerb
	res    *linksWriteResult
	run    *ledger.Run
	// by is who the status changes are recorded for.
	by string
}

func runLinksWrite(ctx context.Context, cmd *cobra.Command, d *Deps, f *linksWriteFlags, verb linksVerb, ids []string) (*output.Envelope, error) {
	ws, err := openLinksWorkspace(d.RT, f.dir)
	if err != nil {
		return nil, err
	}
	command := linksWriteCommand(verb)
	lk, err := ws.lock(command)
	if err != nil {
		return nil, err
	}
	defer lk.release()
	book, err := ws.book()
	if err != nil {
		return nil, err
	}
	eng, err := ws.engine(nil, book)
	if err != nil {
		return nil, err
	}
	w := newLinksWriter(d, cmd, ws, eng, book, f, verb)
	if err := w.execute(ctx, ids); err != nil {
		return nil, err
	}
	return w.finish(command)
}

func linksWriteCommand(verb linksVerb) string {
	return map[linksVerb]string{linksVerbApply: safety.CmdLinksApply, linksVerbPublish: safety.CmdLinksPublish,
		linksVerbRevert: safety.CmdLinksRevert}[verb]
}

// newLinksWriter prepares one write run; the caller holds the lock.
func newLinksWriter(d *Deps, cmd *cobra.Command, ws *linksWorkspace, eng *linksEngine, book *ledger.Book,
	f *linksWriteFlags, verb linksVerb) *linksWriter {
	w := &linksWriter{d: d, cmd: cmd, ws: ws, eng: eng, book: book, f: f, verb: verb, by: "pay links " + string(verb),
		res: &linksWriteResult{Verb: verb, DryRun: d.cfg().DryRun, Done: []linksWriteDone{}, Failed: []linksWriteFailed{},
			Pages: []linksWritePage{}}}
	started := d.RT.Now()
	w.run = &ledger.Run{ID: ledger.RunID(string(verb), started), Kind: string(verb), StartedAt: started,
		Snapshot: eng.snap.ID, DryRun: w.res.DryRun}
	return w
}

// execute selects, confirms once and writes page by page.
func (w *linksWriter) execute(ctx context.Context, ids []string) error {
	groups, order, err := w.pick(ids)
	if err != nil {
		return err
	}
	if len(order) == 0 {
		return nil
	}
	if !w.res.DryRun {
		n := 0
		for _, k := range order {
			n += len(groups[k])
		}
		summary := fmt.Sprintf("links %s will write %d proposal(s) into %d page(s)", w.verb, n, len(order))
		op := linksWriteCommand(w.verb)
		if err := w.d.confirmer().Confirm(safety.Request{Op: safety.Op{Command: op}, Affected: len(order), Summary: summary}); err != nil {
			return err
		}
		// One confirmation covers every page, as in sync.
		if w.d.RT != nil && w.d.RT.Cfg != nil && !w.d.RT.Cfg.Yes {
			confirmed := *w.d.RT.Cfg
			confirmed.Yes = true
			w.d.RT.Cfg = &confirmed
		}
	}
	client, err := w.d.requireClient()
	if err != nil {
		return err
	}
	w.client = client
	for _, k := range order {
		if err := ctx.Err(); err != nil {
			for _, p := range groups[k] {
				w.fail(p, string(apierr.CodeTimeout), "interrupted before this page was written")
			}
			continue
		}
		w.page(ctx, groups[k])
		// The ledger is saved after every page, so an interruption never
		// loses the record of a write that happened.
		if !w.res.DryRun {
			if err := w.ws.saveBook(w.book); err != nil {
				return err
			}
		}
	}
	return nil
}

// select resolves the ids, checks each proposal's status for the verb, and
// groups them by page in a stable order.
func (w *linksWriter) pick(ids []string) (map[string][]*ledger.Proposal, []string, error) {
	var missing []string
	groups := map[string][]*ledger.Proposal{}
	var order []string
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		p := w.book.Get(id)
		if p == nil {
			missing = append(missing, id)
			continue
		}
		if msg := w.statusProblem(p); msg != "" {
			w.res.Failed = append(w.res.Failed, linksWriteFailed{ID: p.ID, Code: string(apierr.CodeProposalState), Message: msg})
			continue
		}
		k := p.Source.Ref.String()
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], p)
	}
	if len(missing) > 0 {
		return nil, nil, apierr.New(apierr.CodeProposalNotFound, "no proposal %s in %s", strings.Join(missing, ", "), w.ws.Dir).
			WithHint("pay links proposals list --dir %s shows the ids", w.ws.Dir)
	}
	return groups, order, nil
}

func (w *linksWriter) statusProblem(p *ledger.Proposal) string {
	switch w.verb {
	case linksVerbApply:
		if p.Status != ledger.Approved {
			return fmt.Sprintf("%s is %s; apply writes approved proposals (pay links proposals approve %s)", p.ID, p.Status, p.ID)
		}
	case linksVerbPublish:
		if p.Status != ledger.Drafted {
			return fmt.Sprintf("%s is %s; publish publishes drafted proposals (pay links apply %s first)", p.ID, p.Status, p.ID)
		}
	case linksVerbRevert:
		if !p.Status.Live() {
			return fmt.Sprintf("%s is %s; only a drafted, published or verified link can be reverted", p.ID, p.Status)
		}
	}
	return ""
}

func (w *linksWriter) fail(p *ledger.Proposal, code, msg string) {
	w.res.Failed = append(w.res.Failed, linksWriteFailed{ID: p.ID, Code: code, Message: msg})
}

func (w *linksWriter) failAll(ps []*ledger.Proposal, err error) {
	e := apierr.From(err)
	for _, p := range ps {
		w.fail(p, string(e.Code), e.Message)
	}
}

// page handles every selected proposal of one document.
func (w *linksWriter) page(ctx context.Context, ps []*ledger.Proposal) {
	ref := ps[0].Source.Ref
	t, err := w.d.collection(ctx, ref.Collection)
	if err != nil {
		w.failAll(ps, err)
		return
	}
	docs, err := fetchLinksDocs(ctx, w.d, w.client, t, ref)
	if err != nil {
		w.failAll(ps, err)
		return
	}
	// drafts is what the read showed, not only what discovery said: a
	// collection whose documents carry no _status has no drafts, and a
	// "draft" write there would go live.
	drafts := docs.newest != nil
	doc := docs.stored
	if drafts {
		doc = docs.newest
	}
	changed := docs.changed != nil && *docs.changed
	// A newer draft over a published page, or a page never published: both
	// are someone's work in progress, unless the engine wrote it.
	if changed && !w.ownsVersion(ref, doc) {
		for _, p := range ps {
			if w.verb == linksVerbPublish {
				w.fail(p, failDraftChanged, ref.String()+" was saved after the engine's draft; publishing would publish that "+
					"work too. Review the draft in the admin and publish it there")
				continue
			}
			w.fail(p, failPendingDraft, ref.String()+" has an unpublished draft saved by someone else; the engine never writes into it")
		}
		return
	}
	switch w.verb {
	case linksVerbApply:
		if !drafts && !w.f.publish {
			for _, p := range ps {
				w.fail(p, failNoDrafts, t.Slug+" has no drafts, so a write would go live at once; pass --publish to allow that")
			}
			return
		}
		if drafts && w.f.publish && w.refuseOtherDrafts(ref, ps, "apply --publish") {
			return
		}
		w.applyPage(ctx, t, ref, doc, drafts, ps)
	case linksVerbPublish:
		if changed && w.refuseOtherDrafts(ref, ps, "publish") {
			return
		}
		w.publishPage(ctx, t, ref, doc, changed, ps)
	case linksVerbRevert:
		w.revertPage(ctx, t, ref, doc, drafts, ps)
	}
}

// fetchLinksDocs reads a page the engine may write back: depth 0 and the
// locale WITHOUT fallback (§7.9a), so a field that has no text in the locale
// reads as empty instead of as the default locale's text, which the write
// would otherwise store as a translation.
func fetchLinksDocs(ctx context.Context, d *Deps, client *payload.Client, t *collTarget, ref content.Ref) (*urlDocs, error) {
	base := query.Params{Depth: query.IntPtr(0)}
	if _, err := applyWriteLocale(d, t, ref.Locale, &base); err != nil {
		return nil, err
	}
	return fetchURLDocsWith(ctx, client, t, d.cfg(), ref.ID, base)
}

// ownsVersion reports whether doc is exactly the version the engine's last
// write to the page left: same updatedAt and same content as read back right
// after that write. Then a pending draft is the engine's own.
func (w *linksWriter) ownsVersion(ref content.Ref, doc payload.Doc) bool {
	last, ok := w.book.LastWrite(ref)
	if !ok || last.Version == "" || docString(doc, "updatedAt") != last.Version {
		return false
	}
	return last.Hash == "" || last.Hash == linksDocHash(doc)
}

// linksDocHash identifies a document's content.
func linksDocHash(doc payload.Doc) string {
	raw, err := json.Marshal(map[string]any(doc))
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// recordWrite reads the page back after a write and remembers its newest
// version as the engine's own, so the engine's draft does not block the next
// apply, publish or revert on the page.
func (w *linksWriter) recordWrite(ctx context.Context, t *collTarget, ref content.Ref) string {
	docs, err := fetchLinksDocs(ctx, w.d, w.client, t, ref)
	if err != nil {
		w.d.RT.Warnf("links_version_unknown", "could not read %s back after the write (%s); until it is published, "+
			"the engine treats its draft there as someone else's", ref.String(), apierr.From(err).Message)
		return ""
	}
	doc := docs.stored
	if docs.newest != nil {
		doc = docs.newest
	}
	v := docString(doc, "updatedAt")
	w.book.Wrote(ref, ledger.Write{Version: v, Hash: linksDocHash(doc), At: w.d.RT.Now()})
	return v
}

// refuseOtherDrafts fails every proposal in ps when the page holds drafted
// engine links that are not in ps: publishing the page would publish them
// too, and nobody approved that.
func (w *linksWriter) refuseOtherDrafts(ref content.Ref, ps []*ledger.Proposal, verb string) bool {
	in := map[string]bool{}
	for _, p := range ps {
		in[p.ID] = true
	}
	var others []string
	for _, p := range w.book.Live() {
		if p.Source.Ref == ref && p.Status == ledger.Drafted && !in[p.ID] {
			others = append(others, p.ID)
		}
	}
	if len(others) == 0 {
		return false
	}
	slices.Sort(others)
	list := strings.Join(others, " ")
	for _, p := range ps {
		w.fail(p, failOtherDrafts, fmt.Sprintf("%s holds the engine's drafted links %s; %s would publish them too. "+
			"Publish them in the same call (pay links publish %s %s), or revert them first", ref.String(), list, verb, p.ID, list))
	}
	return true
}

func docString(doc payload.Doc, key string) string {
	s, _ := doc[key].(string)
	return s
}

// edit is one change to one paragraph of the page.
type linksEdit struct {
	p        *ledger.Proposal
	field    string
	block    string
	linkNode string
}

// applyPage re-checks each proposal on the current document, makes the
// edits and writes the page once.
func (w *linksWriter) applyPage(ctx context.Context, t *collTarget, ref content.Ref, doc payload.Doc, drafts bool,
	ps []*ledger.Proposal) {
	page := w.eng.pageOf(t, doc, ref)
	root := cloneLinksDoc(doc)
	var edits []*linksEdit
	// Within one paragraph, links before an inserted sentence (a wrap keeps
	// the text, so the insertion still finds its paragraph; the other way
	// round the wrap would not), and later spans first.
	slices.SortStableFunc(ps, func(a, b *ledger.Proposal) int {
		return cmp.Or(cmp.Compare(a.Field, b.Field), cmp.Compare(a.Node, b.Node),
			cmp.Compare(boolInt(a.Insert != nil), boolInt(b.Insert != nil)), cmp.Compare(b.Span.Start, a.Span.Start))
	})
	for _, p := range ps {
		if failed := w.eng.recheck(p, page); failed != nil {
			w.stale(p, failed)
			continue
		}
		state, ok := lookupPath(root, p.Field)
		if !ok {
			w.fail(p, failNotFound, fmt.Sprintf("%s has no field %s any more", ref.String(), p.Field))
			continue
		}
		blockPath, ok := locateBlock(state, p.Node, p.ParagraphHash)
		if !ok {
			w.stale(p, &guard.Check{Rule: guard.Reason(failNotFound), Detail: "the paragraph is not on the page any more"})
			continue
		}
		fields := w.eng.linkFields(p.Target)
		var (
			next     any
			linkNode string
			err      error
		)
		if p.Insert == nil {
			next, linkNode, err = lexical.WrapLink(state, blockPath, p.Span.Start, p.Span.End, p.Anchor, fields)
		} else {
			next, linkNode, err = lexical.InsertText(state, blockPath, p.Insert.At, p.Insert.Text,
				p.Span.Start-p.Insert.At, p.Span.End-p.Insert.At, fields)
		}
		if err != nil {
			w.fail(p, failEdit, err.Error())
			continue
		}
		if err := setPathValue(root, p.Field, next); err != nil {
			w.fail(p, failEdit, err.Error())
			continue
		}
		edits = append(edits, &linksEdit{p: p, field: p.Field, block: blockPath, linkNode: linkNode})
	}
	if len(edits) == 0 {
		return
	}
	w.writePage(ctx, t, ref, doc, root, edits, !drafts)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// stale marks a proposal stale: the page changed since it was made.
func (w *linksWriter) stale(p *ledger.Proposal, c *guard.Check) {
	reason := c.Rule
	note := string(reason)
	if c.Detail != "" {
		note += ": " + c.Detail
	}
	if !w.res.DryRun {
		_, _ = w.book.Move(p.ID, ledger.Stale, w.by, note, w.d.RT.Now())
	}
	w.res.Done = append(w.res.Done, linksWriteDone{ID: p.ID, Status: ledger.Stale, Source: p.Source.Ref.String(),
		URL: p.Source.URL, Anchor: p.Anchor, Target: p.Target.URL, Stale: &reason})
	w.run.Proposals = append(w.run.Proposals, p.ID)
}

// writePage proves the edit is confined to the expected paragraphs, then
// writes it through runUpdateOne (as a draft unless live), and records the
// result.
func (w *linksWriter) writePage(ctx context.Context, t *collTarget, ref content.Ref, before, after payload.Doc,
	edits []*linksEdit, live bool) {
	ps := make([]*ledger.Proposal, len(edits))
	allowed := make([][]string, len(edits))
	for i, e := range edits {
		ps[i] = e.p
		allowed[i] = append(pathSegments(e.field), pathSegments(e.block)...)
	}
	var changed [][]string
	diffPaths(map[string]any(before), map[string]any(after), nil, &changed)
	for _, c := range changed {
		if !slices.ContainsFunc(allowed, func(a []string) bool { return hasSegPrefix(c, a) }) {
			for _, p := range ps {
				w.fail(p, failOutsideEdit, fmt.Sprintf("the edit changed %s, outside the expected paragraph; nothing was written",
					strings.Join(c, ".")))
			}
			return
		}
	}
	body := map[string]any{}
	for _, e := range edits {
		top := splitPath(e.field)[0].key
		body[top] = after[top]
	}
	p := query.Params{Depth: query.IntPtr(0)}
	if _, err := applyWriteLocale(w.d, t, ref.Locale, &p); err != nil {
		w.failAll(ps, err)
		return
	}
	if !live {
		p.Draft = query.BoolPtr(true)
	}
	env, err := runUpdateOne(ctx, w.d, w.client, safety.CmdLinksApply, &updateFlags{}, t, ref.ID, body, p, nil)
	if err != nil {
		w.failAll(ps, err)
		return
	}
	pg := linksWritePage{Source: ref.String(), Proposals: proposalIDs(ps)}
	if w.res.DryRun {
		pg.Diff = env.Data
		w.res.Pages = append(w.res.Pages, pg)
		for _, e := range edits {
			w.res.Done = append(w.res.Done, w.done(e.p, e.p.Status, e.linkNode))
		}
		return
	}
	pg.Backups = env.Meta.Backups
	version := w.recordWrite(ctx, t, ref)
	now := w.d.RT.Now()
	to := ledger.Drafted
	if live {
		to = ledger.Published
	}
	for _, e := range edits {
		a := e.p.Applied
		if a == nil {
			a = &ledger.Applied{}
		}
		a.LinkNode, a.Version = e.linkNode, version
		a.Backups = append(a.Backups, env.Meta.Backups...)
		if live {
			a.PublishedAt = &now
		} else {
			a.DraftAt = &now
		}
		e.p.Applied = a
		if _, err := w.book.Move(e.p.ID, to, w.by, "", now); err != nil {
			w.fail(e.p, string(apierr.CodeProposalState), err.Error())
			continue
		}
		w.res.Done = append(w.res.Done, w.done(e.p, to, e.linkNode))
	}
	w.res.Pages = append(w.res.Pages, pg)
	if w.f.publish && !live {
		w.publishNow(ctx, t, ref, ps)
	}
}

func (w *linksWriter) done(p *ledger.Proposal, st ledger.Status, node string) linksWriteDone {
	w.run.Proposals = append(w.run.Proposals, p.ID)
	return linksWriteDone{ID: p.ID, Status: st, Source: p.Source.Ref.String(), URL: p.Source.URL, Anchor: p.Anchor,
		Target: p.Target.URL, Node: node}
}

// publishPage publishes a page whose newest version is the engine's draft
// (changed). Without a pending draft the page was published some other way:
// a proposal counts as published only if its link is on the page.
func (w *linksWriter) publishPage(ctx context.Context, t *collTarget, ref content.Ref, doc payload.Doc, changed bool,
	ps []*ledger.Proposal) {
	if !changed {
		now := w.d.RT.Now()
		for _, p := range ps {
			if !w.eng.hasEngineLink(doc, p) {
				w.fail(p, failLinkMissing, ref.String()+" was published without the engine's link (published by hand from "+
					"another version); `pay links verify` records it")
				continue
			}
			if w.res.DryRun {
				w.res.Done = append(w.res.Done, w.done(p, p.Status, ""))
				continue
			}
			w.markPublished(p, now)
		}
		return
	}
	w.publishNow(ctx, t, ref, ps)
}

// publishNow publishes the page's newest version, which the caller made sure
// is the engine's.
func (w *linksWriter) publishNow(ctx context.Context, t *collTarget, ref content.Ref, ps []*ledger.Proposal) {
	if w.res.DryRun {
		for _, p := range ps {
			w.res.Done = append(w.res.Done, w.done(p, p.Status, ""))
		}
		w.res.Pages = append(w.res.Pages, linksWritePage{Source: ref.String(), Proposals: proposalIDs(ps)})
		return
	}
	env, err := runPublish(ctx, w.cmd, w.d, &publishFlags{locale: ref.Locale}, true, t.Slug, ref.ID)
	if err != nil {
		w.failAll(ps, err)
		return
	}
	now := w.d.RT.Now()
	version := w.recordWrite(ctx, t, ref)
	// Publishing publishes the page: every drafted engine link on it is live
	// (refuseOtherDrafts made sure they all belong to this call).
	for _, p := range w.book.Live() {
		if p.Source.Ref == ref && p.Status == ledger.Drafted {
			p.Applied.Version = version
			w.markPublished(p, now)
		}
	}
	w.res.Pages = append(w.res.Pages, linksWritePage{Source: ref.String(), Proposals: proposalIDs(ps), Backups: env.Meta.Backups})
}

func (w *linksWriter) markPublished(p *ledger.Proposal, now time.Time) {
	if p.Applied == nil {
		p.Applied = &ledger.Applied{}
	}
	p.Applied.PublishedAt = &now
	if _, err := w.book.Move(p.ID, ledger.Published, w.by, "", now); err != nil {
		w.fail(p, string(apierr.CodeProposalState), err.Error())
		return
	}
	w.res.Done = append(w.res.Done, w.done(p, ledger.Published, p.Applied.LinkNode))
}

// revertPage removes the engine's links (or inserted text) from one page.
func (w *linksWriter) revertPage(ctx context.Context, t *collTarget, ref content.Ref, doc payload.Doc, drafts bool,
	ps []*ledger.Proposal) {
	if !drafts && w.f.draftOnly {
		for _, p := range ps {
			w.fail(p, failNoDrafts, t.Slug+" has no drafts, so the removal would go live at once; drop --draft-only to allow that")
		}
		return
	}
	root := cloneLinksDoc(doc)
	var edits []*linksEdit
	live := false
	for _, p := range ps {
		state, ok := lookupPath(root, p.Field)
		if !ok {
			w.fail(p, failLinkMissing, fmt.Sprintf("%s has no field %s any more", ref.String(), p.Field))
			continue
		}
		hash := p.ParagraphHash
		if p.Insert != nil {
			hash = content.ParagraphHash(p.Proposed)
		}
		blockPath, ok := locateBlock(state, p.Node, hash)
		var next any
		var err error
		if ok {
			if p.Insert != nil {
				next, err = lexical.RemoveInserted(state, blockPath, p.Insert.At, p.Insert.Text)
			} else if node := w.eng.findEngineLink(state, blockPath, p); node != "" {
				next, err = lexical.RemoveLink(state, node, p.Anchor)
			} else {
				ok = false
			}
		}
		if !ok {
			w.fail(p, failLinkMissing, "the engine's link is not on the page any more (removed or edited by hand); "+
				"nothing to revert — `pay links verify` records it")
			continue
		}
		if err != nil {
			w.fail(p, failEdit, err.Error())
			continue
		}
		if err := setPathValue(root, p.Field, next); err != nil {
			w.fail(p, failEdit, err.Error())
			continue
		}
		if p.Status == ledger.Published || p.Status == ledger.Verified {
			live = true
		}
		edits = append(edits, &linksEdit{p: p, field: p.Field, block: blockPath})
	}
	if len(edits) == 0 {
		return
	}
	publish := live && !w.f.draftOnly && drafts
	if publish {
		eps := make([]*ledger.Proposal, len(edits))
		for i, e := range edits {
			eps[i] = e.p
		}
		if w.refuseOtherDrafts(ref, eps, "revert (which publishes the removal of a live link)") {
			return
		}
	}
	w.writeRevert(ctx, t, ref, doc, root, edits, !drafts, publish)
}

func (w *linksWriter) writeRevert(ctx context.Context, t *collTarget, ref content.Ref, before, after payload.Doc,
	edits []*linksEdit, live, publish bool) {
	ps := make([]*ledger.Proposal, len(edits))
	allowed := make([][]string, len(edits))
	for i, e := range edits {
		ps[i] = e.p
		allowed[i] = append(pathSegments(e.field), pathSegments(e.block)...)
	}
	var changed [][]string
	diffPaths(map[string]any(before), map[string]any(after), nil, &changed)
	for _, c := range changed {
		if !slices.ContainsFunc(allowed, func(a []string) bool { return hasSegPrefix(c, a) }) {
			for _, p := range ps {
				w.fail(p, failOutsideEdit, "the removal changed "+strings.Join(c, ".")+", outside the paragraph; nothing was written")
			}
			return
		}
	}
	body := map[string]any{}
	for _, e := range edits {
		top := splitPath(e.field)[0].key
		body[top] = after[top]
	}
	p := query.Params{Depth: query.IntPtr(0)}
	if _, err := applyWriteLocale(w.d, t, ref.Locale, &p); err != nil {
		w.failAll(ps, err)
		return
	}
	if !live {
		p.Draft = query.BoolPtr(true)
	}
	env, err := runUpdateOne(ctx, w.d, w.client, safety.CmdLinksRevert, &updateFlags{}, t, ref.ID, body, p, nil)
	if err != nil {
		w.failAll(ps, err)
		return
	}
	pg := linksWritePage{Source: ref.String(), Proposals: proposalIDs(ps)}
	if w.res.DryRun {
		pg.Diff = env.Data
		w.res.Pages = append(w.res.Pages, pg)
		for _, p := range ps {
			w.res.Done = append(w.res.Done, w.done(p, p.Status, ""))
		}
		return
	}
	pg.Backups = env.Meta.Backups
	if publish {
		if _, err := runPublish(ctx, w.cmd, w.d, &publishFlags{locale: ref.Locale}, true, t.Slug, ref.ID); err != nil {
			w.recordWrite(ctx, t, ref)
			w.failAll(ps, err)
			return
		}
	}
	w.recordWrite(ctx, t, ref)
	now := w.d.RT.Now()
	for _, p := range ps {
		if p.Applied == nil {
			p.Applied = &ledger.Applied{}
		}
		p.Applied.RevertedAt = &now
		p.Applied.Backups = append(p.Applied.Backups, env.Meta.Backups...)
		if _, err := w.book.Move(p.ID, ledger.Reverted, w.by, "", now); err != nil {
			w.fail(p, string(apierr.CodeProposalState), err.Error())
			continue
		}
		w.res.Done = append(w.res.Done, w.done(p, ledger.Reverted, ""))
	}
	w.res.Pages = append(w.res.Pages, pg)
}

// finish logs the run and builds the envelope: op_result when nothing
// failed, partial_failure when some proposals were written and some not.
func (w *linksWriter) finish(command string) (*output.Envelope, error) {
	if err := w.record(); err != nil {
		return nil, err
	}
	if len(w.res.Failed) == 0 {
		return output.New(command, output.KindOpResult, w.res), nil
	}
	failures := make([]apierr.Failure, len(w.res.Failed))
	for i, f := range w.res.Failed {
		failures[i] = apierr.Failure{ID: f.ID, Code: apierr.Code(f.Code), Message: f.Message}
	}
	written := 0
	for _, d := range w.res.Done {
		if d.Stale == nil {
			written++
		}
	}
	var e *apierr.Error
	if written > 0 && !w.res.DryRun {
		e = apierr.New(apierr.CodePartialFailure, "links %s: %d proposal(s) done, %d failed", w.verb, written, len(w.res.Failed)).
			WithHint("the done ones are recorded (data.done); fix or drop the failed ones (error.failures) and run again with their ids only")
	} else {
		first := w.res.Failed[0]
		code := apierr.Code(first.Code)
		if !code.Known() {
			code = apierr.CodeValidationFailed
		}
		e = apierr.New(code, "links %s: %d proposal(s) failed; the first: %s", w.verb, len(w.res.Failed), first.Message).
			WithHint("error.failures lists every proposal with its reason")
	}
	env := output.NewError(command, e.WithFailures(failures...))
	env.Partial = written > 0 && !w.res.DryRun
	env.Data = w.res
	return env, nil
}

// record saves the ledger and logs the run (not on a dry run).
func (w *linksWriter) record() error {
	w.run.EndedAt = w.d.RT.Now()
	w.run.Counts = map[string]int{"done": len(w.res.Done), "failed": len(w.res.Failed)}
	if w.res.DryRun {
		return nil
	}
	if err := w.ws.saveBook(w.book); err != nil {
		return err
	}
	return w.ws.logRun(*w.run)
}

func proposalIDs(ps []*ledger.Proposal) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.ID
	}
	return out
}

// locateBlock finds the paragraph a proposal addresses: at its recorded node
// path when the text there still has the expected hash, else the one block
// anywhere in the field with that hash (an editor inserted a paragraph above
// it). Two blocks with the same text are ambiguous: not found.
func locateBlock(state any, node, hash string) (string, bool) {
	blocks := lexical.Blocks(state)
	var found []string
	for _, b := range blocks {
		if content.ParagraphHash(b.Text) != hash {
			continue
		}
		if b.Path == node {
			return node, true
		}
		found = append(found, b.Path)
	}
	if len(found) == 1 {
		return found[0], true
	}
	return "", false
}

// cloneLinksDoc deep-copies a decoded JSON document.
func cloneLinksDoc(doc payload.Doc) payload.Doc {
	out, _ := cloneJSON(map[string]any(doc)).(map[string]any)
	return out
}

func cloneJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = cloneJSON(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = cloneJSON(x)
		}
		return out
	}
	return v
}

// setPathValue replaces the value at a field path (layout[2].richText).
func setPathValue(root map[string]any, path string, v any) error {
	steps := splitPath(path)
	if len(steps) == 0 {
		return errors.New("empty field path")
	}
	var cur any = root
	for i, st := range steps {
		last := i == len(steps)-1
		if st.index >= 0 {
			list, ok := cur.([]any)
			if !ok || st.index >= len(list) {
				return fmt.Errorf("field path %s does not exist", path)
			}
			if last {
				list[st.index] = v
				return nil
			}
			cur = list[st.index]
			continue
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return fmt.Errorf("field path %s does not exist", path)
		}
		if last {
			m[st.key] = v
			return nil
		}
		cur = m[st.key]
	}
	return nil
}

// pathSegments turns layout[2].richText into [layout 2 richText].
func pathSegments(path string) []string {
	var out []string
	for _, st := range splitPath(path) {
		if st.index >= 0 {
			out = append(out, strconv.Itoa(st.index))
		} else {
			out = append(out, st.key)
		}
	}
	return out
}

// diffPaths collects the paths where two JSON values differ. A path stops
// where the shapes diverge (a list changed length, a key appeared).
func diffPaths(a, b any, prefix []string, out *[][]string) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			*out = append(*out, slices.Clone(prefix))
			return
		}
		for _, k := range linksKeys(x) {
			yv, ok := y[k]
			if !ok {
				*out = append(*out, append(slices.Clone(prefix), k))
				continue
			}
			diffPaths(x[k], yv, append(slices.Clone(prefix), k), out)
		}
		for _, k := range linksKeys(y) {
			if _, ok := x[k]; !ok {
				*out = append(*out, append(slices.Clone(prefix), k))
			}
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			*out = append(*out, slices.Clone(prefix))
			return
		}
		for i := range x {
			diffPaths(x[i], y[i], append(slices.Clone(prefix), strconv.Itoa(i)), out)
		}
	default:
		if !jsonEqual(a, b) {
			*out = append(*out, slices.Clone(prefix))
		}
	}
}

// hasSegPrefix reports whether path lies under (or at) prefix.
func hasSegPrefix(path, prefix []string) bool {
	return len(path) >= len(prefix) && slices.Equal(path[:len(prefix)], prefix)
}

// targetKey canonicalises a URL, or returns it unchanged.
func targetKey(u string) string {
	if c, err := mapping.CanonicalURL(u); err == nil {
		return c
	}
	return u
}

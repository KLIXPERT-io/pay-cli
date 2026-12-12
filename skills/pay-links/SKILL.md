---
name: pay-links
description: Plan, propose, review, write and maintain internal links on a Payload CMS site with `pay links`, the internal-link engine - check and import the keyword mapping (the SEO sheet that assigns each target page its main keyword, keywords and link variants), set up a links workspace, read the site, report inbound links, anchors and orphan pages, run link cycles, review and approve proposals, write them as drafts, publish, verify and revert, run a link campaign for one page, and calibrate the models. Use when the user asks about internal links, internal linking, interne Verlinkung, anchor texts, a keyword mapping or keyword-mapping CSV, orphan pages, link proposals, or `pay links`.
---

# Internal links with `pay links`

**Run `pay links --help` first, then `pay links <command> --help` before any command you
have not used in this session.** Every command documents its flags, its output shape and
its exit codes there, and that text comes from the binary you are running.

`pay links` links phrases that **already exist** in a site's editorial text to the page
the **keyword mapping** assigns them to. Rules find the phrases; models only judge whether
the meaning fits; every write goes through pay's update path as a **draft**, with a backup
and an audit record; publishing is a separate approval. The engine records every link it
sets and never touches links written by editors.

This skill covers the link engine only. Everything else about `pay` (the JSON envelope,
`.ok`, exit codes, profiles, drafts, `pay explain`) is in the `pay` skill (name
`payload-cli`); load it as well when you need it. The short version: branch on `.ok` and
the exit code, read `error.code` and `error.hint`, never branch on `error.message`.

---

## 1. The rules that are not yours to bend

These are where an eager agent does damage that someone else has to clean up.

* **Never approve, reject or publish for a person.** `proposals approve`, `proposals
  reject` and `publish` record a human decision (`--by`, default `$USER`). Run them only
  when the user decided, for exactly the ids they decided on. A rejection is remembered:
  the engine never proposes that link again for that paragraph.
* **`publish = "auto"` in `links.toml` is a person's decision**, made after `pay links
  eval` measured a precision of at least 0.97. Never set it yourself, and never run
  `basics run --auto` unless the user asked for an automatic run.
* **`pending_draft` means an editor's unpublished work is on that page.** Never work
  around it: do not publish their draft, do not write over it. Wait, or tell the user.
* **Take an engine link out with `pay links revert`, never by editing the page.** The
  ledger must know, or `verify` records the link as removed by hand and the engine never
  sets it again.
* **Fix the spreadsheet, never the snapshot.** A hand-edited snapshot is refused
  (`mapping_invalid`). Error rows are spreadsheet rows (header = row 1): tell the user
  which row and what to change, then they export again.
* **Priority-2 proposals add a sentence to someone's text.** Show the editor `original`
  and `proposed` (the HTML review sheet does) before anyone approves one.
* **API keys come from the environment**, never from `links.toml`. `hosted = false`
  forbids hosted models; respect it.

---

## 2. The flow

```
mapping validate → init → models check → index sync → graph report
  → basics run (or optimize) → review: proposals export → person decides
  → proposals approve/reject → apply (drafts) → preview → publish → verify --live
```

### 2.1 The keyword mapping (local files, no profile needed)

```bash
pay links mapping validate mapping.csv --language de                    # every problem by sheet row
pay links mapping import mapping.csv --language de --out snapshots/latest.json
pay links mapping diff snapshots/latest.json mapping.csv --language de  # what changed in a new export
pay links mapping show snapshots/latest.json 'Urlaub auf Sardinien'     # which page owns a phrase
pay links mapping show mapping.csv /sardinien-urlaub/                   # the target of a path
```

* Errors fail with `mapping_invalid` (exit 5): `error.failures[]` has `id` = spreadsheet
  row (0 = the whole file), `code` (`keyword_conflict`, `url_has_query`, …) and a
  `message` that ends with the fix. Warnings (`keyword_overlap`, `too_many_keywords`, …)
  never block, but phrases in a `keyword_overlap` are not linked until it is resolved.
* `show` returns only the strongest kind of match (exact, then compact, then similar).
  `data.ambiguous: true` means two pages own the phrase: the sheet must give it to one.
  Never take `matches[0]`.
* Phrases match the way a German reader reads them (case, ä/ae, hyphens, compounds,
  inflection, word order), but only as whole words: "Rom" never matches "Romantik".

The columns, every check code and the other input files (exclusions, protected phrases,
Search Console, the labelled test set) are in `references/inputs.md`.

### 2.2 The workspace

```bash
pay links init --project demo --language de --collections pages,posts   # proposes the rich-text fields
pay links init --print                                                  # the template, nothing written
pay links models check                                                  # is each configured model up
```

A workspace is a folder (`--dir`, else `$PAY_LINKS_DIR`, else `./links`) holding
`links.toml`, the input CSVs and `state/` (the index, proposals and caches; git-ignored).
Every command after `init` reads it, so pass the same `--dir` every time or set
`PAY_LINKS_DIR`.

After `init --collections`, **read `links.toml` with the user**: the proposed fields must
be editorial body text only, not teasers, buttons or call-to-action blocks. After
changing collections or fields, the next sync needs `--full`. Without `[models]` the
engine runs on the rules alone and every proposal is `unjudged` (needs review). Keys,
budgets, models and thresholds: `references/workspace.md`.

Site-reading commands need a configured `pay` profile (`pay doctor` when unsure). One
command runs per workspace at a time: `links_locked` (exit 3) means wait and retry.

### 2.3 Read the site and see where it stands

```bash
pay links index sync                       # changed pages only; nothing is written to Payload
pay links index sync --full                # everything, e.g. after editing links.toml fields or renaming a category used in url_paths
pay links graph report --out report.md     # inbound links and anchors per target, orphans
pay links graph report --target 'Sardinien Urlaub' --top 0
```

`graph report` needs no network. Only links in the editorial rich text count: navigation
and footer links are not in the index. `unindexed_targets` are mapping URLs no indexed
page has (a wrong URL in the sheet, or a collection missing from `links.toml`).

### 2.4 Propose links

```bash
pay links basics run                       # sync, match, check rules, judge, budget → proposals
pay links basics run --no-sync --no-models # rules only, on the stored index
pay links optimize --target 'Sardinien Urlaub'                # campaign for one page, anchors only
pay links optimize --target https://www.example.com/sardinien-urlaub/ --mode draft --want 5
```

Neither command writes to the site. `basics run` covers every page within the budgets
(`per_page`, `per_paragraph`, `per_target`, `per_100_words`); `data.dropped` says how
many candidates each rule or budget removed, `data.bands` how the models judged the rest.
`optimize` gathers source pages for one target (its cluster, neighbouring clusters, hubs,
similar pages) and, with `--mode draft`, proposes one new sentence where no anchor exists
(priority 2; needs `[models] drafter`, and a hosted drafter costs money per call).

### 2.5 Review: a person decides

```bash
pay links proposals list --status proposed                 # best first
pay links proposals list --band review --target https://www.example.com/sardinien-urlaub/
pay links proposals show lp-3f2a9c01de                     # checks, scores, evidence, history
pay links proposals export --format html --out review.html # the sheet for the editor
pay links proposals approve lp-3f2a9c01de lp-77d0e1b2aa --by 'Anna' --note 'ok'
pay links proposals reject lp-5c1e0f9d3b --by 'Anna' --note 'wrong_target: means the island'
```

`band` is the models' verdict: `accept`, `review`, `reject` or `unjudged`. It is advice,
not a decision. Hand the editor the export; approve or reject only what the user tells you
to, with their name in `--by`. A rejection note that starts with `wrong_target` or
`not_helpful` labels the row that way in the test set (default: `wrong_meaning`). Statuses,
bands and the rule checks: `references/proposals.md`.

### 2.6 Write, publish, verify

```bash
pay links apply lp-3f2a9c01de lp-77d0e1b2aa --dry-run   # each page's diff, nothing written
pay links apply lp-3f2a9c01de lp-77d0e1b2aa --yes       # drafts, with backup and audit record
pay url pages 47 --preview                               # let the editor look at the draft
pay links publish lp-3f2a9c01de lp-77d0e1b2aa --yes     # a separate approval
pay links verify --live                                  # links still there? targets 200/indexable?
```

* `apply` checks every proposal again on the page as it is now. A paragraph that changed
  makes the proposal `stale` (run `basics run` again); someone's unpublished draft fails it
  with `pending_draft`. Proposals on one page are written in one save.
* `publish` publishes a page only while its newest version is still the engine's own
  draft (`draft_changed` otherwise), and only with **all** drafted engine links of that
  page in the same call (`unpublished_links` otherwise).
* `apply --publish` writes and publishes in one go. It skips the separate publish
  approval, so use it only when the user approved publishing too.
* Some done, some failed is `partial_failure` (exit 7): `data.done` were written,
  `data.failed[].code` says why the others were not.

### 2.7 Take a link back

```bash
pay links revert lp-3f2a9c01de --dry-run
pay links revert lp-3f2a9c01de --yes                # removes exactly what the engine wrote
pay links revert lp-3f2a9c01de --draft-only --yes   # leave the removal as a draft
```

The anchor text stays; for a priority-2 proposal the inserted sentence goes too. A live
link's page is published again so the link disappears, unless `--draft-only`. A reverted
link is never proposed again for that paragraph.

---

## 3. Recurring cycle

```bash
pay links mapping diff snapshots/latest.json mapping.csv --language de   # did the sheet change?
pay links basics run                                                      # syncs first
pay links verify --live
pay links proposals list --status stale
```

`verify` records links an editor removed (`gone`) and drafts published outside `pay links
publish` (`published_by_hand`). `data.target_problems` lists targets that no longer answer
200, are noindex or canonicalise elsewhere; the next cycle sets no link to them.
`data.mapping_changed` lists live links whose phrase or target the mapping dropped: ask the
user whether to revert them.

---

## 4. Towards automatic runs (a person's decision)

```bash
pay links proposals export --format gold --out gold-new.csv   # decided proposals as test rows
pay links eval                                                # precision/recall at today's thresholds
pay links eval --calibrate                                    # the thresholds that reach 0.97
pay links eval --calibrate --write                            # store them in links.toml
pay links basics run --auto --yes                             # only when the user asked for it
```

`eval` needs a labelled `gold.csv` (aim for 300+ rows with the hard cases). `--write`
rewrites only `[thresholds]`. `basics run --auto` approves the accept band and writes it
as drafts; it publishes only with `publish = "auto"`, which the user sets, not you.

---

## 5. When something fails

| Code | Exit | Do |
|---|---|---|
| `mapping_invalid` | 5 | report each `error.failures[]` row and fix to the user; they fix the sheet |
| `mapping_no_match` | 4 | check spelling, or look the page up by URL or `/path/` |
| `links_locked` | 3 | another `pay links` command runs on this workspace: wait, retry (a dead or day-old lock is taken over by itself) |
| `proposal_not_found` | 4 | `pay links proposals list`; check `--dir` |
| `proposal_state` | 5 | `pay links proposals show <id>` shows status and history |
| `links_input_invalid` | 5 | exclusions, protected, gsc or gold CSV has errors, by sheet row |
| `config_missing` | 9 | no workspace here (`pay links init`, or pass `--dir`), `links.toml` is not valid TOML or has unknown keys, or the profile has no base URL |
| `model_unavailable` | 6 | `pay links models check`; raise `[models] timeout` |
| `model_auth` | 2 | the hosted key is wrong or the quota is spent |
| `model_unsupported` | 10 | the server lacks the model, or `hosted = false` forbids it |
| `partial_failure` | 7 | `data.done` happened; read `data.failed[].code` |

Per-proposal failure codes (`pending_draft`, `draft_changed`, `unpublished_links`,
`paragraph_changed`, `link_missing`, …) and warnings: `references/errors.md`.

---

Further reading, installed alongside this file:

* `references/inputs.md` — the mapping CSV columns and checks; exclusions, protected phrases, Search Console, the test set.
* `references/workspace.md` — `links.toml` key by key: collections and fields, budgets, models, thresholds, publish.
* `references/proposals.md` — statuses and moves, bands, rule checks, priority 2, the review sheet.
* `references/errors.md` — every error, per-proposal failure and warning code of `pay links`.

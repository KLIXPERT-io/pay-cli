# Errors and warnings of `pay links`

Every `pay links` command answers with pay's envelope. Branch on `.ok` and the exit code,
read `error.code`, follow `error.hint`. Never branch on `error.message`: it is meant for
people and its wording changes.

## 1. Command errors

| Code | Exit | Means | Do |
|---|---|---|---|
| `mapping_invalid` | 5 | the mapping CSV has errors, is not CSV, or a snapshot was edited by hand | `error.failures[]`: `id` = spreadsheet row (0 = the whole file), `code`, `message` ending with the fix. The user fixes the sheet and exports again |
| `mapping_no_match` | 4 | `mapping show` found no target | check the spelling; look the page up by URL or `/path/` |
| `match_ambiguous` | 5 | `graph report --target` or `optimize --target` names a phrase several targets own | pass the target's URL instead; the sheet should give the phrase to one page |
| `links_input_invalid` | 5 | `exclusions.csv`, `protected.csv`, the Search Console file or `gold.csv` has errors | `error.failures[]` by spreadsheet row |
| `config_missing` | 9 | no workspace at `--dir` / `$PAY_LINKS_DIR` / `./links`; `links.toml` is not valid TOML, has unknown keys or a bad value; or the profile has no base URL | `pay links init`; fix the key the message names |
| `links_locked` | 3 | another `pay links` command runs on this workspace | wait and retry (retriable). A lock whose process is gone or that is older than a day is taken over by itself |
| `proposal_not_found` | 4 | no proposal with that id here | `pay links proposals list`; check `--dir` |
| `proposal_state` | 5 | the proposal cannot move there (approving a reverted one, publishing one never drafted) | `pay links proposals show <id>` shows status and history |
| `model_unavailable` | 6 | a model server did not answer or timed out (retriable) | `pay links models check`; raise `[models] timeout` |
| `model_auth` | 2 | a model backend refused its key, or the key is not set | `AI_GATEWAY_API_KEY` (jev), `ANTHROPIC_API_KEY` (anthropic), the variable `[models] key_env` names (local) |
| `model_unsupported` | 10 | the server lacks the model or endpoint, or `hosted = false` forbids a hosted backend | `pay links models check` lists what answers |
| `partial_failure` | 7 | `apply`, `publish`, `revert` or `basics run --auto` did some and failed some | `data.done` happened; `error.failures[].code` (below) says why the rest did not |
| `invalid_args`, `invalid_option` | 5 | a flag value is wrong (`--status`, `--band`, `--format`, `--mode` …) | `pay links <command> --help` |

Site errors from pay itself (`auth_*`, `doc_locked`, `server_busy`, `validation_failed`, …)
are in the `pay` skill's `references/errors.md`.

## 2. Per-proposal failures of a write

`apply`, `publish` and `revert` report each proposal that was not done in
`error.failures[]` (and `data.failed[]`) with one of these codes. When some were written,
the command's code is `partial_failure` (exit 7); when none was, it is the first failure's
code (`validation_failed` for a code pay does not know as an error).

| Code | Means | Do |
|---|---|---|
| `pending_draft` | the page holds someone else's unpublished draft | **leave it**: it is an editor's work in progress. Tell the user; retry after they publish or discard it |
| `draft_changed` | someone saved the page after the engine's draft, so publishing would publish their work too | the user decides; never publish it for them |
| `unpublished_links` | the page holds other drafted engine links not named in this call | name all of them (`proposals list --source <coll/id> --status drafted`), or revert the ones not wanted |
| `paragraph_missing` | the field or paragraph is not on the page any more | the proposal becomes stale; `basics run` again |
| `link_missing` | the engine's link is not on the page (removed by hand, or published by other means without it) | `pay links verify` records what happened |
| `no_drafts` | the collection has no drafts, so the write would go live at once | `apply --publish` (or `revert` without `--draft-only`) only when the user approved going live |
| `edit_refused` | the rich-text edit could not be made safely | `pay links proposals show <id>`; report it |
| `diff_outside_paragraph` | the write would change more than the paragraph | nothing was written; report it (a bug or a concurrent edit) |

A proposal that fails a re-check becomes `stale` instead of failing: `paragraph_changed`
(the text changed), `mapping_changed` (the mapping no longer gives the anchor to the
target), or any rule of `references/proposals.md` §5.

## 3. Warnings (never block; in `warnings[]`)

| Code | Means |
|---|---|
| `mapping_<code>` | a mapping warning (`mapping_keyword_overlap`, `mapping_unknown_column`, …) with the rows in `paths` |
| `mapping_ambiguous` | `mapping show` found several owners for one phrase |
| `links_fields_unconfirmed` | a collection in `links.toml` lists no fields, so every rich-text field is read: confirm the list |
| `links_no_models` | `links.toml` configures no model: rules only |
| `links_unjudged` | no reranker or decider: every proposal is unjudged, and `--auto` approves none |
| `links_no_semantic_set` | `optimize` has no embedder, so it finds no similar pages |
| `links_not_calibrated` | `eval --calibrate` found no thresholds that reach the precision |
| `links_gold_small` | the test set has fewer than 300 items: thresholds are rough |
| `links_removed_by_hand` | `verify` found engine links an editor removed: recorded as reverted, never set again |
| `links_target_not_ok` | `verify --live` found targets that are not 200, noindex or not canonical |
| `links_version_unknown` | the engine could not read a page back after writing; until it is published, its draft counts as someone else's |
| `links_cache_dropped` | a cache file in `state/` was unreadable and is rebuilt |
| `links_lock_taken_over` | a dead or day-old lock was taken over |

## 4. `verify` states

`data.items[].state`: `present` (on the published page → `verified`), `in_draft` (still
only in the engine's draft), `published_by_hand` (published outside `pay links publish` →
recorded as `published`), `gone` (removed or rewritten by an editor → `reverted`, never
set again). `data.target_problems[]` lists targets with their HTTP status and the
proposals linking to them; `data.mapping_changed[]` lists live links the mapping no longer
supports, for the user to decide on `pay links revert`.

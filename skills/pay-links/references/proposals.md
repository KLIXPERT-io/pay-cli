# Proposals: statuses, bands, checks

Every link the engine might set is a **proposal** with an id like `lp-3f2a9c01de`. The id
comes from what makes it the same proposal (mode, paragraph and its text, anchor and its
place, target, inserted text), so running the same cycle twice does not duplicate it.

```bash
pay links proposals list --status proposed --band accept
pay links proposals list --mode optimize --target https://www.example.com/sardinien-urlaub/
pay links proposals list --source pages/47 --status drafted --status published
pay links proposals show lp-3f2a9c01de
```

`list` is best rank first: `{"count","by_status","proposals":[{"id","status","mode",
"priority","rank","band","p","source","url","anchor","target","derived","failed"}]}`, where
`source` is `collection/id` and `failed` names the rules it fails now. `show` returns the
whole record: `original`, `match`, `checks`, `verdict`, `evidence`, `history`, `applied`.

## 1. Statuses and the moves between them

| Status | Means | Next |
|---|---|---|
| `proposed` | waits for a person | `approved`, `rejected`, `stale` |
| `approved` | a person said yes | `drafted` (apply), `published` (apply --publish), `rejected`, `stale` |
| `rejected` | a person said no; never proposed again for this paragraph | `approved` (they changed their mind) |
| `drafted` | written into the page as a draft | `published`, `reverted`, `stale` |
| `published` | live on the site | `verified`, `reverted` |
| `verified` | `verify` found it on the published page | `verified`, `reverted` |
| `stale` | the paragraph, mapping or a rule changed since | `proposed` (a re-check finds it unchanged), `rejected` |
| `reverted` | taken back, or removed by an editor | final; never proposed again for this paragraph |

Any other move is `proposal_state` (exit 5). `history[]` records every move with `at`,
`by` and `note`.

## 2. Bands: what the models think

| Band | Means |
|---|---|
| `accept` | the models are confident the meaning fits. `basics run --auto` approves only these |
| `review` | the models are unsure, or one declined to answer |
| `reject` | the models think the meaning does not fit |
| `unjudged` | no models configured, or `--no-models` |

`p` is the score that decided. A band is advice, never a decision: a person still
approves or rejects, and a `reject` band can be the right link.

## 3. Priority 1 and 2

* **Priority 1** links a phrase that is already in the text. Only the link is new; the text
  is unchanged.
* **Priority 2** (`optimize --mode draft`) adds a sentence with the link, for a page with
  no anchor. `original` is the paragraph before, `proposed` the paragraph after, `insert`
  what was added. Drafts are checked: one insertion only, the anchor once, protected
  phrases untouched, short, not a copy of the page or another insertion. Drafts that fail
  are held back and counted in `data.drafts_held`.

Show an editor both texts of a priority-2 proposal before anyone approves it.

## 4. How the anchor matched

`match.via`: `exact`, `compact` (other spacing or hyphens, compounds), `stem` (other
inflection) or `order` (other word order). `match.source`: `main_keyword`, `keyword`,
`link_variant` or `paraphrase`. Word-order matches and paraphrases are **derived** and must
clear higher thresholds.

## 5. The rule checks

`checks[]` lists every rule with `pass`. A failed rule removes the candidate from a run
(counted in `data.dropped` / `data.scan.failed`) or makes an applied proposal stale.

| Rule | Fails when |
|---|---|
| `not_editorial` | the paragraph is a heading or another block that is never linked |
| `inside_link` | the phrase is already inside a link |
| `self_link` | the target is the page itself |
| `already_linked` | the page already links to the target |
| `protected` | the phrase overlaps a protected phrase of the source page (its own keywords, H1, title, `protected.csv`, the mapping's `protected` column) |
| `never_anchor` | the mapping lists the phrase as `never_anchor` for that target |
| `ambiguous` | the mapping gives the phrase to several pages |
| `target_paused` | the target's mapping status is not `active` |
| `target_not_ok` | the target does not answer 200, is noindex or canonicalises elsewhere (checked live once a day; `--recheck-targets` now) |
| `excluded_source`, `excluded_target` | `exclusions.csv` excludes the page |
| `pending_draft` | the page has a draft newer than what is published: an editor's work in progress |
| `rejected_before` | a person rejected (or reverted) this link, and the paragraph has not changed since |
| `mixed_format` | the phrase crosses differently formatted text (part bold, part not) and cannot be one link |
| `later_occurrence` | an earlier occurrence on the same page links the same target; only the first is proposed |
| `budget_page`, `budget_paragraph`, `budget_target`, `density` | a budget is used up |
| `judge_rejected` | the models rejected it |

## 6. The review sheet

```bash
pay links proposals export --format html --out review.html --status proposed
pay links proposals export --format md --band review
pay links proposals export --format json --out proposals.json
pay links proposals export --format gold --out gold-new.csv
```

Per proposal: the source page, the paragraph with the anchor marked, the target and its
main keyword, how the anchor matched, the model scores, Search Console numbers when there
are any, every check and the status; for priority 2 the original and the proposed
paragraph with the insertion marked. Without `--out` the sheet is in `data.sheet`.

`--format gold` writes the decided proposals as test rows for `pay links eval`: approved
and set links as `ok`, rejected ones as `wrong_meaning`, unless the reviewer's note starts
with another label (`wrong_target`, `not_helpful`). So when the user rejects, put the
reason first in `--note`: `--note 'wrong_target: means the island, not the region'`.

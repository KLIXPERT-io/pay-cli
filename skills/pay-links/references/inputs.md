# The input files

The SEO team keeps every input in a spreadsheet; each tab is exported as one CSV (*File →
Download → Comma-separated values*, UTF-8). First row = column names, not case-sensitive,
in any order. Unknown columns are ignored with an `unknown_column` warning.

Every finding names its **spreadsheet row** (the header is row 1; row 0 = the whole file).
Errors are for the user to fix in the sheet; you report the row, the code and the fix from
`message`. Never edit an exported CSV or a snapshot to make an error go away.

| File | `links.toml` key | Read by |
|---|---|---|
| `mapping.csv` | `mapping` (required) | `mapping …` and every engine command |
| `exclusions.csv` | `exclusions` | `basics run`, `optimize` |
| `protected.csv` | `protected` | `basics run`, `optimize` |
| `gsc.csv` | `gsc` | ranking only |
| `gold.csv` | `gold` | `eval` |

The full reference with examples is the interlink repository's `docs/INPUT-FORMATS.md`;
a template mapping is its `examples/mapping.csv`.

---

## 1. `mapping.csv` — the keyword mapping

One row per **target page**: a page that should receive internal links for its keywords.

| Column | Required | Content |
|---|---|---|
| `url` | **yes** | the target's canonical absolute URL; no `?query`, no `#fragment`; trailing slash as the site uses it |
| `main_keyword` | **yes** | the page's main keyword, one phrase |
| `keywords` | no | further SEO keywords, at most 3 (4 with the main keyword) |
| `link_variants` | no | other anchor texts that may link here but are not SEO keywords |
| `never_anchor` | no | phrases that must never link to this page |
| `protected` | no | phrases on this page that must never become a link or be reworded (its own keywords, H1 and title are protected anyway) |
| `cluster` | recommended | topic cluster, spelled the same on every page of it; `optimize` picks sources by it |
| `role` | no | `hub`, `spoke`, `offer`, `blog`, `other` |
| `priority` | no | `1` (highest) to `5`; empty = not set |
| `language` | **yes**\* | `de` or `en`; \*or pass `--language` for rows that leave it empty |
| `market` | no | `AT`, `DE`, `CH` …; or `--market` |
| `status` | no | `active` (default) or `paused`: no new links, but its phrases stay protected and still count for conflicts |
| `id` | no | the team's own stable row id; unique |
| `notes` | no | for people; ignored, and does not change the snapshot id |

Several phrases in one cell: separate with `|` (or a line break in the cell).

**Variants the engine finds by itself**, so nobody needs to list them: case, ä/ae, ö/oe,
ü/ue, ß/ss; hyphen, space and compound (`Sardinien-Urlaub` = `Sardinien Urlaub` =
`Sardinienurlaub`); inflection (`Urlaubs`, `Reisen` ↔ `Reise`); word order with small words
between (`Urlaub auf Sardinien` ↔ `Sardinien Urlaub`). Word-order matches need a stronger
model score; listing the phrase in `link_variants` makes it an approved anchor.

### Errors (block `import` and every engine command)

| Code | Fix |
|---|---|
| `empty_file`, `no_targets` | export the tab that holds the mapping |
| `missing_column` | add `url` / `main_keyword` |
| `duplicate_column` | delete one |
| `missing_url`, `invalid_url` | the full absolute http(s) URL |
| `url_has_query`, `url_has_fragment` | the canonical page URL |
| `duplicate_url` | merge the rows |
| `duplicate_id` | make the ids unique |
| `missing_main_keyword` | fill it in |
| `missing_language`, `unsupported_language` | `de`/`en`, or pass `--language` |
| `invalid_role`, `invalid_priority`, `invalid_status` | a value from the column's list |
| `keyword_conflict` | one SEO keyword on two pages (also spelled differently): give it to one |
| `anchor_conflict` | a link variant equals another page's keyword or variant: remove it from one |
| `never_anchor_conflict` | a phrase is both anchor and never_anchor of one page: remove one |

### Warnings (do not block; arrive as `mapping_<code>`)

| Code | Means |
|---|---|
| `keyword_overlap` | the same words in another order or form on two pages: usually one search intent. **These phrases are not linked until it is resolved** |
| `too_many_keywords` | more than 4 SEO keywords on a page |
| `short_phrase` | an anchor shorter than 3 letters |
| `missing_cluster`, `no_clusters` | cluster empty in some or all rows |
| `mixed_hosts` | URLs on more than one host (`www.` and without) |
| `unknown_column` | ignored |
| `duplicate_keyword`, `redundant_variant` | a repeat in the same row; ignored |

### Snapshots

```bash
pay links mapping import mapping.csv --language de --out snapshots/latest.json
pay links mapping diff snapshots/latest.json mapping.csv --language de
```

A snapshot's id (`km-…`) comes from the content: the same sheet gives the same id, whatever
the row order, the order of phrases in a cell or the notes. Every proposal names the
snapshot it was made from. `diff` compares by target URL; phrase lists compare as sets.

---

## 2. `exclusions.csv` — pages the engine must not touch

| Column | Required | Content |
|---|---|---|
| `url_pattern` | yes | an exact URL, or a prefix ending in `*` |
| `applies_to` | no | `source` (never edited), `target` (never linked to) or `both` (default) |
| `reason` | no | for people |

Errors (`missing_column`, `missing_pattern`, `invalid_pattern`, `invalid_applies_to`, …)
stop the engine: a row it cannot read might be a page it must not touch
(`links_input_invalid`, exit 5).

## 3. `protected.csv` — phrases that never become a link

| Column | Required | Content |
|---|---|---|
| `phrase` | yes | brand and product names, legal wording, slogans |
| `url_pattern` | no | where it applies, as in exclusions; empty = everywhere |
| `reason` | no | for people |

Errors stop the engine too: a phrase it cannot read is not protected.

## 4. Search Console (`gsc.csv`)

Used only to rank proposals, never to allow or forbid one. A missing value stays missing,
never 0. One row per page and query: `page` (required), `query`, `clicks`, `impressions`,
`position`, `start_date`, `end_date`, `property`. German or English number formats are
read. The CSV of
`gsc analytics query <property> --dimensions page,query --all --output csv` reads as it is.
Rows with errors are skipped; the rest are still read.

## 5. `gold.csv` — the labelled test set

Candidate links a person labelled, for `pay links eval`. Aim for 300 rows or more, with the
hard cases (the same phrase in another meaning; targets close but wrong).

| Column | Required | Content |
|---|---|---|
| `source_url` | yes | the page the link would be on |
| `anchor` | yes | the anchor text, exactly as in the context |
| `target_url` | yes | the page the link would lead to |
| `context` | yes | the paragraph; mark the anchor «like this», else its first occurrence counts |
| `label` | yes | `ok`, `wrong_meaning`, `wrong_target` or `not_helpful`; only `ok` should be linked |
| `profile` | no | what the target page is about; empty = built from mapping and index |
| `derived` | no | `true` for an anchor that is a variant, not a mapping phrase |
| `note` | no | for people |

`eval` refuses to run while the file has errors (`anchor_not_in_context`,
`conflicting_labels`, `invalid_label`, …). `pay links proposals export --format gold`
turns reviewed proposals into rows; fewer than enough rows warn `links_gold_small`.

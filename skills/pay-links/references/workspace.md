# The links workspace and `links.toml`

A workspace is one folder per project. `pay links init` creates it; every other `pay links`
command except `mapping …` reads it.

```bash
pay links init --project demo --language de --market AT --collections pages,posts
pay links init --print            # the commented template in data.links_toml; nothing written
pay links init --force            # rewrite links.toml; state/ is never touched
```

Where it is, first match wins: `--dir DIR`, then `$PAY_LINKS_DIR`, then `./links`. A
missing workspace is `config_missing` (exit 9) naming the path it looked for.

```
links/
├── links.toml        the settings (commit it)
├── mapping.csv       the keyword mapping export (and the other input CSVs)
├── .gitignore        keeps state/ out of git
└── state/            index, proposals, runs, model cache, lock (never edit by hand)
```

One command runs per workspace at a time. A second one fails with `links_locked` (exit 3,
retriable). A lock whose process is gone (same host) or that is older than a day is taken
over by itself, with the warning `links_lock_taken_over`.

---

## 1. Top-level keys

| Key | Default | Meaning |
|---|---|---|
| `project` | `""` | name recorded in snapshots and runs |
| `language` | `de` | content language, `de` or `en`; the mapping's default language |
| `market` | `""` | e.g. `AT`; the mapping's default market |
| `mapping` | `mapping.csv` | the keyword mapping CSV. **Required.** Paths are relative to the workspace unless absolute |
| `exclusions` | — | `exclusions.csv`: pages never edited or never linked to |
| `protected` | — | `protected.csv`: phrases that must never become a link |
| `gsc` | — | Search Console export, used for ranking only |
| `gold` | — | the labelled test set for `pay links eval` |
| `locale` | the profile's | the Payload locale to read and write |
| `publish` | `manual` | `manual`: every publication is a person's call (`pay links publish`). `auto`: `basics run --auto` publishes what the models accept. **Only a person sets `auto`**, after `eval` measured the precision |
| `hosted` | allowed | `hosted = false` forbids hosted models (Jev, Anthropic): every model call stays local. Some client contracts require it |

Unknown keys are refused (`config_missing`, naming them), so a typo never silently
switches a setting off.

## 2. `[collections.<slug>]` — what is editorial

```toml
[collections.posts]
fields = ["content"]

[collections.pages]
fields = ["layout[*].richText"]
```

Only these collections are read, and only these rich-text fields are linked. A path selects
that field and everything inside it; `[*]` is any row of an array or blocks field. An empty
list means every rich-text field and is reported with the warning
`links_fields_unconfirmed` until someone confirms the list.

`init --collections a,b` reads a few documents of each collection and proposes the fields.
Check them with the user: body text only, never teasers, buttons, cards or call-to-action
blocks. After changing collections or fields, run `pay links index sync --full`; unchanged
documents are otherwise not read again.

## 3. `[budgets]` — how many new links per cycle

| Key | Default | Limit |
|---|---|---|
| `per_page` | 3 | new links per source page |
| `per_paragraph` | 1 | new links per paragraph |
| `per_target` | 10 | new links per target page |
| `per_100_words` | 1.0 | all links on a page per 100 words, existing ones included |

All apply together; `0` switches one off. Candidates a budget removes show in
`data.dropped` of `basics run` (`budget_page`, `budget_paragraph`, `budget_target`,
`density`). The best-ranked candidates are kept.

## 4. `[models]` — who judges and who drafts

Without `[models]` the engine runs on the rules alone: every proposal is `unjudged` and
needs review. Local models run in an OpenAI-compatible server (llama.cpp, Ollama, vLLM,
TEI).

| Key | Meaning |
|---|---|
| `server` | the local server's base URL, e.g. `http://localhost:8080/v1` |
| `key_env` | the **name** of the environment variable holding the server's key, if it wants one |
| `embedder` | embedding model; finds similar pages for `optimize` (`--top-k`). Without it, `links_no_semantic_set` |
| `reranker` | scores the paragraph against the target page (the first, cheap judge) |
| `rerank_api` | `jina` (llama.cpp, vLLM) or `tei` |
| `decider` | answers yes/no for the scores in between: `local:<model>` or `jev:typesafe-ai/jev` (key in `AI_GATEWAY_API_KEY`) |
| `drafter` | writes the sentence for `optimize --mode draft` and `--paraphrase`: `local:<model>` or `anthropic:<model>` (key in `ANTHROPIC_API_KEY`) |
| `decider_options`, `drafter_options` | extra request fields for a local model, e.g. `{ chat_template_kwargs = { enable_thinking = false } }` for Qwen3 |
| `timeout` | one model call's limit, e.g. `"60s"`; raise it on `model_unavailable` timeouts |

Keys never go in `links.toml`. A value without `backend:` is a local model. Hosted calls
are billed: `data.cost_usd` of `basics run` and `optimize` reports what a run cost.

```bash
pay links models check            # one tiny request per role, timings, the server's loaded models
pay links models check --draft    # also one draft (a hosted drafter bills it)
```

## 5. `[thresholds]` — the cascade

The reranker scores first: at least `hi` accepts, at most `lo` rejects. Only the scores in
between go to the decider: a probability of at least `dec` accepts, at most `lo` rejects,
anything else is `review`. Anchors the matcher derived (other word order or form, or a
paraphrase) must clear `hi` and `dec` raised by `derived_margin`. A model that declines to
answer sends the candidate to review, never to accept or reject.

Defaults: `hi = 0.85`, `lo = 0.15`, `dec = 0.75`, `derived_margin = 0.05`. They are a start,
not a measurement: until `pay links eval --calibrate --write` stores measured values (with
`measured_with`, the models they were measured with), runs warn `links_not_calibrated`.
`--write` rewrites only this section.

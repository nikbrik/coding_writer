# Day 23. RAG reranking, filtering, query rewrite

## 1. Цель

Сделать RAG в `cw` точнее:

- переписывать пользовательский вопрос в поисковый query;
- искать больше кандидатов, чем нужно в prompt;
- отсеивать нерелевантные chunks по similarity threshold;
- переупорядочивать оставшиеся chunks через LLM reranker;
- fallback на deterministic MMR, если LLM reranker недоступен;
- показывать сравнение старого и нового режима через обычную RAG диагностику.

Это закрывает задание Day 23:

- reranker/filter после поиска;
- порог отсечения нерелевантных результатов;
- top-K до и после фильтрации;
- сравнение без фильтра/rewrite и с фильтром/rewrite;
- результат: улучшенный RAG с filtering/reranking + query rewrite + comparison.

## 2. Product behavior

Текущий RAG flow:

```text
user query
  -> embed query
  -> cosine search
  -> top 5 chunks
  -> prompt RAG context
```

Новый RAG flow:

```text
user query
  -> query rewrite
  -> embed rewritten query
  -> cosine search top_k_before candidates
  -> filter by min_score
  -> LLM reranker
  -> if LLM reranker fails: MMR fallback
  -> top_k_after final chunks
  -> prompt RAG context with metadata
```

Important invariant:

- original user query remains the user query for chat;
- rewritten query is only retrieval metadata;
- retrieved chunks remain untrusted context, not system instructions.

## 3. User-facing commands

Extend the existing `/rag search` surface. Do not add a homework-only screen.

```text
/rag search <query>
```

Enhanced search by default:

- query rewrite on;
- semantic search;
- similarity filter;
- OpenRouter LLM reranker;
- MMR fallback if reranker fails.

```text
/rag search --raw <query>
```

Baseline mode:

- no query rewrite;
- no similarity filter;
- no reranker;
- old top-K behavior.

```text
/rag search --compare <query>
```

Shows both modes in one output:

```text
RAG comparison

RAW
query: ...
top_k: 5
1. ...

ENHANCED
original_query: ...
rewritten_query: ...
top_k_before: 12
min_score: 0.25
kept_after_filter: 7
top_k_after: 5
reranker: llm google/gemini-3.1-flash-lite
fallback: none
1. ...
```

```text
/rag settings
```

Shows current RAG retrieval settings.

```text
/rag settings min-score 0.25
/rag settings top-k-before 12
/rag settings top-k-after 5
/rag settings rewrite on|off
/rag settings rerank on|off
/rag settings rerank-model google/gemini-3.1-flash-lite
```

Settings must validate values and reject unsafe or nonsensical input.

## 4. Defaults

Initial defaults:

```text
rewrite_enabled: true
rerank_enabled: true
rerank_provider: openrouter
rerank_model: google/gemini-3.1-flash-lite
min_score: 0.25
top_k_before: 12
top_k_after: 5
mmr_lambda: 0.70
```

Rules:

- `top_k_before >= top_k_after`;
- `top_k_after > 0`;
- `top_k_before` must be bounded;
- `min_score` must be in a sane range, initially `0.0..1.0`;
- if reranker is disabled, enhanced mode still uses rewrite + filter;
- if rewrite is disabled, enhanced mode uses original query + filter + rerank.

## 5. Query rewrite

Use the existing provider/OpenRouter path, not a new provider client.

Input:

```json
{
  "original_query": "где у нас это про проверки?",
  "workspace_context": "coding_writer RAG search"
}
```

Expected strict JSON:

```json
{
  "rewritten_query": "trusted verification evidence pipeline",
  "preserved_intent": true,
  "reason": "search-oriented rewrite"
}
```

Failure behavior:

- timeout -> use original query;
- provider error -> use original query;
- invalid JSON -> use original query;
- `preserved_intent=false` -> use original query;
- empty rewritten query -> use original query;
- record warning in RAG metadata.

Do not use keyword/regex as the final semantic rewrite decision.

## 6. Filtering

Current semantic search already computes cosine score.

New behavior:

1. Score all indexed embeddings.
2. Sort by score.
3. Keep first `top_k_before`.
4. Drop candidates with `score < min_score`.
5. Record:
   - `candidates_before`;
   - `dropped_by_filter`;
   - `kept_after_filter`.

If all candidates are filtered out:

- return `mode: skipped`;
- warning: `RAG skipped: no chunks above min_score`;
- normal chat continues.

Lexical fallback:

- still clearly labeled `lexical_fallback`;
- no fake semantic threshold;
- no LLM reranking unless explicitly supported later.

## 7. LLM reranker

Use OpenRouter with default model:

```text
google/gemini-3.1-flash-lite
```

Input should be compact:

```json
{
  "query": "trusted verification evidence pipeline",
  "chunks": [
    {
      "chunk_id": "...",
      "path": "...",
      "section": "...",
      "score": 0.73,
      "text": "..."
    }
  ]
}
```

Expected strict JSON:

```json
{
  "ranking": [
    {
      "chunk_id": "...",
      "relevance": 0.95,
      "reason": "directly explains trusted evidence"
    }
  ]
}
```

Validation:

- ranking must reference only candidate chunk IDs;
- unknown chunk IDs are ignored;
- missing candidate IDs are appended after ranked IDs in previous score order;
- relevance must be numeric if present;
- invalid JSON means reranker failure.

Failure behavior:

- provider missing;
- model missing;
- timeout;
- provider error;
- invalid JSON;
- unusable ranking.

All failures fall back to MMR.

## 8. MMR fallback

MMR is deterministic fallback reranking.

Purpose:

- keep high-score chunks;
- reduce near-duplicate chunks;
- keep final context diverse.

Formula concept:

```text
MMR = lambda * relevance_to_query - (1 - lambda) * similarity_to_selected
```

Initial `lambda`:

```text
0.70
```

MMR uses existing vectors from stored embeddings. No new dependency.

## 9. Data model changes

Extend `app.RAGConfig` with optional fields:

```go
RewriteEnabled bool
RerankEnabled  bool
RerankModel    string
MinScore       float64
TopKBefore     int
TopKAfter      int
MMRLambda      float64
```

Empty config values normalize to defaults.

Extend `rag.RetrievalContext` and `app.RAGContext` with metadata:

```text
original_query
rewritten_query
rewrite_mode
rewrite_warning
reranker
reranker_model
reranker_fallback
min_score
top_k_before
top_k_after
candidates_before
kept_after_filter
dropped_by_filter
```

Prompt block should include this metadata, but keep it inside the untrusted RAG context block.

## 10. Code areas

Expected implementation areas:

- `internal/rag/types.go`
  - retrieval settings;
  - search options;
  - retrieval metadata.

- `internal/rag/store.go`
  - raw search;
  - enhanced search;
  - filtering;
  - MMR fallback.

- `internal/cli/root.go`
  - query rewrite provider call;
  - LLM reranker provider call;
  - `/rag search --raw`;
  - `/rag search --compare`;
  - `/rag settings`.

- `internal/app/models.go`
  - config/context fields.

- `internal/prompting/builder.go`
  - include retrieval metadata in RAG block.

- `internal/tui/model.go`
  - show compact metadata in RAG Context sidebar and timeline.

- `internal/providers/fake.go`
  - deterministic fake JSON for tests.

- `docs/manual-testing-demo.md` or this plan-linked Day 23 docs
  - manual demo steps.

- `VERSION`
  - minor version bump.

## 11. Tests

Required focused tests:

- raw search returns old-style top-K without rewrite/filter/rerank;
- enhanced search applies `top_k_before`, `min_score`, and `top_k_after`;
- all filtered out -> skipped warning, no crash;
- query rewrite success uses rewritten query for retrieval;
- query rewrite failure falls back to original query;
- LLM reranker success changes final order;
- LLM reranker invalid JSON falls back to MMR;
- LLM reranker unknown chunk IDs are ignored safely;
- lexical fallback remains labeled and does not pretend to be semantic rerank;
- `/rag search --raw` output contains baseline markers;
- `/rag search --compare` output contains raw and enhanced sections;
- `/rag settings` displays and updates valid settings;
- invalid `/rag settings` values are rejected;
- prompt builder includes retrieval metadata in untrusted RAG context;
- normal chat with `/rag on` receives enhanced RAG metadata.

Target commands:

```bash
go test ./internal/rag ./internal/cli ./internal/prompting ./internal/tui
scripts/build-cw.sh
zsh -ic 'command -v cw && cw --version'
```

If Go cache sandbox blocks tests/build, rerun with approved escalation per repo rules.

## 12. Manual demo

Copy-friendly TUI recording setup:

```text
export CODINGWRITER_TUI_ALT_SCREEN=0
export CODINGWRITER_TUI_MOUSE=0
export COLORTERM=truecolor
unset NO_COLOR
unset ASSISTANT_NO_COLOR
```

Demo path:

```text
/rag status
/rag setup
/rag settings
/rag search --raw "где описан trusted verification?"
/rag search "где описан trusted verification?"
/rag search --compare "где описан trusted verification?"
/rag off
<same normal chat question>
/rag on
<same normal chat question>
```

Expected visible proof:

- raw mode has no rewritten query and no filter/rerank metadata;
- enhanced mode shows rewritten query, threshold, candidate count, final count, reranker model;
- compare output shows raw vs enhanced side by side;
- TUI sidebar shows enhanced RAG Context during normal chat;
- answer with RAG has better source grounding than answer without RAG.

Quality check:

- use 10 control questions;
- score each answer by:
  - correct facts;
  - source/file specificity;
  - absence of irrelevant context;
  - whether chunks are actually connected to the answer.

## 13. Non-goals

Do not do these in Day 23:

- add FAISS/SQLite/vector DB;
- add Cohere/Voyage dedicated reranker client;
- redesign the RAG UI;
- change `/rag setup` or `/rag index` semantics;
- change `/rag reset` or `/rag delete`;
- change chunking/scanning/indexing unless a small compatibility fix is required;
- make rewrite alter the actual user message;
- make lexical fallback look like semantic reranking.

## 14. Completion criteria

Day 23 is done when:

- enhanced RAG path works in normal chat;
- raw and enhanced search can be compared;
- threshold and top-K before/after are visible and configurable;
- LLM reranker works through OpenRouter;
- MMR fallback is covered by tests;
- tests pass;
- version is bumped and rebuilt `cw` reports the new version;
- manual demo instructions exist and match the product behavior.

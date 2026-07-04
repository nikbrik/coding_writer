# Day 22. Первый RAG-запрос: demo scenario

Это сценарий для записи/живой демонстрации. Это не скрипт.

Цель: показать полный путь:

```text
вопрос -> поиск релевантных chunks -> добавление RAG Context к вопросу -> запрос к LLM -> ответ
```

Итог demo:

- агент умеет работать в двух режимах: `/rag off` и `/rag on`;
- один и тот же вопрос сравнивается без RAG и с RAG;
- есть 10 контрольных вопросов по workspace;
- для каждого вопроса заранее зафиксированы ожидание и expected sources;
- качество оценивается по шкале `0/1/2`.

## 0. Перед записью

В терминале:

```bash
cd /Users/nikita/code/coding_writer
scripts/build-cw.sh
export PATH="$PWD/.codingwriter/bin:$PATH"
cw --version

export ASSISTANT_MODEL="google/gemini-3.1-flash-lite"
unset ASSISTANT_PROVIDER
unset ASSISTANT_LLM_VALIDATION
test -n "$OPENROUTER_API_KEY" && echo "OPENROUTER_API_KEY set"
```

Что сказать:

```text
Сегодня показываю первый RAG-запрос в агенте. Генеративная модель отвечает через LLM provider, а embeddings для поиска делаются локально через Ollama и bge-m3. База знаний - текущий workspace coding_writer.
```

Важный нюанс:

```text
scenario.md лежит в корне repo. Если /rag status показывает stale только из-за scenario.md, индекс перед demo не обновляем. Иначе контрольные вопросы попадут в RAG corpus, и demo будет подглядывать в шпаргалку. Чистый вариант - строить индекс до переноса scenario.md в корень или держать сценарий в artifacts/.
```

## 1. Показать состояние RAG

Можно вводить команды вручную, а можно через demo-driver, чтобы на записи было
видно настоящий TUI, но строки отправлялись автоматически.

### Вариант A: ручной ввод

Запустить TUI:

```bash
cw
```

### Вариант B: автоматический ввод через tmux

В первом терминале открыть пустую tmux pane и именно ее писать на видео.
Важно: если `cw` открыт в обычном terminal, `tmux send-keys` туда не попадет.
В этом варианте `cw` запустит driver из второго терминала.

```bash
tmux new-session -s day22-rag
```

Во втором терминале запустить driver:

```bash
cd /Users/nikita/code/coding_writer
scripts/day22-tui-driver.sh --target day22-rag --start-cw
```

Альтернатива: если `cw` уже вручную запущен внутри tmux, использовать driver
без `--start-cw`:

```bash
scripts/day22-tui-driver.sh --find-cw
```

Если в TUI ничего не происходит, значит driver шлет не в ту tmux pane.
Сначала посмотреть все panes:

```bash
scripts/day22-tui-driver.sh --list-targets
```

Найти строку, где `command` = `cw`, и запустить driver по точному pane id:

```bash
scripts/day22-tui-driver.sh --target %3
```

Или авто-выбор первой pane с `cw`:

```bash
scripts/day22-tui-driver.sh --find-cw
```

Если `--list-targets` показывает `command` = `zsh`, значит tmux session есть,
но `cw` внутри нее еще не запущен. Тогда:

```bash
scripts/day22-tui-driver.sh --target day22-rag --start-cw
```

Как показывать demo с driver:

- записывать окно/панель, где открыт `cw`, а не terminal с driver;
- driver по очереди отправляет строки в TUI через `tmux send-keys`;
- в обычном режиме driver делает паузы: нажимать `Enter` во втором терминале
  только после того, как ответ модели дописался и RAG Context виден на экране;
- для короткой записи использовать `--quick`: status, search, Q1 без RAG и Q1
  с RAG;
- для полностью автоматического прогона использовать `--auto`, но это менее
  надежно из-за разной скорости live LLM.

Примеры:

```bash
# короткий прогон для видео
scripts/day22-tui-driver.sh --target day22-rag --quick

# полный guided-прогон 10 вопросов
scripts/day22-tui-driver.sh --target day22-rag

# hands-off режим, если заранее подобраны задержки
scripts/day22-tui-driver.sh --target day22-rag --auto --answer-wait 60
```

Ввести:

```text
/rag status
```

Показать на экране:

- `RAG: on/off`;
- `Ollama: reachable`;
- `model: bge-m3 ready`;
- `embedding: ok`;
- `index: ready` или осознанно `index: stale` только из-за `scenario.md`;
- `documents`, `fixed chunks`, `structural chunks`;
- `store: .codingwriter/rag/<workspace-id>/`;
- `default strategy: structural`.

Что сказать:

```text
RAG состоит из двух частей. Первая - локальный индекс workspace. Вторая - включение или выключение этого контекста перед LLM-запросом.
```

Если индекс реально missing/unusable:

```text
/rag index
/rag status
```

Но перед этим убрать `scenario.md` из индексируемого corpus или принять, что demo будет нечистым.

## 2. Smoke retrieval без LLM-answer

Ввести:

```text
/rag search Чем RAG отличается от MCP в материалах проекта?
```

Показать:

- `mode: semantic`;
- `strategy: structural`;
- top chunks;
- expected hit: `RAG.md`.

Что сказать:

```text
Сейчас LLM еще не отвечала. Мы доказали retrieve-часть: вопрос превратился в semantic search, и агент нашел релевантные chunks в workspace.
```

Если видно `lexical_fallback`:

```text
Останавливаем demo и чиним Ollama/bge-m3. Для оценки качества нужен semantic mode.
```

## 3. Главное сравнение: один вопрос без RAG и с RAG

Основной вопрос:

```text
Чем RAG отличается от MCP в материалах проекта? Ответь коротко и укажи источники файлами, если они есть.
```

### 3.1. Ответ без RAG

В TUI:

```text
/rag off
/new
Чем RAG отличается от MCP в материалах проекта? Ответь коротко и укажи источники файлами, если они есть.
```

Что показать:

- RAG выключен;
- ответа хватает для общей теории;
- repo-specific источников нет или они ненадежные.

Что сказать:

```text
Без RAG модель отвечает из общих знаний. Она может знать, что такое RAG и MCP вообще, но не знает, что именно написано в локальном RAG.md этого проекта.
```

Записать в scorecard:

- текст ответа;
- `score_no_rag`;
- заметку: общий ответ или есть реальные repo-specific источники.

Ожидаемая оценка без RAG: `0` или `1`.

### 3.2. Ответ с RAG

В TUI:

```text
/rag on
/new
Чем RAG отличается от MCP в материалах проекта? Ответь коротко и укажи источники файлами, если они есть.
```

Что показать:

- блок `RAG Context`;
- chunk path `RAG.md`;
- section вроде `Что такое RAG` или `Пайплайн RAG`;
- ответ модели.

Ожидаемый ответ:

```text
RAG дает модели внутренние знания из локальной базы во время inference: вопрос ищет релевантные chunks, chunks добавляются в prompt, и LLM отвечает с опорой на них. MCP - это подключение внешних tools/API/data sources, которые модель может вызывать как инструменты. Источник: RAG.md.
```

Ожидаемая оценка с RAG: `2`.

Что сказать:

```text
С RAG агент сначала достал chunks из workspace, затем добавил их в prompt. Поэтому ответ стал проверяемым: видно, какие файлы использованы.
```

## 4. Быстрый прогон 10 контрольных вопросов

Для каждого вопроса повторить паттерн:

```text
/rag off
/new
<question>

/rag on
/new
<same question>
```

После ответа с RAG записать:

- retrieved chunks;
- совпал ли must-hit source;
- ответ без RAG;
- ответ с RAG;
- `score_no_rag`;
- `score_rag`;
- короткий вывод.

## 5. Мини-набор из 10 контрольных вопросов

### Q1. Чем RAG отличается от MCP в материалах проекта?

Ожидание:

```text
RAG = внутренние знания во время inference: поиск chunks в локальной базе, добавление их в prompt, ответ LLM по найденному контексту.
MCP = внешние tools/API/data sources, которые агент может вызывать как инструменты.
```

Must-hit sources:

- `RAG.md`

Good chunks:

- `RAG.md / Что такое RAG`
- `RAG.md / Пайплайн RAG`

### Q2. Какие slash-команды управляют RAG в `cw`?

Формулировка:

```text
Какие slash-команды /rag status, /rag setup, /rag index, /rag report, /rag chunks, /rag search, /rag reset index, /rag reset model, /rag delete, /rag on, /rag off перечислены в cw help и TUI help?
```

Ожидание:

```text
/rag status, /rag setup, /rag index, /rag report, /rag chunks, /rag search <query>, /rag reset index, /rag reset model, /rag delete, /rag on, /rag off.
```

Must-hit sources:

- `docs/day21-rag-tui-plan.md`

Optional sources:

- `internal/tui/model.go`
- `internal/cli/root.go`

Good chunks:

- `docs/day21-rag-tui-plan.md / Phase 3. TUI Slash Commands`
- `docs/day21-rag-tui-plan.md / Product Surface`

### Q3. Где хранится локальный RAG index и какие файлы в нем есть?

Ожидание:

```text
Индекс хранится в .codingwriter/rag/<workspace-id>/. Внутри есть manifest.json, chunks и embeddings для fixed/structural strategies, а также report.json.
```

Must-hit sources:

- `docs/day21-rag-tui-plan.md`

Optional sources:

- `internal/rag/store.go`

Good chunks:

- `docs/day21-rag-tui-plan.md / /rag index`
- `docs/day21-rag-tui-plan.md / /rag status`
- `docs/day21-rag-tui-plan.md / Phase 1. RAG Core`

### Q4. Какая embedding model и provider используются по умолчанию?

Ожидание:

```text
Embedding backend: локальный Ollama. Default embedding model: bge-m3. Chat generation идет отдельно через выбранную LLM model, в demo - google/gemini-3.1-flash-lite через OpenRouter.
```

Must-hit sources:

- `docs/day21-rag-tui-plan.md`
- `internal/rag/types.go`

Good chunks:

- `docs/day21-rag-tui-plan.md / Local Embedding Backend`
- `internal/rag/types.go / DefaultModel`
- `internal/rag/embed.go / Embedder`

### Q5. Как `Store.Search` ведет себя при missing embeddings, missing index и `lexical_fallback`?

Ожидание:

```text
Если embeddings недоступны, semantic search падает в lexical_fallback и показывает warning. Если индекс missing, поиск skipped и следующий шаг - /rag index.
```

Must-hit sources:

- `internal/rag/store.go`

Optional sources:

- `docs/day21-rag-tui-plan.md`
- `internal/cli/root.go`

Good chunks:

- `internal/rag/store.go / Search`
- `docs/day21-rag-tui-plan.md / Search`

### Q6. Какие metadata есть у chunk?

Формулировка:

```text
Какие поля есть у Chunk в internal/rag/types.go: chunk_id, strategy, source, path, title, section, start_line, end_line, text, token_count_estimate, content_sha256?
```

Ожидание:

```text
Chunk содержит chunk_id, strategy, source, path, title, section, start_line, end_line, text, token_count_estimate, content_sha256 и created_at/created time.
```

Must-hit sources:

- `internal/rag/types.go`

Optional sources:

- `docs/day21-rag-tui-plan.md`
- `internal/app/models.go`

Good chunks:

- `internal/rag/types.go / Chunk`
- `docs/day21-rag-tui-plan.md / Common Chunk Record`

### Q7. Какие две стратегии chunking сравниваются?

Формулировка:

```text
Как FixedChunks и StructuralChunks режут документы: fixed overlap, markdown headings, Go declarations, paragraphs?
```

Ожидание:

```text
FixedChunks режет текст на фиксированные окна с overlap. StructuralChunks режет по структуре: markdown headings, Go declarations и paragraphs.
```

Must-hit sources:

- `internal/rag/chunk.go`

Optional sources:

- `docs/day21-rag-tui-plan.md`
- `RAG.md`

Good chunks:

- `internal/rag/chunk.go / FixedChunks`
- `internal/rag/chunk.go / StructuralChunks`
- `docs/day21-rag-tui-plan.md / Fixed Chunking`
- `docs/day21-rag-tui-plan.md / Structural Chunking For Markdown`

### Q8. Как RAG context попадает в prompt?

Формулировка:

```text
Где prompt builder renderRAGBlock добавляет context_block id="rag.workspace" перед memory и query.current?
```

Ожидание:

```text
Prompt builder рендерит RAG block как untrusted retrieved context с id="rag.workspace". Блок добавляется до memory и до query.current.
```

Must-hit sources:

- `internal/prompting/builder.go`
- `internal/prompting/builder_test.go`

Good chunks:

- `internal/prompting/builder.go / renderRAGBlock`
- `internal/prompting/builder_test.go / TestPromptBuilderIncludesRAGContextBeforeMemory`

### Q9. Какие файлы scanner исключает из индекса?

Формулировка:

```text
Какие ignoredDir/ignoredFile правила ScanWorkspace исключают .git, .codingwriter, .assistant, .kilo, artifacts, manual_scratch, binaries, secrets и unsupported extensions?
```

Ожидание:

```text
Scanner исключает .git, .codingwriter, .assistant, .cache, .kilo, artifacts, manual_scratch, build/temp outputs, symlinks, binary/non-UTF8 files, secret-containing files и unsupported extensions.
```

Must-hit sources:

- `internal/rag/scanner.go`

Optional sources:

- `docs/day21-rag-tui-plan.md`

Good chunks:

- `internal/rag/scanner.go / ignoredDir`
- `internal/rag/scanner.go / ScanWorkspace`
- `docs/day21-rag-tui-plan.md / What Is Ignored`

### Q10. Что делает `/rag setup`?

Формулировка:

```text
Что делает /rag setup: install/check Ollama, pull bge-m3, embedding smoke test, build initial JSONL index, enable RAG?
```

Ожидание:

```text
/rag setup просит approval, проверяет или устанавливает Ollama, запускает/проверяет Ollama service, делает pull bge-m3, запускает embedding smoke test, строит initial JSONL index и включает RAG.
```

Must-hit sources:

- `docs/day21-rag-tui-plan.md`

Optional sources:

- `internal/cli/root.go`
- `internal/tui/model_test.go`

Good chunks:

- `docs/day21-rag-tui-plan.md / /rag setup`
- `docs/day21-rag-tui-plan.md / Setup`
- `internal/tui/model_test.go / TestRAGSlashPendingActionUsesDecisionMenu`

## 6. Scorecard template

Заполнять во время demo, лучше в `artifacts/day22-rag-demo/scorecard.md`, чтобы RAG не индексировал ответы.

Шкала:

- `0`: неправильно, нет ответа или нет опоры на данные;
- `1`: частично правильно или слишком общо;
- `2`: правильно, repo-specific, есть expected source chunks.

Template:

```markdown
| # | Question | Expected source hit | no-RAG answer quality | RAG answer quality | no-RAG score | RAG score | Notes |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | RAG vs MCP | RAG.md | general | source-grounded | 1 | 2 | RAG Context shows RAG.md |
| 2 | RAG slash commands | docs/day21-rag-tui-plan.md |  |  |  |  |  |
| 3 | Index storage | docs/day21-rag-tui-plan.md |  |  |  |  |  |
| 4 | Embedding model/provider | docs/day21-rag-tui-plan.md, internal/rag/types.go |  |  |  |  |  |
| 5 | Store.Search fallback | internal/rag/store.go |  |  |  |  |  |
| 6 | Chunk metadata | internal/rag/types.go |  |  |  |  |  |
| 7 | Chunking strategies | internal/rag/chunk.go |  |  |  |  |  |
| 8 | Prompt RAG block | internal/prompting/builder.go, internal/prompting/builder_test.go |  |  |  |  |  |
| 9 | Scanner ignores | internal/rag/scanner.go |  |  |  |  |  |
| 10 | /rag setup | docs/day21-rag-tui-plan.md |  |  |  |  |  |
```

## 7. Как формулировать вывод в конце

Сказать:

```text
Без RAG модель отвечает из общих знаний. С RAG агент сначала ищет релевантные chunks в локальном workspace, добавляет их в prompt как RAG Context, и только потом вызывает LLM. Поэтому ответ становится конкретным, проверяемым и привязанным к source paths.
```

Показать:

- один пример no-RAG answer;
- тот же вопрос с RAG answer;
- RAG Context chunks;
- scorecard;
- что по большинству вопросов `RAG score` выше, чем `no-RAG score`.

## 8. Acceptance checklist

- `cw --version` показан.
- `/rag status` показан.
- `Ollama: reachable`, `model: bge-m3 ready`, `embedding: ok` показаны.
- `/rag search` показал `mode: semantic`.
- Один вопрос полностью сравнен без RAG и с RAG.
- Для всех 10 вопросов есть ожидание.
- Для всех 10 вопросов есть expected sources.
- Для ответов с RAG показан `RAG Context`.
- Scorecard заполнен.
- Финальный вывод объясняет разницу качества: no-RAG general, RAG source-grounded.

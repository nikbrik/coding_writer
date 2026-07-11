# Day 26 Manual Demo: Local LLM via Ollama

## Цель

Показать, что `cw` может заменить облачный OpenRouter-compatible provider на
локальную Ollama model:

- локальная модель установлена;
- модель запускается локально после первого запроса;
- `cw` обращается к ней через локальный OpenAI-compatible HTTP API;
- модель отвечает минимум на 3 запроса разной сложности.

## Модель

Default demo model:

```bash
qwen3.5:9b
```

Default local endpoint:

```bash
http://127.0.0.1:11434/v1
```

`OPENROUTER_API_KEY` для этого endpoint не нужен. `cw` использует тот же
OpenAI-compatible provider слой, но local Ollama endpoint не отправляет данные
во внешний cloud.

## Быстрая проверка Ollama

```bash
ollama list
ollama ps
```

Ожидаемо до запросов:

- `ollama list` содержит `qwen3.5:9b`;
- `ollama ps` пустой или не содержит `qwen3.5:9b`.

## Локальная админка Ollama

Open WebUI для Day 26 не используется: это отдельный chat UI, а приемка должна
идти через `cw`.

Для запуска/остановки/мониторинга модели используйте встроенную локальную
админку:

```bash
cw ollama admin
```

Откройте:

```text
http://127.0.0.1:8765
```

Админка показывает:

- installed models из `/api/tags`;
- loaded/running models из `/api/ps`;
- размер модели и quantization;
- кнопку `Load` с `keep_alive`;
- кнопку `Unload`, которая освобождает модель через `keep_alive=0`.

Админка не отправляет chat-запросы для приемки задания. Она нужна только для
lifecycle: загрузить модель в память, посмотреть статус, выгрузить модель.

## HTTP API smoke

```bash
curl http://127.0.0.1:11434/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "qwen3.5:9b",
    "messages": [
      {"role": "user", "content": "Ответь одним коротким предложением: что такое локальная LLM?"}
    ]
  }'
```

После этого:

```bash
ollama ps
```

Ожидаемо: `qwen3.5:9b` видна как loaded model.

## `cw` TUI proof

Обычный пользовательский сценарий: один терминал, команда `cw`, выбор provider
и модели внутри TUI.

```bash
cd /Users/nikita/code/coding_writer
scripts/build-cw.sh
export PATH="$PWD/.codingwriter/bin:$PATH"
cw
```

Внутри TUI:

```text
/provider
/model
```

`/provider` открывает интерактивный список provider presets. Выберите `ollama`
стрелками и нажмите Enter. Потом `/model` открывает интерактивный список
моделей для выбранного provider.

После выбора Ollama `cw` сохраняет provider preset в config. Следующий запуск:

```bash
cw
```

уже стартует с local provider/model без длинных flags.

## Evidence-first routing

Перед обработкой сообщения `cw` делает один короткий structured-вызов той же
локальной модели. Router не отвечает на вопрос, а выбирает только необходимые
ветки текущего turn:

- `workflow=chat|task`;
- нужен ли workspace RAG и какой `rag_query` использовать;
- точные MCP tools из локального allowlist;
- нужен ли memory classifier;
- достаточно ли данных для ответа или нужно задать уточняющий вопрос;
- `reasoning_effort`, `max_tokens` и `temperature` для внутренних стадий и ответа.

Локальная модель не получает репозиторий, состояние компьютера, provider,
model или endpoint автоматически. Для каждого turn `cw` выбирает минимальный
источник evidence:

| Вопрос | Источник |
|---|---|
| стабильный общий | знания модели |
| по текущему workspace | RAG или выбранные repo tools |
| о текущем provider/model | встроенная read-only tool `cw__provider_info` |
| coding task | task workflow и разрешённые tools |
| актуальный внешний факт | внешний tool; без него честное ограничение |

Статический runtime context больше не добавляется ни в router, ни в каждый
answer prompt. Router видит только имя и описание `cw__provider_info`. Если
вопрос зависит от «текущей», «выбранной», «загруженной» модели или текущего API,
он выбирает эту tool. Модель отдельным tool call запрашивает только нужные facts:

```json
{
  "facts": ["connection", "selected_model", "available_models", "runtime_status", "api_capabilities"]
}
```

Router contract явно определяет: «current/selected/loaded model» означает
активную конфигурацию `cw`, а не недостающую пользовательскую информацию. При
доступной `cw__provider_info` semantic router обязан выбрать `needs_tool` и не
может просить пользователя назвать текущую модель. Keyword/regex routing в
controller для этого не используется. Правило object-scoped: «текущий
workspace/repository/file/task» относится к RAG или task workflow и не выбирает
provider tool.

Результат содержит `observed_at` и provenance. Конфигурационные факты помечены
`source=configuration`, живые probes — `source=live_probe`, недоступные provider
проверки — `unsupported`. Keys, authorization headers, URL credentials и
secret-like значения удаляются до prompt и audit.

Ollama backend явно различает:

- `GET http://127.0.0.1:11434/api/tags` — модели установлены на диске;
- `GET http://127.0.0.1:11434/api/ps` — модели сейчас загружены в память;
- `POST http://127.0.0.1:11434/v1/chat/completions` — модель отвечает через
  OpenAI-compatible chat API.

Поэтому вопрос о текущей локальной модели не требует RAG, но требует
`cw__provider_info`. Ответ использует результат tool, а не pretrained догадку.
В частности,
`/api/tags?q=qwen3.5:9b` не является разрешённым способом проверить loaded
model: `/api/tags` показывает installed models, а loaded state проверяется
через `/api/ps`.

`ollama pull` только скачивает/устанавливает model на диск и не загружает её в
память. Для load нужен generation request, `ollama run` или кнопка `Load` во
встроенной админке `cw`.

Structured route содержит `knowledge_status`:

- `sufficient` — можно отвечать из запроса или стабильных general knowledge;
- `needs_rag` — нужны workspace chunks;
- `needs_tool` — нужна выбранная `cw` или MCP tool;
- `needs_user` — остается неоднозначность, которую может разрешить пользователь.

Только для `needs_user` router обязан назвать `missing_information` и
подготовить один `clarifying_question`. Для `needs_tool` и `needs_rag` эти поля
необязательны: источник evidence уже выбран, а controller может получить данные
или завершить ответ fail-closed без лишнего вопроса пользователю. При
`needs_user` controller сразу показывает уточнение и не делает второй
answer-вызов. Если `needs_rag` не нашел evidence, `cw` также показывает уточнение
вместо неподтвержденного ответа. Числовая `confidence` не используется как gate.

Router получает две попытки вернуть strict JSON. После второй ошибки `cw`
продолжает через bounded fallback: обычный chat без RAG, MCP и memory classifier.
Отдельного fast/quality/local режима нет. Выбор RAG остается semantic-решением
router; локальный код проверяет schema и hard constraints, но не подменяет его
keyword-эвристикой.

`/rag on` теперь означает, что RAG доступен router, а не обязателен для каждого
сообщения. `/rag off` остается жестким запретом. Router-provided `rag_query`
заменяет отдельный LLM query rewrite в автоматическом chat pipeline. Citation и
grounding contract применяется только когда router действительно включил RAG.
LLM reranker запускается только при явном `rerank_enabled=true`; отсутствие
настройки не включает его автоматически.

Для `workflow=chat` локальный inference gate нормализует внутренние strict-JSON
стадии до `reasoning_effort=none`, чтобы Qwen не расходовал весь `max_tokens` на
thinking до JSON. Динамический internal effort сохраняется для task workflow;
answer-параметры остаются выбором router и в chat.

Обычный `workflow=chat` всегда нормализует `classify_memory=false`, даже если
локальная модель ошибочно выбрала `true`. Поэтому простой chat остаётся двумя
LLM-вызовами: router + answer. Memory classification разрешён только для task
workflow.

Только после реального `cw__provider_info` `cw` локально проверяет HTTP-примеры
по полученному каталогу: абсолютный URL, authority, scheme, path, HTTP method,
query parameters, обязательные headers и валидный JSON с обязательными полями.
General answer без provider evidence этой проверкой не ограничивается. При
ошибке answer получает ровно одну correction-попытку; если повторный ответ снова
противоречит tool evidence, он отклоняется.

Если live probe завершился ошибкой, model получает typed error. Полностью
неподтверждённый статус заменяется fail-closed ответом: `cw` прямо сообщает, что
живое состояние не проверено, и не выдаёт конфигурацию за факт запуска.

MCP servers не запускаются, если router вернул пустой `tools`. Если tools нужны,
основной модели передаются только выбранные canonical имена `server__tool`;
runtime approval, permission и write-path gates продолжают действовать.

В TUI временно виден полный streaming JSON стадии `router`, после чего остается
компактное событие вида
`route=chat knowledge=sufficient rag=false tools=0 memory=false`. Audit считает
каждый реальный model request как `llm_call`, поэтому summary показывает точное
`llm_calls=N` вместо неоднозначного `provider_call=N`. Отдельные события
`LLM router · 1.2s`, `LLM chat · 2.3s` показывают duration каждого model call;
`Tool call` и `Tool result` показывают вызов `cw__provider_info` без raw payload.

Ожидаемые вызовы для простого запроса вроде `2+2`:

```text
1. router (qwen3.5:9b)
2. final answer (qwen3.5:9b)
```

RAG, embedding `bge-m3`, validators, MCP и memory classifier для такого turn не
вызываются. Для Ollama endpoint `/v1/chat/completions` `cw` отправляет
`reasoning_effort` и `max_tokens`; native-поле `think` не используется.

Для RAG-вопроса answer model возвращает внутренний strict JSON:

```json
{
  "answer": "Текст ответа",
  "used_chunk_ids": ["точный chunk_id из RAG context"]
}
```

Этот JSON временно виден в streaming progress, но не сохраняется как финальный
ответ. `cw` локально проверяет schema, уникальность и существование chunk IDs,
после чего сам формирует пользовательские секции `## Ответ`, `## Источники` и
`## Цитаты` из metadata выбранных chunks. Модель не генерирует paths, scores или
quotes. Отдельный LLM grounding validator проверяет только смысловую опору
answer на выбранные chunks.

Обычный RAG turn содержит 3 LLM-вызова:

```text
1. router
2. structured RAG answer
3. grounding validator
```

При invalid JSON, неизвестном chunk ID или semantic grounding failure разрешён
ровно один repair. Поэтому RAG turn ограничен пятью вызовами:
`router -> answer -> validator -> repair -> validator`. После второй ошибки
`cw` возвращает fail-closed ответ и не продолжает повторять запросы.

Для вопроса про текущий provider/model ожидаются 3 LLM-вызова:

```text
1. router выбирает cw__provider_info
2. tool-call completion формирует точный список facts
   cw локально выполняет HTTP probes (это не LLM-вызов)
3. final answer без tools, со streaming
```

Невалидный strict JSON router может добавить одну correction-попытку, поэтому
audit в таком turn покажет 4 вызова вместо обычных 3. Если final answer
противоречит API evidence, correction повторяет bounded provider turn со свежим
live probe не более одного раза.

Доступные provider presets:

```text
/provider openrouter
/provider openai
/provider ollama
/provider lmstudio
/provider llamacpp
```

## Driver for repeatable recording

Если нужен повторяемый tmux-прогон для записи/регрессии:

```bash
tmux -2 new-session -s day26-local-llm
scripts/day26-local-llm-driver.sh --target day26-local-llm --start-cw --auto
```

Driver по умолчанию использует isolated storage:

```bash
/private/tmp/cw-day26-local-llm-storage
```

## Запросы

Для ручного proof отправьте 3 запроса:

1. `Сколько будет 2+2? Ответь одной цифрой.` — general, `tools=0`;
2. `Какая модель сейчас выбрана и загружена ли она?` — `cw__provider_info`;
3. `Напиши Go-функцию, которая удаляет дубликаты из []string с сохранением порядка, и объясни сложность.` — сложный ответ.

## Pass Criteria

- `ollama list` содержит `qwen3.5:9b`;
- `cw ollama admin` показывает `qwen3.5:9b` в installed models;
- в `cw` header/status видно `model=qwen3.5:9b`;
- TUI показывает local provider disclosure для `http://127.0.0.1:11434/v1`;
- простой chat показывает `route=chat`, `rag=false`, `tools=0` и `llm_calls=2`;
- обычный chat показывает `memory=false` и не запускает memory classifier;
- вопрос о текущей модели показывает `tools=1`, `cw__provider_info`, обычно
  `llm_calls=3` (4 при router correction), а финальный completion не получает
  tools;
- HTTP API answer использует `/api/tags` только для installed models, `/api/ps`
  для loaded models и `POST /v1/chat/completions` с `Content-Type` и валидным
  JSON для ответа модели;
- `/api/tags?q=qwen3.5:9b` не попадает в финальный ответ;
- все 3 запроса получают ответы;
- после запросов `ollama ps` показывает `qwen3.5:9b`;
- в demo не используется cloud model.

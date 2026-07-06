# Day 25 Manual Demo: RAG chat with task memory

## Цель

Показать в реальном `cw` TUI, что мини-чат:

- хранит историю диалога;
- перед каждым новым вопросом ищет RAG-контекст;
- отвечает с учетом найденной информации;
- всегда выводит `## Ответ`, `## Источники`, `## Цитаты`;
- сохраняет память задачи: цель, уточнения, ограничения, термины;
- не теряет цель на длинных сценариях по 10-15 сообщений;
- при слабом контексте отвечает `не знаю`, просит уточнение и не выдумывает источники.

## Подготовка

В терминале, который будет записываться:

```bash
tmux -2 new-session -s day25-rag-memory
cd /Users/nikita/code/coding_writer
scripts/build-cw.sh
export PATH="$PWD/.codingwriter/bin:$PATH"
export TERM=tmux-256color
export DAY25_MODEL="google/gemini-3.1-flash-lite"
export ASSISTANT_MODEL="$DAY25_MODEL"
export ASSISTANT_LLM_VALIDATION=1
export CODINGWRITER_TUI_ALT_SCREEN=0
export CODINGWRITER_TUI_MOUSE=0
export COLORTERM=truecolor
export CLICOLOR_FORCE=1
unset ASSISTANT_PROVIDER
unset NO_COLOR
unset ASSISTANT_NO_COLOR
cw --tui
```

По умолчанию этот сценарий использует настроенный OpenRouter-compatible
provider. Retrieved RAG chunks и task context могут быть отправлены внешнему
провайдеру модели. Для приватного прогона используйте локальный chat provider,
если он доступен в окружении.

Локальный вариант через OpenAI-compatible endpoint возможен, если chat model уже
доступна локально. `bge-m3` используется только для embeddings/RAG; отдельную
локальную chat model этот сценарий не устанавливает.

```bash
export DAY25_MODEL="<local-chat-model>"
export ASSISTANT_MODEL="$DAY25_MODEL"
export DAY25_OPENROUTER_BASE_URL="http://127.0.0.1:11434/v1"
export OPENROUTER_API_KEY="ollama-local"
cw --openrouter-base-url "$DAY25_OPENROUTER_BASE_URL" --trust-openrouter-base-url --tui
```

Из второго терминала:

```bash
cd /Users/nikita/code/coding_writer
scripts/day25-tui-driver.sh --target day25-rag-memory
```

Для локального Ollama-прогона:

```bash
DAY25_MODEL="<local-chat-model>" \
DAY25_OPENROUTER_BASE_URL="http://127.0.0.1:11434/v1" \
OPENROUTER_API_KEY="ollama-local" \
scripts/day25-tui-driver.sh --target day25-rag-memory
```

Если индекс нужно создать заново:

```bash
scripts/day25-tui-driver.sh --target day25-rag-memory --setup
```

Если target неизвестен:

```bash
scripts/day25-tui-driver.sh --list-targets
scripts/day25-tui-driver.sh --find-cw
```

## Сценарий A

Проверяет обычный RAG-чат:

1. старт задачи Day 25;
2. фиксация цели;
3. фиксация термина `Источники`;
4. фиксация ограничения `не знаю` при слабом контексте;
5. вопросы про `/rag setup`, `/rag index`, retrieval before model call;
6. вопросы про prompt-injection защиту, RAG Context, source metadata;
7. финальный вопрос просит вспомнить цель и ограничения;
8. `/task current` показывает Task memory.

## Сценарий B

Проверяет длинный диалог и weak context:

1. новая задача для второго сценария;
2. фиксация цели weak-context проверки;
3. фиксация термина `weak context`;
4. фиксация ограничения не выдумывать sources/quotes;
5. вопросы про `min_score`, reranker fallback, grounding validator;
6. вопрос про вымышленный сервис `ZephyrPayments`;
7. ожидаемый ответ: `не знаю`, без fake source и fake quote;
8. финальные вопросы проверяют, что цель и ограничения не потерялись;
9. `/task current` показывает Task memory.

## Pass Criteria

- Два сценария идут через реальный `cw --tui`, реальные модели и RAG.
- Обычные RAG-ответы содержат `## Ответ`, `## Источники`, `## Цитаты`.
- В источниках есть `source`, `path`, `section`, `chunk_id`, `score`.
- Цитаты являются точными фрагментами retrieved chunks.
- Weak-context вопрос отвечает `не знаю` и просит уточнить.
- Нет выдуманных источников или цитат.
- В TUI visible state показывает `Task memory`.
- Поздние ответы используют сохраненную цель/ограничения после 10-15 сообщений.

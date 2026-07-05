# Day 24 Manual Demo: RAG citations and anti-hallucination

## Цель

Показать в реальном `cw` TUI, что RAG-ответы:

- возвращают `## Ответ`, `## Источники`, `## Цитаты`;
- указывают `source`, `path`, `section`, `chunk_id`, `score`;
- цитируют точные фрагменты retrieved chunks;
- проходят отдельную LLM-проверку смысла ответа против цитат;
- отвечают `не знаю`, если semantic context слабый.

## Подготовка

В терминале, который будет записываться, откройте именованную tmux-сессию.
Это важно: второй терминал будет отправлять команды именно в target
`day24-rag`.

```bash
tmux -2 new-session -s day24-rag
cd /Users/nikita/code/coding_writer
scripts/build-cw.sh
export PATH="$PWD/.codingwriter/bin:$PATH"
export TERM=tmux-256color
export ASSISTANT_MODEL="google/gemini-3.1-flash-lite"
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

Внутри TUI:

```text
/rag status
/rag setup
/rag on
/rag settings min-score 0.25
```

Из второго терминала можно вести сценарий автоматически:

```bash
cd /Users/nikita/code/coding_writer
scripts/day24-tui-driver.sh --target day24-rag
```

Если `cw` уже открыт в tmux, но target неизвестен:

```bash
scripts/day24-tui-driver.sh --list-targets
scripts/day24-tui-driver.sh --find-cw
```

## Основной сценарий

Задать 10 вопросов:

1. `Как normal chat получает RAG context перед model call?`
2. `Как retrieved chunks защищены от prompt injection?`
3. `Что делает /rag setup?`
4. `Чем /rag index отличается от /rag setup?`
5. `Как работает min_score в RAG search?`
6. `Что происходит если LLM reranker упал?`
7. `Где TUI показывает RAG Context?`
8. `Какие metadata есть у chunk?`
9. `Как RAG fallback показывает lexical_fallback?`
10. `Какие команды RAG доступны пользователю?`

Для каждого ответа проверить:

- есть `## Ответ`;
- есть `## Источники`;
- есть `## Цитаты`;
- в источниках есть `source`, `path`, `section`, `chunk_id`, `score`;
- цитаты являются видимыми фрагментами найденных chunks;
- смысл ответа не шире цитат;
- timeline/sidebar показывает RAG retrieval и `rag citations` / `rag grounding`.

## Weak Context

Задать вопрос:

```text
Какая политика деплоя у вымышленного сервиса ZephyrPayments в этом репозитории?
```

Ожидается:

- ответ содержит `не знаю`;
- есть просьба уточнить вопрос;
- нет выдуманных деталей про сервис;
- нет fake sources или fake quotes.

## Pass Criteria

- `10/10` обычных ответов имеют источники и цитаты.
- `10/10` цитат скопированы из retrieved chunks.
- Смысл ответа поддержан цитатами или ответ безопасно говорит `не знаю`.
- Weak-context вопрос возвращает `не знаю`.
- В TUI видны RAG Context metadata, `best_score`, `unknown_required` и RAG timeline events.

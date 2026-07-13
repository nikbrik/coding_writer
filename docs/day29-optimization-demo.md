# Day 29 Manual Demo: Оптимизация локальной LLM под Go coding

## Цель

Показать разницу между **намеренно плохим baseline** (Ollama Modelfile defaults,
минимальный промпт, `num_ctx=2048`, без применения `InferencePolicy`) и
**optimized** режимом (router-выданные `temperature`/`max_tokens`/`reasoning_effort`,
Go-specific system-промпт, `num_ctx=4096`, параметры видны в TUI).

Переключение — slash-команда `/optimize on|off` в живом TUI `cw`.

## Модель и окружение

```bash
qwen3.5:9b   # Q4_K_M, 6.6 GB на диске
http://127.0.0.1:11434/v1   # Ollama OpenAI-compatible endpoint

ollama list   # qwen3.5:9b присутствует
ollama ps     # RAM ~5.6 GB, 100% GPU, slot ctx 4096 (Modelfile)
```

Modelfile defaults у `qwen3.5:9b`: `temperature=1`, `top_p=0.95`, `top_k=20`,
`presence_penalty=1.5`. В baseline именно эти sampling defaults применяет
Ollama, потому что `cw` НЕ передаёт top-level `temperature`, `max_tokens` и
`reasoning_effort`. При этом `cw` всё равно отправляет `options.num_ctx=2048`,
чтобы baseline context window был явным и видимым в TUI.

## Что переключает `/optimize`

| Параметр | baseline | optimized |
|---|---|---|
| `InferencePolicy` (answer stage) | не применяется | применяется (`t`, `mt`, `e` от router) |
| Ollama `options.num_ctx` | `2048` (fallback, явно передаётся) | `4096` |
| Go system-промпт | нет | есть (`Effective Go`, stdlib, godoc, table-driven) |
| Router | работает всегда (свои жёсткие параметры) | работает всегда |
| TUI events `e`/`ctx` | `e=-`, `ctx=2048` | `e=low`, `ctx=4096` |

Контроль в TUI: header `opt=baseline|optimized`, status box `optimization:`,
slash `/optimize` (без аргумента — показать текущий режим).

## Процедура

Живой TUI `cw` через `tmux`, изолированный `--storage-dir`, provider ollama,
model `qwen3.5:9b`. Тексты вводились вручную; однострочные запросы — обычный
input; запрос Q3 (с кодом) — вставка фрагмента компактного кода (см. ниже).

3 запроса:

1. `Напиши Go-функцию IsPalindrome(s string) bool без учёта регистра и пробелов`
2. `Напиши Go-функцию UniqueStrings(in []string) []string с сохранением порядка. Объясни сложность`
3. `Найди баги в этом Go-коде:` + фрагмент с data race (конкурентная запись в
   `map` из двух горутин без синхронизации).

Формат TUI-событий: `LLM <purpose> · <dur> · t=.. mt=.. e=.. ctx=..`.

## Результаты

### Baseline (ДО)

#### Q1 IsPalindrome
- `LLM router · 31.1s · t=0.0 mt=1024 e=none ctx=2048`
- `LLM chat · 71.1s · t=defaults mt=- e=- ctx=2048`
- assistant total: **102.2s**, RAM 5.6 GB
- Функция рабочая (`strings.ToLower`+`ReplaceAll(" ")`, rune-двухуказатели,
  `len==0`/пусто-из-пробелов → `true`). **НО** `main()` с тестами нерабочий:
  `{'MadAm',true}` (одинарные кавычки — invalid syntax), `{12345,true}`
  (non-string), markdown-таблица ломаная, опечатка «Строкаая».
- Вердикт: **partial** — функция PASS, demo/test FAIL.

#### Q2 UniqueStrings
- `LLM router · 10.3s · t=0.0 mt=1024 e=none ctx=2048`
- `LLM chat · 57.7s · t=defaults mt=- e=- ctx=2048`
- assistant total: **68.2s**, RAM 5.6 GB
- `map[string]bool seen`, `append`, `O(n)` time / `O(k)` space, порядок
  сохранён, корректный `main`-пример. Чисто.
- Вердикт: **PASS**.

#### Q3 bug review (конкурентная запись в map)
- `LLM router · 10.8s · t=0.0 mt=1024 e=none ctx=2048`
- `LLM chat · 76.7s · t=defaults mt=- e=- ctx=2048`
- assistant total: **87.6s**, RAM 5.6 GB
- Корректно находит data race (две горутины пишут в `map` + несинхронизированное
  чтение). **НО** варианты исправления несогласованные: `sync.Map` с
  `m.Loads(...)` (несуществующий API), несуществующий import
  `sigs.k8s.io/go-apis/1.0/sync`, `time.Sleep(1 * ps.nanosec)`, `waitGroup`
  со строчной буквы; 3-й вариант оборван. Много «галлюцинаций» из-за высокого
  `presence_penalty=1.5`/`temperature=1`.
- Вердикт: **PASS** (баг найден) — низкое качество фикса.

### Optimized (ПОСЛЕ)

#### Q1 IsPalindrome
- `LLM router · 9.9s · t=0.0 mt=1024 e=none ctx=2048`
- `LLM chat · 42.7s · t=0.0 mt=512 e=low ctx=4096`
- assistant total: **52.7s**, RAM 5.6 GB
- `unicode.IsLetter`/`IsDigit` нормализация (заодно убирает пунктуацию),
  `strings.Builder`, godoc-комментарии, корректный `main()` с валидными
  строковыми литералами. Мелочь: байтовая индексация `normStr[left]` поверх
  utf-8 (для не-ASCII разрезала бы руны); опечатка «pалиндромом».
- Вердикт: **PASS**, быстрее (42.7 vs 71.1 chat), выше качество.

#### Q2 UniqueStrings
- `LLM router · 10.4s · t=0.0 mt=1024 e=none ctx=2048`
- `LLM chat · 71.3s · t=0.0 mt=8192 e=low ctx=4096`
- assistant total: **81.8s**, RAM 5.6 GB
- `map[string]struct{}` (идиоматично, экономия памяти), `result := in[:0]`
  (реиспользование массива), godoc, table-driven тесты в `main`, сравнительная
  таблица подходов. Caveat: `in[:0]` мутирует массив вызывающего — продвинуто,
  стоило бы явно указать.
- Вердикт: **PASS**, наивысшее качество. Медленнее baseline Q2 — router дал
  `mt=8192` и ответ длиннее/подробнее.

#### Q3 bug review
- `LLM router · 10.6s · t=0.0 mt=1024 e=none ctx=2048`
- `LLM chat · 44.2s · t=0.0 mt=512 e=low ctx=4096`
- assistant total: **54.9s**, RAM 5.6 GB
- Data race найден, объяснение в таблице (3 строки), **связный** исправленный
  вариант на `sync.WaitGroup`.
- Вердикт: **PASS**, значительно быстрее baseline Q3 (44.2 vs 76.7 chat) и
  связнее.

## Сводная таблица

| режим | запрос | router | chat | total | t | mt | e | ctx | RAM | pass/fail |
|---|---|---|---|---|---|---|---|---|---|---|
| baseline | Q1 IsPalindrome | 31.1s | 71.1s | 102.2s | defaults | – | – | 2048 | 5.6 GB | partial |
| baseline | Q2 UniqueStrings | 10.3s | 57.7s | 68.2s | defaults | – | – | 2048 | 5.6 GB | pass |
| baseline | Q3 bug review | 10.8s | 76.7s | 87.6s | defaults | – | – | 2048 | 5.6 GB | pass (low qual) |
| optimized | Q1 IsPalindrome | 9.9s | 42.7s | 52.7s | 0.0 | 512 | low | 4096 | 5.6 GB | pass |
| optimized | Q2 UniqueStrings | 10.4s | 71.3s | 81.8s | 0.0 | 8192 | low | 4096 | 5.6 GB | pass |
| optimized | Q3 bug review | 10.6s | 44.2s | 54.9s | 0.0 | 512 | low | 4096 | 5.6 GB | pass |

## Чеклист качества (pass/fail на каждый ответ)

| запрос | режим | package+imports | компилируется в уме | обработка ошибок | идиоматичность | edge cases | review-цель |
|---|---|---|---|---|---|---|---|
| Q1 | baseline | да | функция да, main НЕТ (invalid `'MadAm'`) | n/a | средне | да | — |
| Q1 | optimized | да | да | n/a | выше (Builder, unicode) | да | — |
| Q2 | baseline | да | да | n/a | да | нет (нет explicit edge-case в main) | — |
| Q2 | optimized | да | да | n/a | да (struct{}, in-place, table-driven) | нет явных | — |
| Q3 | baseline | — | фикс НЕТ | — | низко | — | баг найден, фикс incoherent |
| Q3 | optimized | — | фикс да (WaitGroup) | — | да (godoc-стиль) | — | баг найден, фикс связный |

## Выводы

1. **Параметры видны и работают.** В baseline TUI показывает `t=defaults mt=-
   e=- ctx=2048` (параметры не отправлены, Ollama использует Modelfile); в
   optimized — `t=0.0 mt=512 e=low ctx=4096` (router-выданные значения
   реально прозвучали в API). `/optimize on|off` мгновенно меняет header и
   поведение без перезапуска `cw`.

2. **Baseline = шумно и медленно.** Modelfile defaults (`temperature=1`,
   `presence_penalty=1.5`) приводят к длинным (57–77s chat), менее
   сфокусированным ответам с «галлюцинациями» (несуществующие API/imports в
   Q3-фиксе) и ломаным `main()` в Q1.

3. **Optimized = точнее и быстрее на ключевых запросах.** Q1 52.7 vs 102.2s,
   Q3 54.9 vs 87.6s; ответы сфокусированнее, fixes связные. Q2 оказался
   медленнее (81.8 vs 68.2s), потому что router дал `mt=8192` и модель выдала
   более развёрнутый, но качественный ответ — это trade-off качество/латентность,
   а не регресс.

4. **Router устойчив в обоих режимах.** В обоих режимах router использует
   собственные жёсткие параметры (`t=0`, `mt=1024`, `reasoning_effort=none`)
   и не получает `num_ctx` из controller-контекста, что видно как `ctx=2048` в
   его событиях; на routing-классификацию переключение режима не влияет.

5. **RAM не меняется.** Slot `qwen3.5:9b` держит 4096 context / 5.6 GB
   независимо от per-request `num_ctx` (per-request опция не сжимает уже
   загруженный slot). Для уменьшения RAM надо менять Modelfile `num_ctx`, что
   вне рамок `/optimize`.

## Покрытие приёмки (из плана)

- `/optimize on|off` работает в TUI, режим виден в header `opt=` и в status box
  `optimization:` — **да**.
- TUI events показывают `t`, `mt`, `e`, `ctx` — **да** (`e=` для baseline = `-`,
  для optimized = `low`; `ctx` 2048 vs 4096).
- Baseline: sampling-параметры = Ollama defaults, не передаются в top-level
  (`t=defaults`) — **да** (в API-body нет `temperature`/`max_tokens`; есть
  только `options.num_ctx=2048` как baseline context-window control).
- Optimized: `num_ctx=4096`, Go-промпт, router auto — **да**.
- Живой TUI `cw` (не `cw --once`, не curl) — **да** (tmux-сессия с настоящим
  TUI).
- `go test ./...` + `scripts/build-cw.sh` — **да** (все тесты прошло, `cw`
  v0.17.0 собран и резолвится в `PATH`).

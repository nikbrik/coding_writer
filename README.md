# Coding Writer

Coding Writer - консольный помощник для работы с кодом в классе Claude Code и Codex CLI.

Пользователь открывает репозиторий, запускает `cw`, пишет задачу обычным языком, утверждает план и дальше работает в TUI. Приложение само ведёт состояние задачи, применяет безопасные изменения к файлам, запускает разрешённые проверки и показывает понятный результат.

Главное правило: модель не управляет приложением напрямую. Она предлагает план, код, замечания или следующий шаг. Go-код проверяет формат, смысл, правила, безопасные пути, доказательства проверки и только после этого меняет состояние, пишет файлы или запускает команду.

## Архитектура

Один запрос проходит через контролируемую цепочку:

```mermaid
flowchart TD
    User["Сообщение пользователя"] --> CLI["cw TUI"]
    CLI --> Preflight["Предварительные проверки<br/>секреты, пауза, правила"]
    Preflight --> Intent["Проверка смысла<br/>структурный ответ модели"]
    Intent --> Prompt["Сбор контекста<br/>профиль, память, задача, правила"]
    Prompt --> Model["Вызов модели"]
    Model --> Parse["Разбор ответа<br/>контракт текущего этапа"]
    Parse --> Validate["Проверка структуры и смысла"]
    Validate --> Files["Подготовка PatchSet<br/>без записи в workspace"]
    Files --> Approval["TUI: просмотр diff<br/>Apply или Reject"]
    Approval --> Verify["Доверенная проверка<br/>после успешного Apply"]
    Verify --> Gate["Переход этапа<br/>после доказательств"]
    Gate --> Store["Сохранение<br/>задача, память, журнал"]
    Store --> UI["Читаемый вывод<br/>секции, код, доказательства"]
    UI --> User
```

Основные части кода:

- `internal/cli` - команды, обычный чат, вывод для человека и JSON-режим.
- `internal/providers` - вызовы OpenRouter и локальный fake-режим для тестов.
- `internal/prompting` - сбор запроса к модели из профиля, памяти, задачи и правил.
- `internal/memory` - краткая, рабочая и долговременная память.
- `internal/profiles` - пользовательские стили ответа.
- `internal/tasks` - сохранённое состояние задачи.
- `internal/invariants` - устойчивые правила проекта.
- `internal/process` - этапы работы, проверки, обсуждение плана, переходы, доказательства и журнал.
- `internal/rag` - локальная индексация workspace, чанки, embeddings, JSONL-индекс и поиск для TUI.
- `internal/storage` - безопасное JSON/JSONL-хранилище с блокировками.

## Состояние задачи

Задача хранит этап, текущий шаг, ожидаемое действие, статус, план, критерии, подзадачи, доказательства проверки и историю.

```mermaid
stateDiagram-v2
    [*] --> planning: пользователь ставит задачу
    planning --> execution: план утверждён
    execution --> validation: результат применён или есть проверка
    validation --> done: проверка принята
    execution --> planning: нужен новый план
    validation --> execution: нужны исправления
    planning --> planning: план уточняется
    done --> [*]
```

| Этап | Роль модели | Что видит пользователь | Что проверяет приложение |
| --- | --- | --- | --- |
| `planning` | планировщик и роли обсуждения | цель, допущения, критерии, план, замечания ролей | формат плана и подтверждение пользователя |
| `execution` | исполнитель | результат, текущий шаг, следующий шаг | формат результата, безопасные файлы, отсутствие ложных заявлений |
| `validation` | строгий проверяющий | замечания, проверки, недостающие доказательства, вердикт | доверенные доказательства и принятая проверка |
| `done` | итоговый отчёт | финальный статус | завершение с `expected_action=none` |

## Применение файлов

В `execution` ассистент сам читает и ищет данные в текущем Git workspace через
встроенные project tools. Изменение файла сначала остаётся предложением:
приложение проверяет путь, исходный SHA-256 и содержимое, объединяет предложения
одного ответа в persisted PatchSet и показывает полный diff. До явного `Apply`
workspace не меняется.

```mermaid
flowchart TD
    Goal["Goal-level задача"] --> Inspect["Поиск и чтение файлов"]
    Inspect --> Proposal["Предложения изменений<br/>без записи"]
    Proposal --> Guard["Пути, SHA-256, лимиты,<br/>секреты и symlink"]
    Guard --> Patch["Persisted PatchSet<br/>единый unified diff"]
    Patch --> Files["TUI Files<br/>Apply или Reject"]
    Files -->|Apply| Write["Атомарное изменение workspace"]
    Files -->|Reject| Keep["Workspace без изменений"]
    Write --> Evidence["Task-bound evidence<br/>с точными путями"]
```

Ограничения:

- абсолютные пути, выход через `..`, symlink и state-каталоги блокируются;
- один PatchSet относится к одной задаче и одному workspace;
- конфликт исходного SHA или HEAD останавливает весь multi-file Apply;
- `Reject` и неуспешный Apply не оставляют частично записанный результат;
- pending diff восстанавливается после restart с тем же storage;
- доверенная проверка запускается уже по реальному workspace, а не по тексту ответа.

## Проверка

Пользователь не должен вводить точную команду проверки в обычном сценарии. Приложение берёт проверку из утверждённого плана или критериев. Если точной команды нет, отдельный структурный вызов модели предлагает команду, а локальный код проверяет её безопасность.

```mermaid
flowchart TD
    Intent["Пользователь просит проверить или завершить"] --> Resolver["Выбор проверки"]
    Plan["Утверждённый план и критерии"] --> Resolver
    Resolver --> Exact["Точная команда найдена в плане"]
    Resolver --> Planner["Структурный выбор команды моделью"]
    Exact --> Policy["Локальная политика команд"]
    Planner --> Policy
    Policy -->|разрешённая команда и безопасный путь| Run["Запуск команды"]
    Policy -->|небезопасно| Block["Команда не запускается"]
    Run --> Evidence["Запись доказательства<br/>код выхода, хеш, краткий вывод"]
    Evidence --> Gate["Переход этапа"]
```

Нельзя угадывать язык по пути, например `Go package path -> go test`. Сначала
используется точная команда из утверждённого состояния задачи. `--verify` нужен
только для отладки или восстановления, не для основного интерактивного пути.

## Память

Хранилище задаётся через `--storage-dir` или `ASSISTANT_STORAGE_DIR`. Для демонстрации используется `.assistant/storage/...` внутри репозитория. В обычном режиме данные лежат в пользовательском каталоге приложения.

```mermaid
flowchart TD
    Storage["Корень хранилища"] --> Config["config.json"]
    Storage --> Profiles["profiles/*.json"]
    Storage --> Short["sessions/<id>/short_term.jsonl<br/>краткая память"]
    Storage --> Long["long_term/*.jsonl<br/>долговременная память"]
    Storage --> Tasks["tasks/current.json<br/>tasks/<task>.json"]
    Storage --> Rules["invariants/project.jsonl<br/>правила"]
    Storage --> Proposals["sessions/<id>/memory_proposals.jsonl<br/>предложения памяти"]
    Storage --> Patches["patchsets/*.json<br/>pending и terminal PatchSet"]
    Storage --> Evidence["trusted_evidence/*.json<br/>доказательства проверки"]
    Storage --> Audit["process_audit.jsonl<br/>журнал решений"]
```

Физические слои памяти:

- `short` - текущая сессия;
- `work` - текущая задача;
- `long` - устойчивые предпочтения, решения и знания.

`ignore` существует только как статус предложения и записи в журнале; отдельного слоя хранения для него нет.

## Интерфейс чата

Обычный интерактивный `cw` открывает TUI в новом пустом chat session. Если есть current task/work, на старте виден только компактный task focus; старые plan/criteria/short/audit/pending proposal не открываются автоматически. К старому чату пользователь возвращается явно через `/resume`, а подробности текущей задачи открывает через `/task`; paused task продолжается отдельно через `/task resume`.

Когда пользователь набирает `/`, TUI сразу показывает список доступных slash-команд и фильтрует его по введённому префиксу. Активные `model` и `profile` видны в header/status; выбор модели через `/model` сохраняется в `config.json` и используется следующими запусками.

Для OpenRouter используйте `/provider auth`: TUI маскирует введённый ключ и
сохраняет его в macOS Keychain текущего пользователя, не в `config.json` или
истории чата. `/provider check` проверяет авторизацию через API и показывает
только результат, без ключа.

Сессия появляется в `/resume` только после первого реального сообщения.
Пустой новый chat не сохраняется как старый чат. Сохранённые сессии показываются
с датой/временем старта и автозаголовком из первого пользовательского
сообщения, чтобы старый чат можно было выбрать без копирования `session_id`.

В TUI пользователь видит задачу, план, planning swarm, переходы, файлы, evidence, warnings и memory proposal в одном рабочем интерфейсе. Audit timeline для старой истории появляется после явного `/resume` или после текущего exchange, а длинные retry/audit серии сворачиваются в компактный summary. `cw --once --input <text>` остаётся one-shot режимом для скриптов и проверок.

В интерактивном терминале stderr показывает прогресс сетевого вызова: когда начался запрос к модели и когда пришёл ответ. JSON-режим остаётся пригодным для скриптов: stdout не загрязняется диагностикой.

В интерактивном терминале заголовки, статусы timeline, stage, severity и decisions подсвечиваются ANSI-стилями. При перенаправлении вывода текст остаётся без escape-кодов, чтобы журналы и тесты читались стабильно.

## Рабочий цикл

`coding_writer` работает как помощник для кода, а не как ручное управление
внутренним состоянием. Пользователь работает в одном `cw` TUI; переходы этапов,
применение файлов и проверку выполняет приложение.

```mermaid
sequenceDiagram
    participant U as Пользователь
    participant C as Контроллер
    participant P as Обсуждение плана
    participant A as Исполнитель
    participant W as Project tools
    participant S as PatchSet
    participant F as Workspace
    participant V as Выбор проверки
    participant E as Доказательство
    participant G as Переход этапа

    U->>C: Задача обычным языком
    C->>P: Ролевое обсуждение плана
    P-->>C: Замечания ролей и итоговый план
    C-->>U: План и секция Planning swarm
    U->>C: Утверждает план
    C->>G: planning -> execution
    C->>A: Выполнить шаг
    A->>W: Найти и прочитать файлы
    A->>W: Предложить изменения без записи
    W->>S: Проверить и собрать единый diff
    S-->>U: Files: Apply / Reject
    U->>S: Apply после просмотра
    S->>F: Атомарно изменить файлы
    F-->>C: Точные пути и evidence
    U->>C: Просит проверить
    C->>V: Найти безопасную команду проверки
    V->>E: Запустить разрешённую команду
    C->>G: execution -> validation -> done
```

Роли обсуждения плана:

- `requirements_specialist` - неясности, недостающие требования, полнота критериев.
- `code_research_specialist` - файлы, пакеты, API, поверхность изменения.
- `architecture_specialist` - границы модулей, влияние на процесс, поддерживаемость.
- `test_validation_specialist` - покрытие тестами, проверяемые критерии, доказательства.
- `risk_regression_specialist` - регрессии, опасные допущения, ложное завершение.

Вывод для пользователя показывает вклад роли, количество замечаний и предложений, главное замечание и предложенные изменения, если они есть.

## Ассистент по текущему проекту

`/help` по-прежнему открывает каталог команд. `/help <вопрос>` запускает
read-only project assistant: он ищет evidence в RAG index текущего workspace и,
когда вопрос зависит от живого Git-состояния, вызывает встроенный MCP server.

```text
/help Как устроен проект?
/help Какая текущая git-ветка?
/help Какие файлы есть в internal/rag?
/help Покажи текущий diff VERSION
```

Первый project-help запрос автоматически регистрирует workspace-scoped,
read-only server. Он не получает shell и не может менять Git: доступны только
`git_branch`, `git_list_files` и `git_diff`. Output files/diff ограничен 64 KiB
и помечается `truncated=true`, если целиком не поместился.

Для вопроса о документации ответ показывает RAG sources/quotes. Для текущего
Git-факта TUI timeline показывает MCP tool call/result. Если RAG выключен или
index отсутствует, `/help <вопрос>` останавливается с подсказкой `/rag setup`;
он не скачивает модели и не строит index без approval.

## Ассистент, работающий с файлами

Для goal-level задачи `cw` сам получает безопасный доступ к workspace: читает
файлы, ищет текст или символ по нескольким файлам и проверяет текущий diff.
Если задача требует документацию или код, модель не пишет в workspace напрямую.
Она вызывает `stage_file_change`; приложение собирает все предложения одного
ответа в единый PatchSet и показывает его в панели **Files**.

```text
цель -> read_file/search_project -> stage_file_change (без записи)
     -> единый PatchSet + diff -> TUI: Apply / Reject -> workspace
```

`Apply` повторно сравнивает SHA-256 исходных файлов, запрещает выход из Git
root, symlink, `.git`, state-директории, бинарные данные и устаревшие изменения.
При конфликте ни один файл не записывается. `Reject` также не меняет workspace.
Это позволяет воспроизводимо выполнить, например: «найди использования API и
создай карту файлов» или «сверь README с текущими schemas и обнови
документацию». Старый `/help <вопрос>` остаётся изолированным read-only и не
получает `stage_file_change`.

Полный контракт, два сценария и real-TUI acceptance описаны в
[`docs/day34-file-assistant-plan.md`](docs/day34-file-assistant-plan.md).
Воспроизводимый driver: [`scripts/day34-tui-driver.sh`](scripts/day34-tui-driver.sh).

## Автоматическое ревью pull request

`/review pr <number|URL|owner/repo#number>` запускает тот же production path,
который использует GitHub Actions. `cw` получает PR metadata, changed files и
unified diff через GitHub REST, добавляет RAG-контекст отдельно из документации
и кода workspace, затем показывает evidence-based ревью. Target repository
должен совпадать с GitHub `origin` этого workspace — чужой diff нельзя смешивать
с локальным RAG corpus:

- потенциальные баги;
- архитектурные проблемы;
- рекомендации.

```text
/rag index
/review pr https://github.com/nikbrik/coding_writer/pull/1
```

В выводе видны repository, PR URL, base/head SHA, число файлов, размер/truncation
diff, RAG mode и точные docs/code sources, provider/model. Fake provider для этой
команды запрещён.

Workflow `.github/workflows/ai-pr-review.yml` запускается на новом/обновлённом
PR в `main`. Он выполняет только trusted code из default branch; head PR не
checkout-ится и не запускается. Diff остаётся недоверенными данными. Для live LLM
нужно один раз добавить repository Actions secret `OPENROUTER_API_KEY`. Trusted
authors запускаются автоматически; внешний PR требует maintainer label
`ai-review`, чтобы outsider не тратил LLM budget. Повторный запуск обновляет один
comment `Coding Writer AI Review`, а job summary хранит тот же результат. Полный
план и TUI acceptance: `docs/day32-ai-review-plan.md`.

## Как работает MCP

MCP в `coding_writer` - это не отдельный режим и не ручной pipeline. Пользователь
подключает один или несколько MCP-серверов, а дальше пишет обычный запрос в `cw`
TUI. Приложение показывает модели только разрешённые tools, принимает tool calls
от модели, маршрутизирует каждый вызов к нужному серверу, проверяет policy и
записывает ordered audit trail.

Главная идея: модель выбирает tool по задаче, но Go-код решает, какие tools
вообще видны модели и можно ли выполнить конкретный вызов.

```mermaid
flowchart TD
    User["Пользователь в TUI"] --> Connect["/mcp connect или /mcp allow"]
    Connect --> Config["config.json<br/>mcp_servers[]"]
    Config --> Registry["MCP tool registry"]
    Registry --> ProviderTools["OpenRouter tools<br/>server__tool"]
    User --> Prompt["Обычный chat-запрос"]
    ProviderTools --> Model["Модель выбирает tool"]
    Prompt --> Model
    Model --> Call["tool call<br/>name=server__tool<br/>arguments=json"]
    Call --> Router["MCP router"]
    Router --> Policy["Policy gate<br/>approval, permission, path"]
    Policy -->|allowed| Server["stdio MCP server process"]
    Policy -->|blocked| Blocked["tool result<br/>isError=true"]
    Server --> Result["MCP result"]
    Result --> Audit["process_audit.jsonl<br/>ordinal, server, tool, status"]
    Blocked --> Audit
    Audit --> Model
    Model --> Answer["Финальный ответ пользователю"]
```

### Что хранится в конфиге

Каждый MCP server хранится в `AppConfig.MCPServers`. Это декларация того, как
запустить сервер и какие tools разрешены.

```mermaid
classDiagram
    class AppConfig {
        MCPServers[] mcp_servers
    }
    class MCPServerConfig {
        name
        transport
        command
        args[]
        env_keys[]
        enabled
        tools[]
    }
    class MCPToolConfig {
        name
        permission
        approval
        path_prefixes[]
        description
    }
    AppConfig --> MCPServerConfig
    MCPServerConfig --> MCPToolConfig
```

Пример подключения:

```text
/mcp connect github bin:.codingwriter/mcp-bin/github-mcp-server --env GITHUB_PERSONAL_ACCESS_TOKEN --allow search_repositories -- stdio --read-only --toolsets repos
/mcp connect filesystem npm:@modelcontextprotocol/server-filesystem --allow write_file:write:auto:.data/reports -- .data/reports
```

Что означает эта запись:

- `github` и `filesystem` - имена серверов внутри приложения.
- `bin:` запускает локальный бинарник; `npm:` разворачивается в `npx -y`.
- аргументы после `--` передаются самому MCP server.
- `--env GITHUB_PERSONAL_ACCESS_TOKEN` передаёт только имя переменной; значение
  токена не пишется в config.
- `--allow write_file:write:auto:.data/reports` разрешает tool `write_file`,
  помечает его как write tool, разрешает auto execution и ограничивает путь
  префиксом `.data/reports`.

### Как tools попадают к модели

Перед вызовом модели `appMCPToolRunner.Tools()` проходит по включённым серверам:

1. стартует configured stdio MCP server;
2. выполняет `initialize`;
3. запрашивает `list_tools`;
4. оставляет только tools из allowlist;
5. отдаёт модели function tools с именами вида `server__tool`.

```mermaid
sequenceDiagram
    participant R as appMCPToolRunner
    participant S as MCP server
    participant M as Model provider

    R->>S: start command + args
    R->>S: initialize
    R->>S: list_tools
    S-->>R: tools + input_schema
    R->>R: filter by allowlist
    R-->>M: function tools: github__search_repositories, filesystem__write_file
```

Имена tools специально namespaced. Если два сервера имеют tool `search`, модель
всё равно видит разные функции: `github__search` и `docs__search`.

### Как выбирается сервер

Маршрутизация полностью определяется именем tool call:

```mermaid
flowchart LR
    Call["github__search_repositories"] --> Split["split at __"]
    Split --> Server["server=github"]
    Split --> Tool["tool=search_repositories"]
    Server --> Binding["binding from last Tools() discovery"]
    Tool --> Binding
    Binding --> Run["call MCP server tool"]
```

Модель не передаёт имя server отдельным полем. Она выбирает функцию
`server__tool`, а приложение находит binding, созданный на этапе discovery.
Если binding отсутствует или tool не allowlisted, модель получает tool result с
ошибкой, а не прямой доступ к серверу.

### Policy gate

Перед реальным `call_tool` выполняется локальная policy проверка.

| Поле | Значения | Что делает |
| --- | --- | --- |
| `approval` | `auto`, `ask`, `deny` | `auto` выполняется; `ask` пока блокируется как требующий явного подтверждения; `deny` скрывает или запрещает tool |
| `permission` | `read`, `browser`, `write` | классифицирует риск tool |
| `path_prefixes` | список путей | обязателен для `write`; ограничивает целевой путь |

```mermaid
flowchart TD
    Call["Tool call"] --> Approval{"approval"}
    Approval -->|deny| Deny["blocked"]
    Approval -->|ask| Ask["blocked: requires explicit approval"]
    Approval -->|auto| Permission{"permission"}
    Permission -->|read| Run["run tool"]
    Permission -->|browser| Run
    Permission -->|write| Path{"path inside allowed prefixes?"}
    Path -->|yes| Run
    Path -->|no| Block["blocked: mcp_write_path_denied"]
```

Для write tools приложение ищет path-like argument (`path`, `file`, `filename`
и похожие поля) и проверяет, что путь остаётся внутри разрешённых префиксов.
Поэтому filesystem MCP может сохранить `.data/reports/mcp-report.md`, но не
может писать произвольные файлы репозитория, если это не разрешено policy.

### Длинный flow через несколько серверов

MCP orchestration работает как один обычный запрос, который приводит к цепочке
вызовов на разных MCP-серверах.

```mermaid
sequenceDiagram
    participant U as Пользователь
    participant C as cw controller
    participant L as LLM
    participant G as GitHub MCP
    participant D as Context7 MCP
    participant B as Playwright MCP
    participant F as filesystem MCP
    participant A as Audit

    U->>C: Собери отчет через несколько MCP servers
    C->>L: prompt + allowlisted MCP tools
    L->>C: github__search_repositories
    C->>G: search_repositories
    G-->>C: repositories
    C->>A: ordinal=1 server=github tool=search_repositories
    C->>L: tool result
    L->>C: context7__resolve-library-id
    C->>D: resolve-library-id
    D-->>C: library id
    C->>A: ordinal=2 server=context7 tool=resolve-library-id
    L->>C: context7__get-library-docs
    C->>D: get-library-docs
    D-->>C: docs
    C->>A: ordinal=3 server=context7 tool=get-library-docs
    L->>C: playwright__browser_navigate
    C->>B: browser_navigate
    B-->>C: page loaded
    C->>A: ordinal=4 server=playwright tool=browser_navigate
    L->>C: playwright__browser_snapshot
    C->>B: browser_snapshot
    B-->>C: snapshot
    C->>A: ordinal=5 server=playwright tool=browser_snapshot
    L->>C: filesystem__write_file
    C->>F: write_file .data/reports/mcp-report.md
    F-->>C: saved
    C->>A: ordinal=6 server=filesystem tool=write_file
    C->>L: all tool results
    L-->>U: final answer with file path and call order
```

Каждый call/result попадает в `process_audit.jsonl`. В TUI эти события видны как
цветные `mcp` события, а в следующих запросах same-session MCP audit evidence
добавляется в prompt как trusted context. Это позволяет спросить после flow:
`какие MCP tools ты использовал?` - и модель отвечает по audit evidence, а не по
догадке.

### Что видит пользователь

`/mcp` показывает компактный список серверов и разрешённых tools:

```text
mcp servers:
  github       enabled  stdio  cmd=github-mcp-server args=4
    search_repositories      read    auto
  context7     enabled  stdio  cmd=npx args=2
    resolve-library-id       read    auto
    get-library-docs         read    auto
  playwright   enabled  stdio  cmd=npx args=6
    browser_navigate         browser auto
    browser_snapshot         browser auto
  filesystem   enabled  stdio  cmd=npx args=3
    write_file               write   auto paths=.data/reports
help: /mcp connect | /mcp tools <server> | /mcp allow | /mcp call | /mcp remove
```

Это не подсказка модели, какие tools вызвать. Это user-facing состояние
подключений: какие серверы включены, какие tools allowlisted, какие permissions
и path gates активны.

## Запуск

Сборка локального бинарника:

```bash
mkdir -p .codingwriter/bin
scripts/build-cw.sh
export PATH="$PWD/.codingwriter/bin:$PATH"
cw --version
```

Версия берётся из файла `VERSION` в формате `x.y.z`. Перед заметными правками
увеличивайте `VERSION`, затем запускайте `scripts/build-cw.sh`: в бинарник
попадут SemVer, git commit и UTC build time.

Инициализация:

```bash
test -n "$OPENROUTER_API_KEY" && echo "OPENROUTER_API_KEY set"
cw init --model "google/gemini-3.1-flash-lite"
cw
```

## Проверка разработки

Основные команды:

```bash
go test ./...
go test ./internal/cli ./internal/process ./internal/tasks
git diff --check
```

Если `go test ./...` в песочнице не может открыть локальный порт для `httptest`, тесты провайдера нужно запускать вне песочницы с тем же кодом и теми же переменными окружения.

# День 32: автоматическое AI-ревью pull request

## Результат

Один production-контур получает реальный GitHub pull request, собирает metadata,
список изменённых файлов и unified diff, добавляет RAG-контекст из документации и
кода текущего repository checkout, вызывает настроенную LLM и возвращает Markdown
ревью. GitHub Actions публикует это ревью в PR. Команда `/review` в настоящем
`cw` TUI вызывает тот же Go-код и показывает provenance входных данных.

## Контракт задания

- Action запускается для PR в `main` на `opened`, `synchronize`, `reopened`,
  `ready_for_review`; внешний PR требует maintainer label `ai-review`.
- В модель попадают реальные PR metadata, changed files и bounded unified diff.
- RAG обязан вернуть обе группы: project documentation и repository code.
- Итог всегда содержит разделы `Потенциальные баги`, `Архитектурные проблемы`,
  `Рекомендации`; пустая категория явно пишет, что доказанных замечаний нет.
- Повторный запуск обновляет один bot comment по стабильному marker, а не создаёт
  дубликаты.
- Acceptance проходит только через реальный `cw` TUI на реальном GitHub PR,
  реальном workspace/RAG corpus и live LLM. Fake provider и fixtures не являются
  доказательством Day 32.

## Архитектура

```mermaid
flowchart LR
    PR["GitHub PR event"] --> WF["pull_request_target workflow"]
    TUI["cw TUI /review PR"] --> CLI["shared review entrypoint"]
    WF --> CLI
    CLI --> GH["GitHub REST: metadata + files + diff"]
    CLI --> RAG["Workspace RAG: docs + code"]
    GH --> Prompt["bounded, redacted review payload"]
    RAG --> Prompt
    Prompt --> LLM["configured live LLM"]
    LLM --> Schema["strict JSON schema validation"]
    Schema --> MD["canonical Markdown review"]
    MD --> TUI
    MD --> Comment["idempotent PR comment"]
    MD --> Summary["Actions job summary"]
```

Новые границы ответственности:

- `internal/review`: GitHub REST client, PR limits, RAG context, LLM review
  contract, Markdown renderer и idempotent publisher.
- `internal/cli`: Cobra command `cw review pr` и TUI slash adapter `/review`.
- `.github/workflows/ai-pr-review.yml`: безопасный event/permissions/setup.
- `scripts/day32-tui-driver.sh`: только ввод реального acceptance-сценария в уже
  открытый `cw` TUI; он не подменяет продуктовый путь.

## Входные данные и пределы

Production request содержит:

- repository `owner/name`, PR number и URL;
- title/body/state, base SHA, head SHA;
- changed files: path, status, additions, deletions;
- unified diff;
- RAG chunks: source path, section, line range, score и text.

PR content недоверенный. Он никогда не превращается в shell argument, workflow
script или исполняемый файл. Размер diff, число файлов, число RAG chunks и длина
LLM result ограничены. Truncation явно показывается в TUI/comment; частичное ревью
не маскируется под полное. До LLM serialized payload разбирается как JSON tree:
secret-like значения редактируются во всех string values и map keys, включая
будущие поля структур. Key collisions, typed rehydrate mismatch или остаточный
secret detector finding останавливают отправку fail-closed. Локальная validation
использует тот же sanitized typed snapshot, поэтому redacted path остаётся
проверяемым evidence.

## RAG: документация и код

Retriever переиспользует `internal/rag`:

1. Если для текущего workspace есть свежий persisted structural index, поиск
   использует его; доступный `bge-m3` даёт semantic mode, недоступный embedder —
   существующий lexical fallback.
2. Если index отсутствует или stale (обычный GitHub runner), `ScanWorkspace` и
   `StructuralChunks` строят bounded in-memory corpus из trusted base checkout.
3. Результаты разделяются на documentation (`README`, `docs/*.md`, config/docs)
   и code. Каждая группа имеет собственный лимит и provenance.
4. Changed diff остаётся отдельным первичным evidence. RAG нужен для правил,
   архитектуры и surrounding code; он не заменяет diff.
5. Target repository обязан совпадать с `remote.origin.url` текущего workspace;
   смешивать diff одного repo с RAG corpus другого repo запрещено.

## LLM output contract

LLM возвращает strict JSON:

```json
{
  "summary": "краткая оценка изменения",
  "potential_bugs": [
    {
      "severity": "high|medium|low",
      "title": "что сломается",
      "path": "repo/relative/path",
      "line": 42,
      "evidence": "конкретное доказательство из diff/RAG",
      "impact": "последствие",
      "recommendation": "исправление"
    }
  ],
  "architecture_problems": [],
  "recommendations": []
}
```

Локальная проверка контролирует только форму, enum, размеры и безопасные пути.
Unsupported path при `line=0` объективно нормализуется в пустой repository-wide
path. Непустой path обязан точно совпадать с changed file или переданным sanitized
RAG source; положительный line — с changed-file diff hunk или line range этого
RAG source.
Смысл замечаний генерирует LLM; keyword/regex не принимают semantic decisions.

## Security GitHub Actions

Workflow использует `pull_request_target`, потому что review требует repository
secret для live LLM и write token для comment. При этом:

- checkout остаётся на trusted base/default branch;
- head/merge commit PR не checkout-ится, не скачивается как executable artifact и
  никогда не запускается;
- PR diff читается только как bounded data через GitHub REST;
- permissions: только `contents: read`, `pull-requests: write`;
- untrusted title/body/branch/path не вставляются в `run:` shell text;
- workflow commands отключаются случайным `stop-commands` token на время запуска
  `cw`, а untrusted stdout не попадает в Actions log;
- Markdown-ссылки/mentions из PR и LLM нейтрализуются перед bot comment;
- автоматический paid call разрешён для `OWNER`/`MEMBER`/`COLLABORATOR`, а для
  outsider/fork — только после label `ai-review`;
- trigger ограничен base branch `main`, которая и является trusted RAG checkout;
- metadata/files/diff принимаются только как один стабильный base/head revision;
- перед comment mutation и сразу после неё base/head проверяются повторно;
- concurrency отменяет устаревшее ревью той же PR.

Это соответствует рекомендациям GitHub по
[`pull_request_target`](https://docs.github.com/en/actions/reference/security/securely-using-pull_request_target),
[`GITHUB_TOKEN` permissions](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#permissions)
и защите от
[`script injections`](https://docs.github.com/en/actions/concepts/security/script-injections).

## Setup repository

1. Добавить repository Actions secret `OPENROUTER_API_KEY`.
2. При необходимости изменить model в workflow; default —
   `google/gemini-3.1-flash-lite`.
3. Workflow начинает работать после попадания файла в default branch.
4. Для внешнего PR maintainer добавляет label `ai-review`; trusted authors
   запускаются автоматически.
5. Новый commit в PR обновляет существующий `Coding Writer AI Review` comment.

## План реализации

- [x] GitHub client: metadata, paginated files, diff, limits, redaction.
- [x] RAG retriever: persisted index + fresh workspace fallback, docs + code.
- [x] LLM strict contract, validation и Markdown rendering.
- [x] Idempotent PR comment publisher.
- [x] `cw review pr` и `/review <number|URL>` через общий runner.
- [x] PR-triggered workflow и job summary.
- [x] TUI-first driver, visible provenance и live acceptance evidence.
- [x] Version bump, build, self-review, `/evolve` dry-run.

## Remote acceptance через GitHub

После публикации workflow в `main` проверка идёт на отдельном ready PR с
реальными GitHub events и repository secret:

1. Event `opened` должен запустить `Coding Writer AI PR Review`.
2. Job summary и единственный bot comment должны содержать PR provenance,
   changed files, diff, docs/code RAG sources и три обязательных review-раздела.
3. Новый commit в том же PR должен запустить event `synchronize`.
4. Второй run обязан обновить comment с тем же GitHub comment ID, а не создать
   дубликат; head SHA и generated timestamp должны измениться.
5. После merge локальный `main` синхронизируется с `origin/main`, `cw`
   пересобирается и полный TUI acceptance повторяется на опубликованном snapshot.

Первый remote proof (`opened`):

- PR: `https://github.com/nikbrik/coding_writer/pull/3`;
- run: `https://github.com/nikbrik/coding_writer/actions/runs/29576517180` — success;
- managed comment: `https://github.com/nikbrik/coding_writer/pull/3#issuecomment-5002697048`;
- comment ID: `5002697048`, head SHA: `919d1025a28d935c3c5a2539c7509a0a06b5eb93`.

## Реальный acceptance через TUI

Используется существующий реальный PR:
`https://github.com/nikbrik/coding_writer/pull/1` — 20 changed files,
2301 additions, 151 deletions.

Подготовка:

```bash
cd /Users/nikita/code/coding_writer
export PATH="$PWD/.codingwriter/bin:$PATH"
export ASSISTANT_MODEL="google/gemini-3.1-flash-lite"
export CODINGWRITER_TUI_ALT_SCREEN=0
export CODINGWRITER_TUI_MOUSE=0
unset ASSISTANT_PROVIDER ASSISTANT_LLM_VALIDATION
test -n "$OPENROUTER_API_KEY" && echo "OPENROUTER_API_KEY set"
cw --storage-dir "$PWD/.codingwriter" --tui
```

Внутри одного `cw` TUI:

```text
/rag status
/rag index
/review https://github.com/nikbrik/coding_writer/pull/1
```

Visible proof:

- repository/PR URL, base/head SHA;
- `changed_files=20`, additions/deletions и реальные file paths;
- diff bytes/truncated;
- RAG mode, corpus/chunk counts, отдельные docs/code sources;
- live provider/model;
- три обязательных раздела review;
- отсутствие `fake/model`, fixture или CLI-only acceptance.

Acceptance artifacts сохраняются вне Git: raw TUI transcript и очищенный текст
в `.assistant/day32-live/`, чтобы не коммитить пользовательские runtime данные.

Финальный live run: `.assistant/day32-live/acceptance-proof3/acceptance.txt` =
`status=pass`. Paged TUI transcript подтверждает PR `#1`, `20/20` file records,
diff `111616 bytes`, fresh semantic RAG `289 documents / 3866 structural chunks`,
provider `openrouter`, model `google/gemini-3.1-flash-lite`, все три review-раздела
и `prompt attempts: 1`.

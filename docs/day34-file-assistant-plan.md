# День 34. Ассистент для работы с файлами

`cw` принимает цель, а не перечень файлов. На execution он сам подключает
встроенный project MCP и использует `read_file`, `search_project`, `git_diff`,
а для изменений — `stage_file_change`.

`stage_file_change` ничего не пишет. Успешные предложения одного ответа
собираются в persisted PatchSet. TUI восстанавливает pending PatchSet после
restart, показывает полный unified diff в панели Files и ждёт явный Apply или
Reject. Только Apply меняет workspace и создаёт application-issued evidence с
точными путями файлов. Эти пути обязаны совпасть со следующим
`changed_artifacts`; staging не считается выполнением.

## Два воспроизводимых сценария

1. Найти все использования `ProjectToolOutputLimit` в `internal`, прочитать все
   три найденных файла и создать
   `docs/day34-project-tools-map.md` с ролями и тестовым покрытием.
2. Прочитать README, код project tools и созданную карту, затем обновить только
   `README.md` по фактическим schemas, включая `start_line`, `max_results`,
   `scope`, обязательный `if_sha256` и `workspace_written=false`.

Оба сценария задаются на уровне цели. Пользователь не просит открыть конкретный
исходник; ассистент сам выбирает search/read calls. Детерминированная версия
обоих сценариев находится в `TestDay34TwoGoalLevelFileScenarios`:

```bash
go test -count=1 ./internal/mcp ./internal/workspace ./internal/patchset
```

## Реальный TUI-прогон

> Важно: этот acceptance передаёт выбранные ассистентом фрагменты файлов и
> project metadata внешнему OpenRouter API. Запускайте его только для workspace,
> содержимое которого разрешено отправлять этому провайдеру.

Сначала соберите текущий `cw` и создайте чистый detached worktree. После
публикации Day 34 `HEAD` должен содержать эту реализацию.

```bash
cd /Users/nikita/code/coding_writer
scripts/build-cw.sh
export DAY34_CW="$PWD/.codingwriter/bin/cw"
export DAY34_RUN_ROOT="$(mktemp -d /tmp/coding-writer-day34.XXXXXX)"
export DAY34_WORKTREE="$DAY34_RUN_ROOT/worktree"
export DAY34_STORAGE="$DAY34_RUN_ROOT/storage"
export DAY34_EVIDENCE="$DAY34_RUN_ROOT/evidence"
export DAY34_SESSION="day34-files-$(date +%s)"
git worktree add --detach "$DAY34_WORKTREE" HEAD
mkdir -p "$DAY34_STORAGE" "$DAY34_EVIDENCE"
```

В первом терминале запустите видимый TUI:

```bash
: "${OPENROUTER_API_KEY:?export a real OpenRouter key first}"
export OPENROUTER_API_KEY
export ASSISTANT_STORAGE_DIR="$DAY34_STORAGE"
export ASSISTANT_MODEL="google/gemini-3.1-flash-lite"
export CODINGWRITER_TUI_ALT_SCREEN=0 CODINGWRITER_TUI_MOUSE=0
export COLORTERM=truecolor CLICOLOR=1 CLICOLOR_FORCE=1
tmux -2 new-session -d -s "$DAY34_SESSION" -x 180 -y 55 \
  -E \
  -e "OPENROUTER_API_KEY=$OPENROUTER_API_KEY" \
  -e "ASSISTANT_STORAGE_DIR=$ASSISTANT_STORAGE_DIR" \
  -e "ASSISTANT_MODEL=$ASSISTANT_MODEL" \
  -e "CODINGWRITER_TUI_ALT_SCREEN=$CODINGWRITER_TUI_ALT_SCREEN" \
  -e "CODINGWRITER_TUI_MOUSE=$CODINGWRITER_TUI_MOUSE" \
  -e "COLORTERM=$COLORTERM" -e "CLICOLOR=$CLICOLOR" \
  -e "CLICOLOR_FORCE=$CLICOLOR_FORCE" \
  -c "$DAY34_WORKTREE" \
  /usr/bin/env -u ASSISTANT_PROVIDER -u ASSISTANT_FAKE_PROVIDER \
    -u ASSISTANT_LLM_VALIDATION -u NO_COLOR -u ASSISTANT_NO_COLOR \
    "$DAY34_CW" --tui
tmux attach -t "$DAY34_SESSION"
```

`new-session -E -e` передаёт точные значения в новую session даже при уже
запущенном tmux server. Запрещённые fake/no-color переменные удаляются до
`exec`; environment уже запущенного процесса не меняется через
`tmux set-environment`.

Во втором терминале запустите driver:

```bash
scripts/day34-tui-driver.sh \
  --target "$DAY34_SESSION" \
  --workspace "$DAY34_WORKTREE" \
  --storage-dir "$DAY34_STORAGE" \
  --out "$DAY34_EVIDENCE" \
  --auto
```

Каждый запуск использует новые storage/evidence/worktree. До первой задачи
storage не должен содержать task/config/audit/evidence state; допустим только
служебный lifecycle lock, созданный текущим TUI. Evidence должен быть пустым.
Каталоги не пересекаются друг с другом или с worktree. Driver также проверяет
detached HEAD, build commit, точный executable и SHA-256 запущенного `cw`, его
PID/start time, version/model/storage и неизменность этой process identity перед
каждым `tmux send-keys`. Pane создаётся размером 180x55, потому что полный
scroll панели Files требует не менее 140x35.

Если workspace — отдельный Git repository, а не worktree этого checkout,
передайте его точный commit через `--expected-head <SHA>`. Нестандартный binary
задаётся через `--cw <absolute-path>`; path и hash должны совпасть с foreground
процессом в pane.

Driver отправляет ровно две goal-level задачи, ждёт видимые `Approve plan` и
`Apply patch`, сохраняет все страницы Files и только затем нажимает Enter. Он
не использует fixed sleep как доказательство готовности: переходы проверяются
по TUI markers, persisted task state и новым audit events.

Успешный прогон заканчивается строкой `DAY34_TUI_PASS` и проверяет:

- live model — `google/gemini-3.1-flash-lite`, не fake provider;
- ровно два applied PatchSet, два `workspace_patch_applied` audit event и два
  durable `workspace_patch` evidence record;
- первый task вызывает `search_project`, читает точные файлы
  `internal/mcp/project_server.go`, `internal/mcp/project_server_test.go` и
  `internal/workspace/workspace_test.go`, а карта содержит все три пути;
- второй task читает `README.md`, созданную карту и
  `internal/mcp/project_server.go`, затем добавляет в `README.md` контракт
  `read_file`, `search_project`, `git_diff`, `stage_file_change`, ключевые поля
  schema и явное подтверждение, что staging не пишет workspace;
- каждый tool result, PatchSet, Apply event и durable evidence record привязан к
  точным task ID, PatchSet ID и пути; два сценария получают разные task ID;
- changed files — только `README.md` и
  `docs/day34-project-tools-map.md`;
- `git diff --check` и пустой Git index.

Evidence bundle содержит `preflight.txt`, `tui-transcript.txt`, ANSI transcript,
`files-goal-1-map.txt`, `files-goal-2-readme.txt`, `process-audit.jsonl`, копии
`patchsets/*.json`, `trusted-evidence/*.json`, `final.diff` и итоговый
`acceptance.txt`.

## Точный внешний blocker

Если live-прогон нельзя начать из-за отсутствия разрешения на отправку project
content во внешний API, credential, сети или доступности модели, fake provider
не считается заменой. До отправки первой goal-level задачи сохраните в свежем
evidence-каталоге `external-blocker.txt`:

```text
status=blocked_external_approval
model=google/gemini-3.1-flash-lite
workspace=<absolute clean detached workspace>
storage_dir=<absolute fresh storage>
no_repository_content_sent=true
blocked_at=driver_start_before_first_goal
reason=<exact external error or missing approval>
recovery=<exact rerun action>
```

Такой файл доказывает только blocker, не успешную приёмку, и не должен
сопровождаться строкой `DAY34_TUI_PASS`.

## Reject, conflict и restart

- Reject переводит PatchSet в `rejected`, очищает pending state и не меняет
  workspace. Цель можно повторить.
- Если исходный SHA изменился после preview, Apply возвращает conflict до
  записи. Если ошибка возникла во время multi-file install, уже начатые
  изменения откатываются. Ассистент должен заново прочитать файлы и создать
  новый PatchSet.
- Если TUI закрыт до решения, повторный запуск `cw --tui` с теми же worktree и
  `ASSISTANT_STORAGE_DIR` восстанавливает diff и Apply/Reject. Evidence
  успешного Apply привязано к task и остаётся валидным в новом TUI session.

Ограничения: максимум 20 файлов и 1 MiB нового текста; файл для чтения не более
512 KiB; поиск возвращает не более 100 совпадений. `read_file` отклоняет
secret-like и binary content; `search_project` редактирует secret-like фрагменты
совпавших строк и помечает неполный результат при непрочитанном файле. Запрещены
абсолютные/encoded пути, traversal, symlink,
`.git`, `.codingwriter`, `.assistant` и операции delete/rename/chmod.

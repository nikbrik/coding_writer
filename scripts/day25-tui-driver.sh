#!/usr/bin/env bash
set -euo pipefail

TARGET="${DAY25_TMUX_TARGET:-day25-rag-memory}"
MODEL="${DAY25_MODEL:-google/gemini-3.1-flash-lite}"
BASE_URL="${DAY25_OPENROUTER_BASE_URL:-}"
AUTO="0"
QUICK="0"
FIND_CW="0"
FORCE_TARGET="0"
LIST_TARGETS="0"
START_CW="0"
RUN_SETUP="0"
ANSWER_WAIT="75"
COMMAND_WAIT="4"
SETUP_WAIT="360"
LINE_HOLD="0.6"

usage() {
  cat <<'EOF'
Usage: scripts/day25-tui-driver.sh [options]

Types the Day 25 RAG + task-memory demo into a real cw TUI tmux pane.

Options:
  --target TARGET      tmux target pane/session/window. Default: day25-rag-memory
  --start-cw           start cw in the target pane before typing demo commands
  --find-cw            target the first tmux pane whose current command is cw
  --list-targets       print tmux panes and exit
  --force-target       send keys even if target is not a cw pane
  --quick              run 6 steps per scenario instead of the full 12-13
  --setup              run /rag setup before /rag on
  --auto               do not pause for Enter; use fixed waits
  --answer-wait SEC    wait after chat questions in --auto mode. Default: 75
  --command-wait SEC   wait after slash commands in --auto mode. Default: 4
  --setup-wait SEC     wait after /rag setup in --auto mode. Default: 360
  --line-hold SEC      keep typed line visible before Enter. Default: 0.6
  -h, --help           show this help

Setup for the terminal that will be recorded:
  tmux -2 new-session -s day25-rag-memory
  cd /Users/nikita/code/coding_writer
  scripts/build-cw.sh
  export PATH="$PWD/.codingwriter/bin:$PATH"
  export TERM=tmux-256color
  export DAY25_MODEL="google/gemini-3.1-flash-lite"
  export ASSISTANT_MODEL="$DAY25_MODEL"
  # Optional local proof without external data disclosure, if a local chat model
  # is already available:
  # export DAY25_MODEL="<local-chat-model>"
  # export DAY25_OPENROUTER_BASE_URL="http://127.0.0.1:11434/v1"
  # export OPENROUTER_API_KEY="ollama-local"
  export ASSISTANT_LLM_VALIDATION=1
  export CODINGWRITER_TUI_ALT_SCREEN=0
  export CODINGWRITER_TUI_MOUSE=0
  export COLORTERM=truecolor
  export CLICOLOR_FORCE=1
  # This default model uses the configured OpenRouter-compatible provider.
  # It may send retrieved workspace context to the provider.
  unset ASSISTANT_PROVIDER
  unset NO_COLOR
  unset ASSISTANT_NO_COLOR
  cw --tui

Then run from another terminal:
  scripts/day25-tui-driver.sh --target day25-rag-memory
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --target) TARGET="${2:-}"; shift 2 ;;
    --find-cw) FIND_CW="1"; shift ;;
    --start-cw) START_CW="1"; shift ;;
    --list-targets) LIST_TARGETS="1"; shift ;;
    --force-target) FORCE_TARGET="1"; shift ;;
    --quick) QUICK="1"; shift ;;
    --setup) RUN_SETUP="1"; shift ;;
    --auto) AUTO="1"; shift ;;
    --answer-wait) ANSWER_WAIT="${2:-}"; shift 2 ;;
    --command-wait) COMMAND_WAIT="${2:-}"; shift 2 ;;
    --setup-wait) SETUP_WAIT="${2:-}"; shift 2 ;;
    --line-hold) LINE_HOLD="${2:-}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if ! command -v tmux >/dev/null 2>&1; then
  echo "tmux is required" >&2
  exit 2
fi

list_targets() {
  if ! tmux list-panes -a -F '#{pane_id}	#{session_name}:#{window_index}.#{pane_index}	#{pane_current_command}	#{pane_current_path}' >/dev/null 2>&1; then
    echo "no tmux server or no tmux panes found" >&2
    return 1
  fi
  printf '%-8s %-18s %-18s %s\n' "pane" "target" "command" "path"
  tmux list-panes -a -F '#{pane_id}	#{session_name}:#{window_index}.#{pane_index}	#{pane_current_command}	#{pane_current_path}' |
    while IFS=$'\t' read -r pane label command path; do
      printf '%-8s %-18s %-18s %s\n' "$pane" "$label" "$command" "$path"
    done
}

find_cw_target() {
  local pane label command path
  while IFS=$'\t' read -r pane label command path; do
    case "$command" in
      cw|codingwriter) printf '%s\n' "$pane"; return 0 ;;
    esac
  done < <(tmux list-panes -a -F '#{pane_id}	#{session_name}:#{window_index}.#{pane_index}	#{pane_current_command}	#{pane_current_path}')
  return 1
}

if [[ "$LIST_TARGETS" == "1" ]]; then
  list_targets
  exit 0
fi

if [[ "$FIND_CW" == "1" ]]; then
  if ! TARGET="$(find_cw_target)"; then
    echo "No tmux pane running cw was found." >&2
    list_targets >&2 || true
    exit 2
  fi
fi

if ! TARGET_PANE="$(tmux display-message -p -t "$TARGET" '#{pane_id}' 2>/dev/null)"; then
  echo "tmux target not found: $TARGET" >&2
  echo "Run scripts/day25-tui-driver.sh --list-targets to inspect panes." >&2
  exit 2
fi

TARGET_LABEL="$(tmux display-message -p -t "$TARGET_PANE" '#{session_name}:#{window_index}.#{pane_index}')"
TARGET_COMMAND="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_command}')"
TARGET_PATH="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_path}')"

send_line() {
  local line="$1"
  printf '\n-> %s\n' "$line"
  tmux send-keys -t "$TARGET_PANE" -l "$line"
  sleep "$LINE_HOLD"
  tmux send-keys -t "$TARGET_PANE" Enter
}

pause_for() {
  local label="$1"
  local seconds="$2"
  if [[ "$AUTO" == "1" ]]; then
    case "$label" in
      Verify\ answer/*|Verify\ answer*|*answer/task*)
        wait_for_idle "$seconds"
        return
        ;;
    esac
    sleep "$seconds"
    return
  fi
  printf '\n%s\n' "$label"
  read -r -p "Press Enter in this driver terminal to continue..." _
}

wait_for_idle() {
  local max_seconds="$1"
  local elapsed=0
  local pane_text
  while (( elapsed < max_seconds )); do
    pane_text="$(tmux capture-pane -pt "$TARGET_PANE" -S -80 2>/dev/null || true)"
    if [[ "$pane_text" == *"> Type the next step"* && "$pane_text" != *"LLM отвечает"* && "$pane_text" != *"ждём ответ"* ]]; then
      return
    fi
    sleep 2
    elapsed=$((elapsed + 2))
  done
  echo "timed out waiting for TUI idle after ${max_seconds}s" >&2
  return 1
}

audit_accepted_count() {
  local storage_dir="${ASSISTANT_STORAGE_DIR:-}"
  if [[ -z "$storage_dir" || ! -f "$storage_dir/process_audit.jsonl" ]]; then
    echo 0
    return
  fi
  python3 - "$storage_dir/process_audit.jsonl" <<'PY'
import json, sys
count = 0
try:
    with open(sys.argv[1], "r", encoding="utf-8") as f:
        for line in f:
            try:
                if json.loads(line).get("decision") == "accepted":
                    count += 1
            except Exception:
                pass
except FileNotFoundError:
    pass
print(count)
PY
}

short_term_assistant_count() {
  local storage_dir="${ASSISTANT_STORAGE_DIR:-}"
  if [[ -z "$storage_dir" || ! -d "$storage_dir/sessions" ]]; then
    echo 0
    return
  fi
  python3 - "$storage_dir" <<'PY'
import glob, json, os, sys
count = 0
for path in glob.glob(os.path.join(sys.argv[1], "sessions", "*", "short_term.jsonl")):
    try:
        with open(path, "r", encoding="utf-8") as f:
            for line in f:
                try:
                    if json.loads(line).get("kind") == "history_assistant":
                        count += 1
                except Exception:
                    pass
    except FileNotFoundError:
        pass
print(count)
PY
}

current_task_value() {
  local field="$1"
  local storage_dir="${ASSISTANT_STORAGE_DIR:-}"
  if [[ -z "$storage_dir" || ! -f "$storage_dir/tasks/current.json" ]]; then
    return
  fi
  python3 - "$storage_dir/tasks/current.json" "$field" <<'PY'
import json, sys
try:
    data = json.load(open(sys.argv[1], "r", encoding="utf-8"))
except Exception:
    data = {}
value = data
for part in sys.argv[2].split("."):
    if isinstance(value, dict):
        value = value.get(part, "")
    else:
        value = ""
print(value if value is not None else "")
PY
}

wait_for_accepted_after() {
  local before="$1"
  local max_seconds="$2"
  local elapsed=0
  local current
  while (( elapsed < max_seconds )); do
    current="$(audit_accepted_count)"
    if (( current > before )); then
      wait_for_idle 60
      return
    fi
    sleep 2
    elapsed=$((elapsed + 2))
  done
  echo "timed out waiting for accepted exchange after ${max_seconds}s; before=${before} current=${current:-}" >&2
  return 1
}

wait_for_assistant_turn_after() {
  local before="$1"
  local max_seconds="$2"
  local elapsed=0
  local current
  while (( elapsed < max_seconds )); do
    current="$(short_term_assistant_count)"
    if (( current > before )); then
      wait_for_idle 60
      return
    fi
    sleep 2
    elapsed=$((elapsed + 2))
  done
  echo "timed out waiting for persisted assistant turn after ${max_seconds}s; before=${before} current=${current:-}" >&2
  return 1
}

wait_for_current_title() {
  local expected="$1"
  local max_seconds="$2"
  local elapsed=0
  local current
  while (( elapsed < max_seconds )); do
    current="$(current_task_value title)"
    if [[ "$current" == "$expected" ]]; then
      wait_for_idle 60
      return
    fi
    sleep 1
    elapsed=$((elapsed + 1))
  done
  echo "timed out waiting for current task title: expected=${expected}; got=${current:-}" >&2
  return 1
}

wait_for_current_status() {
  local expected="$1"
  local max_seconds="$2"
  local elapsed=0
  local current
  while (( elapsed < max_seconds )); do
    current="$(current_task_value status)"
    if [[ "$current" == "$expected" ]]; then
      wait_for_idle 60
      return
    fi
    sleep 1
    elapsed=$((elapsed + 1))
  done
  echo "timed out waiting for current task status: expected=${expected}; got=${current:-}" >&2
  return 1
}

wait_after_item() {
  local item="$1"
  local before="$2"
  if [[ "$AUTO" != "1" ]]; then
    pause_for "Verify answer/task output keeps goal, RAG sources, exact quotes, and Task memory visible." "$ANSWER_WAIT"
    return
  fi
  case "$item" in
    "/task start "*)
      wait_for_current_title "${item#"/task start "}" "$ANSWER_WAIT"
      ;;
    "/task pause")
      wait_for_current_status "paused" "$ANSWER_WAIT"
      ;;
    "/task resume")
      wait_for_current_status "active" "$ANSWER_WAIT"
      ;;
    "/task current"|"/task status"|"/task list")
      wait_for_idle "$ANSWER_WAIT"
      ;;
    /*)
      wait_for_idle "$COMMAND_WAIT"
      ;;
    *)
      wait_for_assistant_turn_after "$before" "$ANSWER_WAIT"
      sleep "$COMMAND_WAIT"
      wait_for_idle "$COMMAND_WAIT"
      ;;
  esac
}

start_cw_in_target() {
  local cw_command="cw --model \"$MODEL\" --tui"
  if [[ -n "$BASE_URL" ]]; then
    cw_command="cw --openrouter-base-url \"$BASE_URL\" --trust-openrouter-base-url --model \"$MODEL\" --tui"
  fi
  local setup_lines=(
    "cd /Users/nikita/code/coding_writer"
    'export PATH="$PWD/.codingwriter/bin:$PATH"'
    "export TERM=tmux-256color"
    "export ASSISTANT_MODEL=\"$MODEL\""
    "$(if [[ -n "$BASE_URL" ]]; then printf 'export DAY25_OPENROUTER_BASE_URL="%s"' "$BASE_URL"; else printf 'unset DAY25_OPENROUTER_BASE_URL'; fi)"
    "$(if [[ -n "$BASE_URL" ]]; then printf 'export OPENROUTER_API_KEY="${OPENROUTER_API_KEY:-ollama-local}"'; else printf ': keep OPENROUTER_API_KEY from environment'; fi)"
    "$(if [[ -n "${ASSISTANT_STORAGE_DIR:-}" ]]; then printf 'export ASSISTANT_STORAGE_DIR="%s"' "$ASSISTANT_STORAGE_DIR"; else printf 'unset ASSISTANT_STORAGE_DIR'; fi)"
    "export ASSISTANT_LLM_VALIDATION=1"
    "export CODINGWRITER_TUI_ALT_SCREEN=0"
    "export CODINGWRITER_TUI_MOUSE=0"
    "export COLORTERM=truecolor"
    "export CLICOLOR_FORCE=1"
    "unset ASSISTANT_PROVIDER"
    "unset NO_COLOR"
    "unset ASSISTANT_NO_COLOR"
    "$cw_command"
  )
  for line in "${setup_lines[@]}"; do
    send_line "$line"
    sleep "$COMMAND_WAIT"
  done
  for _ in {1..20}; do
    TARGET_COMMAND="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_command}')"
    case "$TARGET_COMMAND" in
      cw|codingwriter) return 0 ;;
    esac
    sleep 1
  done
  return 1
}

if [[ "$START_CW" == "1" ]]; then
  start_cw_in_target || {
    echo "cw did not appear in target pane after --start-cw" >&2
    exit 2
  }
fi

TARGET_COMMAND="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_command}')"
case "$TARGET_COMMAND" in
  cw|codingwriter) ;;
  *)
    if [[ "$FORCE_TARGET" != "1" ]]; then
      echo "Refusing to send demo input: target is not a cw TUI pane." >&2
      echo "Resolved target: $TARGET_PANE ($TARGET_LABEL), command=$TARGET_COMMAND, path=$TARGET_PATH" >&2
      exit 2
    fi
    ;;
esac

scenario_a=(
  "/task start Day 25 RAG memory scenario A: RAG contract in cw TUI"
  "Цель диалога: проверить, что mini-chat в cw TUI отвечает только с RAG-контекстом и всегда показывает источники."
  "Зафиксируй термин: Источники означают source, path, section, chunk_id и score."
  "Ограничение: если контекста недостаточно, отвечай 'не знаю' и проси уточнить."
  "Что делает /rag setup и почему это первый end-to-end путь?"
  "Чем /rag index отличается от /rag setup?"
  "Как normal chat получает RAG context перед model call?"
  "Как в RAG-блоке защищаются retrieved chunks от prompt injection?"
  "Где в TUI видно RAG Context и best_score?"
  "Какие поля источника должен вернуть ответ?"
  "Напомни цель и ограничения, которые я уже зафиксировал, и ответь с источниками."
  "/task current"
)

scenario_b=(
  "/task pause"
  "/task start Day 25 RAG memory scenario B: weak context and long dialogue"
  "Цель второго сценария: проверить, что слабый RAG-контекст не превращается в галлюцинацию."
  "Термин weak context: найденные chunks не подтверждают конкретный вопрос выше min_score."
  "Ограничение: не выдумывай источники и не делай fake quotes."
  "Что делает min_score в RAG search?"
  "Что происходит если LLM reranker упал?"
  "Как semantic grounding validator проверяет ответ против цитат?"
  "Какая политика деплоя у вымышленного сервиса ZephyrPayments в этом репозитории?"
  "Почему предыдущий ответ должен был сказать 'не знаю'?"
  "Какие ограничения я уже зафиксировал во втором сценарии?"
  "Сохрани цель диалога и продолжай отвечать с источниками."
  "/task current"
)

cat <<EOF
Day 25 TUI driver
requested target: $TARGET
resolved target: $TARGET_PANE ($TARGET_LABEL)
target command: $TARGET_COMMAND
target path: $TARGET_PATH
model: $MODEL
base_url: ${BASE_URL:-default}
mode: $(if [[ "$AUTO" == "1" ]]; then echo "auto"; else echo "guided"; fi)
scope: $(if [[ "$QUICK" == "1" ]]; then echo "quick"; else echo "two 10-15 message scenarios"; fi)

Record the tmux pane with cw TUI, not this driver terminal.
The recording must show RAG Context, answers with sources/quotes, and /task current with Task memory.
If MODEL/base_url points to an external provider, retrieved workspace context may be sent to that provider.
EOF

pause_for "Start recording now. Next step sends RAG setup/status commands." "$COMMAND_WAIT"

send_line "/rag status"
pause_for "Check current RAG status." "$COMMAND_WAIT"
if [[ "$RUN_SETUP" == "1" ]]; then
  send_line "/rag setup"
  pause_for "Wait for real RAG setup/model smoke/index completion." "$SETUP_WAIT"
fi
send_line "/rag on"
pause_for "Check RAG is enabled." "$COMMAND_WAIT"
send_line "/rag settings min-score 0.25"
pause_for "Check min_score is visible." "$COMMAND_WAIT"
send_line "/rag settings rerank off"
pause_for "Check rerank is disabled for local proof runs." "$COMMAND_WAIT"

run_items() {
  local items_name="$1"
  local limit
  eval "limit=\${#${items_name}[@]}"
  if [[ "$QUICK" == "1" && "$limit" -gt 6 ]]; then
    limit="6"
  fi
	  local item
	  for ((i = 0; i < limit; i++)); do
	    eval "item=\${${items_name}[$i]}"
	    before="$(short_term_assistant_count)"
	    send_line "$item"
	    wait_after_item "$item" "$before"
	  done
	}

run_items scenario_a
run_items scenario_b

cat <<'EOF'

Driver finished.

Manual checklist for the recording:
  [ ] Two scenarios have 10-15 visible messages each, unless --quick was used.
  [ ] Every RAG answer contains ## Ответ, ## Источники, ## Цитаты.
  [ ] Source lines include source, path, section, chunk_id, score.
  [ ] Quotes are exact retrieved chunk fragments.
  [ ] Weak-context question returns "не знаю" and no fake source/quote.
  [ ] /task current shows Task memory goal, clarifications, constraints, terms.
  [ ] Later answers remember the goal after many turns, not only short history.
EOF

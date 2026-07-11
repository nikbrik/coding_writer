#!/usr/bin/env bash
set -euo pipefail

TARGET="${DAY26_TMUX_TARGET:-day26-local-llm}"
MODEL="${DAY26_MODEL:-qwen3.5:9b}"
BASE_URL="${DAY26_OPENROUTER_BASE_URL:-http://127.0.0.1:11434/v1}"
STORAGE_DIR="${DAY26_STORAGE_DIR:-/private/tmp/cw-day26-local-llm-storage}"
AUTO="0"
START_CW="0"
FORCE_TARGET="0"
LIST_TARGETS="0"
FIND_CW="0"
ANSWER_WAIT="90"
COMMAND_WAIT="4"
LINE_HOLD="0.6"

usage() {
  cat <<'EOF'
Usage: scripts/day26-local-llm-driver.sh [options]

Types the Day 26 local LLM proof into a real cw TUI tmux pane.

Options:
  --target TARGET      tmux target pane/session/window. Default: day26-local-llm
  --start-cw           start cw in the target pane before typing demo prompts
  --find-cw            target the first tmux pane whose current command is cw
  --list-targets       print tmux panes and exit
  --force-target       send keys even if target is not a cw pane
  --auto               do not pause for Enter; use fixed waits and idle checks
  --answer-wait SEC    wait after chat questions in --auto mode. Default: 90
  --command-wait SEC   wait after slash commands in --auto mode. Default: 4
  --line-hold SEC      keep typed line visible before Enter. Default: 0.6
  -h, --help           show this help

Environment:
  DAY26_MODEL                 default qwen3.5:9b
  DAY26_OPENROUTER_BASE_URL   default http://127.0.0.1:11434/v1
  DAY26_STORAGE_DIR           default /private/tmp/cw-day26-local-llm-storage
  DAY26_TMUX_TARGET           default day26-local-llm
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --target) TARGET="${2:-}"; shift 2 ;;
    --start-cw) START_CW="1"; shift ;;
    --find-cw) FIND_CW="1"; shift ;;
    --list-targets) LIST_TARGETS="1"; shift ;;
    --force-target) FORCE_TARGET="1"; shift ;;
    --auto) AUTO="1"; shift ;;
    --answer-wait) ANSWER_WAIT="${2:-}"; shift 2 ;;
    --command-wait) COMMAND_WAIT="${2:-}"; shift 2 ;;
    --line-hold) LINE_HOLD="${2:-}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if ! command -v tmux >/dev/null 2>&1; then
  echo "tmux is required" >&2
  exit 2
fi

if ! command -v ollama >/dev/null 2>&1; then
  echo "ollama is required" >&2
  exit 2
fi

if ! ollama list | awk '{print $1}' | grep -Fxq "$MODEL"; then
  echo "model is not installed in Ollama: $MODEL" >&2
  echo "run: ollama pull $MODEL" >&2
  exit 2
fi

mkdir -p "$STORAGE_DIR"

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
  echo "Run scripts/day26-local-llm-driver.sh --list-targets to inspect panes." >&2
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

wait_for_idle() {
  local max_seconds="$1"
  local elapsed=0
  local pane_text
  while (( elapsed < max_seconds )); do
    pane_text="$(tmux capture-pane -pt "$TARGET_PANE" -S -80 2>/dev/null || true)"
    if { [[ "$pane_text" == *"Type a coding task"* ]] || [[ "$pane_text" == *"Type a task"* ]]; } &&
      [[ "$pane_text" != *"LLM отвечает"* ]] &&
      [[ "$pane_text" != *"ждём ответ"* ]]; then
      return
    fi
    sleep 2
    elapsed=$((elapsed + 2))
  done
  echo "timed out waiting for TUI idle after ${max_seconds}s" >&2
  return 1
}

pause_for() {
  local label="$1"
  local seconds="$2"
  if [[ "$AUTO" == "1" ]]; then
    wait_for_idle "$seconds" || sleep "$COMMAND_WAIT"
    return
  fi
  printf '\n%s\n' "$label"
  read -r -p "Press Enter in this driver terminal to continue..." _
}

start_cw_in_target() {
  local cw_command="cw --storage-dir \"$STORAGE_DIR\""
  local setup_lines=(
    "cd /Users/nikita/code/coding_writer"
    'export PATH="$PWD/.codingwriter/bin:$PATH"'
    "export TERM=tmux-256color"
    "export ASSISTANT_MODEL=\"$MODEL\""
    "export ASSISTANT_LLM_VALIDATION=off"
    "export CODINGWRITER_TUI_ALT_SCREEN=0"
    "export CODINGWRITER_TUI_MOUSE=0"
    "export COLORTERM=truecolor"
    "export CLICOLOR_FORCE=1"
    "unset ASSISTANT_PROVIDER"
    "unset OPENROUTER_API_KEY"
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

cat <<EOF
Day 26 local LLM driver
requested target: $TARGET
resolved target: $TARGET_PANE ($TARGET_LABEL)
target command: $TARGET_COMMAND
target path: $TARGET_PATH
model: $MODEL
base_url: $BASE_URL
storage_dir: $STORAGE_DIR
mode: $(if [[ "$AUTO" == "1" ]]; then echo "auto"; else echo "guided"; fi)

Record the tmux pane with cw TUI, not this driver terminal.
EOF

pause_for "Start recording now. Next step switches to local provider." "$COMMAND_WAIT"

send_line "/provider ollama"
pause_for "Check active provider is local Ollama." "$COMMAND_WAIT"

send_line "/model $MODEL"
pause_for "Check active model is local Ollama model." "$COMMAND_WAIT"

prompts=(
  "Простой запрос: ответь одним коротким предложением, что такое локальная LLM."
  "Средний запрос: дай 3 шага, как проверить, что локальная модель запущена и отвечает через HTTP API."
  "Сложный запрос: напиши маленькую Go-функцию IsPalindrome(s string) bool без учета регистра и пробелов, затем кратко объясни два edge case."
)

for prompt in "${prompts[@]}"; do
  send_line "$prompt"
  pause_for "Verify the local model answered this request." "$ANSWER_WAIT"
done

cat <<EOF

Driver finished.

Run after the demo:
  ollama ps

Manual checklist:
  [ ] cw header/status shows model=$MODEL
  [ ] local provider disclosure references $BASE_URL
  [ ] three assistant answers are visible
  [ ] ollama ps shows $MODEL loaded after the requests
  [ ] no cloud model was used
EOF

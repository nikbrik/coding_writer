#!/usr/bin/env bash
set -euo pipefail

TARGET="${DAY31_TMUX_TARGET:-day31}"
AUTO=0
ANSWER_WAIT="${DAY31_ANSWER_WAIT:-75}"

usage() {
  cat <<'EOF'
Usage: scripts/day31-tui-driver.sh [--target pane] [--auto] [--answer-wait sec]

Types the Day 31 developer-assistant acceptance sequence into an open cw TUI.

Prepare the TUI pane:
  cd /Users/nikita/code/coding_writer
  export PATH="$PWD/.codingwriter/bin:$PATH"
  export ASSISTANT_MODEL="google/gemini-3.1-flash-lite"
  export CODINGWRITER_TUI_ALT_SCREEN=0 CODINGWRITER_TUI_MOUSE=0
  unset ASSISTANT_PROVIDER ASSISTANT_LLM_VALIDATION
  cw --tui

Inside cw first run /rag setup (or /rag index after source changes), then run:
  scripts/day31-tui-driver.sh --target day31
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --target) TARGET="${2:?--target requires a pane}"; shift 2 ;;
    --auto) AUTO=1; shift ;;
    --answer-wait) ANSWER_WAIT="${2:?--answer-wait requires seconds}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

if ! tmux display-message -p -t "$TARGET" '#{pane_current_command}' >/dev/null 2>&1; then
  echo "tmux target not found: $TARGET" >&2
  exit 2
fi

send_line() {
  local line="$1"
  tmux send-keys -t "$TARGET" -l -- "$line"
  sleep 0.6
  tmux send-keys -t "$TARGET" Enter
}

pause() {
  local label="$1"
  if [[ "$AUTO" == 1 ]]; then
    sleep "$ANSWER_WAIT"
  else
    read -r -p "$label — Enter to continue" _
  fi
}

send_line '/help Как устроен проект? Укажи README.md и docs источники.'
pause 'Capture RAG Context and sources'
send_line '/help Какая текущая git-ветка?'
pause 'Capture project Git MCP tool call/result'
send_line '/help Какие файлы есть в internal/rag?'
pause 'Capture git_list_files result'
send_line '/help Покажи текущий diff VERSION'
pause 'Capture git_diff result'
send_line '/help'

echo "Day 31 sequence sent to $TARGET"

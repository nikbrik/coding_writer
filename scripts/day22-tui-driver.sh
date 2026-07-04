#!/usr/bin/env bash
set -euo pipefail

TARGET="${DAY22_TMUX_TARGET:-day22-rag}"
AUTO="0"
QUICK="0"
FIND_CW="0"
FORCE_TARGET="0"
LIST_TARGETS="0"
START_CW="0"
ANSWER_WAIT="45"
COMMAND_WAIT="3"
LINE_HOLD="0.6"

usage() {
  cat <<'EOF'
Usage: scripts/day22-tui-driver.sh [options]

Types the Day 22 RAG demo into an already-open cw TUI tmux pane.

Default mode is guided: after each visible step, press Enter in the driver
terminal to send the next command. This avoids racing variable LLM latency.

Options:
  --target TARGET      tmux target pane/session/window. Default: day22-rag
  --start-cw           start cw in the target pane before typing demo commands
  --find-cw            target the first tmux pane whose current command is cw
  --list-targets       print tmux panes and exit
  --force-target       send keys even if target is not a cw pane
  --quick              only run status, search, and Q1 no-RAG/RAG comparison
  --auto               do not pause for Enter; use fixed waits
  --answer-wait SEC    wait after LLM questions in --auto mode. Default: 45
  --command-wait SEC   wait after slash commands in --auto mode. Default: 3
  --line-hold SEC      keep typed line visible before Enter. Default: 0.6
  -h, --help           show this help

Setup:
  tmux new-session -s day22-rag
  cd /Users/nikita/code/coding_writer
  export PATH="$PWD/.codingwriter/bin:$PATH"
  export ASSISTANT_MODEL="google/gemini-3.1-flash-lite"
  unset ASSISTANT_PROVIDER
  unset ASSISTANT_LLM_VALIDATION
  cw

Then run this script from another terminal:
  scripts/day22-tui-driver.sh --target day22-rag

If the tmux pane exists but only shows zsh, start cw there first:
  scripts/day22-tui-driver.sh --target day22-rag --start-cw

If nothing appears in the TUI, the target is wrong:
  scripts/day22-tui-driver.sh --list-targets
  scripts/day22-tui-driver.sh --target %3

Or let the script pick the first pane running cw:
  scripts/day22-tui-driver.sh --find-cw
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --target)
      TARGET="${2:-}"
      if [[ -z "$TARGET" ]]; then
        echo "--target requires a value" >&2
        exit 2
      fi
      shift 2
      ;;
    --find-cw)
      FIND_CW="1"
      shift
      ;;
    --start-cw)
      START_CW="1"
      shift
      ;;
    --list-targets)
      LIST_TARGETS="1"
      shift
      ;;
    --force-target)
      FORCE_TARGET="1"
      shift
      ;;
    --quick)
      QUICK="1"
      shift
      ;;
    --auto)
      AUTO="1"
      shift
      ;;
    --answer-wait)
      ANSWER_WAIT="${2:-}"
      shift 2
      ;;
    --command-wait)
      COMMAND_WAIT="${2:-}"
      shift 2
      ;;
    --line-hold)
      LINE_HOLD="${2:-}"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if ! command -v tmux >/dev/null 2>&1; then
  echo "tmux is required" >&2
  exit 2
fi

list_targets() {
  if ! tmux list-panes -a -F '#{pane_id}	#{session_name}:#{window_index}.#{pane_index}	#{pane_current_command}	#{pane_current_path}	#{pane_title}' >/dev/null 2>&1; then
    echo "no tmux server or no tmux panes found" >&2
    return 1
  fi
  printf '%-8s %-18s %-18s %s\n' "pane" "target" "command" "path"
  tmux list-panes -a -F '#{pane_id}	#{session_name}:#{window_index}.#{pane_index}	#{pane_current_command}	#{pane_current_path}	#{pane_title}' |
    while IFS=$'\t' read -r pane label command path title; do
      printf '%-8s %-18s %-18s %s\n' "$pane" "$label" "$command" "$path"
      if [[ -n "$title" && "$title" != "$command" ]]; then
        printf '         title=%s\n' "$title"
      fi
    done
}

find_cw_target() {
  local pane label command path title
  while IFS=$'\t' read -r pane label command path title; do
    case "$command" in
      cw|codingwriter)
        printf '%s\n' "$pane"
        return 0
        ;;
    esac
  done < <(tmux list-panes -a -F '#{pane_id}	#{session_name}:#{window_index}.#{pane_index}	#{pane_current_command}	#{pane_current_path}	#{pane_title}')
  return 1
}

if [[ "$LIST_TARGETS" == "1" ]]; then
  list_targets
  exit 0
fi

if [[ "$FIND_CW" == "1" ]]; then
  if ! TARGET="$(find_cw_target)"; then
    cat >&2 <<EOF
No tmux pane running cw was found.

Current panes:
EOF
    list_targets >&2 || true
    exit 2
  fi
fi

if ! TARGET_PANE="$(tmux display-message -p -t "$TARGET" '#{pane_id}' 2>/dev/null)"; then
  cat >&2 <<EOF
tmux target not found: $TARGET

Open the demo TUI first:
  tmux new-session -s day22-rag
  cd /Users/nikita/code/coding_writer
  export PATH="\$PWD/.codingwriter/bin:\$PATH"
  export ASSISTANT_MODEL="google/gemini-3.1-flash-lite"
  unset ASSISTANT_PROVIDER
  unset ASSISTANT_LLM_VALIDATION
  cw

Then run:
  scripts/day22-tui-driver.sh --target day22-rag

Debug:
  scripts/day22-tui-driver.sh --list-targets
EOF
  exit 2
fi

TARGET_LABEL="$(tmux display-message -p -t "$TARGET_PANE" '#{session_name}:#{window_index}.#{pane_index}')"
TARGET_COMMAND="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_command}')"
TARGET_PATH="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_path}')"

start_cw_in_target() {
  local line
  local setup_lines=(
    "cd /Users/nikita/code/coding_writer"
    'export PATH="$PWD/.codingwriter/bin:$PATH"'
    'export ASSISTANT_MODEL="google/gemini-3.1-flash-lite"'
    "unset ASSISTANT_PROVIDER"
    "unset ASSISTANT_LLM_VALIDATION"
    "cw"
  )

  printf 'Starting cw in %s (%s)...\n' "$TARGET_PANE" "$TARGET_LABEL"
  for line in "${setup_lines[@]}"; do
    printf '=> %s\n' "$line"
    tmux send-keys -t "$TARGET_PANE" -l "$line"
    sleep "$LINE_HOLD"
    tmux send-keys -t "$TARGET_PANE" Enter
    sleep "$COMMAND_WAIT"
  done

  for _ in {1..20}; do
    TARGET_COMMAND="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_command}')"
    TARGET_PATH="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_path}')"
    case "$TARGET_COMMAND" in
      cw|codingwriter)
        return 0
        ;;
    esac
    sleep 1
  done

  return 1
}

if [[ "$START_CW" == "1" ]]; then
  if ! start_cw_in_target; then
    cat >&2 <<EOF
cw did not appear in target pane after --start-cw.

Resolved pane:    $TARGET_PANE ($TARGET_LABEL)
Current command:  $TARGET_COMMAND
Current path:     $TARGET_PATH

Attach to the pane and check what happened:
  tmux attach -t ${TARGET_LABEL%%:*}
EOF
    exit 2
  fi
fi

case "$TARGET_COMMAND" in
  cw|codingwriter)
    ;;
  *)
    if [[ "$FORCE_TARGET" != "1" ]]; then
      cat >&2 <<EOF
Refusing to send demo input: target is not a cw TUI pane.

Requested target: $TARGET
Resolved pane:    $TARGET_PANE ($TARGET_LABEL)
Current command:  $TARGET_COMMAND
Current path:     $TARGET_PATH

This is why nothing appears in the visible TUI: tmux is sending keys to a
different pane/session, or the visible cw is not running inside tmux.

Find the real pane:
  scripts/day22-tui-driver.sh --list-targets

Then run with the pane id that has command=cw:
  scripts/day22-tui-driver.sh --target %3

Or auto-pick the first cw pane:
  scripts/day22-tui-driver.sh --find-cw

If you intentionally want this target anyway:
  scripts/day22-tui-driver.sh --target "$TARGET" --force-target
EOF
      exit 2
    fi
    ;;
esac

questions=(
  "Чем RAG отличается от MCP в материалах проекта?"
  "Какие slash-команды /rag status, /rag setup, /rag index, /rag report, /rag chunks, /rag search, /rag reset index, /rag reset model, /rag delete, /rag on, /rag off перечислены в cw help и TUI help?"
  "Где хранится локальный RAG index и какие файлы в нем есть?"
  "Какая embedding model и provider используются по умолчанию?"
  "Как Store.Search ведет себя при missing embeddings, missing index и lexical_fallback?"
  "Какие поля есть у Chunk в internal/rag/types.go: chunk_id, strategy, source, path, title, section, start_line, end_line, text, token_count_estimate, content_sha256?"
  "Как FixedChunks и StructuralChunks режут документы: fixed overlap, markdown headings, Go declarations, paragraphs?"
  "Где prompt builder renderRAGBlock добавляет context_block id=\"rag.workspace\" перед memory и query.current?"
  "Какие ignoredDir/ignoredFile правила ScanWorkspace исключают .git, .codingwriter, .assistant, .kilo, artifacts, manual_scratch, binaries, secrets и unsupported extensions?"
  "Что делает /rag setup: install/check Ollama, pull bge-m3, embedding smoke test, build initial JSONL index, enable RAG?"
)

labels=(
  "RAG vs MCP"
  "RAG slash commands"
  "RAG index storage"
  "Embedding backend"
  "Store.Search fallback"
  "Chunk metadata"
  "Chunking strategies"
  "Prompt RAG block"
  "Scanner ignores"
  "/rag setup"
)

pause_for() {
  local label="$1"
  local seconds="$2"
  if [[ "$AUTO" == "1" ]]; then
    sleep "$seconds"
    return
  fi
  printf '\n%s\n' "$label"
  read -r -p "Press Enter in this driver terminal to continue..." _
}

send_line() {
  local line="$1"
  printf '\n-> %s\n' "$line"
  tmux send-keys -t "$TARGET_PANE" -l "$line"
  sleep "$LINE_HOLD"
  tmux send-keys -t "$TARGET_PANE" Enter
}

send_slash() {
  send_line "$1"
  pause_for "Check the TUI output for: $1" "$COMMAND_WAIT"
}

ask_turn() {
  local mode="$1"
  local question="$2"
  local prompt
  prompt="$question Ответь коротко и укажи источники файлами, если они есть."

  if [[ "$mode" == "off" ]]; then
    send_line "/rag off"
  else
    send_line "/rag on"
  fi
  sleep "$COMMAND_WAIT"
  send_line "/new"
  sleep "$COMMAND_WAIT"
  send_line "$prompt"

  if [[ "$mode" == "off" ]]; then
    pause_for "Wait until the no-RAG answer is complete. Capture whether it is generic or source-grounded." "$ANSWER_WAIT"
  else
    pause_for "Wait until the RAG answer is complete. Capture RAG Context paths and source grounding." "$ANSWER_WAIT"
  fi
}

cat <<EOF
Day 22 TUI driver
requested target: $TARGET
resolved target: $TARGET_PANE ($TARGET_LABEL)
target command: $TARGET_COMMAND
target path: $TARGET_PATH
mode: $(if [[ "$AUTO" == "1" ]]; then echo "auto"; else echo "guided"; fi)
scope: $(if [[ "$QUICK" == "1" ]]; then echo "quick"; else echo "full 10 questions"; fi)

Record the tmux pane with cw TUI, not this driver terminal.
EOF

pause_for "Start video recording now. The next step sends /rag status." "$COMMAND_WAIT"

send_slash "/rag status"
send_slash "/rag search Чем RAG отличается от MCP в материалах проекта?"

limit="${#questions[@]}"
if [[ "$QUICK" == "1" ]]; then
  limit="1"
fi

for ((i = 0; i < limit; i++)); do
  number=$((i + 1))
  printf '\n=== Q%s: %s ===\n' "$number" "${labels[$i]}"
  ask_turn "off" "${questions[$i]}"
  ask_turn "on" "${questions[$i]}"
done

cat <<'EOF'

Driver finished.

Now show/fill the scorecard:
  artifacts/day22-rag-demo/scorecard.md

Final line to say:
  Без RAG модель отвечает из общих знаний. С RAG агент сначала ищет chunks в workspace, добавляет RAG Context в prompt, и ответ становится проверяемым по source paths.
EOF

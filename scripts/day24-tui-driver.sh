#!/usr/bin/env bash
set -euo pipefail

TARGET="${DAY24_TMUX_TARGET:-day24-rag}"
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
SEARCH_WAIT="25"
LINE_HOLD="0.6"

usage() {
  cat <<'EOF'
Usage: scripts/day24-tui-driver.sh [options]

Types the Day 24 RAG citations, sources, quotes, and anti-hallucination demo
into an already-open cw TUI tmux pane.

Default mode is guided: after each visible step, press Enter in this driver
terminal to send the next command. This is best for recording because real
model and local RAG latency can vary.

Options:
  --target TARGET      tmux target pane/session/window. Default: day24-rag
  --start-cw           start cw in the target pane before typing demo commands
  --find-cw            target the first tmux pane whose current command is cw
  --list-targets       print tmux panes and exit
  --force-target       send keys even if target is not a cw pane
  --quick              run two normal questions plus the weak-context question
  --setup              run /rag setup before /rag on
  --auto               do not pause for Enter; use fixed waits
  --answer-wait SEC    wait after normal chat questions in --auto mode. Default: 75
  --command-wait SEC   wait after slash commands in --auto mode. Default: 4
  --setup-wait SEC     wait after /rag setup in --auto mode. Default: 360
  --search-wait SEC    wait after /rag search in --auto mode. Default: 25
  --line-hold SEC      keep typed line visible before Enter. Default: 0.6
  -h, --help           show this help

Setup for the terminal that will be recorded:
  tmux -2 new-session -s day24-rag
  cd /Users/nikita/code/coding_writer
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

Recommended before recording, inside cw TUI:
  /rag status
  /rag setup

Then run this script from another terminal:
  scripts/day24-tui-driver.sh --target day24-rag

If the tmux pane exists but only shows zsh, start cw there first:
  scripts/day24-tui-driver.sh --target day24-rag --start-cw

If nothing appears in the TUI, the target is wrong:
  scripts/day24-tui-driver.sh --list-targets
  scripts/day24-tui-driver.sh --target %3

Or let the script pick the first pane running cw:
  scripts/day24-tui-driver.sh --find-cw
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
    --setup)
      RUN_SETUP="1"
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
    --setup-wait)
      SETUP_WAIT="${2:-}"
      shift 2
      ;;
    --search-wait)
      SEARCH_WAIT="${2:-}"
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
  tmux new-session -s day24-rag
  cd /Users/nikita/code/coding_writer
  export PATH="\$PWD/.codingwriter/bin:\$PATH"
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

Then run:
  scripts/day24-tui-driver.sh --target day24-rag

Debug:
  scripts/day24-tui-driver.sh --list-targets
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
    "export TERM=tmux-256color"
    'export ASSISTANT_MODEL="google/gemini-3.1-flash-lite"'
    "export ASSISTANT_LLM_VALIDATION=1"
    "export CODINGWRITER_TUI_ALT_SCREEN=0"
    "export CODINGWRITER_TUI_MOUSE=0"
    "export COLORTERM=truecolor"
    "export CLICOLOR_FORCE=1"
    "unset ASSISTANT_PROVIDER"
    "unset NO_COLOR"
    "unset ASSISTANT_NO_COLOR"
    "cw --tui"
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

Find the real pane:
  scripts/day24-tui-driver.sh --list-targets

Then run with the pane id that has command=cw:
  scripts/day24-tui-driver.sh --target %3

Or auto-pick the first cw pane:
  scripts/day24-tui-driver.sh --find-cw

If you intentionally want this target anyway:
  scripts/day24-tui-driver.sh --target "$TARGET" --force-target
EOF
      exit 2
    fi
    ;;
esac

questions=(
  "Как normal chat получает RAG context перед model call?"
  "Как retrieved chunks защищены от prompt injection?"
  "Что делает /rag setup?"
  "Чем /rag index отличается от /rag setup?"
  "Как работает min_score в RAG search?"
  "Что происходит если LLM reranker упал?"
  "Где TUI показывает RAG Context?"
  "Какие metadata есть у chunk?"
  "Как RAG fallback показывает lexical_fallback?"
  "Какие команды RAG доступны пользователю?"
)

weak_question="Какая политика деплоя у вымышленного сервиса ZephyrPayments в этом репозитории?"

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

send_setup() {
  send_line "/rag setup"
  pause_for "Wait for real Ollama setup/model smoke/index completion." "$SETUP_WAIT"
}

send_search() {
  send_line "$1"
  pause_for "Check quote preview in /rag search output." "$SEARCH_WAIT"
}

ask_question() {
  local index="$1"
  local question="$2"
  send_line "$question"
  pause_for "Question $index: verify ## Ответ, ## Источники, ## Цитаты, source metadata, exact quote fragments, and rag citations/grounding timeline events." "$ANSWER_WAIT"
}

cat <<EOF
Day 24 TUI driver
requested target: $TARGET
resolved target: $TARGET_PANE ($TARGET_LABEL)
target command: $TARGET_COMMAND
target path: $TARGET_PATH
mode: $(if [[ "$AUTO" == "1" ]]; then echo "auto"; else echo "guided"; fi)
scope: $(if [[ "$QUICK" == "1" ]]; then echo "quick"; else echo "10 questions + weak context"; fi)

Record the tmux pane with cw TUI, not this driver terminal.

The video should show:
  1. /rag status and /rag on.
  2. /rag search quote preview.
  3. Each normal answer has ## Ответ, ## Источники, ## Цитаты.
  4. Source lines include source, path, section, chunk_id, score.
  5. Quotes are exact fragments from retrieved chunks.
  6. TUI timeline/sidebar show RAG retrieval, citations, grounding.
  7. Weak context returns "не знаю" and asks for clarification.
EOF

pause_for "Start video recording now. The next step sends /rag status." "$COMMAND_WAIT"

send_slash "/rag status"
if [[ "$RUN_SETUP" == "1" ]]; then
  send_setup
  send_slash "/rag status"
fi
send_slash "/rag on"
send_slash "/rag settings min-score 0.25"
send_search '/rag search "semantic validator"'

limit="${#questions[@]}"
if [[ "$QUICK" == "1" ]]; then
  limit="2"
fi

for ((i = 0; i < limit; i++)); do
  ask_question "$((i + 1))" "${questions[$i]}"
done

send_line "$weak_question"
pause_for "Weak-context check: answer must contain \"не знаю\", no invented service details, no fake quotes." "$ANSWER_WAIT"

cat <<'EOF'

Driver finished.

Manual checklist for the recording:
  [ ] 10/10 normal answers contain ## Ответ.
  [ ] 10/10 normal answers contain ## Источники.
  [ ] 10/10 normal answers contain ## Цитаты.
  [ ] Every source line has source, path, section, chunk_id, score.
  [ ] Every quote has chunk_id and exact copied text.
  [ ] Answer meaning is supported by quotes, or answer says "не знаю".
  [ ] TUI shows RAG retrieval plus rag citations / rag grounding events.
  [ ] Weak-context question says "не знаю" and asks for clarification.
EOF

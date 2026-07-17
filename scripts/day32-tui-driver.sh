#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TARGET="${DAY32_TMUX_TARGET:-day32-review}"
REPOSITORY=""
PR_NUMBER=""
AUTO=0
SKIP_INDEX=0
OUT_DIR=""
COMMAND_TIMEOUT="${DAY32_COMMAND_TIMEOUT:-45}"
INDEX_TIMEOUT="${DAY32_INDEX_TIMEOUT:-1200}"
REVIEW_TIMEOUT="${DAY32_REVIEW_TIMEOUT:-900}"
POLL_INTERVAL="${DAY32_POLL_INTERVAL:-2}"
LINE_HOLD="${DAY32_LINE_HOLD:-0.6}"
TARGET_PANE=""
TARGET_LABEL=""
TARGET_COMMAND=""
TARGET_PATH=""
FINAL_STATUS="failed"

usage() {
  cat <<'EOF'
Usage: scripts/day32-tui-driver.sh --repo OWNER/REPO --pr NUMBER [options]

Types the real Day 32 PR-review acceptance flow into an already-open cw TUI.
No fake provider, fixture, CLI review, checkout, or PR mutation is used.

Required:
  --repo OWNER/REPO    GitHub repository containing the real pull request
  --pr NUMBER          real GitHub pull request number

Options:
  --target TARGET      tmux pane/session/window. Default: day32-review
  --auto               wait automatically for visible completion markers
  --skip-index         recovery only: reuse index already built in this TUI
  --out PATH           ignored/outside-repo evidence directory
                       Default: .assistant/day32-live/<UTC timestamp>
  -h, --help           show this help

Prepare the visible terminal first:
  cd /Users/nikita/code/coding_writer
  scripts/build-cw.sh
  export PATH="$PWD/.codingwriter/bin:$PATH"
  export ASSISTANT_MODEL="google/gemini-3.1-flash-lite"
  export CODINGWRITER_TUI_ALT_SCREEN=0 CODINGWRITER_TUI_MOUSE=0
  export TERM=tmux-256color COLORTERM=truecolor CLICOLOR=1 CLICOLOR_FORCE=1
  unset ASSISTANT_PROVIDER ASSISTANT_LLM_VALIDATION NO_COLOR ASSISTANT_NO_COLOR
  tmux -2 new-session -s day32-review
  cw --tui

Then run from another terminal:
  scripts/day32-tui-driver.sh --target day32-review \
    --repo nikbrik/coding_writer --pr 1 --auto
EOF
}

die() {
  echo "day32 driver: $*" >&2
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --target)
      [[ $# -ge 2 ]] || die "--target requires a value"
      TARGET="$2"
      shift 2
      ;;
    --repo)
      [[ $# -ge 2 ]] || die "--repo requires OWNER/REPO"
      REPOSITORY="$2"
      shift 2
      ;;
    --pr)
      [[ $# -ge 2 ]] || die "--pr requires a number"
      PR_NUMBER="$2"
      shift 2
      ;;
    --auto)
      AUTO=1
      shift
      ;;
    --skip-index)
      SKIP_INDEX=1
      shift
      ;;
    --out)
      [[ $# -ge 2 ]] || die "--out requires a path"
      OUT_DIR="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown option: $1"
      ;;
  esac
done

[[ "$REPOSITORY" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || die "--repo must be OWNER/REPO"
[[ "$PR_NUMBER" =~ ^[1-9][0-9]*$ ]] || die "--pr must be a positive integer"
[[ "$COMMAND_TIMEOUT" =~ ^[1-9][0-9]*$ ]] || die "DAY32_COMMAND_TIMEOUT must be a positive integer"
[[ "$INDEX_TIMEOUT" =~ ^[1-9][0-9]*$ ]] || die "DAY32_INDEX_TIMEOUT must be a positive integer"
[[ "$REVIEW_TIMEOUT" =~ ^[1-9][0-9]*$ ]] || die "DAY32_REVIEW_TIMEOUT must be a positive integer"
[[ "$POLL_INTERVAL" =~ ^[1-9][0-9]*$ ]] || die "DAY32_POLL_INTERVAL must be a positive integer"
[[ "$LINE_HOLD" =~ ^[0-9]+([.][0-9]+)?$ ]] || die "DAY32_LINE_HOLD must be a non-negative number"
[[ -n "$TARGET" ]] || die "--target must not be empty"

command -v tmux >/dev/null 2>&1 || die "tmux is required"

if [[ -z "$OUT_DIR" ]]; then
  OUT_DIR="$ROOT_DIR/.assistant/day32-live/$(date -u +%Y%m%d-%H%M%S)"
elif [[ "$OUT_DIR" != /* ]]; then
  case "/$OUT_DIR/" in
    */../*|*/./*) die "--out must not contain . or .. path segments" ;;
  esac
  OUT_DIR="$ROOT_DIR/$OUT_DIR"
fi

mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd -P)"
REPO_ROOT="$(git -C "$ROOT_DIR" rev-parse --show-toplevel)"
case "$OUT_DIR" in
  "$REPO_ROOT")
    die "--out cannot be the repository root"
    ;;
  "$REPO_ROOT"/*)
    OUT_REL="${OUT_DIR#"$REPO_ROOT"/}"
    git -C "$REPO_ROOT" check-ignore -q -- "$OUT_REL" || \
      die "--out inside the repository must be gitignored: $OUT_REL"
    ;;
esac

if ! TARGET_PANE="$(tmux display-message -p -t "$TARGET" '#{pane_id}' 2>/dev/null)"; then
  die "tmux target not found: $TARGET"
fi
TARGET_LABEL="$(tmux display-message -p -t "$TARGET_PANE" '#{session_name}:#{window_index}.#{pane_index}')"
TARGET_COMMAND="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_command}')"
TARGET_PATH="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_path}')"

case "$TARGET_COMMAND" in
  cw|codingwriter) ;;
  *) die "target is not a cw TUI pane: $TARGET_PANE ($TARGET_LABEL), command=$TARGET_COMMAND" ;;
esac
[[ "$TARGET_PATH" == "$REPO_ROOT" ]] || \
  die "cw target must run from $REPO_ROOT; got $TARGET_PATH"

capture_text() {
  tmux capture-pane -p -J -S - -t "$TARGET_PANE"
}

capture_ansi() {
  tmux capture-pane -p -e -J -S - -t "$TARGET_PANE"
}

fixed_count() {
  local needle="$1"
  awk -v needle="$needle" '
    {
      text = $0
      while ((pos = index(text, needle)) > 0) {
        count++
        text = substr(text, pos + length(needle))
      }
    }
    END { print count + 0 }
  '
}

capture_artifacts() {
  local status="$1"
  if [[ -n "$TARGET_PANE" ]]; then
    capture_ansi > "$OUT_DIR/tui-transcript.ansi" 2>/dev/null || true
    capture_text > "$OUT_DIR/tui-transcript.txt" 2>/dev/null || true
  fi
  {
    printf 'status=%s\n' "$status"
    printf 'repository=%s\n' "$REPOSITORY"
    printf 'pr_number=%s\n' "$PR_NUMBER"
    printf 'target=%s\n' "$TARGET"
    printf 'resolved_target=%s\n' "$TARGET_PANE"
    printf 'target_label=%s\n' "$TARGET_LABEL"
    printf 'target_command=%s\n' "$TARGET_COMMAND"
    printf 'target_path=%s\n' "$TARGET_PATH"
    printf 'captured_at=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  } > "$OUT_DIR/acceptance.txt"

  if [[ -n "${ASSISTANT_STORAGE_DIR:-}" && -f "$ASSISTANT_STORAGE_DIR/process_audit.jsonl" ]]; then
    cp "$ASSISTANT_STORAGE_DIR/process_audit.jsonl" "$OUT_DIR/process-audit.jsonl" || \
      echo "warning: could not copy process audit from ASSISTANT_STORAGE_DIR" >&2
  fi
}

trap 'capture_artifacts "$FINAL_STATUS"' EXIT

send_line() {
  local line="$1"
  printf '\n-> %s\n' "$line"
  tmux send-keys -t "$TARGET_PANE" -l -- "$line"
  sleep "$LINE_HOLD"
  tmux send-keys -t "$TARGET_PANE" Enter
}

wait_for_new_markers() {
  local command="$1"
  local timeout="$2"
  shift 2
  local -a markers=("$@")
  local -a before_counts=()
  local before snapshot elapsed current i ready

  before="$(capture_text)"
  for ((i = 0; i < ${#markers[@]}; i++)); do
    before_counts[$i]="$(printf '%s\n' "$before" | fixed_count "${markers[$i]}")"
  done

  send_line "$command"

  if [[ "$AUTO" != 1 ]]; then
    printf 'Wait until cw visibly finishes this step, then press Enter here.\n'
    printf 'Expected marker(s): %s\n' "${markers[*]}"
    read -r _
  fi

  elapsed=0
  while (( elapsed < timeout )); do
    snapshot="$(capture_text)"
    ready=1
    for ((i = 0; i < ${#markers[@]}; i++)); do
      current="$(printf '%s\n' "$snapshot" | fixed_count "${markers[$i]}")"
      if (( current <= before_counts[$i] )); then
        ready=0
      fi
    done
    if (( ready == 1 )); then
      return 0
    fi
    if [[ "$AUTO" != 1 ]]; then
      break
    fi
    sleep "$POLL_INTERVAL"
    elapsed=$((elapsed + POLL_INTERVAL))
  done

  capture_artifacts "failed"
  echo "timed out or missing visible marker(s) after: $command" >&2
  echo "expected: ${markers[*]}" >&2
  return 1
}

capture_timeline_pages() {
  local out="$OUT_DIR/tui-review-pages.txt"
  local previous=""
  local snapshot=""
  local page

  : > "$out"
  tmux send-keys -t "$TARGET_PANE" Home
  sleep 1
  for ((page = 1; page <= 80; page++)); do
    snapshot="$(capture_text)"
    if [[ "$snapshot" == "$previous" ]]; then
      break
    fi
    {
      printf '\n===== TUI PAGE %02d =====\n' "$page"
      printf '%s\n' "$snapshot"
    } >> "$out"
    previous="$snapshot"
    tmux send-keys -t "$TARGET_PANE" PgDn
    sleep 0.5
  done
  tmux send-keys -t "$TARGET_PANE" End
  printf '%s\n' "$out"
}

require_page_markers() {
  local file="$1"
  shift
  local marker
  for marker in "$@"; do
    if ! grep -Fq -- "$marker" "$file"; then
      echo "missing TUI marker in paged transcript: $marker" >&2
      return 1
    fi
  done
}

initial_screen="$(capture_text)"
if [[ "$initial_screen" == *"fake/model"* || "$initial_screen" == *"model=fake"* ]]; then
  die "fake model detected in target; Day 32 acceptance requires a live model"
fi

{
  printf 'repository=%s\n' "$REPOSITORY"
  printf 'pr_number=%s\n' "$PR_NUMBER"
  printf 'workspace=%s\n' "$REPO_ROOT"
  printf 'target=%s (%s)\n' "$TARGET_PANE" "$TARGET_LABEL"
  printf 'target_command=%s\n' "$TARGET_COMMAND"
  printf 'target_path=%s\n' "$TARGET_PATH"
  printf 'driver_mode=%s\n' "$(if [[ "$AUTO" == 1 ]]; then printf auto; else printf guided; fi)"
  if command -v cw >/dev/null 2>&1; then
    cw --version
  else
    printf 'cw_path=not-resolved-in-driver-shell\n'
  fi
} > "$OUT_DIR/preflight.txt"

cat <<EOF
Day 32 real TUI acceptance
target: $TARGET_PANE ($TARGET_LABEL)
repository: $REPOSITORY
pull request: #$PR_NUMBER
evidence: $OUT_DIR
mode: $(if [[ "$AUTO" == 1 ]]; then printf auto; else printf guided; fi)

Record the cw pane. This driver sends only TUI input.
EOF

wait_for_new_markers "/rag status" "$COMMAND_TIMEOUT" "RAG:"
capture_artifacts "rag-status-complete"

if [[ "$SKIP_INDEX" == 1 ]]; then
  printf '\n-> reusing RAG index already built in this TUI\n'
else
  wait_for_new_markers "/rag index" "$INDEX_TIMEOUT" "RAG index ready"
  capture_artifacts "rag-index-complete"
fi

REVIEW_COMMAND="/review pr $REPOSITORY#$PR_NUMBER"
wait_for_new_markers "$REVIEW_COMMAND" "$REVIEW_TIMEOUT" \
  "Рекомендации" \
  "Generated at"

PAGED_TRANSCRIPT="$(capture_timeline_pages)"
require_page_markers "$PAGED_TRANSCRIPT" \
  "Repository:" \
  "Changed files:" \
  "Diff:" \
  "RAG: mode=" \
  "RAG sources: документация" \
  "RAG sources: код" \
  "LLM:" \
  "Потенциальные баги" \
  "Архитектурные проблемы" \
  "Рекомендации"

final_screen="$(capture_text)"
if [[ "$final_screen" == *"fake/model"* || "$final_screen" == *"model=fake"* ]]; then
  die "fake model detected in final transcript"
fi

FINAL_STATUS="pass"
capture_artifacts "$FINAL_STATUS"

cat <<EOF

DAY32_TUI_PASS repo=$REPOSITORY pr=$PR_NUMBER target=$TARGET_PANE
transcript: $OUT_DIR/tui-transcript.txt
ansi: $OUT_DIR/tui-transcript.ansi
paged transcript: $PAGED_TRANSCRIPT
preflight: $OUT_DIR/preflight.txt
acceptance: $OUT_DIR/acceptance.txt
EOF

#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TARGET="${DAY34_TMUX_TARGET:-day34-files}"
WORKSPACE=""
STORAGE_DIR=""
OUT_DIR=""
EXPECTED_CW_PATH="${DAY34_CW:-$ROOT_DIR/.codingwriter/bin/cw}"
EXPECTED_HEAD="${DAY34_EXPECTED_HEAD:-}"
AUTO=0
POLL_INTERVAL="${DAY34_POLL_INTERVAL:-2}"
PLAN_TIMEOUT="${DAY34_PLAN_TIMEOUT:-300}"
PATCH_TIMEOUT="${DAY34_PATCH_TIMEOUT:-900}"
DONE_TIMEOUT="${DAY34_DONE_TIMEOUT:-900}"
TARGET_PANE=""
TARGET_LABEL=""
FINAL_STATUS="failed"
FAILURE_REASON=""
ACCEPTANCE_FINALIZED=0
GOAL_ONE_TASK_ID=""
GOAL_TWO_TASK_ID=""
LIVE_MODEL="google/gemini-3.1-flash-lite"
EXPECTED_VERSION="$(tr -d '[:space:]' < "$ROOT_DIR/VERSION")"

usage() {
  cat <<'EOF'
Usage: scripts/day34-tui-driver.sh --workspace PATH --storage-dir PATH [options]

Runs two goal-level file-assistant scenarios through an already-open real cw
TUI. It drives planning approval and PatchSet Apply, captures every Files page,
and fails unless persisted audit/evidence proves the complete flow.

This sends selected project file contents and metadata to OpenRouter. Run it
only for a workspace authorized for that external provider.

Required:
  --workspace PATH      clean detached Git worktree used by the visible cw TUI
  --storage-dir PATH    isolated cw storage used by that TUI

Options:
  --target TARGET       tmux pane/session/window. Default: day34-files
  --cw PATH             exact cw executable expected in the target pane
                        Default: .codingwriter/bin/cw from this checkout
  --expected-head SHA   exact workspace HEAD. Required when the workspace is
                        not a worktree of this checkout
  --out PATH            evidence directory outside the worktree
                        Default: /tmp/coding-writer-day34-<UTC timestamp>
  --auto                press Approve/Apply automatically after markers appear
  -h, --help            show this help

Start the visible TUI first:
  export DAY34_CW="$PWD/.codingwriter/bin/cw"
  : "${OPENROUTER_API_KEY:?export a real OpenRouter key first}"
  export OPENROUTER_API_KEY
  export ASSISTANT_STORAGE_DIR=/tmp/cw-day34-storage
  export ASSISTANT_MODEL=google/gemini-3.1-flash-lite
  export CODINGWRITER_TUI_ALT_SCREEN=0 CODINGWRITER_TUI_MOUSE=0
  export COLORTERM=truecolor CLICOLOR=1 CLICOLOR_FORCE=1
  mkdir -p "$ASSISTANT_STORAGE_DIR"
  tmux -2 new-session -E -s day34-files -x 180 -y 55 \
    -e "OPENROUTER_API_KEY=$OPENROUTER_API_KEY" \
    -e "ASSISTANT_STORAGE_DIR=$ASSISTANT_STORAGE_DIR" \
    -e "ASSISTANT_MODEL=$ASSISTANT_MODEL" \
    -e "CODINGWRITER_TUI_ALT_SCREEN=$CODINGWRITER_TUI_ALT_SCREEN" \
    -e "CODINGWRITER_TUI_MOUSE=$CODINGWRITER_TUI_MOUSE" \
    -e "COLORTERM=$COLORTERM" -e "CLICOLOR=$CLICOLOR" \
    -e "CLICOLOR_FORCE=$CLICOLOR_FORCE" \
    -c /path/to/clean-detached-worktree \
    /usr/bin/env -u ASSISTANT_PROVIDER -u ASSISTANT_FAKE_PROVIDER \
      -u ASSISTANT_LLM_VALIDATION -u NO_COLOR -u ASSISTANT_NO_COLOR \
      "$DAY34_CW" --tui

Then, from another terminal:
  scripts/day34-tui-driver.sh --target day34-files \
    --workspace /path/to/clean-detached-worktree \
    --storage-dir /tmp/cw-day34-storage --auto
EOF
}

die() {
  FAILURE_REASON="$*"
  echo "day34 driver: $*" >&2
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --target)
      [[ $# -ge 2 ]] || die "--target requires a value"
      TARGET="$2"
      shift 2
      ;;
    --workspace)
      [[ $# -ge 2 ]] || die "--workspace requires a path"
      WORKSPACE="$2"
      shift 2
      ;;
    --storage-dir)
      [[ $# -ge 2 ]] || die "--storage-dir requires a path"
      STORAGE_DIR="$2"
      shift 2
      ;;
    --cw)
      [[ $# -ge 2 ]] || die "--cw requires a path"
      EXPECTED_CW_PATH="$2"
      shift 2
      ;;
    --expected-head)
      [[ $# -ge 2 ]] || die "--expected-head requires a SHA"
      EXPECTED_HEAD="$2"
      shift 2
      ;;
    --out)
      [[ $# -ge 2 ]] || die "--out requires a path"
      OUT_DIR="$2"
      shift 2
      ;;
    --auto)
      AUTO=1
      shift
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

[[ -n "$WORKSPACE" ]] || die "--workspace is required"
[[ -n "$STORAGE_DIR" ]] || die "--storage-dir is required"
[[ "$POLL_INTERVAL" =~ ^[1-9][0-9]*$ ]] || die "DAY34_POLL_INTERVAL must be a positive integer"
[[ "$PLAN_TIMEOUT" =~ ^[1-9][0-9]*$ ]] || die "DAY34_PLAN_TIMEOUT must be a positive integer"
[[ "$PATCH_TIMEOUT" =~ ^[1-9][0-9]*$ ]] || die "DAY34_PATCH_TIMEOUT must be a positive integer"
[[ "$DONE_TIMEOUT" =~ ^[1-9][0-9]*$ ]] || die "DAY34_DONE_TIMEOUT must be a positive integer"

command -v tmux >/dev/null 2>&1 || die "tmux is required"
command -v jq >/dev/null 2>&1 || die "jq is required"
command -v pgrep >/dev/null 2>&1 || die "pgrep is required"

sha256_file() {
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  elif command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    die "shasum or sha256sum is required"
  fi
}

git_common_dir() {
  local repo="$1" common
  common="$(git -C "$repo" rev-parse --git-common-dir 2>/dev/null)" || return 1
  if [[ "$common" != /* ]]; then
    common="$repo/$common"
  fi
  (cd "$common" && pwd -P)
}

WORKSPACE="$(cd "$WORKSPACE" && pwd -P)"
REPO_ROOT="$(git -C "$WORKSPACE" rev-parse --show-toplevel 2>/dev/null)" || die "workspace is not a Git repository"
[[ "$WORKSPACE" == "$REPO_ROOT" ]] || die "--workspace must be the Git root: $REPO_ROOT"
[[ -d "$STORAGE_DIR" ]] || die "--storage-dir must already exist and be used by the running TUI"
STORAGE_DIR="$(cd "$STORAGE_DIR" && pwd -P)"
STORAGE_CONTAMINATION="$(find "$STORAGE_DIR" -mindepth 1 \( -type l -o \( -type f ! -path "$STORAGE_DIR/turns/*.lock" ! -path "$STORAGE_DIR/turns/*.lock.lock" \) \) -print -quit)"
[[ -z "$STORAGE_CONTAMINATION" ]] || die "storage is not fresh: unexpected state exists before the first goal: $STORAGE_CONTAMINATION"
if [[ -z "$OUT_DIR" ]]; then
  OUT_DIR="${TMPDIR:-/tmp}/coding-writer-day34-$(date -u +%Y%m%d-%H%M%S)"
fi
if [[ -e "$OUT_DIR" ]]; then
  [[ -d "$OUT_DIR" ]] || die "--out must be a directory"
  OUT_DIR="$(cd "$OUT_DIR" && pwd -P)"
  [[ -z "$(find "$OUT_DIR" -mindepth 1 -print -quit)" ]] || die "--out must be a fresh empty directory"
else
  OUT_PARENT="$(dirname "$OUT_DIR")"
  OUT_BASE="$(basename "$OUT_DIR")"
  [[ -d "$OUT_PARENT" ]] || die "--out parent must already exist: $OUT_PARENT"
  [[ "$OUT_BASE" != "." && "$OUT_BASE" != ".." ]] || die "unsafe --out path"
  OUT_DIR="$(cd "$OUT_PARENT" && pwd -P)/$OUT_BASE"
fi
case "$STORAGE_DIR" in "$WORKSPACE"|"$WORKSPACE"/*) die "storage must be outside the worktree" ;; esac
case "$OUT_DIR" in "$WORKSPACE"|"$WORKSPACE"/*) die "evidence output must be outside the worktree" ;; esac
case "$OUT_DIR" in "$STORAGE_DIR"|"$STORAGE_DIR"/*) die "evidence output and storage must be disjoint" ;; esac
case "$STORAGE_DIR" in "$OUT_DIR"/*) die "evidence output and storage must be disjoint" ;; esac
mkdir -p "$OUT_DIR"
git -C "$WORKSPACE" diff --quiet || die "workspace has tracked changes"
git -C "$WORKSPACE" diff --cached --quiet || die "workspace has staged changes"
[[ -z "$(git -C "$WORKSPACE" status --porcelain --untracked-files=all)" ]] || die "workspace is not clean"
if git -C "$WORKSPACE" symbolic-ref -q HEAD >/dev/null 2>&1; then
  die "workspace must be detached; create a fresh detached worktree"
fi
WORKSPACE_HEAD="$(git -C "$WORKSPACE" rev-parse HEAD)" || die "cannot resolve workspace HEAD"
if [[ -z "$EXPECTED_HEAD" ]]; then
  ROOT_COMMON_DIR="$(git_common_dir "$ROOT_DIR")" || die "cannot resolve driver checkout Git common dir"
  WORKSPACE_COMMON_DIR="$(git_common_dir "$WORKSPACE")" || die "cannot resolve workspace Git common dir"
  [[ "$ROOT_COMMON_DIR" == "$WORKSPACE_COMMON_DIR" ]] || die "--expected-head is required for a workspace outside this checkout"
  [[ -z "$(git -C "$ROOT_DIR" status --porcelain --untracked-files=all)" ]] || die "driver checkout must be clean so the cw build is attributable to its Git commit"
  EXPECTED_HEAD="$(git -C "$ROOT_DIR" rev-parse HEAD)" || die "cannot resolve driver checkout HEAD"
else
  EXPECTED_HEAD="$(git -C "$WORKSPACE" rev-parse "$EXPECTED_HEAD^{commit}" 2>/dev/null)" || die "--expected-head is not a commit in the workspace"
fi
[[ "$WORKSPACE_HEAD" == "$EXPECTED_HEAD" ]] || die "workspace HEAD mismatch: expected $EXPECTED_HEAD got $WORKSPACE_HEAD"

[[ -x "$EXPECTED_CW_PATH" ]] || die "expected cw executable is not executable: $EXPECTED_CW_PATH"
EXPECTED_CW_PATH="$(cd "$(dirname "$EXPECTED_CW_PATH")" && pwd -P)/$(basename "$EXPECTED_CW_PATH")"
EXPECTED_CW_SHA256="$(sha256_file "$EXPECTED_CW_PATH")"

if ! TARGET_PANE="$(tmux display-message -p -t "$TARGET" '#{pane_id}' 2>/dev/null)"; then
  die "tmux target not found: $TARGET"
fi

find_cw_process() {
  local queue="$1" pid child comm
  while [[ -n "$queue" ]]; do
    pid="${queue%% *}"
    if [[ "$queue" == *" "* ]]; then queue="${queue#* }"; else queue=""; fi
    comm="$(ps -p "$pid" -o comm= 2>/dev/null || true)"
    case "$(basename "$comm")" in
      cw|codingwriter)
        printf '%s\n' "$pid"
        return 0
        ;;
    esac
    for child in $(pgrep -P "$pid" 2>/dev/null || true); do
      queue="${queue:+$queue }$child"
    done
  done
  return 1
}

resolve_cw_path() {
  local pid="$1" resolved candidate
  resolved=""
  if [[ -e "/proc/$pid/exe" ]]; then
    resolved="$(readlink "/proc/$pid/exe" 2>/dev/null || true)"
  elif command -v lsof >/dev/null 2>&1; then
    while IFS= read -r candidate; do
      case "$(basename "$candidate")" in
        cw|codingwriter)
          resolved="$candidate"
          break
        ;;
      esac
    done < <(lsof -a -p "$pid" -d txt -Fn 2>/dev/null | sed -n 's/^n//p')
  else
    resolved="$(ps -p "$pid" -o comm= 2>/dev/null | sed 's/^[[:space:]]*//')" || return 1
  fi
  [[ "$resolved" == /* && -x "$resolved" ]] || return 1
  printf '%s\n' "$(cd "$(dirname "$resolved")" && pwd -P)/$(basename "$resolved")"
}

process_start_identity() {
  ps -p "$1" -o lstart= 2>/dev/null | sed 's/^[[:space:]]*//; s/[[:space:]]*$//'
}

TARGET_LABEL="$(tmux display-message -p -t "$TARGET_PANE" '#{session_name}:#{window_index}.#{pane_index}')"
TARGET_COMMAND="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_command}')"
TARGET_PATH="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_path}')"
TARGET_PID="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_pid}')"
TARGET_WIDTH="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_width}')"
TARGET_HEIGHT="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_height}')"
case "$TARGET_COMMAND" in cw|codingwriter) ;; *) die "target is not a cw TUI pane: command=$TARGET_COMMAND" ;; esac
[[ "$TARGET_PATH" == "$WORKSPACE" ]] || die "cw pane runs from $TARGET_PATH, expected $WORKSPACE"
(( TARGET_WIDTH >= 140 )) || die "cw pane must be at least 140 columns for complete Files capture; got $TARGET_WIDTH"
(( TARGET_HEIGHT >= 35 )) || die "cw pane must be at least 35 rows for complete Files capture; got $TARGET_HEIGHT"
TARGET_CW_PID="$(find_cw_process "$TARGET_PID")" || die "cannot resolve foreground cw process below tmux pane pid $TARGET_PID"
TARGET_CW_COMMAND="$(ps -p "$TARGET_CW_PID" -o command= 2>/dev/null)" || die "cannot inspect cw command"
TARGET_CW_PATH="$(resolve_cw_path "$TARGET_CW_PID")" || die "cannot resolve absolute cw executable path"
TARGET_CW_START="$(process_start_identity "$TARGET_CW_PID")"
[[ -n "$TARGET_CW_START" ]] || die "cannot resolve cw process start time"
TARGET_CW_SHA256="$(sha256_file "$TARGET_CW_PATH")"
[[ "$TARGET_CW_PATH" == "$EXPECTED_CW_PATH" ]] || die "cw process path mismatch: expected $EXPECTED_CW_PATH got $TARGET_CW_PATH"
[[ "$TARGET_CW_SHA256" == "$EXPECTED_CW_SHA256" ]] || die "cw process binary hash mismatch"
TARGET_CW_VERSION="$("$TARGET_CW_PATH" --version 2>&1)" || die "cannot execute cw --version via $TARGET_CW_PATH"
[[ "$TARGET_CW_VERSION" == *"$EXPECTED_VERSION"* ]] || die "cw process binary version mismatch: expected $EXPECTED_VERSION"
TARGET_CW_COMMIT="$(printf '%s\n' "$TARGET_CW_VERSION" | sed -n 's/^commit:[[:space:]]*//p' | head -1)"
[[ "$TARGET_CW_COMMIT" =~ ^[0-9a-fA-F]{12,64}$ ]] || die "cw --version does not expose a valid build commit"
case "$WORKSPACE_HEAD" in "$TARGET_CW_COMMIT"*) ;; *) die "cw build commit mismatch: workspace=$WORKSPACE_HEAD binary=$TARGET_CW_COMMIT" ;; esac
TARGET_ENV="$(ps eww -p "$TARGET_CW_PID" -o command= 2>/dev/null)" || die "cannot inspect cw process environment"
[[ "$TARGET_ENV" == *"ASSISTANT_MODEL=$LIVE_MODEL"* ]] || die "cw process does not use required ASSISTANT_MODEL=$LIVE_MODEL"
TARGET_STORAGE_ENV="$(printf '%s\n' "$TARGET_ENV" | sed -n 's/.*ASSISTANT_STORAGE_DIR=\([^[:space:]]*\).*/\1/p')"
[[ -d "$TARGET_STORAGE_ENV" ]] || die "cw process has no valid ASSISTANT_STORAGE_DIR"
TARGET_STORAGE_ENV="$(cd "$TARGET_STORAGE_ENV" && pwd -P)"
[[ "$TARGET_STORAGE_ENV" == "$STORAGE_DIR" ]] || die "cw process does not use required ASSISTANT_STORAGE_DIR=$STORAGE_DIR"
[[ "$TARGET_ENV" =~ (^|[[:space:]])OPENROUTER_API_KEY=[^[:space:]]+ ]] || die "cw process has no non-empty OPENROUTER_API_KEY"
[[ "$TARGET_ENV" != *"ASSISTANT_FAKE_PROVIDER="* ]] || die "ASSISTANT_FAKE_PROVIDER must be unset in cw process"
[[ "$TARGET_ENV" != *"ASSISTANT_PROVIDER=fake"* ]] || die "fake provider detected in cw process"
unset TARGET_ENV

assert_target_cw_same() {
  local pane_command pane_pid pane_dead current_pid current_path current_start current_hash
  pane_dead="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_dead}' 2>/dev/null)" || die "cannot inspect tmux pane $TARGET_PANE"
  [[ "$pane_dead" == "0" ]] || die "target tmux pane is dead"
  pane_command="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_current_command}')"
  case "$pane_command" in cw|codingwriter) ;; *) die "target foreground command changed: $pane_command" ;; esac
  pane_pid="$(tmux display-message -p -t "$TARGET_PANE" '#{pane_pid}')"
  [[ "$pane_pid" == "$TARGET_PID" ]] || die "target tmux pane pid changed"
  current_pid="$(find_cw_process "$pane_pid")" || die "foreground cw process disappeared"
  [[ "$current_pid" == "$TARGET_CW_PID" ]] || die "foreground cw pid changed: expected $TARGET_CW_PID got $current_pid"
  current_start="$(process_start_identity "$current_pid")"
  [[ "$current_start" == "$TARGET_CW_START" ]] || die "foreground cw process identity changed"
  current_path="$(resolve_cw_path "$current_pid")" || die "cannot resolve current cw executable"
  [[ "$current_path" == "$TARGET_CW_PATH" ]] || die "foreground cw executable path changed"
  current_hash="$(sha256_file "$current_path")"
  [[ "$current_hash" == "$TARGET_CW_SHA256" ]] || die "foreground cw executable hash changed"
}

safe_send_keys() {
  assert_target_cw_same
  tmux send-keys -t "$TARGET_PANE" "$@"
}

capture_screen() {
  tmux capture-pane -p -J -t "$TARGET_PANE"
}

capture_text() {
  tmux capture-pane -p -J -S - -t "$TARGET_PANE"
}

capture_ansi() {
  tmux capture-pane -p -e -J -S - -t "$TARGET_PANE"
}

append_no_index_diff() {
  local path="$1"
  local rc=0
  git -C "$WORKSPACE" diff --no-index -- /dev/null "$path" || rc=$?
  case "$rc" in
    0|1) return 0 ;;
    *) return "$rc" ;;
  esac
}

write_workspace_diff() {
  local path
  {
    git -C "$WORKSPACE" diff --no-ext-diff
    while IFS= read -r -d '' path; do
      append_no_index_diff "$path"
    done < <(git -C "$WORKSPACE" ls-files --others --exclude-standard -z)
  } > "$OUT_DIR/final.diff"
}

check_workspace_diff() {
  local path rc
  git -C "$WORKSPACE" diff --check
  while IFS= read -r -d '' path; do
    rc=0
    git -C "$WORKSPACE" diff --no-index --check -- /dev/null "$path" || rc=$?
    case "$rc" in
      0|1) ;;
      *) return "$rc" ;;
    esac
  done < <(git -C "$WORKSPACE" ls-files --others --exclude-standard -z)
}

sync_evidence() {
  capture_text > "$OUT_DIR/tui-transcript.txt" 2>/dev/null || true
  capture_ansi > "$OUT_DIR/tui-transcript.ansi" 2>/dev/null || true
  git -C "$WORKSPACE" status --short > "$OUT_DIR/git-status-after.txt" || true
  write_workspace_diff || true
  if [[ -f "$STORAGE_DIR/process_audit.jsonl" ]]; then
    cp "$STORAGE_DIR/process_audit.jsonl" "$OUT_DIR/process-audit.jsonl"
  fi
  mkdir -p "$OUT_DIR/patchsets" "$OUT_DIR/trusted-evidence" "$OUT_DIR/tasks"
  find "$STORAGE_DIR/patchsets" -maxdepth 1 -type f -name '*.json' -exec cp {} "$OUT_DIR/patchsets/" \; 2>/dev/null || true
  find "$STORAGE_DIR/trusted_evidence" -maxdepth 1 -type f -name '*.json' -exec cp {} "$OUT_DIR/trusted-evidence/" \; 2>/dev/null || true
  find "$STORAGE_DIR/tasks" -maxdepth 1 -type f -name '*.json' -exec cp {} "$OUT_DIR/tasks/" \; 2>/dev/null || true
}

write_acceptance() {
  local status="$1" reason
  reason="$(printf '%s' "$FAILURE_REASON" | tr '\r\n' '  ')"
  {
    printf 'status=%s\n' "$status"
    printf 'model=%s\n' "$LIVE_MODEL"
    printf 'workspace=%s\n' "$WORKSPACE"
    printf 'storage_dir=%s\n' "$STORAGE_DIR"
    printf 'target=%s\n' "$TARGET_PANE"
    printf 'target_label=%s\n' "$TARGET_LABEL"
    printf 'mode=%s\n' "$(if [[ "$AUTO" == 1 ]]; then printf auto; else printf guided; fi)"
    if [[ -n "$reason" ]]; then
      printf 'failure_reason=%s\n' "$reason"
    fi
    printf 'captured_at=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  } > "$OUT_DIR/acceptance.txt"
}

on_exit() {
  sync_evidence
  if [[ "$ACCEPTANCE_FINALIZED" != 1 ]]; then
    write_acceptance "$FINAL_STATUS"
  fi
}
trap on_exit EXIT

wait_for_screen() {
  local marker="$1"
  local timeout="$2"
  local elapsed=0
  while (( elapsed < timeout )); do
    if capture_screen | grep -Fq -- "$marker"; then
      return 0
    fi
    sleep "$POLL_INTERVAL"
    elapsed=$((elapsed + POLL_INTERVAL))
  done
  die "visible marker not found within ${timeout}s: $marker"
}

wait_for_task_jq() {
  local filter="$1"
  local timeout="$2"
  local elapsed=0
  while (( elapsed < timeout )); do
    if [[ -f "$STORAGE_DIR/tasks/current.json" ]] && jq -e "$filter" "$STORAGE_DIR/tasks/current.json" >/dev/null 2>&1; then
      return 0
    fi
    sleep "$POLL_INTERVAL"
    elapsed=$((elapsed + POLL_INTERVAL))
  done
  die "task state did not satisfy: $filter"
}

audit_count() {
  local decision="$1"
  if [[ ! -f "$STORAGE_DIR/process_audit.jsonl" ]]; then
    printf '0\n'
    return
  fi
  jq -s --arg decision "$decision" '[.[] | select(.decision == $decision)] | length' "$STORAGE_DIR/process_audit.jsonl"
}

wait_for_audit_increment() {
  local decision="$1"
  local before="$2"
  local timeout="$3"
  local elapsed=0 current
  while (( elapsed < timeout )); do
    current="$(audit_count "$decision")"
    if (( current > before )); then
      return 0
    fi
    sleep "$POLL_INTERVAL"
    elapsed=$((elapsed + POLL_INTERVAL))
  done
  die "audit marker did not increase: $decision"
}

drive_to_validation() {
  local timeout="$1"
  local elapsed=0 attempts=0 stage pending screen updated waiting_update=""
  while (( elapsed < timeout )); do
    stage="$(jq -r '.stage // ""' "$STORAGE_DIR/tasks/current.json" 2>/dev/null || true)"
    pending="$(jq -r '.pending_patchset_id // ""' "$STORAGE_DIR/tasks/current.json" 2>/dev/null || true)"
    updated="$(jq -r '.updated_at // ""' "$STORAGE_DIR/tasks/current.json" 2>/dev/null || true)"
    screen="$(capture_screen)"
    if [[ "$stage" == "validation" && "$screen" == *"Validate result."* && "$screen" != *"ждём ответ"* ]]; then
      return 0
    fi
    if [[ -n "$pending" ]]; then
      die "unexpected additional PatchSet while advancing to validation: $pending"
    fi
    if [[ "$screen" == *"Execution blocked."* ]]; then
      die "execution continuation failed before validation"
    fi
    if [[ -n "$waiting_update" && "$updated" != "$waiting_update" ]]; then
      waiting_update=""
    fi
    if [[ "$stage" == "execution" && -z "$waiting_update" && "$screen" == *"Continue execution."* && "$screen" != *"ждём ответ"* ]]; then
      attempts=$((attempts + 1))
      (( attempts <= 4 )) || die "execution did not reach validation after $attempts continuations"
      waiting_update="$updated"
      safe_send_keys Enter
    fi
    sleep "$POLL_INTERVAL"
    elapsed=$((elapsed + POLL_INTERVAL))
  done
  die "task did not reach an idle validation screen"
}

wait_for_idle_done() {
  local timeout="$1"
  local elapsed=0 screen
  while (( elapsed < timeout )); do
    screen="$(capture_screen)"
    if jq -e '.stage == "done"' "$STORAGE_DIR/tasks/current.json" >/dev/null 2>&1 &&
       [[ "$screen" == *"Task is done."* && "$screen" != *"ждём ответ"* ]]; then
      return 0
    fi
    sleep "$POLL_INTERVAL"
    elapsed=$((elapsed + POLL_INTERVAL))
  done
  die "task did not reach an idle done screen"
}

send_line() {
  local line="$1"
  if printf '%s' "$line" | grep -Eq '[;&|`$<>]'; then
    die "refusing to send shell-metacharacter input to the TUI pane"
  fi
  printf '\n-> %s\n' "$line"
  safe_send_keys -l -- "$line"
  safe_send_keys Enter
}

confirm_first_decision() {
  local label="$1"
  wait_for_screen "$label" "$PATCH_TIMEOUT"
  if [[ "$AUTO" != 1 ]]; then
    printf 'Inspect the visible %s decision, then press Enter here to confirm it.\n' "$label"
    read -r _
  fi
  safe_send_keys Enter
}

assert_task_tool_result() {
  local task_id="$1"
  local tool="$2"
  jq -e --arg task_id "$task_id" --arg marker "tool=$tool" '
    select(.task_id == $task_id and .decision == "mcp_tool_result" and
      (.reason | contains($marker)) and (.reason | contains("status=ok")))
  ' "$STORAGE_DIR/process_audit.jsonl" >/dev/null || die "task $task_id lacks successful $tool audit"
}

assert_task_read_path() {
  local task_id="$1"
  local path="$2"
  jq -e --arg task_id "$task_id" --arg marker "path=$path" '
    select(.task_id == $task_id and .decision == "mcp_tool_result" and
      (.reason | contains("tool=read_file")) and (.reason | contains($marker)) and
      (.reason | contains("status=ok")))
  ' "$STORAGE_DIR/process_audit.jsonl" >/dev/null || die "task $task_id lacks successful read_file for $path"
}

task_read_path_count() {
  local task_id="$1"
  jq -r --arg task_id "$task_id" '
    select(.task_id == $task_id and .decision == "mcp_tool_result" and
      (.reason | contains("tool=read_file")) and (.reason | contains("status=ok"))) | .reason
  ' "$STORAGE_DIR/process_audit.jsonl" | sed -n 's/.* path=\([^ ]*\).*/\1/p' | sort -u | wc -l | tr -d ' '
}

focus_decision_pane() {
  local pane="$1" attempt marker="decision menu pane=$1"
  for ((attempt = 1; attempt <= 5; attempt++)); do
    if capture_screen | grep -Fq -- "$marker"; then
      return 0
    fi
    if (( attempt < 5 )); then
      safe_send_keys Tab
      sleep 0.2
    fi
  done
  die "cannot focus TUI decision pane: $pane"
}

capture_files_pages() {
  local name="$1"
  local out="$OUT_DIR/files-${name}.txt"
  local previous="" snapshot page reached_end=0
  : > "$out"
  focus_decision_pane files
  safe_send_keys Home
  sleep "$POLL_INTERVAL"
  for ((page = 1; page <= 80; page++)); do
    snapshot="$(capture_screen)"
    if [[ "$snapshot" == "$previous" ]]; then
      reached_end=1
      break
    fi
    {
      printf '\n===== FILES PAGE %02d =====\n' "$page"
      printf '%s\n' "$snapshot"
    } >> "$out"
    previous="$snapshot"
    safe_send_keys PgDn
    sleep 1
  done
  (( reached_end == 1 )) || die "Files capture exceeded 80 pages without reaching the end: $out"
  safe_send_keys End
  focus_decision_pane timeline
  grep -Fq -- "Workspace patch" "$out" || die "Files capture lacks Workspace patch decision: $out"
  grep -Fq -- "diff --git" "$out" || die "Files capture lacks unified diff: $out"
}

assert_patch_contains() {
  local patch_path="$1" marker="$2"
  jq -e --arg marker "$marker" '.files[0].new_content | contains($marker)' "$patch_path" >/dev/null ||
    die "PatchSet content lacks required marker: $marker"
}

assert_file_contains() {
  local path="$1" marker="$2"
  grep -Fq -- "$marker" "$WORKSPACE/$path" || die "$path lacks required marker after Apply: $marker"
}

workspace_evidence_ref() {
  local task_id="$1" patch_id="$2" expected_file="$3" count ref evidence_id evidence_path
  count="$(jq -s --arg task_id "$task_id" --arg patch_id "$patch_id" '
    [.[] | select(.task_id == $task_id and .decision == "workspace_patch_applied" and
      (.reason | contains("patchset_id=" + $patch_id)))] | length
  ' "$STORAGE_DIR/process_audit.jsonl")"
  (( count == 1 )) || die "expected one Apply audit for task $task_id and PatchSet $patch_id, got $count"
  ref="$(jq -sr --arg task_id "$task_id" --arg patch_id "$patch_id" '
    [.[] | select(.task_id == $task_id and .decision == "workspace_patch_applied" and
      (.reason | contains("patchset_id=" + $patch_id)))][0].evidence_refs[0] // ""
  ' "$STORAGE_DIR/process_audit.jsonl")"
  case "$ref" in app:evidence:v2:*) ;; *) die "Apply audit has no durable workspace evidence ref" ;; esac
  evidence_id="${ref#app:evidence:v2:}"
  evidence_path="$STORAGE_DIR/trusted_evidence/$evidence_id.json"
  [[ -f "$evidence_path" ]] || die "workspace evidence record missing: $evidence_path"
  jq -e --arg task_id "$task_id" --arg patch_id "$patch_id" --arg expected_file "$expected_file" '
    .task_id == $task_id and .patchset_id == $patch_id and .kind == "workspace_patch" and
    .source == "workspace_patch" and .exit_code == 0 and .sha256 != "" and
    (.paths == [$expected_file])
  ' "$evidence_path" >/dev/null || die "workspace evidence is not exactly bound to task/PatchSet/path"
  printf '%s\n' "$ref"
}

run_goal() {
  local name="$1"
  local goal="$2"
  local expected_file="$3"
  local applied_before task_id patch_id patch_path read_count evidence_ref marker
  send_line "$goal"
  wait_for_screen "Approve plan" "$PLAN_TIMEOUT"
  confirm_first_decision "Approve plan"
  wait_for_screen "Apply patch" "$PATCH_TIMEOUT"
  wait_for_task_jq '.stage == "execution" and .pending_patchset_id != ""' "$PATCH_TIMEOUT"
  task_id="$(jq -r '.id' "$STORAGE_DIR/tasks/current.json")"
  patch_id="$(jq -r '.pending_patchset_id' "$STORAGE_DIR/tasks/current.json")"
  patch_path="$STORAGE_DIR/patchsets/$patch_id.json"
  [[ -f "$patch_path" ]] || die "persisted PatchSet missing: $patch_path"
  jq -e --arg task_id "$task_id" --arg expected_file "$expected_file" '
    .task_id == $task_id and .status == "pending" and ([.files[].path] == [$expected_file])
  ' "$patch_path" >/dev/null || die "PatchSet $patch_id is not scoped exactly to $expected_file and task $task_id"
  assert_task_tool_result "$task_id" stage_file_change
  case "$name" in
    goal-1-map)
      assert_task_tool_result "$task_id" search_project
      for marker in internal/mcp/project_server.go internal/mcp/project_server_test.go internal/workspace/workspace_test.go; do
        assert_task_read_path "$task_id" "$marker"
        assert_patch_contains "$patch_path" "$marker"
      done
      assert_patch_contains "$patch_path" ProjectToolOutputLimit
      read_count="$(task_read_path_count "$task_id")"
      (( read_count >= 3 )) || die "goal 1 task $task_id read only $read_count unique paths"
      GOAL_ONE_TASK_ID="$task_id"
      ;;
    goal-2-readme)
      assert_task_read_path "$task_id" README.md
      assert_task_read_path "$task_id" docs/day34-project-tools-map.md
      assert_task_read_path "$task_id" internal/mcp/project_server.go
      for marker in read_file search_project git_diff stage_file_change start_line max_results scope if_sha256 workspace_written=false docs/day34-project-tools-map.md; do
        assert_patch_contains "$patch_path" "$marker"
      done
      jq -r '.unified_diff' "$patch_path" | grep -Eq '^\+[^+].*if_sha256' ||
        die "README PatchSet does not add the required if_sha256 schema documentation"
      GOAL_TWO_TASK_ID="$task_id"
      ;;
  esac
  {
    printf 'task_id=%s\n' "$task_id"
    printf 'patchset_id=%s\n' "$patch_id"
    printf 'expected_file=%s\n' "$expected_file"
  } > "$OUT_DIR/${name}-ids.txt"
  capture_files_pages "$name"
  grep -Fq -- "$expected_file" "$OUT_DIR/files-${name}.txt" || die "PatchSet preview lacks expected file: $expected_file"
  applied_before="$(audit_count workspace_patch_applied)"
  if [[ "$AUTO" != 1 ]]; then
    printf 'The full Files diff is saved. Press Enter here to Apply it.\n'
    read -r _
  fi
  safe_send_keys Enter
  wait_for_audit_increment workspace_patch_applied "$applied_before" "$PATCH_TIMEOUT"
  jq -e --arg task_id "$task_id" --arg patch_id "$patch_id" '
    select(.task_id == $task_id and .decision == "workspace_patch_applied" and
      (.reason | contains("patchset_id=" + $patch_id)))
  ' "$STORAGE_DIR/process_audit.jsonl" >/dev/null || die "Apply audit is not bound to task $task_id and PatchSet $patch_id"
  wait_for_task_jq '.pending_patchset_id == null or .pending_patchset_id == ""' "$PATCH_TIMEOUT"
  evidence_ref="$(workspace_evidence_ref "$task_id" "$patch_id" "$expected_file")"
  printf 'evidence_ref=%s\n' "$evidence_ref" >> "$OUT_DIR/${name}-ids.txt"
  case "$name" in
    goal-1-map)
      for marker in ProjectToolOutputLimit internal/mcp/project_server.go internal/mcp/project_server_test.go internal/workspace/workspace_test.go; do
        assert_file_contains "$expected_file" "$marker"
      done
      ;;
    goal-2-readme)
      for marker in read_file search_project git_diff stage_file_change start_line max_results scope if_sha256 workspace_written=false docs/day34-project-tools-map.md; do
        assert_file_contains "$expected_file" "$marker"
      done
      ;;
  esac

  drive_to_validation "$DONE_TIMEOUT"
  send_line "Проведи строгую проверку результата по критериям и доверенному evidence приложения. Если замечаний нет, заяви ready_for_done."
  wait_for_idle_done "$DONE_TIMEOUT"
  sync_evidence
}

initial_screen="$(capture_screen)"
[[ "$initial_screen" == *"$LIVE_MODEL"* ]] || die "visible TUI does not show required model $LIVE_MODEL"
[[ "$initial_screen" == *"codingwriter v$EXPECTED_VERSION"* ]] || die "visible TUI does not show required build $EXPECTED_VERSION"
[[ "$initial_screen" != *"fake/model"* && "$initial_screen" != *"model=fake"* ]] || die "fake model detected"

git -C "$WORKSPACE" status --short > "$OUT_DIR/git-status-before.txt"
git -C "$WORKSPACE" diff --no-ext-diff > "$OUT_DIR/before.diff"
{
  printf 'workspace=%s\n' "$WORKSPACE"
  printf 'head=%s\n' "$WORKSPACE_HEAD"
  printf 'expected_head=%s\n' "$EXPECTED_HEAD"
  printf 'detached=true\n'
  printf 'storage_fresh=true\n'
  printf 'storage_dir=%s\n' "$STORAGE_DIR"
  printf 'target=%s (%s)\n' "$TARGET_PANE" "$TARGET_LABEL"
  printf 'target_command=%s\n' "$TARGET_COMMAND"
  printf 'cw_pid=%s\n' "$TARGET_CW_PID"
  printf 'cw_path=%s\n' "$TARGET_CW_PATH"
  printf 'expected_cw_path=%s\n' "$EXPECTED_CW_PATH"
  printf 'cw_sha256=%s\n' "$TARGET_CW_SHA256"
  printf 'cw_started=%s\n' "$TARGET_CW_START"
  printf 'cw_command=%s\n' "$TARGET_CW_COMMAND"
  printf 'cw_version=%s\n' "$TARGET_CW_VERSION"
  printf 'cw_commit=%s\n' "$TARGET_CW_COMMIT"
  printf 'pane_size=%sx%s\n' "$TARGET_WIDTH" "$TARGET_HEIGHT"
  printf 'model=%s\n' "$LIVE_MODEL"
  printf 'api_key_present_in_cw_process=true\n'
  printf 'fake_provider_present_in_cw_process=false\n'
} > "$OUT_DIR/preflight.txt"

cat <<EOF
Day 34 real TUI acceptance
target: $TARGET_PANE ($TARGET_LABEL)
workspace: $WORKSPACE
storage: $STORAGE_DIR
evidence: $OUT_DIR
mode: $(if [[ "$AUTO" == 1 ]]; then printf auto; else printf guided; fi)
EOF

GOAL_ONE='Найди все использования ProjectToolOutputLimit в исходном коде внутри internal. Сам прочитай и проанализируй каждый найденный файл, затем создай docs/day34-project-tools-map.md: перечисли точные пути, роль каждого файла и тестовое покрытие. Работай через project tools. Покажи единый PatchSet и жди Apply.'
GOAL_TWO='Сверь README с фактическими schemas встроенных project tools и с созданной картой. Сам прочитай README, код tools и docs/day34-project-tools-map.md. Обнови только README.md. Добавь компактный контракт inputs для read_file, search_project, git_diff и stage_file_change. Явно укажи start_line, max_results, scope, if_sha256 и workspace_written=false. Код не меняй. Покажи единый PatchSet и жди Apply.'

run_goal "goal-1-map" "$GOAL_ONE" "docs/day34-project-tools-map.md"
send_line "/task close"
wait_for_screen "task focus: none" "$PLAN_TIMEOUT"
run_goal "goal-2-readme" "$GOAL_TWO" "README.md"

[[ -n "$GOAL_ONE_TASK_ID" && -n "$GOAL_TWO_TASK_ID" && "$GOAL_ONE_TASK_ID" != "$GOAL_TWO_TASK_ID" ]] ||
  die "the two scenarios did not produce distinct task IDs"

sync_evidence

[[ -f "$STORAGE_DIR/process_audit.jsonl" ]] || die "process audit missing"
applied_count="$(find "$STORAGE_DIR/patchsets" -maxdepth 1 -type f -name '*.json' -print0 | xargs -0 jq -s '[.[] | select(.status == "applied")] | length')"
(( applied_count == 2 )) || die "expected exactly 2 applied PatchSets, got $applied_count"
audit_applied="$(audit_count workspace_patch_applied)"
(( audit_applied == 2 )) || die "expected exactly 2 workspace_patch_applied events, got $audit_applied"

grep -Fq -- 'tool=search_project' "$STORAGE_DIR/process_audit.jsonl" || die "search_project audit missing"
grep -Fq -- 'tool=stage_file_change' "$STORAGE_DIR/process_audit.jsonl" || die "stage_file_change audit missing"
read_path_count="$(jq -r 'select(.decision == "mcp_tool_result" and (.reason | contains("tool=read_file"))) | .reason' "$STORAGE_DIR/process_audit.jsonl" | sed -n 's/.* path=\([^ ]*\).*/\1/p' | sort -u | wc -l | tr -d ' ')"
(( read_path_count >= 3 )) || die "expected at least 3 unique read_file paths, got $read_path_count"

workspace_evidence_count="$(find "$STORAGE_DIR/trusted_evidence" -maxdepth 1 -type f -name '*.json' -print0 | xargs -0 jq -s '[.[] | select(.kind == "workspace_patch")] | length')"
(( workspace_evidence_count == 2 )) || die "expected exactly 2 workspace_patch evidence records, got $workspace_evidence_count"

actual_files="$(git -C "$WORKSPACE" status --porcelain=v1 --untracked-files=all | cut -c4- | LC_ALL=C sort)"
expected_files="$(printf '%s\n' README.md docs/day34-project-tools-map.md | LC_ALL=C sort)"
[[ "$actual_files" == "$expected_files" ]] || die "unexpected changed files: $actual_files"
git -C "$WORKSPACE" diff --cached --quiet || die "TUI unexpectedly staged Git index changes"
check_workspace_diff || die "final diff has whitespace errors"
for marker in ProjectToolOutputLimit internal/mcp/project_server.go internal/mcp/project_server_test.go internal/workspace/workspace_test.go; do
  assert_file_contains docs/day34-project-tools-map.md "$marker"
done
for marker in read_file search_project git_diff stage_file_change start_line max_results scope if_sha256 workspace_written=false docs/day34-project-tools-map.md; do
  assert_file_contains README.md "$marker"
done

FINAL_STATUS="pass"
sync_evidence
write_acceptance "$FINAL_STATUS"
cat >> "$OUT_DIR/acceptance.txt" <<EOF
applied_patchsets=$applied_count
workspace_patch_applied_events=$audit_applied
unique_read_file_paths=$read_path_count
workspace_patch_evidence=$workspace_evidence_count
goal_1_task_id=$GOAL_ONE_TASK_ID
goal_2_task_id=$GOAL_TWO_TASK_ID
changed_files=README.md,docs/day34-project-tools-map.md
EOF
ACCEPTANCE_FINALIZED=1

cat <<EOF

DAY34_TUI_PASS target=$TARGET_PANE
transcript: $OUT_DIR/tui-transcript.txt
ansi: $OUT_DIR/tui-transcript.ansi
goal 1 Files: $OUT_DIR/files-goal-1-map.txt
goal 2 Files: $OUT_DIR/files-goal-2-readme.txt
audit: $OUT_DIR/process-audit.jsonl
diff: $OUT_DIR/final.diff
acceptance: $OUT_DIR/acceptance.txt
EOF

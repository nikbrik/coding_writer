# Goal: Day 25 - RAG mini-chat with task memory

## Context

Implement Day 25 in `coding_writer` as production-like behavior in the real
`cw` TUI, not as a separate demo-only chat. Existing RAG, citations, grounding,
short memory, task state, and TUI surfaces must be reused.

## Acceptance criteria

- `cw --tui` with `/rag on` retrieves RAG context before every normal chat
  question and shows it in TUI.
- Every RAG-grounded answer contains `## Ответ`, `## Источники`, and
  `## Цитаты`.
- Source lines include `source`, `path`, `section`, `chunk_id`, and `score`.
- Quote lines are exact retrieved chunk fragments, not invented quotes.
- Weak context returns `не знаю`, asks for clarification, and does not invent
  sources or quotes.
- Task memory stores the dialogue goal, user clarifications, fixed constraints,
  and terms.
- Task memory is persisted in task state, survives restart/resume, and is
  included in prompts.
- Short history is not the only mechanism preserving the goal over 10-15 turns.
- Two long 10-15 message scenarios run through real `cw` TUI with real models.
- Final scenario answers preserve the original goal, constraints, and terms.
- Fake provider is used only for automated unit/integration tests, not as the
  primary user-facing proof.
- Version is bumped as a feature release.
- `scripts/build-cw.sh` is run and `cw --version` reports the new version.
- A Day 25 demo doc/driver exists for repeating the TUI scenarios.
- Implemented feature is self-reviewed for bugs and review findings are fixed or
  explicitly justified.
- Repo harness evolution is run after the significant task.

## Constraints

- Primary acceptance proof must use real `cw` TUI.
- Do not replace acceptance with `cw chat --once`, direct storage edits,
  debug-only commands, or fake-only tests.
- Use the existing RAG pipeline, citations/grounding validator, memory/task
  architecture.
- Do not add a separate web UI or parallel mini-chat unless unavoidable.
- Do not save task memory as global long-term preference.
- Do not save secrets.
- Keep `day11.md`, `day12.md`, and `03-memory-state-notes.md` unchanged.

## Blast radius

- `internal/app`
- `internal/tasks`
- `internal/process`
- `internal/prompting`
- `internal/tui`
- `internal/cli`
- `internal/providers` fake provider support for tests
- `docs/day25-*`
- `scripts/day25-*`
- `tests`
- `VERSION`

## Verification checklist

- `go test ./internal/tasks ./internal/process ./internal/prompting ./internal/tui ./internal/cli ./internal/rag ./tests`
- `go test ./...`
- `scripts/build-cw.sh`
- `zsh -ic 'command -v cw && cw --version'`
- Real `cw --tui` run with real model and two 10-15 message Day 25 scenarios.

## Progress log

- Created goal file from user-provided Day 25 objective.
- Added persisted `task_memory` to `TaskState`: goal, clarifications,
  constraints, terms, updated_at.
- Added `tasks.Manager.MergeTaskMemory` with trim, dedup, caps, persistence,
  lost-update guard, and secret blocking.
- Added semantic task-memory extraction through the existing validator provider.
- Wired task-memory extraction after accepted RAG answers, weak-context unknown
  answers, and fail-closed grounding fallback answers.
- Added task-memory visibility to `/task current` text output and TUI plan view.
- Added fake validator support only for automated tests.
- Added unit/integration tests for task memory persistence, RAG answer update,
  prompt inclusion, CLI text, and TUI view.
- Ran `go test ./internal/tasks ./internal/process ./internal/tui ./internal/cli`
  successfully with approved Go cache access.
- Added repeatable Day 25 manual TUI demo doc and tmux driver.
- Bumped `VERSION` from `0.5.0` to `0.6.0`.
- Added direct production prompt-builder test for `task_memory` inside
  `task.current`.
- Ran required targeted suite:
  `go test ./internal/tasks ./internal/process ./internal/prompting ./internal/tui ./internal/cli ./internal/rag ./tests`.
- Ran full suite: `go test ./...`.
- Ran `scripts/build-cw.sh`; built `cw version 0.6.0`.
- Ran `zsh -ic 'command -v cw && cw --version'`; output points to
  `.codingwriter/bin/cw` and reports `cw version 0.6.0`.
- Ran `bash -n scripts/day25-tui-driver.sh` and
  `scripts/day25-tui-driver.sh --help`.
- Attempted real TUI run with external `google/gemini-3.1-flash-lite`; blocked
  by approval reviewer because RAG chunks/task context may be sent to an
  external provider.
- Checked local Ollama with escalation. Day 25 local chat models
  `qwen2.5:3b`, `qwen2.5:1.5b`, and `qwen2.5:0.5b` were present and were
  removed after the user asked to keep only `bge-m3`; verified that only
  `bge-m3:latest` remains.

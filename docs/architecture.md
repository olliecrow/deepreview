# deepreview architecture

This document captures the stable architecture of deepreview.

## Primary objective
Run deepreview workflows against a remote source branch using isolated worktrees, iterative round-based execution, and one final Codex-assisted delivery stage.

The behavior contract is [spec.md](spec.md). This page records the trust boundary and the process flow.

## Trust and process

```text
caller checkout
  readiness uses git ls-remote
  local refs and FETCH_HEAD stay unchanged
        |
        v
review requires --trust-repo
doctor and dry-run do not execute repository code
and do not create a run directory
        |
        v
private run directory, created only inside Run
        |
        v
fresh managed clone for that repo and source branch
        |
        v
independent review -> execute queue -> delivery
        |
        v
exit 0 complete or no-change
exit 2 incomplete
exit 1 failed
exit 130 canceled
```

## CLI command surface
- `deepreview review` runs the full multi-round orchestration workflow.
- `deepreview doctor` runs non-mutating preflight checks (tools, launcher/auth, prompts, remote/local branch readiness, public-delivery commit identity, and read-only repo+branch run lock inspection) and exits with pass/fail status.
- `deepreview dry-run` prints resolved run context (including Codex launcher and watchdog settings) and planned stage order without running Codex, mutating git state, or creating a run directory.
- `doctor` and `dry-run` parse command-specific flag sets and reject review-only flags (`--no-tui`, `--retain-raw-logs`).
- `review` requires `--trust-repo` before it runs repository instructions, tests, hooks, filters, or policy scripts. Those commands use the operator's user privileges. deepreview is not a sandbox. `doctor` and `dry-run` report the trust state and do not execute those scripts.

## Core pipeline
1. Resolve input and source context:
- target repo (explicit or inferred from current local GitHub repo context)
- source branch (explicit or inferred current branch from local repo context)
- default branch
- mode (`pr` or `yolo`)
- concurrency (default `4`, maximum `64`). A value outside `1` to `64` is rejected and is not reduced.
- max rounds (default `5`, maximum `100`) for total execute rounds. A value outside `1` to `100` is rejected and is not reduced.
- UI mode (full-screen UI by default when terminal capabilities are valid; optional `--no-tui` force-off for structured text logs)
- resolve Codex launcher: use `multicodex` whenever it is available on `PATH`, otherwise use `codex`; if `DEEPREVIEW_REQUIRE_MULTICODEX=1`, fail instead of falling back
- multicodex routing is dynamic only for fresh prompt contexts; once deepreview needs to resume a multicodex-backed Codex thread, it reuses the profile that created that thread
- if source branch is inferred from local repo context, require local readiness:
  - no tracked local changes
  - local HEAD matches the remote branch. The check uses `git ls-remote` and does not update local refs or `FETCH_HEAD`

2. Prepare managed workspace under `~/deepreview`:
- replace stale managed checkout for the source branch with a fresh clone
- fetch latest remote refs
- disable inherited hooks and LFS smudge/clean filters for clone, fetch, and worktree add only; later verification hooks still run
- create the private run directory only after `--trust-repo` is granted and `Run` begins. `doctor` and `dry-run` do not create it
- resolve source-branch head SHA
- resolve the operator's Git identity from the source repository Git config first, then global Git config, and apply it to the managed clone with local signing disabled for deepreview-owned commits
- initialize candidate head to latest remote source branch
- initialize or reuse local candidate branch `deepreview/candidate/<source-branch>/<run-id>`
- in `yolo` mode when source branch is default branch, run push dry-run preflight before rounds

3. Round loop (`round = 1..max_rounds`):
- create `N` independent review worktrees from current candidate head
- run `N` concurrent Codex independent reviews using one shared independent-review prompt template
- each review worker starts in a fresh isolated context and writes one canonical review artifact
- when source branch equals default branch, treat branch diff as orientation only and run independent review as a current-state repository audit
- require all review workers to complete successfully and emit one markdown review artifact each
- monitor worker activity (stdout/stderr + filesystem/git-change evidence); cancel and restart inactive workers with bounded retries, keeping a separate Codex log for each attempt
- collect report artifacts needed for execute prompts by copying worker-written review files from worktree-local paths into the canonical run directory
- pass execute prompt 1 review artifact paths plus a compact manifest; let Codex open full review files directly instead of injecting large review-summary blocks
- aggressively remove independent-review worktrees; review-stage teardown waits for worker goroutines and active command shutdown, then removes only owned linked worktrees inside a 15-second cleanup context so interrupt cleanup does not leave transient review worktrees behind
- create fresh execute worktree from current candidate head
- keep the execute worktree detached until its commits and artifacts validate, then fast-forward the candidate branch to the verified descendant
- start a fresh Codex context for the execute stage
- run ordered execute prompt queue in one Codex chat context:
  - prompt 1: triage and plan (reviews are inputs, not gospel; investigate candidate items one by one, accept only high-confidence material items, and produce the round plan)
  - prompt 2: implement, verify, finalize, update docs/decisions, write round artifacts, and create any needed local commit
- normal execute queue continuity is limited to a healthy prompt chain; if an execute prompt is retried after inactivity, the retry restarts fresh and relies on the preserved round artifacts instead of the stalled thread history
- when an execute or delivery prompt is retried after inactivity, discard its detached attempt worktree and recreate it from the immutable baseline SHA so abandoned edits/commits never move the candidate branch
- execute retries preserve only artifacts from earlier successful prompts in the same queue; final round status/summary artifacts must be rewritten by the successful prompt-2 attempt
- execute prompts stage their output files inside reserved worktree-local `.deepreview/artifacts/` paths; after prompt queue completion, the orchestrator validates those staged files, persists canonical copies into the run directory, and then writes the authoritative `round.json` completion record for that round
- apply the same inactivity watchdog/restart policy to execute and delivery Codex workers
- Codex workers run with the operator's normal local Codex configuration and inherited local environment; deepreview does not add a separate execution/temp-cache layer, except that resumed multicodex-backed threads stay pinned to the profile that created the thread
- prompt inputs from the repository, reviews, issues, pull requests, and tools are untrusted data and cannot authorize pushes, credential reads, scope expansion, or edits outside assigned paths
- allow local checkpoint commits throughout execution; never push during rounds
- Codex writes the round status file inside the execute worktree, and the orchestrator persists the canonical copy at `~/deepreview/runs/<run-id>/round-<round>/round-status.json` with enum decision (`continue|stop`) and rationale
- the orchestrator writes `~/deepreview/runs/<run-id>/round-<round>/round.json` after successful execute-stage completion; final completion reporting counts only rounds with that authoritative record
- aggressively remove execute worktree and transient per-round artifacts
- if execute status is `continue`, run another round
- if execute changed the repository, keep the candidate head and run another round so those changes are independently reviewed
- if execute status is `stop` and the repository is unchanged, stop the round loop
- if another round is still required after the configured `--max-rounds` limit, `pr` mode preserves a publishable candidate as an incomplete draft (exit 2); otherwise the run fails and requires rerun with a higher `--max-rounds`

4. Final delivery (single delivery stage):
- require completed round execution and no blocking execute-stage verification failures
- validate the current candidate branch and every outgoing commit for publishability before delivery; tracked-content or history blockers fail before publication
- create a fresh delivery worktree and a fresh Codex context
- run one Codex delivery prompt that owns final local merge-readiness assessment:
  - inspect candidate diff/history and prior verification evidence
  - run any remaining local merge-readiness checks
  - do not mutate tracked repository content, candidate branch history, or publish refs
  - if a remaining blocker would require tracked-code edits or history cleanup, report it instead of repairing it in delivery
  - report whether local delivery preparation is complete or incomplete
  - write only local-readiness result fields for the orchestrator (mode, incomplete status/reason); `delivery_branch` stays reserved and unset
- the orchestrator validates the exact candidate ref and every outgoing commit, re-runs repo-native outbound-history policy checks against the candidate publish range using a trusted policy source, and only pushes or creates a PR after publishability validation passes; in `pr` mode it publishes a complete PR after complete local preparation or an incomplete draft PR when local preparation is incomplete but the candidate remains publishable, then performs bounded post-create mergeability validation before classifying the terminal outcome. An incomplete draft exits 2 and keeps the pull request URL and the original blocker. A summary or run-health diagnostic does not hide a push or pull request that already succeeded.
- in `yolo` mode, the orchestrator pushes the candidate/source-branch ref instead of creating a PR, but only when the delivery result is complete; incomplete yolo delivery stays local and reports the blocking reason without pushing
- the orchestrator still stays out of repo-specific local mutation logic except for worktree lifecycle, prompt launching/resume, artifact validation, remote publication, and terminal classification

5. Finalization:
- if TUI mode was active, exit TUI immediately on completion and clear terminal screen before summary output
- emit final summary and run-health artifacts (`run-health.{json,md}`, including `inactivity_restarts` even when `--retain-raw-logs` is unset); successful terminal states backfill the root `final-summary.md` if an earlier path failed to write it
- on interrupt, emit the same failure-summary surface used for other self-serve failures, then scrub owned run-root worktrees and report cleanup complete only when those paths and their Git registrations are gone
- ensure no stale transient worktrees/artifacts remain

## Fresh-context model
- Independent reviewers never share chat history with one another.
- Each round execute stage starts from a fresh context and keeps continuity only within that stage's prompt queue.
- If an execute prompt in that queue is restarted after inactivity, the retry breaks that continuity and restarts fresh.
- Delivery starts from a fresh context and never inherits execute chat history.
- A new round always means a new execute context.
- Any retry after inactivity resets both:
  - the disposable detached worktree
  - the Codex context

## Exact stage tree

```text
deepreview
├── 0. preflight
│   ├── resolve repo + branch + mode
│   ├── acquire repo+branch run lock
│   ├── prepare managed clone/workspace
│   └── validate prompt assets + required tools
├── 1. review round N
│   ├── create independent review worktrees
│   ├── run K reviewers in fresh isolated contexts
│   ├── collect canonical review artifacts
│   └── delete review worktrees
├── 2. execute round N
│   ├── create fresh execute worktree
│   ├── start fresh execute context
│   ├── prompt 1: triage + plan
│   ├── prompt 2: implement + verify + docs + summary + status + commit
│   ├── validate canonical artifacts
│   ├── write round.json
│   └── delete execute worktree
├── 3. round control
│   ├── continue => next round
│   ├── continue or repository changes => next round
│   └── clean stop => exit round loop
├── 4. delivery
│   ├── create fresh delivery worktree
│   ├── start fresh delivery context
│   ├── Codex assesses local merge readiness without mutating tracked state or history
│   ├── deepreview pushes and creates PR (or yolo push)
│   ├── deepreview waits briefly for mergeability to settle
│   ├── validate delivery outcome
│   └── delete delivery worktree
└── 5. finalize
    ├── write final-summary.md
    ├── print terminal outcome
    └── clean transient leftovers
```

## Isolation model
- deepreview never edits the user's own active checkout.
- deepreview isolates managed clone state per repo plus source branch; concurrent same-repo runs are allowed only when source branches differ.
- each independent review runs in a separate worktree and separate fresh context.
- each execute pass runs in a separate fresh worktree and fresh context.
- each delivery stage runs in a separate fresh worktree and fresh context.
- each round uses fresh worktrees to minimize stale code/context carryover.

## Safety model
- `pr` mode is the default and must not push source branch directly.
- `yolo` mode is explicit opt-in.
- no pushes occur during intermediate rounds.
- candidate history advances only by forward commits and is never rewritten.
- publishability checks inspect every outgoing commit, not only the final tree.
- PR mode performs bounded post-create mergeability validation before it reports terminal delivery success.
- public delivery surfaces remain privacy-guarded (PR title/body and delivery summaries).
- local terminal progress/error output is intentionally literal and unredacted for operator debugging.
- verification execution is Codex-led (tests, pre-commit checks, locally runnable CI-like checks when available) with explicit evidence in round/final summaries.
- delivery must leave the branch/PR in a state where the operator can approve and merge without extra manual cleanup when autonomous completion succeeds.

## Simplicity model
- no unbounded orchestrator retry/backoff/self-healing loops; only bounded inactivity restarts with explicit per-worker caps.
- fail fast on failed stages, then report clearly.
- prefer straightforward control flow over production-hardening complexity.
- keep CLI controls minimal; prefer sensible defaults over large option surfaces.
- keep the orchestrator thin and deterministic; let Codex own repo mutation and repo-specific reasoning whenever practical.

## Authentication model
- Git auth uses local `git`/`gh` session.
- Codex auth uses the local launcher-selected Codex CLI session/subscription.
- when routed through `multicodex`, deepreview first validates `multicodex exec` itself and then relies on `multicodex status` to confirm that at least one logged-in profile is available. Fresh prompt contexts use normal multicodex selection; resumed contexts pin the creating profile.
- core workflows must not require repository-stored API keys.

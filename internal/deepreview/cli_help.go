package deepreview

import (
	"fmt"
	"os"
)

func MainHelpText() string {
	return `deepreview

Deep branch review orchestrator using isolated worktrees plus Codex.

Usage:
  deepreview review [<repo>] [--source-branch <branch>] [options]
  deepreview doctor [<repo>] [--source-branch <branch>] [options]
  deepreview dry-run [<repo>] [--source-branch <branch>] [options]
  deepreview completion [bash|zsh]
  deepreview help
  deepreview --help

Commands:
  review    Run the deepreview pipeline for one source branch.
  doctor    Run non-mutating preflight checks for a planned run.
  dry-run   Print the planned execution order without mutating anything.
  completion Print shell tab-completion script output.
  help      Show this help text.

Get command-specific help:
  deepreview review --help
  deepreview doctor --help
  deepreview dry-run --help
  deepreview completion --help
`
}
func ReviewHelpText() string {
	return fmt.Sprintf(`deepreview review

Run a deep, multi-stage review pipeline against a source branch in an isolated workspace.

What this command does:
  1) Clones/fetches a branch-scoped managed copy of the repository under ~/deepreview (or override env).
  2) Runs independent review workers in isolated worktrees.
  3) Runs two execute-stage prompts in one fresh Codex thread: triage+plan, then implement+verify+finalize.
  4) Repeats rounds up to max rounds while another round is still required.
     A `+"`continue`"+` decision always forces another round.
     Repository changes always force another review round.
     A `+"`stop`"+` with no repository changes ends the loop.
  5) Delivers once at the end:
     - mode=pr (default): runs one fresh Codex delivery stage for final local merge-readiness assessment, validates the exact reviewed history, then deepreview pushes, opens the PR, and performs bounded post-create mergeability validation
     - mode=yolo: pushes directly to source branch

Usage:
  deepreview review [<repo>] [--source-branch <branch>] [--concurrency N] [--max-rounds N] [--mode pr|yolo] [--yolo] [--no-tui] [--trust-repo] [--retain-raw-logs]

Arguments:
  <repo>
    Repository locator. Supported forms:
      - local git repo path (directory containing .git and a supported GitHub or local filesystem origin remote)
      - owner/repo
      - GitHub remote URL (HTTPS, SSH, or SCP-style GitHub clone URL)
    Context:
      Local path mode reads remote.origin.url and clones/fetches in managed workspace.
      deepreview never runs review work directly in your local repo directory.
      PR mode requires a GitHub-backed remote; local filesystem origin remotes are rejected for `+"`--mode pr`"+`.

Inference behavior:
  If <repo> is omitted:
    deepreview infers repo from the current directory when it is a valid GitHub repo
    (git repo with origin remote resolvable to github owner/repo).

  If --source-branch is omitted:
    deepreview infers the current branch from local repo context.
    Before continuing, deepreview verifies branch readiness:
      - no tracked (non-untracked) local changes
      - local branch is synchronized with upstream remote branch
    If not synchronized, deepreview errors and asks you to commit/push/pull first.

Optional source branch:
  --source-branch <branch>
    Source branch to review. If omitted, inferred from local repo context when available.

Optional flags:
  --concurrency <int>   (default: %d, maximum: %d)
    Number of independent review workers (separate worktrees).
    Higher means more parallel review coverage but more local load.
    A value outside 1 to %d is rejected. deepreview does not reduce it.

  --max-rounds <int>    (default: %d, maximum: %d)
    Maximum review/execute rounds before stopping.
    A value outside 1 to %d is rejected. deepreview does not reduce it.
    `+"`continue`"+` always requires another round.
    Repository changes require another review round even when the decision is `+"`stop`"+`.
    A `+"`stop`"+` with no repository changes ends the loop.
    If another round is still required after max rounds, `+"`pr`"+` mode preserves a publishable candidate as an incomplete draft (exit 2); otherwise deepreview fails and asks you to rerun with a higher limit.

  --mode <pr|yolo>      (default: %s)
    Delivery strategy:
      pr   -> open a pull request into the original source branch (GitHub-backed repos only)
      yolo -> push directly to source branch
    Values are case-insensitive.

  --yolo                (default: false)
    Alias for --mode yolo. If set, it overrides --mode.

  --no-tui              (default: false)
    Force structured text progress logs (disables full-screen terminal user interface).
    Default behavior enables terminal user interface when terminal capabilities are valid.

  --trust-repo          (default: false)
    Required before review runs repository instructions, tests, hooks, filters,
    and policy scripts with your user privileges. deepreview is not a sandbox.
    doctor and dry-run show this state and do not execute those scripts.

  --retain-raw-logs     (default: false)
    Keep raw Codex stdout JSONL and stderr logs under this run's directory.
    Those files can contain source, credentials, and prompts. Delete the run
    directory under runs/ when you no longer need them.

Environment overrides:
  DEEPREVIEW_WORKSPACE_ROOT   (default: ~/deepreview)
    Root for managed repos + run artifacts.

  DEEPREVIEW_PROMPTS_ROOT     (optional)
    Directory path that replaces the embedded prompt pack.

  DEEPREVIEW_CALLER_CWD       (optional)
    Explicit caller working directory override for repo/branch inference.
    This override is honored even when wrappers launch deepreview from another repo
    or a non-repo directory.

  DEEPREVIEW_GIT_BIN          (default: git)
  DEEPREVIEW_CODEX_BIN        (default: codex)
    Fallback `+"`codex`"+` binary override used only when `+"`multicodex`"+` is unavailable.
  DEEPREVIEW_GH_BIN           (default: gh)
    Tool binary overrides (name or absolute path).

  DEEPREVIEW_REQUIRE_MULTICODEX (default: off)
    Require `+"`multicodex exec`"+` for prompt runs. When unset, deepreview prefers
    `+"`multicodex`"+` from PATH when available and otherwise falls back to `+"`codex exec`"+`.

  DEEPREVIEW_REVIEW_INACTIVITY_SECONDS (default: %d)
    Maximum time a worker can run with no evidence of activity before it is restarted.
    Set to 0 to disable inactivity restarts.

  DEEPREVIEW_REVIEW_ACTIVITY_POLL_SECONDS (default: %d)
    Poll interval for activity signals (stdout/stderr output plus filesystem/git-change evidence).

  DEEPREVIEW_REVIEW_MAX_RESTARTS (default: %d)
    Maximum inactivity-triggered restarts per worker before the stage fails.

Operational defaults:
  Codex execution uses your normal local Codex config/profile for model, approvals, and network access.
  Codex prompt timeout per prompt: %ds
  Run ID: auto-generated UTC timestamp + random suffix

Exit codes:
  0   complete or no-change
  2   incomplete (draft PR may exist; not success)
  1   failed
  130 canceled by user interrupt

Examples:
  deepreview review /path/to/repo --source-branch feature/login --trust-repo
  deepreview review owner/repo --source-branch feature/login --trust-repo --concurrency 6 --max-rounds 2
  deepreview review owner/repo --source-branch feature/login --trust-repo --mode yolo
  deepreview review owner/repo --source-branch feature/login --trust-repo --yolo
  deepreview review owner/repo --source-branch feature/login --trust-repo
  deepreview review owner/repo --source-branch feature/login --trust-repo --no-tui

Troubleshooting:
  - Missing tools: ensure git/codex/(gh for pr mode) are on PATH or set env overrides.
  - Multicodex routing: install/expose `+"`multicodex`"+` on PATH; set DEEPREVIEW_REQUIRE_MULTICODEX=1 to fail instead of falling back to codex.
  - Auth failures: run local auth flows for the launcher deepreview is using (`+"`multicodex status`"+` or `+"`codex login status`"+`) and gh.
  - Terminal rendering issues: pass --no-tui for stable text logs.
  - Installed binaries use the embedded prompt pack. Set DEEPREVIEW_PROMPTS_ROOT to replace it. Set DEEPREVIEW_CALLER_CWD when a launcher changes directories. deepreview does not read OLDPWD.
  - To stop a run safely at any time, press Ctrl+C once (deepreview cancels and runs cleanup).
  - Invalid mode: allowed values are only pr or yolo (case-insensitive).
`, defaultConcurrency, maxConcurrency, maxConcurrency, defaultMaxRounds, maxReviewRounds, maxReviewRounds, ModePR, defaultReviewInactivitySec, defaultReviewActivityPollS, defaultReviewMaxRestarts, defaultCodexTimeoutSeconds)
}
func DoctorHelpText() string {
	return fmt.Sprintf(`deepreview doctor

Run non-mutating preflight checks for a planned deepreview run.

What this checks:
  - required tools are available on PATH
  - the selected Codex launcher is runnable
  - prompt templates and execute queue are present
  - launcher auth status is healthy (`+"`multicodex status`"+` or `+"`codex login status`"+`)
  - GitHub auth status is healthy (when mode=pr)
  - source branch is reachable on remote
  - git commit identity is configured and approved for public delivery
  - no active repo+branch run lock blocks this target
  - whether --trust-repo is set; this check is informational and does not execute repository scripts

Usage:
  deepreview doctor [<repo>] [--source-branch <branch>] [--concurrency N] [--max-rounds N] [--mode pr|yolo] [--yolo] [--trust-repo]

Notes:
  - doctor does not clone, commit, push, open PRs, or create a run directory.
  - doctor reports whether --trust-repo is set. It does not execute repository instructions, tests, hooks, filters, or policy scripts.
  - review requires --trust-repo because that execution uses operator privileges and is not a sandbox.
  - argument inference and validation follow the same rules as "deepreview review".
  - `+"`--mode pr`"+` requires a GitHub-backed repo identity.

Examples:
  deepreview doctor
  deepreview doctor owner/repo --source-branch feature/login
  deepreview doctor owner/repo --source-branch feature/login --mode yolo

Defaults:
  --concurrency %d
  --max-rounds %d
  --mode %s
`, defaultConcurrency, defaultMaxRounds, ModePR)
}
func DryRunHelpText() string {
	return fmt.Sprintf(`deepreview dry-run

Print the planned execution order for a run without mutating anything.

What this prints:
  - resolved repo, source branch, mode, Codex launcher, watchdog settings, and key settings
  - ordered stage list for prepare, round loop, and delivery
  - execute-stage step order from the configured queue
  - stop conditions and delivery behavior

Usage:
  deepreview dry-run [<repo>] [--source-branch <branch>] [--concurrency N] [--max-rounds N] [--mode pr|yolo] [--yolo] [--trust-repo]

Notes:
  - dry-run does not run Codex, does not mutate git state, does not push, and does not create a run directory.
  - dry-run reports whether --trust-repo is set. It does not execute repository instructions, tests, hooks, filters, or policy scripts.
  - argument inference and validation follow the same rules as "deepreview review".
  - `+"`--mode pr`"+` requires a GitHub-backed repo identity.

Examples:
  deepreview dry-run
  deepreview dry-run owner/repo --source-branch feature/login
  deepreview dry-run owner/repo --source-branch feature/login --mode yolo

Defaults:
  --concurrency %d
  --max-rounds %d
  --mode %s
`, defaultConcurrency, defaultMaxRounds, ModePR)
}
func CompletionHelpText() string {
	return `deepreview completion

Print a shell completion script for deepreview.

Usage:
  deepreview completion [bash|zsh]

Defaults:
  If shell is omitted, output defaults to bash.

Examples:
  deepreview completion bash > ~/.local/share/bash-completion/completions/deepreview
  mkdir -p ~/.zsh/completions
  deepreview completion zsh > ~/.zsh/completions/_deepreview
`
}
func PrintUsage() {
	fmt.Fprint(os.Stderr, MainHelpText())
}
